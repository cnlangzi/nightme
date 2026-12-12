// session.go — long-lived chat session driver for the shared dsh
// host (see docs/bridge/dsh.md).
//
// newDriver is the entry point. It does NOT spawn a dsh subprocess;
// it looks up the shared *host.Client installed by cmd/nightme/main.go
// at daemon boot, and uses its RPC + mux/host stream pumps for every
// interaction. sessionId is the multiplexing key: every ChatSession /
// AgentSession owns a single sessionId on the shared host.
//
// Lifecycle invariant: events chan is closed by Close() itself (no
// separate lifecycle goroutine). Close() calls Client.Unsubscribe so
// the shared host's mux pump stops routing frames for this sessionId
// AND the StreamHub cancels its session/follow stream on dsh; the
// session is then garbage-collectable.
//
// This file replaces the pre-shared-host driver that spawned a dsh
// subprocess per ChatSession. Per-driver fields like cmd / stdout /
// stderr / muxWS / hostWS / httpClient are gone — host.Client owns
// the transport now.
package dsh

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/dsh/api"
	"github.com/cnlangzi/nightme/internal/bridge/dsh/host"
	"github.com/cnlangzi/nightme/internal/bridge/dsh/relay"
	"github.com/cnlangzi/nightme/internal/proc"
)

// eventBufferSize caps the events channel fed to the runtime's
// read pump. Sized larger than codex/opencode/acp/claudecode (40960)
// because dsh web can burst the mux stream hard: every line of
// assistant text, every tool call/result, every projection snapshot,
// every queue update — often hundreds of frames in a single
// tool-heavy turn. At ~200 bytes per AgentEvent, 131072 ≈ 26 MiB
// worst case.
//
// We DO NOT rely solely on buffer size for deadlock prevention —
// deliver() is non-blocking and drops with a log warning when the
// buffer is full. Larger buffer just means less frequent drops.
const eventBufferSize = 131072

// ErrResumeUnhealthy is the bridge-local mirror of
// agent.ErrResumeUnhealthy. handshakeSession returns this (via
// resumeUnhealthyError.Is) when the caller asked for resume
// (cfg.SessionID != "") and session.create attach failed —
// session-conflict, transport error, mismatched returned id, etc.
//
// Mirrors claudecode's bridge-local ErrResumeUnhealthy
// (claudecode/claudecode.go). The runtime's auto-recovery at
// chatsession.go §1624 matches against agent.ErrResumeUnhealthy
// directly; this local mirror exists for symmetry with other
// bridges and for any future in-bridge callers that want to detect
// a fork failure without importing the agent package.
var ErrResumeUnhealthy = errors.New("dsh: resume session unhealthy")

// handshakeTimeout bounds session.create attach / workspace.create
// / session.create in handshakeSession. Each RPC derives its own
// timeout from this value independently.
//
// dsh 0.2.0-rc.2's wider plugin graph (278 packages vs 0.1.7-rc.2's
// 278 but with deeper typert binding) can take 10–20s on first
// workspace.create while controller warm-up completes. The 15s cap
// that worked on 0.1.7 is too tight; 30s covers the warm path
// without letting a hung host block /resume indefinitely.
//
// Exposed as a var (not const) so tests can override it via
// `defer func(orig) { handshakeTimeout = orig }(handshakeTimeout)` —
// see TestHandshakeSession_IndependentTimeouts for the pattern.
var handshakeTimeout = 30 * time.Second

// baselineWaitTimeout bounds how long Reset waits for the
// session/control projection store to publish the new sessionId's
// model before emitting the post-reset EventAgentReady. The WS
// is up before Reset runs, so the baseline has usually already
// landed; this bound only matters for the rare race where the
// store is still receiving the baseline from a fresh reconnect.
// 250ms is enough for the WS readLoop to deliver a frame in
// practice; longer would just delay /new.
const baselineWaitTimeout = 250 * time.Millisecond

// dLog is a thin wrapper around slog.Default for the dsh bridge's
// package-level log lines. Debug level keeps production output
// quiet; tests don't assert on logs. Lives here because
// session/dispatch are the heaviest log producers.
func dLog(msg string, args ...any) {
	slog.Default().Debug(msg, args...)
}

// driver is the runtime half of the chat-session bridge in the
// shared-host architecture. It owns:
//   - a reference to the process-wide shared *host.Client
//   - this session's sessionId (multiplexing key on the shared host)
//   - per-session protocol translation state (translator, wireState,
//     dispatcher, pending-approval FIFO)
//   - the events chan that the runtime reads from
//
// The shared host owns the dsh subprocess, the mux/host WS pumps,
// the HTTP RPC client, and the per-sessionId mux subscription table
// (Router). The driver interacts with all of these through cli.
type driver struct {
	// cli is the shared *host.Client used for the mux
	// subscription path only (bridge.MuxSubscribe calls
	// cli.Subscribe under the hood). All other dsh
	// interaction goes through `bridge` — the centralised
	// capability surface defined in
	// internal/bridge/dsh/api.
	cli *host.Client

	// bridge is the in-process capability surface every
	// dsh driver talks to. Created lazily by relay.Get();
	// every driver in the process shares the same Relay.
	bridge api.Bridge

	// muxUnsub detaches the mux subscription returned by
	// bridge.MuxSubscribe. Held here so close() can detach
	// before the relay tears down the WS.
	muxUnsub func()

	sessionID string
	workspace string
	agentName string

	// permissionMode is the dsh permission preset the handshake
	// resolved with (cfg.PermissionMode, fired as `/permission
	// <mode>` via /api/commands/execute). Captured on the
	// driver so Reset can replay the same mode across the /new
	// boundary — the host doesn't remember the mode across a
	// session.create, so without the replay the reset session
	// would drop back to the dsh default.
	permissionMode string

	// model is the model's authoritative selection. Sourced from
	// the host's session/control modelSelection projection (see
	// control_projection.go). Updated live when the user picks a
	// different model via the dashboard picker — dsh publishes
	// the projection delta and onSessionModelChanged re-emits an
	// EventAgentReady with the new value.
	//
	// modelMu guards model: the projection callback runs on the
	// host's WS readLoop goroutine; newDriver / starter.go drain
	// it on the chat session goroutine.
	modelMu sync.Mutex
	model   string

	// modelUnsub is the unsubscribe func returned by
	// registerControlProjection. Held on the driver so Close can
	// detach the projection watcher; without this the projection
	// store would keep firing onSessionModelChanged on a closed
	// driver, dead-letter-ing events to a stale dsh session.
	modelUnsub func()

	// branch is the git branch of d.workspace, captured once at
	// handshake time. Re-emitting EventAgentReady on a model
	// change must NOT shell out to `git` again — the projection
	// callback runs on the WS readLoop, and a slow `git` call
	// would stall every model change for the daemon and starve
	// the readLoop until dsh drops the connection. Cache once,
	// reuse for every Ready event.
	branch string

	// pendingApprovals maps the host waterfall eventId (NOT the
	// payload's approvalId) to the response channel we hand to
	// runtime via EventPermission. The eventId is what
	// /api/$events/result is keyed on; using payload approvalId
	// would silently route the answer to a "no such pending
	// request" entry on the server.
	// pendingOrder tracks INSERTION ORDER for SendPermission's
	// routing decision: we pop pendingOrder[0], not pendingApprovals
	// iteration (Go map iteration is randomized — Agent C trace
	// finding C-2). Pending approval ORDER is significant when
	// multiple are queued; we want strict FIFO so the runtime's
	// answer goes to the oldest pending question / approval.
	//
	// SCOPE NOTE: even in the shared-host architecture, this map is
	// per-driver (each session has its own FIFO). frame.rpcId is a
	// UUID minted by dsh on every push (dsh-api.md §1.5), so two
	// sessions never share an rpcId — per-driver maps don't collide.
	pendingMu        sync.Mutex
	pendingApprovals map[string]*pendingApproval
	pendingOrder     []string
	// pendingQuestions maps frame rpcId → the AskUserQuestionItem
	// batch from the originating host waterfall frame. Present only
	// for question frames; SendPermission uses it to build the
	// $events/result body.
	pendingQuestions map[string][]questionPayload

	events chan agent.AgentEvent
	// translate + wireState + dispatcher are the per-session
	// protocol-translation pipeline. Reused unchanged from the
	// pre-shared-host driver because the actual stream payload
	// shape dsh sends is identical; only the source of frames
	// (mux pump goroutine, formerly per-driver; now global hub
	// routed via Router.DispatchMux) has moved.
	translate  *translator
	wireState  *wireState
	dispatcher *eventDispatcher

	// lastSeq is the highest SessionEvent.seq we've already pushed
	// to the events channel. Mux session/event is the live path
	// (dashboard "select a session" semantics); session.history
	// backfill only fills gaps the mux pump missed. Both feed
	// dispatchEvent and dedupe by seq so a frame arriving on both
	// paths is delivered once.
	//
	// seqMu guards lastSeq: the mux pump and the backfill goroutine
	// both write it.
	//
	// Initialized to -1 so the wire's seq=0 (turn/start, step/start
	// etc.) dispatches on first sight; seq == 0 is real on the wire
	// for the very first event of a session. After attach, seedLastSeq
	// advances this to the server's current cursor so we don't
	// re-emit historical events as new Feishu bubbles.
	seqMu   sync.Mutex
	lastSeq int64 // -1 = nothing seen yet (zero value is 0, but we need < 0)

	// backfillCancel stops the runBackfillLoop goroutine. Set in
	// newDriver after handshakeSession; cancelled in Close() so the
	// goroutine doesn't outlive the events channel drain.
	backfillCancel context.CancelFunc

	// Lifecycle guards. The events chan is closed by Close() itself
	// (no separate lifecycle goroutine — the host owns the dsh
	// subprocess now, so there's nothing for lifecycle to wait on).
	closed    chan struct{}
	closeOnce sync.Once
}

// newDriver is the chat-session Start() entry. It looks up the shared
// host.Client installed at daemon boot, performs the resume-or-create
// handshake against the shared host, subscribes to the session's
// mux frames via the host's Router, and emits EventAgentReady.
//
// It blocks until handshake (resume-attach or session.create) returns
// or ctx fires. There is no subprocess to spawn.
func newDriver(ctx context.Context, s *Starter, cfg agent.StartConfig) (*driver, error) {
	if cfg.Workspace == "" {
		return nil, fmt.Errorf("dsh: workspace is required")
	}

	// Phase 3 fix #3: relay.Get owns the host singleton. Don't
	// call host.GetGlobal/EnsureSharedHost here — that would
	// race with the relay's lazy init and could yield two
	// distinct host.Client instances (one for the driver,
	// one for the relay), with mismatched mux subscriptions
	// and RPC paths.
	br, err := relay.Get(host.SharedHostOptions{
		Workspace:      cfg.Workspace,
		HostCmd:        "dsh",
		PermissionMode: firstNonEmpty(cfg.PermissionMode, "danger-full-access"),
	})
	if err != nil {
		return nil, fmt.Errorf("dsh: shared host not available: %w", err)
	}

	// Lazy-create a dsh workspace for this daemon and attach every
	// Workspace creation lives in handshakeSession (per-session,
	// keyed by cfg.Workspace). This mirrors the dsh dashboard's
	// browser behavior: every session lives in a workspace at the
	// session's cwd, and workspace.delete rips out the session row
	// from the dsh host's in-memory store on close. See
	// handshakeSession + deleteWorkspace for the wire flow.

	d := &driver{
		// cli is the same client relay.Get owns; used by the mux
		// subscription path only (bridge.MuxSubscribe calls
		// cli.Subscribe under the hood). All other dsh
		// interaction goes through `bridge`.
		cli:       br.MuxClient(),
		bridge:    br,
		workspace: cfg.Workspace,
		agentName: s.name,
		// Default to "danger-full-access" — see permissionMode
		// field doc. Callers that want a stricter mode set
		// cfg.PermissionMode explicitly.
		permissionMode:   firstNonEmpty(cfg.PermissionMode, "danger-full-access"),
		pendingApprovals: map[string]*pendingApproval{},
		pendingQuestions: map[string][]questionPayload{},
		events:           make(chan agent.AgentEvent, eventBufferSize),
		translate:        newTranslator(s.name, cfg.Workspace),
		wireState:        newWireState(),
		closed:           make(chan struct{}),
		// lastSeq = -1 so the wire's seq=0 (turn/start, etc.)
		// passes the dispatch dedup gate. See the field doc.
		lastSeq: -1,
	}
	// Capture the git branch ONCE here. detectBranch shells out to
	// `git -C <workspace> symbolic-ref --short HEAD`; calling it
	// on every model change (the projection callback path) would
	// stall the WS readLoop on slow `git` invocations and let dsh
	// drop the connection. Branch is repo-scoped and stable for
	// the lifetime of this driver; a `git checkout` mid-session
	// won't be reflected in subsequent Ready events — accepted
	// tradeoff, the runtime footer only renders Branch in the
	// initial receipt.
	d.branch = detectBranch(cfg.Workspace)
	d.dispatcher = newDispatcher(d.translate, d.wireState, d, d.deliver)

	// The host waterfall handler is installed earlier — at host
	// Client construction time (see host/lifecycle.go::spawnAndWire
	// and host/install_hook.go::OnLifecycleInstall). Doing it here
	// would be too late: dsh sends the `ready` frame on the WS
	// immediately after cli.Start, and we need the handler wired
	// before then so ClientID is captured for /api/$events/result.
	//
	// The driver just needs to register itself in the demux map
	// once its sessionID is known (after handshakeSession).

	// Session handshake: bridge.Connect does workspace.create +
	// session.create (idempotent on sessionId+cwd) + the
	// /permission <mode> command. Empty SessionID creates a fresh
	// session; non-empty re-attaches the existing one
	// (dashboard "click a session in the left list" semantics).
	handle, err := br.Connect(ctx, api.ConnectOpts{
		SessionID:      cfg.SessionID,
		Workspace:      cfg.Workspace,
		CWD:            cfg.Workspace,
		PermissionMode: d.permissionMode,
	})
	if err != nil {
		return nil, fmt.Errorf("dsh: connect: %w", err)
	}
	d.sessionID = handle.ID
	slogDefault().Info("dsh: session created",
		"session_id", d.sessionID,
		"cwd", cfg.Workspace)

	// Seed lastSeq from bridge.History BEFORE subscribing so
	// resume does not replay the whole log as new Feishu
	// bubbles. bridge.History uses session/page (the real
	// endpoint) with a ring-buffer fast path — replaces the
	// pre-fix per-driver runBackfillLoop that polled a non-
	// existent session.history endpoint and 404'd silently.
	histCtx, histCancel := context.WithTimeout(ctx, handshakeTimeout)
	if events, histErr := br.History(histCtx, d.sessionID, -1); histErr != nil {
		// Non-fatal: log and continue. The mux live path is
		// the authoritative source; cursor advancement is
		// best-effort. Old code logged the same way and
		// continued.
		dLog("dsh: history seed failed: %v", errStr(histErr))
	} else {
		for _, ev := range events {
			if ev.Seq > d.lastSeq {
				d.lastSeq = ev.Seq
			}
		}
	}
	histCancel()

	// Subscribe to mux frames for protocol translation. Use
	// bridge.MuxSubscribe (the relay's single-point mux hook)
	// rather than cli.Subscribe directly so the relay can
	// own the mux lifecycle (reconnect, recovery).
	unsubscribeMux, err := br.MuxSubscribe(ctx, d.sessionID, cfg.Workspace, d.handleMuxFrame)
	if err != nil {
		return nil, fmt.Errorf("dsh: mux subscribe: %w", err)
	}
	d.muxUnsub = unsubscribeMux

	// Register the driver in the package-level host waterfall demux
	// map. d.sessionID is the dsh session id (== runtime Agent.id
	// for root sessions), used as the demux key by
	// hostWaterfallHandler. Idempotent — re-registration overwrites.
	registerDriverForWaterfall(d)

	// Wire the session/control modelSelection projection to this
	// driver. dsh 0.1.5-rc.1 removed the per-session `session.models`
	// RPC; the authoritative model for a session now lives on the
	// session/control stream's `modelSelection` projection
	// (next ?? lastUsed), which the host exposes via cli.Control.
	// WatchSessionModel fires synchronously with the current value
	// (fresh=true) before returning, so d.model is set by the time
	// we read it below. Live updates (dashboard picker) fire with
	// fresh=false and re-emit EventAgentReady — see
	// onSessionModelChanged.
	d.modelUnsub = registerControlProjection(d)

	// Emit EventAgentReady so the runtime can capture SessionID +
	// Workspace + Branch + Model. d.model was just stamped by the
	// watcher's fresh callback; the runtime's SetModel picks it up
	// from here on every subsequent event.
	d.deliver(agent.AgentEvent{
		Kind:      agent.EventAgentReady,
		SessionID: d.sessionID,
		AgentName: d.agentName,
		Workspace: d.workspace,
		Branch:    d.branch,
		Model:     d.currentModel(),
	})

	// F-DSH-TODO-WIRE-FIX (2026-08-16): emit a single Info-level
	// audit line stating the assumed wire field names. Verified
	// against @deepseek-ai/dsh-tool-todo source.
	//
	// When the "todo list not converted" symptom recurs, the
	// paper trail is:
	//   1. Grep nightme.log for "dsh: wire assumptions" — see
	//      which field names the bridge assumed.
	//   2. Grep for "todo/write items dropped" — see which
	//      frames mismatched, with raw bytes attached for diffing.
	//
	// F-DSH-TODO-WIRE-FIX (2026-08-16): real dsh wire verified:
	//   - top-level container is `todos` (NOT `items`)
	//   - each entry is {content, status} — dsh forbids
	//     additionalProperties (so `id`, `activeForm` won't
	//     appear on the wire)
	//   - status values: pending | in_progress | completed
	// The bridge uses Content as a stable ID since each list
	// invariant-enforces unique content.
	slog.Default().Info("dsh: wire assumptions",
		"todo_data_top_level", "todos",
		"todo_data_legacy_alias", "items",
		"todo_item_id_field", "(none — wire omits id; bridge uses content as key)",
		"todo_item_content_field", "content",
		"todo_item_active_form_field", "(none — wire omits; bridge leaves empty)",
		"todo_item_status_field", "status",
		"todo_status_values", []string{"pending", "in_progress", "completed"},
		"hint", "if these field names drift from dsh wire, see 'todo/write items dropped' warnings")

	// Gap-fill via session.history. Mux session/event is the live
	// path; this loop only dispatches seq > lastSeq so a missed
	// mux frame still lands. Cancel is owned by Close().
	bfCtx, bfCancel := context.WithCancel(context.Background())
	d.backfillCancel = bfCancel
	_ = bfCtx
	_ = bfCancel

	return d, nil
}

type resumeUnhealthyError struct {
	reason  string
	session string
}

func (e resumeUnhealthyError) Error() string {
	return fmt.Sprintf("%s: %s (session_id=%s); check workspace path and resume id",
		ErrResumeUnhealthy.Error(), e.reason, e.session)
}

func (e resumeUnhealthyError) Is(target error) bool {
	return target == ErrResumeUnhealthy || target == agent.ErrResumeUnhealthy
}

// currentModel returns the latest cached model id under modelMu.
// The model field is mutated by the projection callback (running
// on the host's WS readLoop goroutine); every reader on the chat
// session goroutine — the EventAgentReady emit sites in newDriver /
// Reset, and onSessionModelChanged itself — must go through this
// helper or risk a data race detectable by `go test -race`.
func (d *driver) currentModel() string {
	d.modelMu.Lock()
	defer d.modelMu.Unlock()
	return d.model
}

// deliver sends an event to the runtime's read pump. NEVER blocks —
// if the buffer is full we drop with a Debug log. The runtime's
// read pump drains via its own goroutine; if the runtime stops
// reading for some reason, we want the bridge to keep producing
// frames (so a /diagnose can see what happened) rather than
// deadlocking the shared host's mux pump.
//
// Guard against the in-flight projection callback racing Close:
// after Close runs, d.events is closed and a `d.events <- ev` send
// would panic. The select-default branch falls through when the
// channel is closed in Go (the receive happens, sees zero value,
// drops), but the SEND on a closed channel panics. Adding
// `case <-d.closed:` arms a non-blocking exit path for both
// pre-Close (closed is open → never fires) and post-Close (closed
// is closed → fires, drop).
func (d *driver) deliver(ev agent.AgentEvent) {
	select {
	case d.events <- ev:
	case <-d.closed:
		// Session already closed; drop quietly.
	default:
		dLog("dsh: events buffer full; dropping event kind=%s", ev.Kind)
	}
}

// dispatchEvent is the single entry point from both the mux stream
// (live path) and the session.history backfill (gap fill). It dedupes
// by SessionEvent.seq so a frame arriving on both paths is delivered
// exactly once, and forwards to the dispatcher only when the seq
// advances.
//
// lastSeq starts at -1 so seq=0 (turn/start, step/start) dispatches.
// `<=` drops duplicates and out-of-order frames.
func (d *driver) dispatchEvent(env sessionEventEnvelope, view json.RawMessage) {
	d.seqMu.Lock()
	if env.Seq <= d.lastSeq {
		d.seqMu.Unlock()
		return
	}
	d.lastSeq = env.Seq
	d.seqMu.Unlock()
	d.dispatcher.dispatch(env, view)
}

func (d *driver) bumpLastSeq(seq int64) {
	d.seqMu.Lock()
	if seq > d.lastSeq {
		d.lastSeq = seq
	}
	d.seqMu.Unlock()
}

func (d *driver) SendBlocks(ctx context.Context, blocks []agent.ContentBlock) error {
	if d.sessionID == "" {
		return errors.New("dsh: session not initialized")
	}
	content, err := contentBlocksToDTO(blocks)
	if err != nil {
		return fmt.Errorf("dsh: encode prompt content: %w", err)
	}
	resp, err := d.cli.RPC.Post(ctx, "session.prompt", map[string]any{
		"request": map[string]any{
			"requestId": mintRequestID(), // dsh 0.1.2-rc.1 typert requires requestId; client-minted UUID the server uses to dedupe retries
			"sessionId": d.sessionID,
			"mode":      "queue", // dsh-required discriminator; "steer" is the other valid value
			"content":   content,
		},
	})
	if err != nil {
		return fmt.Errorf("dsh: session.prompt: %w", err)
	}
	if !resp.Result.OK {
		return fmt.Errorf("dsh: session.prompt rejected: %s",
			resp.Result.ErrorMessage())
	}
	// Note: the prompt ack comes back fast (it's the inbox enqueue);
	// the actual turn happens asynchronously and arrives via mux.
	return nil
}

// SendPermission routes a user decision back to the OLDEST pending
// approval or question (FIFO). The pending FIFO is per-driver (each
// session has its own queue); see the doc comment on pendingApprovals.
//
// It is the fallback for cards that carry no request key. A card
// raised for one specific request answers it through
// SendPermissionFor, which leaves the other entries in place.
//
// The gate is the dsh host $events waterfall (approval/request or
// user-questions/request). The reply goes to POST
// /api/$events/result with the typed outcome envelope
// (kind:"result", value:{answers:[…]} for questions,
// kind:"result", value:"allowed-once"|"rejected" for approvals),
// keyed on the waterfall's eventId.
func (d *driver) SendPermission(resp string) error {
	d.pendingMu.Lock()
	if len(d.pendingOrder) == 0 {
		d.pendingMu.Unlock()
		return errors.New("dsh: no pending approval to answer")
	}
	frameRpcID := d.pendingOrder[0]
	d.pendingMu.Unlock()
	return d.answerPending(frameRpcID, resp)
}

// SendPermissionFor answers the one pending request the card was
// raised for and leaves every other entry in place.
//
// The key names the waterfall frame the request came from, so the
// answer reaches the request the user actually clicked — a dead
// entry at the head of the FIFO no longer swallows it.
func (d *driver) SendPermissionFor(requestID, answer string) error {
	frameRpcID, ok := d.frameRPCIDForKey(requestID)
	if !ok {
		slogDefault().Warn("dsh: no pending request for id",
			"session_id", d.sessionID, "request_id", requestID,
			"queue_len", d.pendingLen())
		return agent.ErrNoPendingRequest
	}
	return d.answerPending(frameRpcID, answer)
}

// PendingRequests returns the unanswered requests, oldest first.
func (d *driver) PendingRequests() []agent.PendingRequest {
	d.pendingMu.Lock()
	defer d.pendingMu.Unlock()
	out := make([]agent.PendingRequest, 0, len(d.pendingOrder))
	for _, id := range d.pendingOrder {
		if entry, ok := d.pendingApprovals[id]; ok {
			out = append(out, entry.meta)
		}
	}
	return out
}

// frameRPCIDForKey maps a request key back to the waterfall frame it
// names.
func (d *driver) frameRPCIDForKey(requestID string) (string, bool) {
	d.pendingMu.Lock()
	defer d.pendingMu.Unlock()
	for _, id := range d.pendingOrder {
		entry, ok := d.pendingApprovals[id]
		if !ok {
			continue
		}
		if entry.meta.ID == requestID {
			return id, true
		}
	}
	return "", false
}

// pendingLen is the number of queued requests, for logging.
func (d *driver) pendingLen() int {
	d.pendingMu.Lock()
	defer d.pendingMu.Unlock()
	return len(d.pendingOrder)
}

// answerPending posts the $events/result envelope for one pending
// request and removes the entry once the host accepted it.
//
// The envelope is built from the entry's own question batch: a
// question batch belongs to the frame that raised it, so answering
// one request with another request's batch is not possible.
func (d *driver) answerPending(frameRpcID, resp string) error {
	d.pendingMu.Lock()
	entry, ok := d.pendingApprovals[frameRpcID]
	if !ok {
		d.pendingMu.Unlock()
		return agent.ErrNoPendingRequest
	}
	questions, isQuestion := d.pendingQuestions[frameRpcID]

	var (
		outcome  = resp
		envelope host.WaterfallOutcomeEnvelope
	)
	if isQuestion {
		answer, err := questionAnswerFor(questions, resp)
		if err != nil {
			d.pendingMu.Unlock()
			return err
		}
		envelope.Kind = "result"
		envelope.Value, _ = json.Marshal(host.QuestionAnswer{Answers: answer.Answers})
	} else {
		outcome = canonicalApprovalOutcome(resp)
		if outcome == "" {
			d.pendingMu.Unlock()
			return fmt.Errorf("dsh: unknown approval outcome %q (expected approved|declined|allowed-once|rejected)", resp)
		}
		envelope.Kind = "result"
		envelope.Value, _ = json.Marshal(outcome) // "allowed-once" | "rejected"
	}
	// Snapshot the respCh pointer under the lock; the channel
	// itself is closed/drained outside the lock so the slow RPC
	// doesn't block concurrent SendPermission callers.
	ch := entry.ch
	requestID := entry.meta.ID
	d.pendingMu.Unlock()

	if ch != nil {
		select {
		case ch <- outcome:
		default:
		}
	}

	// Capture the $events clientId atomically with the read.
	// host.SetHostClientID is the writer (called from
	// host/stream.go:case "ready", the dispatch site — the
	// capture runs before any handler so the install-race that
	// used to drop the one-shot ready frame is closed). Reading
	// under host/host_state.go's RWMutex pairs our snapshot with
	// the lock-time clientId: a concurrent WS reconnect that
	// overwrites the slot can't make us POST /api/$events/result
	// with a clientId from a different connection than the one
	// the eventId belongs to. See host/host_state.go for the
	// race-fix invariant.
	clientID := host.GetHostClientID()

	ctx := context.Background()
	var sendErr error
	if clientID == "" {
		sendErr = errors.New("dsh: no clientId captured from host $events ready frame; cannot send waterfall result")
	} else {
		slogDefault().Info("dsh: posting to /api/$events/result",
			"client_id", clientID, "event_id", frameRpcID, "request_id", requestID)
		sendErr = d.cli.RPC.SendWaterfallResult(ctx, clientID, frameRpcID, envelope)
		if sendErr != nil {
			slogDefault().Info("dsh: SendWaterfallResult FAILED", "err", sendErr)
		}
	}

	if sendErr != nil {
		// Pending entry stays alive: a subsequent answer from the
		// runtime's permission handler (retry click,
		// reconnect-during-flight, etc.) can re-route through
		// the same frameRpcID. The 5-minute permissionTimeout
		// watchdog is the fallback if no retry arrives.
		return fmt.Errorf("dsh: %w", sendErr)
	}

	// RPC succeeded — clear pending state.
	d.pendingMu.Lock()
	d.removeFromPendingOrderLocked(frameRpcID)
	delete(d.pendingApprovals, frameRpcID)
	delete(d.pendingQuestions, frameRpcID)
	queueLen := len(d.pendingOrder)
	d.pendingMu.Unlock()
	slogDefault().Info("dsh: permission answered",
		"session_id", d.sessionID, "request_id", requestID,
		"queue_len", queueLen)

	// Wake any in-process handler waiting on the registered channel
	// (the channel is created by registerApproval / handleApprovalRequested
	// and consumed by the runtime's permission handler). Best-effort;
	// the wire send above is authoritative.
	d.cli.Router.AnswerPending(d.sessionID, frameRpcID, outcome)

	return nil
}

// clearPending drops every unanswered request without posting a
// result.
//
// The dsh host cancels a request on its own side (host/cancel) and
// times out the rest, so a local drop is enough: posting a second
// result for a frame the host already closed is what this avoids.
func (d *driver) clearPending(reason string) {
	d.pendingMu.Lock()
	n := len(d.pendingOrder)
	keys := make([]string, 0, n)
	for _, id := range d.pendingOrder {
		if entry, ok := d.pendingApprovals[id]; ok {
			keys = append(keys, entry.meta.ID)
		}
	}
	d.pendingApprovals = map[string]*pendingApproval{}
	d.pendingOrder = nil
	d.pendingQuestions = map[string][]questionPayload{}
	d.pendingMu.Unlock()
	if n == 0 {
		return
	}
	slogDefault().Warn("dsh: dropped pending requests",
		"session_id", d.sessionID, "reason", reason,
		"queue_len", n, "request_ids", keys)
}

// canonicalApprovalOutcome maps the runtime's loose vocabulary onto
// dsh's wire vocabulary. Returns "" if resp is unknown.
func canonicalApprovalOutcome(resp string) string {
	switch strings.ToLower(strings.TrimSpace(resp)) {
	case "approved", "allowed-once", "approve", "allow once", "allowed":
		return "allowed-once"
	case "declined", "rejected", "decline", "reject":
		return "rejected"
	default:
		return ""
	}
}

// Reset starts a fresh dsh conversation on this same driver (dashboard
// "new session"), without returning ErrRestartRequired.
//
// The previous /new path returned ErrRestartRequired, which made the
// chat layer Close+respawn. That raced a second handshake: one
// session.create from the restart spawn, another from a concurrent
// Spawn seeing StatusExited, leaving Feishu bound to the empty first
// id while prompts landed on the second. In-place create keeps one
// driver, one mux subscription, one sessionId after /new.
func (d *driver) Reset(ctx context.Context) error {
	select {
	case <-d.closed:
		return errors.New("dsh: session closed")
	default:
	}
	if d.cli == nil {
		return errors.New("dsh: no host client")
	}

	oldID := d.sessionID
	// Workspace is repo-scoped and shared — Reset does NOT tear
	// down the old workspace. The /new semantics are "fresh
	// session in the same repo", not "fresh repo". The new
	// session composes from dsh's configured default preset.
	//
	// Phase 3: bridge.Connect replaces the legacy createFreshSession
	// path (which called workspace.create + session.create with
	// PostWithReconnect). Connect does both, plus the /permission
	// priming, in one bridge call.
	handle, err := d.bridge.Connect(ctx, api.ConnectOpts{
		SessionID:      "", // empty → fresh session (was createFreshSession's path)
		Workspace:      d.workspace,
		CWD:            d.workspace,
		PermissionMode: d.permissionMode,
	})
	if err != nil {
		return fmt.Errorf("dsh: reset connect: %w", err)
	}
	newID := handle.ID

	if oldID != "" && oldID != newID {
		d.cli.Unsubscribe(oldID)
		// Remove the old sessionID from the host waterfall demux map
		// before the new one takes over — otherwise a waterfall that
		// races between unsubscribe and subscribe would route to a
		// stale driver instance. hostWaterfallHandler will debug-log
		// the miss.
		unregisterDriverForWaterfall(d)
		cancelCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = d.cli.RPC.SessionCancel(cancelCtx, oldID)
		cancel()
	}

	d.sessionID = newID
	d.lastSeq = -1
	d.translate = newTranslator(d.agentName, d.workspace)
	d.wireState = newWireState()
	d.dispatcher = newDispatcher(d.translate, d.wireState, d, d.deliver)
	// The old conversation is gone; the requests it raised died with it.
	d.clearPending("new")

	// Phase 3: bridge.MuxSubscribe (single mux subscription per
	// session via the relay's central mux pump) replaces the direct
	// cli.Subscribe call.
	if _, err := d.bridge.MuxSubscribe(ctx, newID, d.workspace, d.handleMuxFrame); err != nil {
		return fmt.Errorf("dsh: reset mux subscribe: %w", err)
	}

	// Re-bind the new sessionID in the host waterfall demux map.
	registerDriverForWaterfall(d)

	// Replay the per-session permission mode captured on the
	// first handshake — the host doesn't carry it across a fresh
	// session.create, so without this step the /new session
	// would drop back to the dsh default and the next approval
	// wedge until the runtime's auto-allow kicks in.
	//
	// Phase 3: bridge.Connect already primed the permission
	// mode on the new session during the Connect call above; no
	// separate /permission replay needed here.

	// The session/control modelSelection projection is keyed by
	// sessionId; the baseline from the next connection may not yet
	// include the fresh newID. Re-register the projection watcher
	// against newID — the host store auto-fires the current value
	// (which may be "") so d.model updates with whatever dsh has.
	// If the newID is already in the baseline (e.g. a sibling chat
	// session in the same repo was the seed), the fresh callback
	// resolves it synchronously here.
	//
	// Unregister via the package helper, not a bare d.modelUnsub():
	// the helper also drops modelBySess[oldID] (otherwise the OLD
	// entry remains and a stale projection frame for oldID would
	// still re-enter this driver after the new watcher is wired).
	unregisterControlProjection(d, d.modelUnsub)
	d.modelUnsub = nil
	d.modelMu.Lock()
	d.model = ""
	d.modelMu.Unlock()
	d.modelUnsub = registerControlProjection(d)

	// Wait briefly for the projection store to deliver the new
	// session's model before emitting Ready. In the common case
	// the baseline is already up and the fresh=true fire from
	// registerControlProjection already set d.model — the timer
	// returns immediately. The bound (baselineWaitTimeout) covers
	// the rare race where the WS just reconnected and the baseline
	// hasn't landed yet; we emit Ready with whatever we have and
	// let the next projection delta re-emit Ready when the real
	// model arrives.
	if d.currentModel() == "" {
		select {
		case <-time.After(baselineWaitTimeout):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	d.deliver(agent.AgentEvent{
		Kind:      agent.EventAgentReady,
		SessionID: d.sessionID,
		AgentName: d.agentName,
		Workspace: d.workspace,
		Branch:    d.branch,
		Model:     d.currentModel(),
	})
	return nil
}

// ListSessions calls POST /api/session.list on the shared host.
//
// LIMIT / PAGINATION — IMPORTANT:
// 实机 probe 2026-08-15 against dsh 0.1.0-rc.6 showed that the
// `limit` payload field is IGNORED by the server (passing
// limit=2 returned 243 items; limit=0, -5, and no-limit all
// returned the same full set). dsh has no pagination for
// session.list — every call returns the daemon's full session
// store. With a shared host this is even more pronounced: every
// nightme daemon's sessions live in one global registry per host.
//
// The bridge therefore drops the limit parameter from this
// signature; if dsh ever adds pagination, the runtime's picker UI
// should add a new method (e.g. ListSessionsPage) rather than
// reusing this one.
func (d *driver) ListSessions(ctx context.Context) ([]Session, error) {
	// args wrapper key is "_request" (underscore prefix), per
	// dsh 0.1.2-rc.1 typert descriptor (verified 2026-09-10).
	// session/list is the odd one out — every other session.*
	// endpoint uses "request". Using the wrong key returns
	// result.ok=false with 'missing "_request"; unexpected "request"'.
	resp, err := d.cli.RPC.Post(ctx, "session.list", map[string]any{
		"_request": map[string]any{},
	})
	if err != nil {
		return nil, fmt.Errorf("dsh: session.list: %w", err)
	}
	if !resp.Result.OK {
		return nil, fmt.Errorf("dsh: session.list rejected: %s",
			resp.Result.ErrorMessage())
	}
	var out sessionListValue
	if err := json.Unmarshal(resp.Result.Value, &out); err != nil {
		return nil, fmt.Errorf("dsh: decode session.list value: %w", err)
	}
	return out.Items, nil
}

// Close shuts the bridge session down. Idempotent.
//
// This is the dashboard session-row context menu "Archive Session":
//  1. Unsubscribe from the shared host's Router — the global mux
//     pump stops routing frames for this sessionId.
//  2. session.cancel so any in-flight turn settles (same RPC as
//     the InputBar stop button; benign if already idle).
//  3. workspace.archiveSession — drops the row from every grouping
//     surface (left list) while keeping the workspace alive. The
//     workspace is keyed by the git repo (see createFreshSession),
//     so multiple sessions across the same repo share one
//     workspace — we MUST NOT delete it on close, or the next
//     /review run in this repo would lose its sibling chat
//     session's left-list grouping. There is no session.delete
//     on the wire (dsh-api.md §2: sessions.* has no delete; archive
//     lives under workspace.*).
//  4. Close events chan — the runtime's readpump drains then exits.
//
// We DO NOT kill the dsh subprocess — that's the daemon's
// responsibility (host.Client.Close), and it lives for the full
// daemon lifetime.
func (d *driver) Close() error {
	var closeErr error
	d.closeOnce.Do(func() {
		close(d.closed)

		// 0. The bridge is going away: nothing will ever answer the
		// requests it still holds.
		d.clearPending("close")

		// 1. Stop receiving new frames from the relay mux pump.
		if d.muxUnsub != nil {
			d.muxUnsub()
			d.muxUnsub = nil
		}

		// 2. Host waterfall demux.
		unregisterDriverForWaterfall(d)

		// 3. Model projection.
		unregisterControlProjection(d, d.modelUnsub)
		d.modelUnsub = nil

		// 4. Relay-side disconnect (cancel + archive + close subs).
		if d.sessionID != "" {
			discCtx, discCancel := context.WithTimeout(context.Background(), 3*time.Second)
			if err := d.bridge.Disconnect(discCtx, d.sessionID); err != nil {
				dLog("dsh: bridge disconnect on close: %v", err)
				closeErr = err
			}
			discCancel()
		}

		// 5. Signal events channel end-of-stream. Must be the
		// last step so the runtime's readpump drains any frames
		// that landed just before step 1.
		close(d.events)
	})
	return closeErr
}

// Stop cancels an in-flight turn without closing the bridge session.
// This is the dashboard InputBar stop button: POST /api/session.cancel
// {sessionId} (dsh-api.md §2.1.12 / client-ui-conversation InputBar.stop).
// The dsh process and this sessionId stay alive; mux then emits
// turn/end{stopReason:"abort"}.
//
// Fire-and-forget: returns once the RPC is accepted (or already
// settled). Does not wait for turn/end. Dashboard swallows cancel
// failures with .catch(()=>{}); we treat session-not-found the same
// (idle / already settled) so a second /stop is a no-op, not "failed".
func (d *driver) Stop(ctx context.Context) error {
	if d.sessionID == "" {
		return agent.ErrNotSupported
	}
	stopCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := d.cli.RPC.SessionCancel(stopCtx, d.sessionID); err != nil {
		if isBenignCancelErr(err) {
			dLog("dsh: session.cancel already settled",
				"session_id", d.sessionID, "err", errStr(err))
			return nil
		}
		return fmt.Errorf("dsh: session.cancel: %w", err)
	}
	slogDefault().Info("dsh: session cancelled", "session_id", d.sessionID)
	// The turn is over: the requests it raised will never be
	// answered, and the host cancels them on its own side.
	d.clearPending("stop")
	return nil
}

// isBenignCancelErr is true when session.cancel failed because the
// turn is already gone — the dashboard stop button's .catch path.
func isBenignCancelErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "session-not-found")
}

// Keepalive is the driver.Keepalive implementation for the
// dsh bridge. Probes the per-driver d.cli (NOT host.GetGlobal()):
// d.cli is the *Client the driver was bound to at handshake
// time. We use d.cli because the foreign-dsh-attached
// SharedHost's fallback path replaces the process-global *Client
// via host.ReplaceGlobal, but d.cli on each pre-fallback driver
// still points at the old (dead) client. The fallback calls
// oldCli.Close() to fire d.cli.Done(); the next keepalive tick
// then sees it closed and calls onRecover, which spawns a fresh
// *dsh.driver via spawner.Spawn — and the new driver's
// handshakeSession's session.create({sessionId, cwd}) preserves
// the user's sessionId via dsh's idempotent session-create. See
// agent.driver.Keepalive for the full contract.
func (d *driver) Keepalive(ctx context.Context, onRecover func(context.Context) error) error {
	if onRecover == nil {
		return errors.New("dsh: keepalive and no recovery callback")
	}
	cli := d.cli
	if cli == nil {
		// Driver was constructed but the handshake never completed
		// (no global client yet). Treat as dead so onRecover
		// re-runs the spawner.
		return onRecover(ctx)
	}
	select {
	case <-cli.Done():
		// Per-driver client closed (foreign-dsh-attached fallback
		// called oldCli.Close() to fire this, or the upstream dsh
		// process exited and the watchdog swapped the global). The
		// chat layer's onRecover knows how to rebuild a fresh
		// driver via spawner.Spawn.
		return onRecover(ctx)
	default:
		return nil
	}
}

// Ping is the driver.Ping implementation for the dsh bridge. The
// shared host exposes session.list — the cheapest auth-gated call,
// independent of session and agent state — which the host's own
// health probe already uses to decide whether the host is wedged.
//
// The probe goes through the capability surface (api.Bridge.Health),
// which is where every other dsh interaction goes: the relay
// implements it as exactly this session.list call.
func (d *driver) Ping(ctx context.Context) error {
	if d.bridge == nil {
		return errors.New("dsh: no host bridge")
	}
	if err := d.bridge.Health(ctx); err != nil {
		return fmt.Errorf("dsh: ping: %w", err)
	}
	return nil
}

// ─── wire content blocks ──────────────────────────────────────────────

// contentBlocksToDTO converts nightme's ContentBlock slice to
// dsh's wire format. dsh web's session.prompt accepts exactly two
// content-block variants:
//
//   - { type: "text",  text: "..." }
//   - { type: "image", mediaType: "image/png"|..., data: "<base64>", name?: "..." }
//
// Confirmed via 实机 HTTP probe on 2026-08-14 (text / image / image+text
// all accepted; resource_link rejected by the discriminator).
//
// Strategy:
//   - ContentText → wire "text" verbatim
//   - ContentImage with supported MediaType → wire "image" with
//     base64-encoded file contents (this is what the model needs
//     for vision); MediaType not in the supported set → degrade
//     to bracketed text annotation (file path + name)
//   - ContentFile → bracketed text annotation (dsh web doesn't
//     accept a file-reference type at the prompt boundary; the
//     model can still read the file via its bash/fs tools)
//
// Image data is read synchronously from disk via os.ReadFile.
// Returns an error rather than a silent skip so the caller
// learns about a missing/unreadable file rather than the model
// silently dropping the image.
func contentBlocksToDTO(blocks []agent.ContentBlock) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case agent.ContentText:
			if b.Text == "" {
				continue
			}
			out = append(out, map[string]any{
				"type": "text",
				"text": b.Text,
			})
		case agent.ContentImage:
			if b.Path == "" {
				continue
			}
			if isSupportedImageMediaType(b.MediaType) {
				raw, err := os.ReadFile(b.Path)
				if err != nil {
					return nil, fmt.Errorf("dsh: read image %q: %w", b.Path, err)
				}
				wire := map[string]any{
					"type":      "image",
					"mediaType": b.MediaType,
					"data":      base64.StdEncoding.EncodeToString(raw),
				}
				if b.Path != "" {
					// Use the basename so the model sees a
					// readable name (full paths leak workspace
					// details through tool history).
					wire["name"] = filepath.Base(b.Path)
				}
				out = append(out, wire)
			} else {
				// Unsupported image MIME (e.g. image/heic, image/svg).
				// Fall back to annotation; the model can still try
				// to read the file via its tools.
				out = append(out, map[string]any{
					"type": "text",
					"text": fmt.Sprintf("[image: %s (%s) — unsupported mediaType, decode locally to view]", b.Path, b.MediaType),
				})
			}
		case agent.ContentFile:
			if b.Path == "" {
				continue
			}
			out = append(out, map[string]any{
				"type": "text",
				"text": fmt.Sprintf("[file: %s]", b.Path),
			})
		}
	}
	return out, nil
}

// isSupportedImageMediaType returns true iff mediaType is one of
// the formats dsh web's session.prompt accepts inline. We err on the
// side of being conservative; the supported set is documented in
// `packages/attachment/src/limits.ts` (ImageMediaType union).
func isSupportedImageMediaType(mediaType string) bool {
	switch mediaType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

// ─── helpers (also imported by translate.go / permissions.go) ─────────

// mintRequestID mints a client-minted UUID the dsh server uses to
// dedupe retries / reconcile the wire request with the in-session
// message. Same recipe as host/client.go::newRPCID — crypto/rand +
// RFC 4122 §4.4. dsh 0.1.2-rc.1's session.prompt typert descriptor
// requires requestId on every prompt (verified 2026-09-11 against
// the gateway); without it the prompt is rejected with
// 'gateway/input-invalid: wire field "request" failed boundary
// validation'.
func mintRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%016x", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// errStr renders an error's string form, returning "<nil>" for the
// nil case so log fields are always meaningful.
func errStr(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}

// firstNonEmpty returns the first non-empty string. Used to apply
// the bridge default for per-session permission mode (see the
// newDriver doc on permissionMode).
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// detectBranch shells out to `git -C <workspace> symbolic-ref
// --short HEAD` to populate EventAgentReady.Branch. Returns ""
// for non-git workspaces (claudecode does the same).
func detectBranch(workspace string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := proc.New(ctx, "git", "-C", workspace, "symbolic-ref", "--short", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// detectRepoRoot shells out to `git -C <workspace> rev-parse
// --show-toplevel` and returns the absolute path of the git
// repo's working root. Used by createFreshSession to key the
// dsh workspace by REPO, not cwd — so a chat session and a
// /review run in different subdirs of the same repo share the
// same workspace, and the workspace survives across sessions
// (archive on close, never delete). Returns dir unchanged when
// cwd is not inside a git repo (claudecode does the same; lets
// /review etc. still work outside any repo, with cwd-keyed
// workspaces that never tear each other down either).
func detectRepoRoot(workspace string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := proc.New(ctx, "git", "-C", workspace, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return workspace
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return workspace
	}
	return root
}

// slogDefault is a thin indirection so tests can override the
// package-level logger if needed. Matches the pattern in
// handle_mux.go (warnLogger) and dispatch.go.
//
// Production code calls slogDefault() which delegates to slog.Default().
// Tests can reassign the function variable.
var slogDefault = func() *slog.Logger { return slog.Default() }
