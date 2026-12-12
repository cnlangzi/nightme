// Public Agent (template + live) for the codex app-server bridge.
//
// Two states share one type:
//
//   - Template state (after New, before Start): only the spec-half
//     fields are populated. Registered in agent.Builtins and held
//     there as a long-lived singleton per name.
//
//   - Live state (after Start, before Close): the receiver is a
//     freshly-allocated clone with runtime fields populated (session,
//     events, deliver, etc.). Calls to Events / PID / Send* / New /
//     Close are valid here.
//
// The template in Builtins is never mutated; Start returns a
// separate *driver so concurrent Start calls from different chats do
// not interfere with each other.
//
// Session lifetime is two-tier:
//
//   - process: newSession() → cmd.Wait() → close(events)
//   - turn:    turn/start → stream events → turn/completed → EventAgentDone{Reason:"settled"}
//
// The process can carry many turns. EventAgentDone marks the end of
// one turn but does NOT close the events channel; only process exit
// (or Close) does that. This mirrors the contract documented in
// docs/bridge/codex.md §2.3 and lets ChatSession's
// readpump continue reading across many turns on the same AS.
//
// The liveness probe (driver.Ping) asks for `getAuthStatus` — the
// cheapest call in the protocol, which reads the auth state and
// touches neither the thread nor the turn, so the app-server answers
// it while a turn is running. The request carries an empty params
// object: the app-server rejects a request whose params field is
// missing. The answer never reaches the model's context. The probe
// rides the session's own pending-request map: the answer is not
// published as an event, so the probe does not wait for the event
// pipeline to deliver anything. The protocol loop that reads the
// answer also reads the events, so a fully blocked event channel can
// still delay it.
package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/agent/procutil"
)

// ─── errors ───

// ErrTurnBusy is returned by SendBlocks when a previous turn is still
// streaming. The caller may retry after the turn settles.
var ErrTurnBusy = errors.New("codex: previous turn still active")

// ErrImageTooLarge is returned by SendBlocks when a single image
// exceeds maxImageBytes. Mirrors pi's limit.
var ErrImageTooLarge = errors.New("codex: image too large")

const maxImageBytes = 10 * 1024 * 1024

// ─── Agent struct ───

// Agent is the Codex-app-server bridge descriptor. See file doc for
// the template vs live state semantics.
type driver struct {
	// ─── runtime fields (zero before Start; populated on the clone) ───
	session *session

	closeOnce sync.Once
	closed    chan struct{}

	// pendingMu guards pendingTurnActive and currentTurnID.
	//
	// pendingTurnActive is set true on entry to SendBlocks and
	// released by the translator's onTurnEnd at the per-turn
	// terminal event (turn/completed / turn/failed /
	// thread/status/changed.idle). Stop() reads pendingTurnActive
	// to decide whether there is anything to interrupt.
	//
	// currentTurnID is the turnId returned by the most recent
	// turn/start RPC. It is the half of (threadId, turnId) Stop()
	// passes to turn/interrupt. Empty until turn/start's response
	// arrives — Stop() waits briefly for that response when
	// pendingTurnActive is true but currentTurnID is still empty.
	pendingMu         sync.Mutex
	pendingTurnActive bool
	currentTurnID     string
}

// ─── lifecycle ───

// Start spawns codex app-server and returns a live Agent that streams
// events on its Events channel.
//
// Start clones the receiver — the template in Builtins is untouched.
// The clone gets template fields copied (defensively), runtime fields
// zeroed, then exec.CommandContext spawns the process, the read pump
// + stderr drainer + lifecycle goroutine are kicked off, and the
// initialize + thread/start handshake runs synchronously before
// Start returns.
//
// cfg.Workspace is the child process's cwd. cfg.Args / cfg.Env are
// forwarded. cfg.SessionID, when non-empty, is forwarded as
// thread/resume. cfg.PermissionMode is ignored (the app-server uses
// approvalPolicy on a per-turn / per-thread basis; not exposed yet).
func newDriver(ctx context.Context, s *Starter, cfg agent.StartConfig) (*driver, error) {
	if cfg.Workspace == "" {
		return nil, fmt.Errorf("codex: workspace is required")
	}

	live := &driver{
		closed: make(chan struct{}),
	}

	cLog("Start enter",
		"agent", s.name,
		"command", s.command,
		"workspace", cfg.Workspace,
		"resume_id", cfg.SessionID,
	)

	sess, err := newSession(ctx, sessionConfig{
		name:      s.name,
		command:   s.command,
		workspace: cfg.Workspace,
		args:      s.args,
		env:       cfg.Env,
		sessionID: cfg.SessionID,
		resume:    cfg.SessionID != "",
	})
	if err != nil {
		return nil, err
	}
	live.session = sess

	// Translator is wired AFTER newSession so we have access to
	// the session's current thread id / model. onTurnEnd releases
	// the busy guard at the per-turn terminal event; the prior
	// defer-in-SendBlocks pattern cleared it the instant turn/start
	// returned, opening a window where a concurrent SendBlocks would
	// race the in-flight turn on codex's side.
	tr := newTranslator(
		live.deliver, s.name, cfg.Workspace, sess.branch, sess.stderrTail,
		// Captures live (not the template): SendBlocks is
		// called on the live clone, so the busy guard lives on
		// live. Clearing `d.pendingTurnActive` (the template)
		// would leave live's guard stuck at true forever and
		// every subsequent SendBlocks would return ErrTurnBusy.
		func() {
			live.pendingMu.Lock()
			live.pendingTurnActive = false
			live.pendingMu.Unlock()
		},
	)
	// A cancelled turn takes the requests it raised with it. The
	// hook is set before the translator is published, so it is in
	// place before any notification can reach it.
	tr.onTurnInterrupted = func() {
		sess.clearPending("turn_interrupted")
	}
	live.session.translator.Store(tr)

	// Synthesize the initial EventAgentReady. The runtime subscribes
	// to Events(); it will see this immediately and capture the
	// thread id via SetSessionID.
	live.deliver(agent.AgentEvent{
		Kind:      agent.EventAgentReady,
		SessionID: sess.sessionID(),
		Model:     sess.modelName(),
		AgentName: s.name,
		Workspace: cfg.Workspace,
		Branch:    sess.branch,
	})
	cLog("Start: EventAgentReady emitted",
		"pid", sess.pid,
		"thread_id", sess.sessionID(),
		"model", sess.modelName(),
	)

	go func() {
		<-ctx.Done()
		_ = live.Close()
	}()

	return live, nil
}

// Events streams AgentEvent values until the session ends. The channel
// is closed by the session's lifecycle goroutine only when the
// underlying process (or transport) terminates — NOT after every
// EventAgentDone. Long-lived bridges multiplex many turns over a
// single process; AgentDoneEvent.Reason disambiguates turn-end from
// process-end.
func (d *driver) Events() <-chan agent.AgentEvent { return d.session.events }

// PID returns the OS process id of the underlying child. A driver
// without a session has no child yet — 0 means "not running".
func (d *driver) PID() int {
	if d.session == nil {
		return 0
	}
	return d.session.pid
}

// ─── user input ───

// SendBlocks delivers a structured user turn. The bridge maps:
//
//	ContentText  → {type:"text", text, text_elements:[]}
//	ContentImage → stage to disk + {type:"localImage", path}
//	ContentFile  → "@<path>" appended to a text block
//
// Empty blocks is a no-op. Concurrent calls during a streaming turn
// return ErrTurnBusy (the app-server single-turns per thread).
func (d *driver) SendBlocks(ctx context.Context, blocks []agent.ContentBlock) error {
	cLog("SendBlocks enter", "blocks", len(blocks), "threadID", func() string {
		if d.session == nil {
			return "<nil>"
		}
		return d.session.sessionID()
	}())
	if len(blocks) == 0 {
		return nil
	}
	d.pendingMu.Lock()
	if d.pendingTurnActive {
		d.pendingMu.Unlock()
		return ErrTurnBusy
	}
	d.pendingTurnActive = true
	d.pendingMu.Unlock()
	// pendingTurnActive is released by the translator's onTurnEnd
	// callback when the turn settles (turn/completed, turn/failed,
	// or thread/status/changed.idle). NOT here — clearing on
	// SendBlocks return would re-open the busy window while the
	// turn is still active on codex's side.

	input := make([]turnInput, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case agent.ContentText:
			if b.Text == "" {
				continue
			}
			input = append(input, turnInput{
				Type:         "text",
				Text:         b.Text,
				TextElements: []json.RawMessage{},
			})
		case agent.ContentImage:
			path, err := d.stageImage(b)
			if err != nil {
				// We never sent a turn — release the busy guard
				// so the next SendBlocks can proceed. The normal
				// release path is the translator's onTurnEnd
				// callback, but that only fires after a turn was
				// actually started.
				d.pendingMu.Lock()
				d.pendingTurnActive = false
				d.pendingMu.Unlock()
				return err
			}
			input = append(input, turnInput{
				Type: "localImage",
				Path: path,
			})
		case agent.ContentFile:
			if b.Path == "" {
				continue
			}
			input = append(input, turnInput{
				Type: "text",
				Text: "@" + b.Path,
				// TextElements is allowed to be nil for appended lines.
			})
		default:
			cLog("SendBlocks: unknown block type, skipping",
				"type", string(b.Type))
		}
	}
	if len(input) == 0 {
		// Nothing to send — release the busy guard so the next
		// SendBlocks with non-empty input can proceed. Without
		// this, every subsequent SendBlocks would return
		// ErrTurnBusy since no turn was ever started to clear
		// the guard via onTurnEnd.
		d.pendingMu.Lock()
		d.pendingTurnActive = false
		d.pendingMu.Unlock()
		return nil
	}

	// turn/start's response carries the turnId we need for
	// turn/interrupt (Stop()). Capture it BEFORE returning so a
	// concurrent Stop() can find (threadId, turnId) on the driver
	// instead of having to wait — and so a panic between rpc
	// return and pendingTurnActive=true never leaves the turnId
	// dangling.
	//
	// pendingTurnActive stays true until the translator's
	// onTurnEnd callback fires (turn/completed /
	// turn/status/changed.idle). Stop() relies on that flag to
	// decide whether there is an in-flight turn to interrupt;
	// see agent.go Stop for the full contract.
	var resp turnStartResponse
	if err := d.session.rpc.request(ctx, "turn/start", turnStartParams{
		ThreadID: d.session.sessionID(),
		Input:    input,
	}, &resp); err != nil {
		// turn/start RPC failed — release the busy guard so the
		// next SendBlocks can proceed. The translator will not
		// fire onTurnEnd for a turn that never started.
		d.pendingMu.Lock()
		d.pendingTurnActive = false
		d.currentTurnID = ""
		d.pendingMu.Unlock()
		return err
	}
	d.pendingMu.Lock()
	d.currentTurnID = resp.Turn.ID
	d.pendingMu.Unlock()
	return nil
}

// stageImage copies an image from b.Path into a workspace-local
// staging dir and returns the absolute path the app-server can read.
// Matches cc-connect's pattern of creating
// `<workspace>/.nightme/codex/images/img_<ms>_<idx>.<ext>` so
// the path is stable for log debugging and survives a /new.
func (d *driver) stageImage(b agent.ContentBlock) (string, error) {
	data, err := os.ReadFile(b.Path)
	if err != nil {
		return "", fmt.Errorf("codex: read image: %w", err)
	}
	if len(data) > maxImageBytes {
		return "", fmt.Errorf("%w: %d > %d", ErrImageTooLarge, len(data), maxImageBytes)
	}
	// Stage to a workspace-local dir so the app-server (which only
	// sees the workspace) can read it via localImage. We do NOT
	// decode the payload here — content sniffing is the app-server's
	// job; we just need to get the bytes to disk with the right
	// extension so it routes to the correct decoder.
	dir := filepath.Join(d.session.workspace, ".nightme", "codex", "images")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("codex: mkdir images: %w", err)
	}
	ext := strings.ToLower(filepath.Ext(b.Path))
	if ext == "" {
		ext = imageExtFromMediaType(b.MediaType)
	}
	fname := fmt.Sprintf("img_%d_%d%s", time.Now().UnixNano(), os.Getpid(), ext)
	dst := filepath.Join(dir, fname)
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		return "", fmt.Errorf("codex: write image: %w", err)
	}
	return dst, nil
}

// imageExtFromMediaType maps a MIME type to a file extension. Default
// is .bin (the app-server will sniff the magic bytes anyway).
func imageExtFromMediaType(mt string) string {
	switch strings.ToLower(mt) {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	default:
		return ".bin"
	}
}

// ─── permission response ───

// SendPermission responds to the most recent EventAgentPermission.
// The argument is interpreted as:
//
//	"accept"   → JSON-RPC {decision:"accept"}
//	"decline"  → JSON-RPC {decision:"decline"}
//	"<qid>:<labels>|..." → structured requestUserInput response
//
// Empty resp is treated as "decline" so a no-op call cannot wedge
// the bridge.
//
// Routing: in a multi-approval scenario (e.g. an in-flight
// requestUserInput plus a tool approval), the user's choice targets
// the most-recently-emitted approval only. Older approvals keep
// their pending channels untouched and stay pending until their
// own timeout or ctx cancellation. The previous broadcast-all
// behaviour caused concurrent approvals to receive duplicate or
// unrelated responses, which is wrong for both the binary accept/
// decline decision and the structured requestUserInput response
// (whose `<qid>:labels` payload is per-question).
//
// It is the fallback for cards that carry no request key. A card
// raised for one specific request answers it through
// SendPermissionFor, which leaves the other entries in place.
func (d *driver) SendPermission(resp string) error {
	if resp == "" {
		resp = "decline"
	}
	d.session.pendingMu.Lock()
	defer d.session.pendingMu.Unlock()
	if d.session.lastPendingID == "" {
		return fmt.Errorf("codex: no pending approval")
	}
	id := d.session.lastPendingID
	entry, ok := d.session.pendingApprovals[id]
	if !ok {
		d.session.lastPendingID = ""
		return fmt.Errorf("codex: no pending approval")
	}
	select {
	case entry.ch <- resp:
	default:
		// Channel already has a pending value; do not block.
	}
	d.session.removePendingLocked(id)
	return nil
}

// SendPermissionFor answers the one pending request the card was
// raised for and leaves every other entry in place.
func (d *driver) SendPermissionFor(requestID, answer string) error {
	return d.session.SendPermissionFor(requestID, answer)
}

// PendingRequests returns the requests the bridge still owes the
// app-server, oldest first.
func (d *driver) PendingRequests() []agent.PendingRequest {
	return d.session.PendingRequests()
}

// ─── /new (F-34 §3.2.1) ───

// New resets the conversation context on the running session.
// Stays on the same transport (process); only the thread changes.
// Re-emits EventAgentReady with the new threadId / model so the
// runtime's SetSessionID picks up the fresh id.
// Reset is the agent.driver interface name for New. Implements
// the agent.driver Reset method (F-34).
func (d *driver) Reset(ctx context.Context) error { return d.New(ctx) }

func (d *driver) New(ctx context.Context) error {
	if err := d.session.ensureThread(ctx, ""); err != nil {
		return agent.WithStderrTail(err, d.session.stderrTailText())
	}
	// The old conversation is gone; the requests it raised died with it.
	d.session.clearPending("new")
	d.deliver(agent.AgentEvent{
		Kind:      agent.EventAgentReady,
		SessionID: d.session.sessionID(),
		Model:     d.session.modelName(),
		AgentName: d.session.agentName,
		Workspace: d.session.workspace,
		Branch:    d.session.branch,
	})
	return nil
}

// Stop requests the in-flight turn to settle by sending a structured
// turn/interrupt JSON-RPC. The codex app-server STAYS ALIVE and
// shortly after emits turn/completed with Status="interrupted";
// the bridge's translator routes that to EventAgentDone and clears
// pendingTurnActive, so the chat layer's TryFlush picks up the next
// queued prompt on the SAME thread (no respawn, no --resume, no
// ghost turn).
//
// This is the same wire signal the codex TUI uses for the ESC key —
// not SIGINT. SIGINT would terminate the app-server, force the chat
// layer to --resume a fresh process, and on a thread whose previous
// turn was interrupted mid-flight the resumed app-server can wedge
// in a state where turn/start is accepted but turn/completed never
// arrives (see fix-stop for the failure-mode report).
//
// State machine:
//
//   - session not started                 → ErrNotSupported
//   - no in-flight turn (busy=false)      → nil (noop; matches
//     stop.go's "nothing
//     to stop" reply)
//   - in-flight turn, turnId known       → turn/interrupt
//   - in-flight turn, turnId still empty  → brief wait for
//     turn/start's response,
//     then turn/interrupt
//   - turn/interrupt fails with          → SIGINT (legacy
//     method-not-found                     fallback for old codex)
//   - turnId stays empty after wait,      → SIGINT (last-resort
//     no other RPC to interrupt             fallback)
//
// Stop is fire-and-forget — it does not block waiting for the
// app-server to confirm the turn has settled. The chat layer's
// TryFlush watches IsReady() and reschedules the next queued
// prompt automatically once the bridge sees the translated
// turn/completed notification.
//
// Returns ErrNotSupported only when the bridge has not been
// started at all (no session).
func (d *driver) Stop(ctx context.Context) error {
	if d.session == nil || d.session.rpc == nil {
		return agent.ErrNotSupported
	}

	d.pendingMu.Lock()
	busy := d.pendingTurnActive
	turnID := d.currentTurnID
	threadID := d.session.sessionID()
	d.pendingMu.Unlock()

	if !busy {
		// No in-flight turn — mirrors stop.go's "noop" branch so
		// a second /stop in quick succession doesn't surface a
		// spurious "stop failed" reply.
		return nil
	}

	// Race window: turn/start is still in flight on the wire.
	// pendingTurnActive was set true just before we issued the
	// RPC, so any /stop arriving in that ~ms window sees busy=true
	// but turnID="". Wait briefly for the response to land; the
	// RPC is local-process so this resolves in well under 200ms.
	if turnID == "" {
		turnID = waitForTurnID(d, 200*time.Millisecond)
	}

	stopCtx, cancel := context.WithTimeout(ctx, stopRPCTimeout)
	defer cancel()

	if turnID != "" {
		err := d.session.rpc.request(stopCtx, "turn/interrupt",
			turnInterruptParams{ThreadID: threadID, TurnID: turnID}, nil)
		if err == nil {
			// The app-server took the cancel: the requests the
			// turn raised will never be answered, and it needs a
			// response on every id it asked for.
			d.session.clearPending("stop")
			// translator will release pendingTurnActive when
			// turn/completed{status:"interrupted"} arrives.
			return nil
		}
		// Method-not-found on older codex versions: fall back
		// to SIGINT. Anything else bubbles up so the chat
		// layer can render "stop failed: ...".
		if !isRPCMethodNotFound(err) {
			return fmt.Errorf("codex: stop: %w", err)
		}
	}

	// Last-resort SIGINT fallback: turnId never materialised (so
	// no turn/interrupt to send) or the method isn't supported
	// on this codex build. SIGINT still terminates the
	// app-server cleanly from the OS's perspective; the chat
	// layer will see KindLifecycle{StatusExited} and run
	// RestartFromDeath.
	if d.session.cmd == nil || d.session.cmd.Process == nil {
		return agent.ErrNotSupported
	}
	// The whole process is going away: nothing will ever answer.
	d.session.clearPending("stop")
	return agent.SignalProcessGroup(d.session.cmd.Process, os.Interrupt)
}

// stopRPCTimeout bounds how long Stop() waits for the app-server
// to acknowledge turn/interrupt. The wire reply is `{}` and
// typically lands in <50ms; 3s is generous. Unrelated to
// handshakeTimeout, which bounds the app-server's cold start.
const stopRPCTimeout = 3 * time.Second

// waitForTurnID polls d.pendingMu briefly for the turnId that
// turn/start's response writes into d.currentTurnID. Returns ""
// if the deadline elapses first.
//
// Polled rather than channel-based because the writer is the
// rpc.request call inside SendBlocks, which does not publish on a
// channel — it locks pendingMu directly. 10ms granularity is
// plenty for an in-process JSON-RPC reply.
func waitForTurnID(d *driver, timeout time.Duration) string {
	deadline := time.Now().Add(timeout)
	for {
		d.pendingMu.Lock()
		tid := d.currentTurnID
		d.pendingMu.Unlock()
		if tid != "" {
			return tid
		}
		if time.Now().After(deadline) {
			return ""
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// isRPCMethodNotFound reports whether err corresponds to the
// JSON-RPC 2.0 reserved error -32601 (Method not found). Older
// codex builds that pre-date the turn/interrupt method return
// this; we treat it as a soft signal to fall back to SIGINT
// rather than surface a "stop failed" reply to the user.
//
// Match order:
//  1. *rpcError with Code == -32601 (the rpcClient surfaces the
//     wire code verbatim on JSON-RPC errors).
//  2. Otherwise, a substring match for "method not found" —
//     some error-wrapping layers redact the numeric code but
//     preserve the message. We only fall back to substring
//     matching when no *rpcError is in the chain, so a
//     well-formed -32600 invalid-request error that happens to
//     mention "method not found" in its body is NOT
//     mis-classified.
func isRPCMethodNotFound(err error) bool {
	if err == nil {
		return false
	}
	var re *rpcError
	if errors.As(err, &re) {
		return re.Code == codeMethodNotFound
	}
	return strings.Contains(err.Error(), "method not found")
}

// ─── close ───

// Close terminates the session: closes stdin (so the child sees EOF
// and exits), waits up to closeDrainTimeout for graceful reap, then
// SIGKILLs if necessary. Idempotent.
func (d *driver) Close() error {
	var firstErr error
	d.closeOnce.Do(func() {
		close(d.closed)
		if d.session != nil {
			// The bridge is going away: the app-server still needs
			// a response on every id it asked for.
			d.session.clearPending("close")
			firstErr = d.session.Close()
		}
	})
	return firstErr
}

// alive reports whether the codex bridge is still usable. The RPC
// session's closed flag is authoritative: it flips in the session
// lifecycle goroutine right after cmd.Wait returns, and in the RPC
// read pump on stdout EOF. The PID probe is the fallback for a
// child that died before either of those ran — and a recycled PID
// would make that probe report a healthy bridge, so it is checked
// last.
func (d *driver) alive() bool {
	if d.session != nil && d.session.rpc != nil && d.session.rpc.closed.Load() {
		return false
	}
	return procutil.AlivePID(d.PID()) == nil
}

// Keepalive is the driver.Keepalive implementation for the
// codex bridge. codex spawns the `codex app-server` subprocess
// per AS — when it dies, the next SendBlocks silently fails.
// Ask the bridge's own death signal first (the RPC session's
// closed flag) and fall back to the OS PID probe, then invoke
// onRecover so the chat layer can spawn a fresh codex with the
// saved thread_id. See agent.driver.Keepalive for the full
// contract.
func (d *driver) Keepalive(ctx context.Context, onRecover func(context.Context) error) error {
	if d.alive() {
		return nil
	}
	if onRecover == nil {
		return fmt.Errorf("codex: bridge process dead (pid=%d) and no recovery callback", d.PID())
	}
	return onRecover(ctx)
}

// Ping is the driver.Ping implementation for the codex bridge. The
// app-server speaks JSON-RPC 2.0; getAuthStatus is the cheapest
// call in the protocol — it reads the auth state and touches
// neither the thread nor the turn — so it answers while a turn is
// running.
//
// The request carries an empty params object: the app-server
// rejects a request whose params field is missing ("Invalid
// request: missing field `params`"), and a rejection would still
// count as an answer — but the probe should ask a question the
// agent can answer properly.
//
// An error response counts as an answer: the app-server received
// the request and replied. Only the absence of a reply (a
// transport failure, or the deadline firing) means "not
// responding".
//
// The probe rides the session's own pending-request map, so it
// never travels the event channel the runtime drains.
func (d *driver) Ping(ctx context.Context) error {
	if d.session == nil || d.session.rpc == nil {
		return errors.New("codex: no rpc session")
	}
	err := d.session.rpc.request(ctx, "getAuthStatus", map[string]any{}, nil)
	if err == nil {
		return nil
	}
	var rpcErr *rpcError
	if errors.As(err, &rpcErr) {
		// The app-server answered — with a JSON-RPC error.
		return nil
	}
	return fmt.Errorf("codex: ping: %w", err)
}

// ─── deliver ───

// deliver stamps the bridge-side session context onto every event
// before delivery, then blocks on pushing onto the events channel
// until either the runtime drains it OR the session is closed /
// lifecycle has reaped the child.
//
// Producer-side contract (matches pi / claudecode / pty / acp,
// promoted in commit 67b295ec):
//   - No `default:` instant-drop. The producer is allowed to block
//     until the consumer (runtime readpump) drains. The runtime's
//     own per-AS eventQueue absorbs natural bursts.
//   - No timeout drop. A `case <-time.After(1s)` branch was the
//     root cause of the F-54 "bridge reset: pi: new_session:
//     context deadline exceeded" incident when the runtime was
//     busy with another AS.
//   - Close signals release a parked deliver(). This prevents
//     leaked goroutines after the session is torn down.
//
// Translators / handlers call this with the event they want to emit;
// the public-facing signature has been kept tight so the call sites
// stay grep-friendly.
func (d *driver) deliver(ev agent.AgentEvent) agent.AgentEvent {
	if d.session == nil {
		return ev
	}
	return d.session.deliverEvent(ev)
}
