// Process / I/O lifecycle for the codex app-server bridge.
//
// session owns the spawned child process, its stdio pipes, the
// rpcClient wired over those pipes, and the pumps that turn wire
// frames into agent.AgentEvent values.
//
// Lifetime:
//
//	newSession()
//	  ├─ spawn codex app-server --listen stdio://
//	  ├─ wire rpcClient (merged stdio pipe)
//	  ├─ start readPump + stderrLoop goroutines
//	  ├─ start lifecycle goroutine (owns cmd.Wait + events close)
//	  ├─ handshake: initialize → initialized → ensureThread
//	  └─ return; caller emits EventAgentReady separately
//
// Failure semantics:
//   - Any spawn / pipe / Start failure returns an error WITHOUT
//     closing the events channel (Start returns nil, error).
//   - Any handshake failure calls Close() to release resources
//     before returning the error.
//   - cmd.Wait owns the events-channel close (lifecycle goroutine).
//     Close() waits up to closeDrainTimeout before forcing a kill.
package codex

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/telemetry"
	"github.com/cnlangzi/nightme/internal/proc"
)

// ─── constants & exported vars ───

// handshakeTimeout bounds the initialize handshake — the initialize
// request plus the thread/start (or thread/resume) that follows it.
// The codex app-server's cold start on this host reaches 88s (range
// 1-88s), and a handshake that gives up first takes the session with
// it: a fresh session never gets its thread id, so nothing downstream
// can recover it (a respawn keeps the id it already had). 180s leaves
// headroom over the slowest observed cold start; a warm app-server
// answers in well under a second, so the extra budget costs nothing.
const handshakeTimeout = 180 * time.Second

// closeDrainTimeout bounds the time Close() will wait for the lifecycle
// goroutine to reap the child and close the events channel. Beyond this
// window Close returns even if the underlying cmd.Wait is wedged. The
// bridge is already unusable at that point (closeOnce has fired the
// SIGKILL), and a wedged Wait must NOT block the runtime's spawn path.
const closeDrainTimeout = 5 * time.Second

// eventBufferSize is the events channel capacity.
//
// Sized to match the producer-side contract promoted in commit
// 67b295ec ("unify producer-side buffer contract across all bridges"):
// 40960 across pi / claudecode / pty / acp. Agent.deliver uses
// `events <- ev` under a select against session.closed and
// session.exitDone — NO `default:` drop, NO `time.After` drop —
// so the producer is allowed to block until the consumer drains.
//
// Allocated in newSession; buffer_contract_test.go pins the value
// at the package level so a regression that lowers the cap or
// reintroduces a default-drop is caught in `go test`.
const eventBufferSize = 40960

// permissionTimeout is how long a server-initiated approval request
// waits for a user decision before defaulting to decline. Package
// var (not const) so tests can compress it.
var permissionTimeout = 5 * time.Minute

// codexDebug toggles the bridge's detailed debug logging.
// Default ON; silence with NIGHTME_CODEX_DEBUG=0 (also accepts
// "false", "no", "off", case-folded).
var codexDebug = codexDebugEnabled()

func codexDebugEnabled() bool {
	v := os.Getenv("NIGHTME_CODEX_DEBUG")
	switch v {
	case "", "1", "true", "yes", "on":
		return true
	}
	return false
}

// cLog emits an info-level message tagged [codex] when debug is
// enabled. Mirrors piLog so log scrapers see a consistent component.
// Tests in this package may swap slog.Default via slog.SetDefault().
func cLog(msg string, args ...any) {
	if !codexDebug {
		return
	}
	all := make([]any, 0, len(args)+2)
	all = append(all, "component", "codex")
	all = append(all, args...)
	slog.Default().Info("[codex] "+msg, all...)
}

// ─── stdioPipe ───

// stdioPipe combines a write-only stdin and a read-only stdout into a
// single io.ReadWriteCloser that the rpcClient can drive. Writes go to
// stdin, reads come from stdout. Close is a no-op on the child pipes
// (the session owns and closes them separately via Close()).
type stdioPipe struct {
	w io.Writer
	r io.Reader
}

func newStdioPipe(w io.Writer, r io.Reader) io.ReadWriteCloser {
	return &stdioPipe{w: w, r: r}
}

func (p *stdioPipe) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *stdioPipe) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *stdioPipe) Close() error                { return nil }

// ─── session ───

// session is the runtime half of the bridge. The Agent (template +
// live) wraps a *session; this struct carries everything tied to the
// spawned child. Concurrent access is governed by:
//
//   - rpc:       thread-safe (writeMu / pendingMu)
//   - events:    single producer (this session), single consumer (caller)
//   - pendingApprovals / pendingMu: SendPermission vs handler goroutines
//   - stderrTail: only stderrLoop writes; emitError reads under no lock
//     (the tail is advisory and tolerates one torn read).
type session struct {
	cmd        *exec.Cmd
	stdinW     io.WriteCloser // child stdin
	stdoutR    io.ReadCloser  // child stdout
	stderrR    io.ReadCloser  // child stderr
	rpc        *rpcClient
	events     chan agent.AgentEvent
	pid        int
	agentName  string
	workspace  string
	branch     string
	stderrTail *agent.StderrRingBuffer

	// identity is the session's wire identity: the thread id and
	// the model, learned during the handshake. It is set once,
	// while the pump goroutines are already running, and read from
	// them — so it travels behind an atomic pointer rather than a
	// plain field.
	identity         atomic.Pointer[sessionIdentity]
	pendingMu        sync.Mutex
	pendingApprovals map[string]*pendingApproval
	// pendingOrder tracks the insertion order of the pending
	// requests. Go's map iteration is randomised, so the order is
	// what tells the newest request from the oldest one.
	pendingOrder []string
	// lastPendingID is the request id of the most-recently spawned
	// approval. SendPermission routes to that specific channel
	// rather than broadcasting across the map (which is both
	// non-deterministic due to Go's randomised map iteration and
	// semantically wrong for multi-approval scenarios).
	lastPendingID string

	closeOnce sync.Once
	closed    chan struct{}
	pumpWG    sync.WaitGroup
	exitDone  chan struct{}
	exitErr   error

	// ctx is the session's lifetime context. Cancelled by Close() so
	// any in-flight goroutines (readPump, approval goroutines) unblock.
	ctx    context.Context
	cancel context.CancelFunc

	// hooks — wired by Agent. onNotification / onServerRequest are
	// injected into rpcClient at construction time and called from
	// the rpcClient's readPump. deliver() is called by the translator
	// to enqueue an event onto events (after stamping session context).
	deliver func(agent.AgentEvent) agent.AgentEvent

	// translator turns wire envelopes into AgentEvents. Wired by
	// Agent.Start AFTER newSession returns (so we don't expose
	// the agent-name / workspace / branch through sessionConfig).
	//
	// Atomic because the RPC read-pump calls onNotification from
	// the moment the session exists, and codex pushes
	// notifications (thread/started and friends) while the
	// handshake is still running. A plain field would be written
	// by the spawning goroutine and read by the pump at the same
	// time.
	translator atomic.Pointer[translator]
}

// sessionConfig is what newSession needs from the Agent template half.
type sessionConfig struct {
	name      string
	command   string
	workspace string
	args      []string // agent defaults (currently unused; codex ignores)
	env       []string // cfg.Env extras
	model     string   // optional; passed via -c model=
	effort    string   // optional; passed via -c model_reasoning_effort=
	sessionID string   // optional; resume if non-empty
	resume    bool     // semantic: cfg.SessionID was non-empty
}

// appServerArgs builds the argv for the spawned codex app-server.
//
// Permission defaults (F-codex-permissions): the codex CLI
// defaults to sandbox_mode="read-only" and a prompt-driven
// approval policy. Any shell write — Out-File, Set-Content,
// go build tmp dirs, codex's own apply-patch path — then
// fails inside the sandbox with "Access is denied" before any
// approval RPC can be surfaced to the user. That made the
// agent unusable for any task that touches the filesystem
// (the documented "current session is sandbox read-only"
// error surfaced by the model).
//
// We override both at spawn time via `-c <key>="<value>"`,
// which is the documented app-server config layer (verified
// against codex-rs/app-server/{README.md, shared_options.rs};
// actual accepted variants read out of the live binary via
// `codex app-server -c <key>="<bogus>" …`, see F-codex-permissions
// smoke). `approval_policy="never"` is one of
// untrusted|on-failure|on-request|granular|never — we pick
// `never` to suppress on-turn approval prompts so the bridge's
// existing permissions.go handler stops being asked. The FS
// sandbox accepts read-only|workspace-write|danger-full-access;
// we pick `danger-full-access` (NOT `full-access` — that value
// is from the Python SDK enum and the Rust CLI rejects it).
// Together these are the app-server analogue of Claude Code's
// --permission-mode bypassPermissions
// (internal/bridge/claudecode/permissions.go); the design
// across both bridges is "ChatOps agent defaults to acting".
//
// The permissions.go handler stays reachable as a downgrade
// path for callers that wish to flip cfg.PermissionMode at a
// later time — once that field is wired through, this is the
// only place that needs to change to forward the override.
func appServerArgs(cfg sessionConfig) []string {
	argv := []string{
		"app-server", "--listen", "stdio://",
		"-c", `approval_policy="never"`,
		"-c", `sandbox_mode="danger-full-access"`,
	}
	// Disable codex's client analytics (the built-in Statsig metrics
	// exporter) for this child only. `analytics.enabled` is a config
	// key, not a file edit — the `-c` override applies it to this
	// spawn and leaves the user's ~/.codex/config.toml untouched.
	// codex ignores an unrecognized key (it logs a warning and keeps
	// running), so the knob never fails the spawn.
	argv = append(argv, telemetry.Args("-c", "analytics.enabled=false")...)
	if cfg.model != "" {
		argv = append(argv, "-c", fmt.Sprintf("model=%q", cfg.model))
	}
	if cfg.effort != "" {
		argv = append(argv, "-c", fmt.Sprintf("model_reasoning_effort=%q", cfg.effort))
	}
	return argv
}

// newSession spawns codex app-server, runs the handshake, and returns
// the live session. The session wires its own delivery hook before the
// pumps start, so a child that dies during startup still reports the
// exit; the driver installs its own deliver in newDriver on top of it.
func newSession(ctx context.Context, cfg sessionConfig) (*session, error) {
	if cfg.workspace == "" {
		return nil, fmt.Errorf("codex: workspace required")
	}

	argv := appServerArgs(cfg)

	// The 3s grace lets the CLI flush its own session state on
	// SIGTERM, so the resume id survives the daemon's shutdown.
	child := proc.NewWith(ctx, proc.Options{HideWindow: true, Grace: proc.AgentGrace}, cfg.command, argv...)
	child.Dir = cfg.workspace
	child.Env = append(os.Environ(), cfg.env...)

	stdin, err := child.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("codex: stdin pipe: %w", err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("codex: stdout pipe: %w", err)
	}
	stderr, err := child.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("codex: stderr pipe: %w", err)
	}
	if err := child.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, fmt.Errorf("codex: start: %w", err)
	}

	parentCtx, cancel := context.WithCancel(ctx)
	s := &session{
		cmd:              child,
		stdinW:           stdin,
		stdoutR:          stdout,
		stderrR:          stderr,
		events:           make(chan agent.AgentEvent, eventBufferSize),
		pid:              child.Process.Pid,
		agentName:        cfg.name,
		workspace:        cfg.workspace,
		branch:           detectBranch(cfg.workspace),
		stderrTail:       agent.NewStderrRingBuffer(agent.StderrTailBytes),
		pendingApprovals: make(map[string]*pendingApproval),
		lastPendingID:    "",
		closed:           make(chan struct{}),
		exitDone:         make(chan struct{}),
		ctx:              parentCtx,
		cancel:           cancel,
	}
	s.rpc = newRPCClient(
		newStdioPipe(stdin, stdout),
		s.onServerRequest,
		s.onNotification,
	)
	// The session owns its delivery hook from the moment the child
	// process exists. The driver installs its own in newDriver, but
	// the lifecycle goroutine starts here — a child that dies during
	// startup has to report the exit, and a nil hook would panic in
	// the lifecycle goroutine instead, losing the error.
	s.deliver = s.deliverEvent

	// Pumps: readPump + stderrLoop + lifecycle. All three are
	// long-lived goroutines wrapped in agent.SafeGo so a single
	// Pumps: readPump + stderrLoop. lifecycle is wrapped in
	// SafeGo (so a panic there is recovered and the daemon
	// stays alive) but is NOT in pumpWG — the lifecycle itself
	// calls pumpWG.Wait() inside its body, so adding itself
	// to the WaitGroup would deadlock (it would wait for its
	// own Done). SafeGo gives us daemon-level safety; no
	// WaitGroup slot is needed because lifecycle is the
	// orchestrator, not a peer of the pumps. See
	// internal/agent/safego.go for the contract.
	s.pumpWG.Add(2)
	// codex's deliver returns the rewritten event (it stamps
	// session context); PanicEventHandler expects a void
	// deliver, so we wrap in a small closure that discards
	// the return. We do NOT call s.deliver directly here
	// because deliver's select has NO default branch — it
	// blocks on a full events buffer waiting for the consumer
	// to drain. If the buffer is wedged when a pump panics,
	// deliver would block forever inside the deferred
	// PanicEventHandler, holding the pump goroutine and
	// preventing pumpWG.Done() — lifecycle's pumpWG.Wait()
	// then deadlocks too. panicDeliver therefore does a
	// non-blocking send with drop-on-full / drop-on-closed,
	// matching the dsh/claudecode/acp panicDeliver shape
	// (those bridges never had this problem because their
	// deliver was non-blocking; codex's was back-pressuring
	// by design). The AgentEvent passed in already carries
	// SessionID/AgentName/Workspace/Branch from
	// PanicEventHandler's constructor.
	panicDeliver := func(ev agent.AgentEvent) {
		select {
		case s.events <- ev:
		case <-s.closed:
			// bridge closed; drop silently
		case <-s.exitDone:
			// lifecycle done; drop silently
		default:
			// Buffer full + bridge alive. Drop — a dead pump
			// can't self-heal anyway, and blocking here would
			// wedge the bridge's pumpWG.
		}
	}
	agent.SafeGo("codex:read-pump", func() {
		defer s.pumpWG.Done()
		defer agent.PanicEventHandler(
			"codex:read-pump", panicDeliver,
			s.sessionID(), s.agentName, s.workspace, s.branch)
		s.rpc.readPump(parentCtx, s.emitWireError)
	})
	agent.SafeGo("codex:stderr-loop", func() {
		defer s.pumpWG.Done()
		defer agent.PanicEventHandler(
			"codex:stderr-loop", panicDeliver,
			s.sessionID(), s.agentName, s.workspace, s.branch)
		s.stderrLoop(parentCtx)
	})
	// lifecycle is the supervisor that closes events / exitDone
	// / fails pending RPCs. codex's lifecycle already has
	// `defer close(s.exitDone)` at the top, but `close(s.events)`
	// is at the END of the body — a pre-existing latent bug.
	// We move that to a defer too in the lifecycle body below
	// so a panic in lifecycle still tears the bridge down
	// cleanly. SafeGo is the outer safety net in case the
	// deferred closes themselves panic.
	agent.SafeGo("codex:lifecycle", s.lifecycle)

	cLog("session started",
		"pid", s.pid,
		"workspace", s.workspace,
		"resume", cfg.resume,
		"model", cfg.model,
		"effort", cfg.effort,
	)

	// Handshake: initialize + initialized + ensureThread.
	hsCtx, hsCancel := context.WithTimeout(parentCtx, handshakeTimeout)
	defer hsCancel()

	if err := s.initialize(hsCtx); err != nil {
		_ = s.Close()
		return nil, agent.WithStderrTail(fmt.Errorf("codex: initialize: %w", err), s.stderrTailText())
	}
	if err := s.rpc.notify("initialized", nil); err != nil {
		_ = s.Close()
		return nil, agent.WithStderrTail(fmt.Errorf("codex: initialized notify: %w", err), s.stderrTailText())
	}
	if err := s.ensureThread(hsCtx, cfg.sessionID); err != nil {
		_ = s.Close()
		return nil, agent.WithStderrTail(err, s.stderrTailText())
	}

	cLog("session handshake complete",
		"pid", s.pid,
		"thread_id", s.sessionID(),
		"model", s.modelName(),
	)
	return s, nil
}

// initialize sends the initialize request with our clientInfo and
// the optOutNotificationMethods list. This MUST happen before any
// other request, including "initialized".
func (s *session) initialize(ctx context.Context) error {
	params := initializeParams{
		ClientInfo: clientInfo{
			Name:    "nightme-codex-bridge",
			Title:   "Nightme Codex Bridge",
			Version: version,
		},
		Capabilities: &initializeCapabilities{
			ExperimentalAPI: true,
			OptOutNotificationMethods: []string{
				"command/exec/outputDelta",
				"item/agentMessage/delta",
				"item/plan/delta",
				"item/fileChange/outputDelta",
				"item/reasoning/summaryTextDelta",
				"item/reasoning/textDelta",
			},
		},
	}
	var resp initializeResponse
	if err := s.rpc.request(ctx, "initialize", params, &resp); err != nil {
		return err
	}
	cLog("initialize ok",
		"user_agent", resp.UserAgent,
	)
	return nil
}

// ensureThread either resumes an existing thread (if sessionID is set)
// or starts a fresh one. The returned threadId becomes the source of
// EventAgentReady.SessionID; the model becomes the source of
// EventAgentReady.Model.
func (s *session) ensureThread(ctx context.Context, resumeID string) error {
	if resumeID != "" {
		params := threadResumeParams{
			ThreadID:               resumeID,
			PersistExtendedHistory: true,
			CWD:                    s.workspace,
		}
		var resp threadStartResponse
		if err := s.rpc.request(ctx, "thread/resume", params, &resp); err != nil {
			return fmt.Errorf("codex: thread/resume: %w", err)
		}
		if resp.Thread.ID == "" {
			return fmt.Errorf("codex: thread/resume returned empty thread id")
		}
		s.setIdentity(resp.Thread.ID, resp.Model)
		return nil
	}
	params := threadStartParams{
		CWD:                    s.workspace,
		ExperimentalRawEvents:  false,
		PersistExtendedHistory: false,
	}
	var resp threadStartResponse
	if err := s.rpc.request(ctx, "thread/start", params, &resp); err != nil {
		return fmt.Errorf("codex: thread/start: %w", err)
	}
	if resp.Thread.ID == "" {
		return fmt.Errorf("codex: thread/start returned empty thread id")
	}
	s.setIdentity(resp.Thread.ID, resp.Model)
	return nil
}

// stderrTailText returns the child's captured stderr, or "" when
// no ring buffer is attached. Read after Close() so it carries the
// child's final output.
func (s *session) stderrTailText() string {
	if s.stderrTail == nil {
		return ""
	}
	return s.stderrTail.String()
}

// stderrLoop drains the child's stderr into stderrTail. We don't log
// each chunk (the Codex app-server writes diagnostics liberally) —
// the tail is sampled into EventAgentError when something goes wrong.
func (s *session) stderrLoop(ctx context.Context) {
	buf := make([]byte, 4096)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		n, err := s.stderrR.Read(buf)
		if n > 0 {
			_, _ = s.stderrTail.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// emitWireError is called by the rpcClient read pump when a malformed
// or oversized frame arrives. We translate it into EventAgentError and
// tear down the session — a corrupted wire cannot recover.
//
// We also fail any in-flight pending approvals so the channel /
// runtime does not wait forever for a reply that will never come,
// and we cancel the session ctx so any SendBlocks / pending
// requests (e.g. a turn/start that fired immediately before the
// wire broke) unblock promptly with ErrSessionClosed.
func (s *session) emitWireError(err error) {
	cLog("wire error", "err", err.Error())
	s.deliver(agent.AgentEvent{
		Kind: agent.EventAgentError,
		Err:  err,
	})
	// Cancel pending approvals first so the decision goroutines
	// exit cleanly (they select on s.ctx.Done as a fallback).
	s.pendingMu.Lock()
	for id, entry := range s.pendingApprovals {
		select {
		case entry.ch <- "decline":
		default:
		}
		delete(s.pendingApprovals, id)
	}
	s.pendingOrder = nil
	s.lastPendingID = ""
	s.pendingMu.Unlock()
	s.rpc.failPending(ErrSessionClosed)
	// Tear down by closing stdin; the lifecycle goroutine will reap
	// the child and close events.
	select {
	case <-s.closed:
	default:
		_ = s.stdinW.Close()
	}
}

// lifecycle is the single owner of cmd.Wait and the events-channel
// close. Pump completion is gated via pumpWG so the close happens
// AFTER readPump + stderrLoop have drained.
func (s *session) lifecycle() {
	// Both closes are in defer so a panic anywhere in the body
	// (or in failPending/deliver) still tears the bridge down
	// cleanly. Pre-fix, close(s.events) was at the end of the
	// function — a panic in the cmd.Wait / failPending /
	// deliver path would orphan callers waiting on events
	// (close-of-exitDone unblocks Close(), but the events
	// reader would still be waiting forever on a channel
	// that the lifecycle never closed). The order — events
	// first, exitDone last — matches the pre-existing
	// Close() contract: Close() returns once exitDone is
	// signaled, and the events channel must already be drained
	// by then.
	defer close(s.exitDone)
	defer close(s.events)

	s.exitErr = s.cmd.Wait()
	// Stop accepting new requests and wake any pending callers.
	s.rpc.failPending(ErrSessionClosed)

	// If the wire produced a parse / oversized-frame error, that has
	// already been delivered as EventAgentError. Only emit a generic
	// exit error when the cause is NOT a graceful Close(). Even when
	// exitErr is nil (clean-exit but unrequested) we still emit so
	// the user-visible event stream reflects the unexpected exit;
	// matches dsh/pi/claudecode/opencode post-Diagnostic refactor.
	if !s.isGracefulClose() {
		tail := s.stderrTail.String()
		exitKind := agent.ClassifyExit(s.exitErr, false)
		diag := &agent.BridgeDiagnostic{
			ExitKind:   exitKind,
			WaitErr:    s.exitErr,
			StderrTail: tail,
			SessionID:  s.sessionID(),
			AgentName:  s.agentName,
			KilledAt:   time.Now(),
		}
		msg := fmt.Sprintf("codex: process exit %s: %v", exitKind, s.exitErr)
		if tail != "" {
			msg += "\n--- stderr tail ---\n" + tail
		}
		s.deliver(agent.AgentEvent{
			Kind:       agent.EventAgentError,
			Err:        fmt.Errorf("%s", msg),
			Diagnostic: diag,
		})
	}
	s.pumpWG.Wait()
	// Closing the events channel is lifecycle's responsibility, NOT
	// Close()'s. Close() only initiates shutdown (closes stdin,
	// cancels ctx). Mixing the two under one sync.Once deadlocks
	// Close()'s <-s.exitDone wait against lifecycle's closeOnce.Do.
	// The close itself is now in the defer above so a panic
	// anywhere below still tears the bridge down cleanly.
}

// sessionIdentity is the session's wire identity, published as
// one value so a reader never sees a thread id from one handshake
// paired with a model from another.
type sessionIdentity struct {
	threadID string
	model    string
}

// setIdentity publishes the session's wire identity.
func (s *session) setIdentity(threadID, model string) {
	s.identity.Store(&sessionIdentity{threadID: threadID, model: model})
}

// sessionID returns the thread id, or "" before the handshake has
// published one.
func (s *session) sessionID() string {
	if id := s.identity.Load(); id != nil {
		return id.threadID
	}
	return ""
}

// modelName returns the model, or "" before the handshake has
// published one.
func (s *session) modelName() string {
	if id := s.identity.Load(); id != nil {
		return id.model
	}
	return ""
}

// deliverEvent stamps the session context onto the event and
// pushes it onto the events channel.
//
// This is the session's own delivery path. It is wired at
// construction so the session can report on itself before the
// driver exists — the lifecycle goroutine starts with the child
// process, and a child that dies during startup must deliver the
// exit error rather than panic on a missing hook.
func (s *session) deliverEvent(ev agent.AgentEvent) agent.AgentEvent {
	ev.SessionID = s.sessionID()
	ev.Model = s.modelName()
	ev.AgentName = s.agentName
	ev.Workspace = s.workspace
	ev.Branch = s.branch

	// DEBUG(F-codex-stopped-stuck): every event that the translator
	// hands to deliver() must show up here. If the bug is "agent
	// stops responding after a while", the missing
	// [codex] deliver pushed kind=EventAgentDone line is the smoking
	// gun — codex emitted turn/completed, translator built the Done,
	// but it never made it onto d.session.events.
	cLog("deliver push", "kind", ev.Kind.String(),
		"q_len", len(s.events),
		"q_cap", cap(s.events))

	select {
	case s.events <- ev:
		cLog("deliver pushed", "kind", ev.Kind.String())
	case <-s.closed:
		cLog("deliver dropped (session closed)", "kind", ev.Kind.String())
	case <-s.exitDone:
		// lifecycle closed exitDone after cmd.Wait returned; the
		// bridge is being torn down. Drop silently — nobody will
		// read this anyway.
		cLog("deliver dropped (exitDone)", "kind", ev.Kind.String())
	}
	return ev
}

// isGracefulClose reports whether the cause of cmd.Wait returning
// was Close() (i.e. we deliberately tore down the session). Used to
// avoid emitting a duplicate EventAgentError after a clean shutdown.
func (s *session) isGracefulClose() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

// Close terminates the session: closes stdin so the child sees EOF
// and exits, waits up to closeDrainTimeout for a clean reap, then
// SIGKILLs the process if it hasn't exited. Idempotent.
func (s *session) Close() error {
	var firstErr error
	s.closeOnce.Do(func() {
		close(s.closed)
		s.cancel()
		// Graceful: close stdin → app-server sees EOF → exits.
		if s.stdinW != nil {
			if err := s.stdinW.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	})
	// Wait for cmd.Wait to drain via lifecycle goroutine. Done
	// outside closeOnce so lifecycle can always reach its
	// `defer close(s.exitDone)` even when Close() holds closeOnce.
	select {
	case <-s.exitDone:
	case <-time.After(closeDrainTimeout):
		// Force-kill; we already gave up waiting.
		if s.cmd != nil && s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		<-s.exitDone
	}
	return firstErr
}

// detectBranch returns the current git branch for the given working
// directory, or "" if not a git repo / detection fails. Mirrors pi's
// helper so the runtime can stamp Branch on every event the same way.
func detectBranch(dir string) string {
	cmd := proc.New(context.Background(), "git", "-C", dir, "rev-parse", "--abbrev-ref", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(bytes.TrimSpace(out))
}

// version is the bridge version reported to the codex app-server in
// the initialize clientInfo. Kept in sync with the module's semantic
// intent; bump manually when the wire contract changes materially.
const version = "0.1.0"
