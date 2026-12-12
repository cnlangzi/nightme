// Package claudecode implements a bridge to the Claude Code CLI
// using stream-json mode over stdin/stdout. See docs/bridge/claude.md.
//
// The liveness probe (driver.Ping) writes a control_request with the
// get_usage subtype and waits for the matching control_response. The
// request_id sits at the top level of the request — the only place
// the CLI echoes it back. The answer is resolved from the bridge's
// own pending-probe map and is not published as an event: the probe
// does not wait for the event pipeline to deliver anything. The
// stream loop that reads the answer also reads the events, so a
// fully blocked event channel can still delay it. The probe never
// reaches the model's context.
//
// Agent is BOTH the template (registered with agent.Builtins) and the
// live handle (returned by Start). The template half is set once by
// New and is immutable thereafter; Start clones the receiver and
// populates runtime fields on the clone. The two states share one
// type so the registry, the Spawner, and AgentSession.handle all
// deal with a single agent.Agent — no separate session struct.
package claudecode

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/agent/procutil"
	"github.com/cnlangzi/nightme/internal/bridge/telemetry"
	"github.com/cnlangzi/nightme/internal/proc"
)

// ─── constants & exported errors ───

// ErrResumeUnhealthy indicates the bridge refused to fall back from a
// failing --resume spawn. Surfaces a usable error message to the
// caller (chat-session runtime, which surfaces it as OutReply) so
// the user knows their --resume session ID could not be loaded.
//
// T-alive (2026-08-07): previously the bridge silently fell back to
// a fresh session on stderr-detected --resume rejection. That
// silently dropped the user's resume context — the runtime saw a
// "working" session but the assistant had no memory of the prior
// conversation. The user explicitly required resume preservation,
// so the bridge now fails loudly instead.
var ErrResumeUnhealthy = errors.New("claudecode: --resume session unhealthy")

// resumeFallbackTimeout is the safety net for the stderr-driven
// probe: if stderr emits no resume-rejection signal AND the
// stderr drainer closes within this window (meaning the child
// process died), we assume the spawn is wedged. stderr signals
// themselves short-circuit the fallback decision — this timer
// only catches "process died cleanly without stderr signal".
//
// T-alive (2026-08-07): renamed from a previous "60s no init"
// safety net. The earlier version raced with AgentSession's
// readpump over sess.Events() — both consume from the same
// buffered channel and only ONE goroutine sees each event. The
// probe stealing events meant AS readpump missed init/result
// events, which broke downstream routing (verified 2026-08-07:
// manual `claude --resume <id>` works in ~17s but nightme's
// bridge timed out at 60s because probe consumed init instead
// of letting the readpump see it). Probe is now STDERR-ONLY.
// Stderr is deterministic across machines, doesn't race with
// the AS readpump, and carries the same resume-rejection
// signal claude emits to stdout (we verified both empirically).
const resumeFallbackTimeout = 5 * time.Second

// eventsBufferSize is the capacity of the AgentEvent channel.
//
// Sized large enough to absorb a sustained backlog rather than
// dropping. The send sites in stream.go's translate() and elsewhere
// use bare `events <- ev` (no select, no default drop), so the
// producer is allowed to block until the consumer drains — the
// natural pipe back-pressure to the upstream claude PTY bounds
// memory in practice. Matches the producer-side contract across
// pi / acp / pty (no timeout, no default-drop).
//
// Allocated in startOnce; buffer_contract_test.go pins the value at
// the package level so a regression that lowers the cap or
// introduces a `default:` drop is caught in `go test`.
const eventsBufferSize = 40960

// maxStderrLineBytes caps a single line the bridge reads from the
// CLI's stderr. stderr carries diagnostics, not payloads, so the cap
// stays far below the stdout one — but it must still be a real
// ceiling rather than a swallowed error: a drain that stops reading
// wedges the CLI on a full stderr pipe.
const maxStderrLineBytes = 1 * 1024 * 1024

// pendingAsk is one in-flight AskUserQuestion request. We keep it
// here (rather than only on the EventAgentPermission) so
// SendPermissionFor can serialize the user's answer back to stdin
// even if the channel dropped its copy of the response channel.
//
// TextFallback distinguishes the two interception paths:
//
//   - false: (a) tool_use path. ToolUseID carries the cc-assigned
//     tool_use_id; SendPermissionFor writes a `tool_result` content
//     block referencing it. cc closes the tool_use and the model
//     resumes.
//
//   - true: (b) text-fallback path. cc itself emits a markdown table
//     fallback ("AskUserQuestion 不可用...") because the AskUserQuestion
//     tool isn't available in its environment; there is no tool_use_id.
//     SendPermissionFor writes a plain user-role text message —
//     equivalent to the user typing the answer in the cli prompt,
//     which is what cc's text-fallback was designed to consume. Model
//     treats it as the next user turn.
//
// A request with several questions fans out into one card per
// question. The answers are collected here and written back once, in
// one tool_result, when every question has an answer.
//
// See docs/bridge/claude.md §5.5 for the full design rationale.
type pendingAsk struct {
	// key is the key the request is answered by. It is also the
	// key of its single card.
	key string
	// ToolUseID is the cc-assigned tool_use_id; empty on the
	// text-fallback path.
	ToolUseID string
	// TextFallback=true → writeUserText (user-role text message);
	// TextFallback=false → encodeUserAnswer (tool_result).
	TextFallback bool
	// cards are the questions that got a card, in order.
	cards []askCard
	// answers records the answer per card index. A card with no
	// entry is unanswered.
	answers map[int]string
	// since is when the request was armed.
	since time.Time
	// ResponseCh is the channel handed to the permission events.
	ResponseCh chan string
}

// askCard is one question of an AskUserQuestion request: the card the
// channel renders and the key its answer comes back on.
type askCard struct {
	question Question
	key      string
}

// cardIndex is the index of the card a key names: a card key names
// its own question, the request key names the first question that has
// no answer yet.
func (a *pendingAsk) cardIndex(requestID string) (int, bool) {
	for i, card := range a.cards {
		if card.key == requestID {
			return i, true
		}
	}
	if requestID != a.key {
		return 0, false
	}
	for i := range a.cards {
		if _, done := a.answers[i]; !done {
			return i, true
		}
	}
	return 0, false
}

// recordAnswer records the answer of one card and reports whether
// every card of the request has an answer now.
func (a *pendingAsk) recordAnswer(idx int, answer string) bool {
	a.answers[idx] = answer
	return len(a.answers) >= len(a.cards)
}

// pendingAskKeyPrefix namespaces the key this bridge answers one
// inbound request by.
const pendingAskKeyPrefix = "cc:"

// pendingAskKey is the key one AskUserQuestion request is answered
// by. The tool_use path keys on the cc-assigned tool_use_id; the
// text-fallback path has no tool_use_id, so it gets a synthetic key.
func pendingAskKey(toolUseID string, textFallback bool) string {
	if textFallback || toolUseID == "" {
		return fmt.Sprintf("%stext:%d", pendingAskKeyPrefix, time.Now().UnixNano())
	}
	return pendingAskKeyPrefix + toolUseID
}

// askCardKey is the key one card is answered by. A request with a
// single question is answered by the request key; a request with
// several questions gets one key per question.
func askCardKey(requestKey string, idx, total int) string {
	if total <= 1 {
		return requestKey
	}
	return fmt.Sprintf("%s#%d", requestKey, idx)
}

// ─── driver struct (runtime + protocol) ───

// driver is the claudecode runtime handle. After the
// starter+driver split (P2 pilot), the template
// fields (name/command/args) live on starter; this struct holds
// only runtime state populated by starter.Start. Implements the
// agent.driver interface (5 methods, package-private) plus a few
// bridge-internal helpers (readPump, drainStderr, writeLine).
//
// driver is package-private. External code interacts through
// starter.Start returning *agent.Agent which delegates the
// public Send*/Events/Close methods back here.
//
// Two states share one type:
//
//   - Live state (after Start, before Close): the receiver is a
//     freshly-allocated clone with runtime fields populated (cmd,
//     stdin, events, stderrLines, pumpWG, pendingMu/Ask, ...).
//     Calls to Events / PID / Send* / New / Close are valid here.
//     Spec-half fields are still readable.
//
// The template (in Builtins) is never mutated; Start returns a
// separate *driver so concurrent Start calls from different chats do
// not interfere with each other.
type driver struct {
	// ─── runtime fields (zero before Start; populated by newDriver) ───
	cmd     *exec.Cmd
	stdin   *bufio.Writer
	stdinMu sync.Mutex // guards Write on the underlying pipe
	events  chan agent.AgentEvent
	pid     int

	// stderrLines captured line-by-line by drainStderr and pushed
	// to this buffered channel so the resume-fallback probe can
	// listen for --resume rejections and MCP server failures
	// without parsing the bridge's stderr-drain log lines.
	// Buffered so a slow probe can't wedge drainStderr. Closed by
	// drainStderr when it returns, whatever the cause.
	stderrLines chan string

	// stderrReadErr is the failure that ended the stderr drain, or
	// nil while it is running / after a clean EOF. Recorded before
	// stderrLines closes so the resume probe can tell a drained
	// stream from a broken one.
	stderrReadErr atomic.Pointer[error]

	// stderrTail keeps the LAST StderrTailBytes of claudecode's
	// stderr for diagnostic capture on non-graceful exit. Mirrors
	// dsh / pi / codex pattern. drainStderr writes to it; lifecycle
	// reads at exit. NOT thread-safe on its own; drainStderr is the
	// sole writer.
	stderrTail *agent.StderrRingBuffer

	// turnActive reports whether the CLI is working on a user turn:
	// the bridge wrote a user message and has not seen the turn's
	// result yet. The fatal-stderr path only ends a turn that is
	// running — a fatal line outside a turn (the startup handshake,
	// a line printed after the turn closed) is logged and kept in
	// the stderr tail, but ends nothing.
	turnActive atomic.Bool

	// errReported records that the bridge already reported the
	// failure of the current turn. The fatal-stderr path and the
	// exit path both claim it, so a CLI that prints a fatal line and
	// exits right after reaches the chat as one error, not two.
	errReported atomic.Bool

	// pumpWG tracks the pumpStream + stderr-drain + lifecycle
	// goroutines so Close can wait for them all to finish before
	// returning. pumpStream + drainStderr decrement pumpWG; lifecycle
	// ALSO decrements pumpWG (so a stalled stream-pump can't block
	// lifecycle's defer-close of events) AND closes exitDone so
	// Close() can wake from its drain wait.
	pumpWG sync.WaitGroup

	// exitDone is closed by lifecycle after cmd.Wait() returns AND
	// the events channel has been closed. Close() blocks on
	// exitDone to guarantee no goroutine outlives the bridge.
	// Mirrors dsh / pi / codex / opencode. Required because we
	// moved cmd.Wait() out of Close() into lifecycle() — Close()
	// now needs an explicit signal that "cmd is fully reaped".
	exitDone chan struct{}

	// agentName + workspace + branch are captured at session start
	// so the translate goroutine can stamp them onto the EventAgentReady
	// payload. All three are immutable for the session's lifetime.
	agentName string
	workspace string
	branch    string

	// pendingAsks holds the AskUserQuestion requests that are still
	// waiting for an answer, keyed by the key their card carries.
	// pendingOrder keeps the arm order so the oldest request can be
	// picked when a card carries no key.
	pendingMu    sync.Mutex
	pendingAsks  map[string]*pendingAsk
	pendingOrder []string

	// probeMu guards pendingProbes.
	probeMu sync.Mutex
	// pendingProbes holds the control_request probes that are in
	// flight, keyed by their request_id. The stream pump resolves
	// them from the control_response frames it reads.
	pendingProbes map[string]chan struct{}
	// nextControlID mints the request_id of each control_request
	// the bridge sends (the liveness probe, the interrupt). The id
	// sits at the top level of the request — next to "type" and
	// "request" — because that is the only place the CLI echoes it
	// back.
	nextControlID atomic.Int64

	closeOnce sync.Once
	// signalOnce guards the close signal (d.closed + stdin EOF +
	// SIGINT) on its own, so the read-failure teardown can raise it
	// without consuming closeOnce — a teardown that entered closeOnce
	// and then blocked would stall every later Close() behind it.
	signalOnce sync.Once
	closed     chan struct{}
}

// ─── lifecycle ───

// newDriver spawns the process and returns a fully-wired driver.
// This is what starter.Start calls; the resume-preservation probe
// (probeResume) sees the live driver before starter.Start wraps
// it in a *agent.Agent. Split out of the old Agent.Start so
// the probe can interact with the runtime before it's exposed.
// telemetryEnv disables Claude Code's client telemetry for the child
// the bridge spawns. Claude Code reads DISABLE_TELEMETRY from the
// environment; the value below reaches the child only, so a `claude`
// the user runs by hand keeps its own defaults.
//
// Applied unless the user opts out of nightme's telemetry policy —
// see internal/bridge/telemetry.
var telemetryEnv = []string{"DISABLE_TELEMETRY=1"}

// childEnviron returns the environment for the child process: the
// daemon's own environment, then the bridge's own entries, then
// cfg.Env. The telemetry knob lands after the daemon's environment so
// it wins over it, and before cfg.Env so a per-session override still
// wins — the same order the ACP bridges use.
func childEnviron(cfg agent.StartConfig) []string {
	env := append([]string(nil), telemetry.Env(telemetryEnv...)...)
	env = append(env, cfg.Env...)
	return append(os.Environ(), env...)
}

func newDriver(ctx context.Context, s *Starter, cfg agent.StartConfig) (*driver, error) {
	args := buildArgs(s.args, cfg)

	// Spawn via the proc.NewWith helper so the platform-specific
	// SysProcAttr (Setsid on unix, no-op on Windows) is in one
	// place — see internal/proc/exec_unix.go for the rationale.
	// The 3s grace lets the CLI flush its own session state on
	// SIGTERM, so the resume id survives the daemon's shutdown.
	child := proc.NewWith(ctx, proc.Options{HideWindow: true, Grace: proc.AgentGrace}, s.command, args...)
	child.Dir = cfg.Workspace
	child.Env = childEnviron(cfg)

	stdin, err := child.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("claudecode: stdin pipe: %w", err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("claudecode: stdout pipe: %w", err)
	}
	stderr, err := child.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("claudecode: stderr pipe: %w", err)
	}

	if err := child.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, fmt.Errorf("claudecode: start: %w", err)
	}

	branch := detectBranch(cfg.Workspace)

	live := &driver{
		cmd:         child,
		stdin:       bufio.NewWriter(stdin),
		events:      make(chan agent.AgentEvent, eventsBufferSize),
		stderrLines: make(chan string, 64),
		stderrTail:  agent.NewStderrRingBuffer(agent.StderrTailBytes),
		pid:         child.Process.Pid,
		agentName:   s.name,
		workspace:   cfg.Workspace,
		branch:      branch,
		closed:      make(chan struct{}),
		exitDone:    make(chan struct{}),
		pendingAsks: map[string]*pendingAsk{},
	}

	// Register the pending-ask bridge for AskUserQuestion: the
	// handler emits EventAgentPermission with our own ResponseCh and
	// the key of the card it belongs to, so SendPermissionFor routes
	// the user's answer back to the question it was raised for.
	//
	// The (a) tool_use path uses armPendingAsk(block.ID, questions,
	// false). The (b) text-fallback path lives in pumpStream
	// (stream.go) and uses armPendingAsk("", questions, true); same
	// helper, different origin flag. See docs/bridge/claude.md §5.5.
	handler := func(block contentBlock, events chan<- agent.AgentEvent, logger *slog.Logger) {
		questions := askQuestions(block.Input, logger)
		if len(questions) == 0 {
			return
		}
		armedEvents, done := live.armPendingAsk(block.ID, questions, false)
		emitAskCards(questions, armedEvents)
		close(armedEvents)
		<-done
	}

	logger := slog.Default()
	// pumpStream + stderr-drain take 2 slots in pumpWG. The
	// events-channel close is owned by lifecycle() (was pumpStream
	// before refactor) so lifecycle has the child.Wait result +
	// stderr tail available when emitting the EventAgentError.
	// Diagnostic on non-graceful exit. Mirrors dsh / pi / codex /
	// opencode — claudecode was the outlier.
	//
	// lifecycle is NOT in pumpWG (would deadlock — it calls
	// pumpWG.Wait() inside its body). SafeGo gives us daemon-level
	// safety; no WaitGroup slot is needed because lifecycle is the
	// orchestrator, not a peer of the pumps.
	live.pumpWG.Add(2)
	// All three pumps are wrapped in agent.SafeGo (outer,
	// daemon-level safety net) + agent.PanicEventHandler (inner,
	// domain-level recovery that emits EventAgentError) so a
	// claudecode translator bug or a wire-decode panic cannot take
	// down the nightme daemon AND the runtime can surface a
	// "bridge died" EventAgentError to the user. The 2026-08-15
	// dsh textBuf panic that motivated this pattern is the
	// prototype — pre-fix, it killed the daemon; with this
	// two-layer recovery, the user would get a bridge-error card
	// and the daemon would stay alive. See internal/agent/safego.go
	// for the contract.
	//
	// claudecode's pumpStream writes to live.events directly
	// (no .deliver() method), so we synthesize a panicDeliver
	// closure here that does a non-blocking send (drop-on-full,
	// drop-on-closed) — matches dsh/pi's "non-blocking deliver"
	// pattern documented in session.go deliver().
	panicDeliver := func(ev agent.AgentEvent) {
		select {
		case live.events <- ev:
		case <-live.closed:
			// bridge closed; drop silently
		default:
			// buffer full + bridge alive. Drop — the
			// stream-pump will close the channel soon
			// anyway, and the next deliver() from there
			// will see live.closed.
		}
	}
	// armPendingAskFn is the stream-pump's bridge back into the
	// driver for the (b) text-fallback path. armPendingAsk is a
	// *driver method; stream.go's pumpStream is package-level and
	// can't call it directly, so we hand it a method value bound to
	// the named armPendingAskFn type. See ask.go::armPendingAskFn.
	var armPendingAskFn armPendingAskFn = live.armPendingAsk

	agent.SafeGo("claudecode:stream-pump", func() {
		defer live.pumpWG.Done()
		defer agent.PanicEventHandler(
			"claudecode:stream-pump", panicDeliver,
			"", live.agentName, live.workspace, live.branch)
		if err := pumpStream(stdout, live.events, handler, armPendingAskFn, &live.turnActive,
			live.agentName, live.workspace, live.branch, logger,
			withControlResponder(live.resolveControlResponse)); err != nil {
			live.terminateAfterReadFailure()
		}
	})

	// stderr drainer — Claude Code logs to stderr; we both log
	// (debug) and forward each line to live.stderrLines so the
	// --resume fallback probe can react to deterministic stderr
	// signals. Each line is also mirrored into live.stderrTail
	// (no Debug gating) so lifecycle() can attach the last
	// StderrTailBytes to EventAgentError.Diagnostic on non-graceful
	// exit. A line the bridge declared fatal ends the turn it
	// interrupted — see reportFatalStderr.
	agent.SafeGo("claudecode:stderr-drain", func() {
		defer live.pumpWG.Done()
		defer agent.PanicEventHandler(
			"claudecode:stderr-drain", panicDeliver,
			"", live.agentName, live.workspace, live.branch)
		if err := drainStderr(stderr, logger, live.stderrLines, live.stderrTail,
			isFatalStderr, live.reportFatalStderr, live.recordStderrReadError); err != nil {
			live.terminateAfterReadFailure()
		}
	})

	// lifecycle — single owner of child.Wait + close(events) +
	// close(exitDone). On non-graceful exit it emits an
	// EventAgentError with a structured Diagnostic so the runtime /
	// recovery policy / /diagnose can act on it. Mirrors dsh/pi/
	// codex/opencode — claudecode was the outlier before this
	// refactor.
	agent.SafeGo("claudecode:lifecycle", func() {
		defer close(live.events)
		defer close(live.exitDone)
		defer agent.PanicEventHandler(
			"claudecode:lifecycle", panicDeliver,
			"", live.agentName, live.workspace, live.branch)
		live.lifecycle()
	})

	return live, nil
}

// lifecycle is the single owner of cmd.Wait and the events-channel
// close. Once-close semantics are enforced by the closeOnce in
// Close(); everything else just nudges the process toward a clean
// exit. Mirrors dsh/pi/codex/opencode.
// lifecycle is the single owner of cmd.Wait and the events-channel
// close. Once-close semantics are enforced by the closeOnce in
// Close(); everything else just nudges the process toward a clean
// exit. Mirrors dsh/pi/codex/opencode.
//
// IMPORTANT: we call d.cmd.Process.Wait() — NOT d.cmd.Wait() — so
// that Go does NOT close the parent-side stdio pipes when the child
// exits. cmd.Wait() closes c.parentFiles (the FDs that the
// stream-pump + stderr-drain are reading from) and races the pumps
// on the way out: pumpStream's bufio.Scanner hits a "file already
// closed" error from os.File.Read and aborts with a spurious
// EventAgentError before the buffered assistant / result frames
// reach events. Process.Wait() only reaps the OS process; the FDs
// stay open until the cmd is GC'd, so pumpStream sees a clean EOF
// (the kernel closes the write end on process exit) and reads the
// full transcript. This matches internal/bridge/opencode/agent.go
// lifecycle's pattern.
func (d *driver) lifecycle() {
	var waitErr error
	if d.cmd != nil && d.cmd.Process != nil {
		_, waitErr = d.cmd.Process.Wait()
	}

	graceful := isClosed(d.closed)
	exitKind := agent.ClassifyExit(waitErr, graceful)
	if !graceful && d.claimError() {
		// Bridge died without our permission — emit EventAgentError
		// with structured Diagnostic. Even when waitErr is nil
		// (clean-exit but unrequested) we still emit so the
		// user-visible event stream reflects the unexpected exit.
		//
		// The claim keeps this to one error per failure: when the
		// stderr drain already reported a fatal line, that report
		// carries the CLI's own reason and this one is skipped.
		tail := d.stderrTailString()
		diag := &agent.BridgeDiagnostic{
			ExitKind:   exitKind,
			WaitErr:    waitErr,
			StderrTail: tail,
			SessionID:  "",
			AgentName:  d.agentName,
			KilledAt:   time.Now(),
		}
		errMsg := fmt.Sprintf("claudecode: lifecycle exit %s: %v", exitKind, errStr(waitErr))
		if tail != "" {
			errMsg += "\n--- stderr tail ---\n" + agent.TruncateForLog(tail, 1024)
		}
		select {
		case d.events <- agent.AgentEvent{
			Kind:       agent.EventAgentError,
			Err:        fmt.Errorf("%s", errMsg),
			Diagnostic: diag,
		}:
		case <-d.closed:
			// bridge closed; drop silently
		default:
			// buffer full; drop. The events channel
			// is about to be closed (defer above)
			// so the reader will see EOF soon.
		}
	}

	// Wait for stream-pump + stderr-drain to drain before we close
	// events. Without this, a still-running pump could panic on
	// send-to-closed-channel after our defer close(events) fires.
	// lifecycle itself is NOT in pumpWG — it calls Wait() to wait
	// for the 2 sibling pumps (stream-pump + stderr-drain).
	d.pumpWG.Wait()
}

// stderrTailString returns the child's stderr tail, or "" when the
// bridge kept none.
func (d *driver) stderrTailString() string {
	if d.stderrTail == nil {
		return ""
	}
	return d.stderrTail.String()
}

// isClosed reports whether ch has been closed. Used by lifecycle()
// to distinguish a graceful Close()-induced exit from an
// unexpected child crash. Mirrors dsh/session.go's helper.
func isClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// errStr renders an error for a log line: nil becomes "<nil>",
// anything else keeps its own message.
func errStr(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}

// ─── live-half methods ───

// Events returns the live event stream. Closed by lifecycle()
// (defer at the top of the claudecode:lifecycle SafeGo).
func (d *driver) Events() <-chan agent.AgentEvent { return d.events }

// StderrLines exposes the per-line stderr stream captured by
// drainStderr. The --resume fallback probe reads from this channel
// to detect deterministic stderr signals without relying on
// timeout. Returns nil if drainStderr hasn't been wired (should not
// happen for sessions produced by Start).
func (d *driver) StderrLines() <-chan string { return d.stderrLines }

// recordStderrReadError stores the failure that ended the stderr
// drain. Called by drainStderr before it closes stderrLines.
func (d *driver) recordStderrReadError(err error) {
	d.stderrReadErr.Store(&err)
}

// stderrReadError returns the failure that ended the stderr drain, or
// nil when the drain is still running or reached a clean EOF.
func (d *driver) stderrReadError() error {
	if err := d.stderrReadErr.Load(); err != nil {
		return *err
	}
	return nil
}

// PID returns the OS process id of the child.
func (d *driver) PID() int { return d.pid }

// SendBlocks writes a structured user turn to Claude Code's stdin
// in stream-json format. Each block is encoded into an Anthropic-API
// content-array element:
//
//	{type:"text",    text:"..."}              for ContentText
//	{type:"image",   source:{type:"base64",
//	                         media_type:"image/png",
//	                         data:"..."}}    for ContentImage
//	{type:"document",source:{type:"base64",
//	                         media_type:"application/pdf",
//	                         data:"..."}}    for ContentFile (PDF only)
//
// Non-image, non-PDF files fall back to a text-block annotation so
// the agent knows the file exists and can read it via its file
// tools.
//
// Empty blocks slice is a no-op. Image/file blocks whose Path does
// not exist are logged at warn level and dropped.
func (d *driver) SendBlocks(ctx context.Context, blocks []agent.ContentBlock) error {
	_ = ctx
	if len(blocks) == 0 {
		return nil
	}

	content := make([]map[string]any, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case agent.ContentText:
			if b.Text == "" {
				continue
			}
			content = append(content, map[string]any{
				"type": "text",
				"text": b.Text,
			})

		case agent.ContentImage:
			if b.Path == "" {
				continue
			}
			info, statErr := os.Stat(b.Path)
			if statErr != nil {
				slog.Default().Warn("claudecode: skip image block (stat failed)",
					"path", b.Path, "err", statErr)
				continue
			}
			if info.Size() > 5*1024*1024 {
				slog.Default().Warn("claudecode: image exceeds 5MB, falling back to text annotation",
					"path", b.Path, "size", info.Size())
				content = append(content, map[string]any{
					"type": "text",
					"text": fmt.Sprintf("Image (too large to inline, %d bytes): %s", info.Size(), b.Path),
				})
				continue
			}
			encoded, err := readFileAsBase64(b.Path)
			if err != nil {
				slog.Default().Warn("claudecode: skip image block (read/encode failed)",
					"path", b.Path, "size", info.Size(), "err", err)
				continue
			}
			slog.Default().Debug("claudecode: inline image",
				"path", b.Path, "size", info.Size(), "media_type", b.MediaType)
			content = append(content, map[string]any{
				"type": "image",
				"source": map[string]any{
					"type":       "base64",
					"media_type": b.MediaType,
					"data":       encoded,
				},
			})

		case agent.ContentFile:
			if b.Path == "" {
				continue
			}
			// Anthropic API inline file support is PDF-only. For
			// PDFs we inline; for everything else we emit a text
			// annotation so the agent can `Read` the file.
			if b.MediaType == "application/pdf" {
				encoded, err := readFileAsBase64(b.Path)
				if err != nil {
					slog.Default().Warn("claudecode: skip file block",
						"path", b.Path, "err", err)
					continue
				}
				content = append(content, map[string]any{
					"type": "document",
					"source": map[string]any{
						"type":       "base64",
						"media_type": "application/pdf",
						"data":       encoded,
					},
				})
			} else {
				content = append(content, map[string]any{
					"type": "text",
					"text": fmt.Sprintf("File: %s", b.Path),
				})
			}

		default:
			slog.Default().Warn("claudecode: skip unknown block", "type", b.Type)
		}
	}
	if len(content) == 0 {
		return nil
	}

	msg := map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": content,
		},
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("claudecode: marshal user msg: %w", err)
	}
	// The turn starts before the write: the CLI can reject the
	// message and report the failure on stderr before writeLine
	// returns, and the stderr drain must already see a turn in
	// flight. A failed write means no turn started.
	d.turnActive.Store(true)
	if err := d.writeLine(data); err != nil {
		d.turnActive.Store(false)
		return err
	}
	return nil
}

// readFileAsBase64 reads the file at path and returns its contents
// base64-encoded. Errors include the path for log readability.
func readFileAsBase64(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return base64.StdEncoding.EncodeToString(data), nil
}

// SendPermission writes the user's answer to the most recent
// AskUserQuestion prompt. resp is the option label the user selected
// (or the typed text for "Other").
//
// Two wire shapes, picked by pendingAsk.TextFallback:
//
//   - false (a tool_use path): writes a tool_result content block
//     referencing the original tool_use_id. claude closes the
//     pending tool_use and the model resumes with the structured
//     answer.
//
//   - true (b text-fallback path): writes a plain user-role text
//     message. claude's text-fallback ("AskUserQuestion 不可用...")
//     was designed to be answered by the user's next turn input —
//     a user-role text block is exactly what would arrive there if
//     the user typed the answer in the cli prompt. The model
//     resumes as if the user had replied in chat.
//
// Blocks until the pending question is resolved.
func (d *driver) SendPermission(resp string) error {
	// It is the fallback for cards that carry no request key. A card
	// raised for one specific question answers it through
	// SendPermissionFor, which leaves the other requests in place.
	d.pendingMu.Lock()
	var ask *pendingAsk
	idx := 0
	for _, key := range d.pendingOrder {
		entry, ok := d.pendingAsks[key]
		if !ok {
			continue
		}
		// The answer belongs to the first question that has none.
		i, ok := entry.cardIndex(entry.key)
		if !ok {
			continue
		}
		ask, idx = entry, i
		break
	}
	if ask == nil {
		d.pendingMu.Unlock()
		return fmt.Errorf("claudecode: no pending AskUserQuestion")
	}
	// The answer is recorded under the lock that chose the request,
	// so a concurrent answer cannot turn a valid click into a miss.
	if !ask.recordAnswer(idx, resp) {
		d.pendingMu.Unlock()
		return nil
	}
	d.removePendingAskLocked(ask)
	d.pendingMu.Unlock()
	return d.writePendingAsk(ask, ask.answers)
}

// SendPermissionFor answers the one card the click was raised for.
//
// A request with several questions collects its answers and is
// written back once every question has one; a request with a single
// question is written back right away.
func (d *driver) SendPermissionFor(requestID, answer string) error {
	d.pendingMu.Lock()
	var ask *pendingAsk
	idx := -1
	for _, key := range d.pendingOrder {
		entry, ok := d.pendingAsks[key]
		if !ok {
			continue
		}
		if i, ok := entry.cardIndex(requestID); ok {
			ask = entry
			idx = i
			break
		}
	}
	if ask == nil {
		queueLen := len(d.pendingOrder)
		d.pendingMu.Unlock()
		slog.Default().Warn("claudecode: no pending question for id",
			"request_id", requestID, "queue_len", queueLen)
		return agent.ErrNoPendingRequest
	}
	complete := ask.recordAnswer(idx, answer)
	answered := len(ask.answers)
	total := len(ask.cards)
	if !complete {
		d.pendingMu.Unlock()
		slog.Default().Info("claudecode: question answered",
			"request_id", requestID, "answered", answered, "total", total)
		// The request still has an open question: nothing goes back
		// to cc until every question is answered.
		return nil
	}
	// The request leaves the queue under the lock, so a second click
	// cannot write it back twice.
	d.removePendingAskLocked(ask)
	d.pendingMu.Unlock()

	slog.Default().Info("claudecode: question answered",
		"request_id", requestID, "answered", answered, "total", total)
	return d.writePendingAsk(ask, ask.answers)
}

// PendingRequests returns the requests the bridge still owes cc,
// oldest first.
func (d *driver) PendingRequests() []agent.PendingRequest {
	d.pendingMu.Lock()
	defer d.pendingMu.Unlock()
	out := make([]agent.PendingRequest, 0, len(d.pendingOrder))
	for _, key := range d.pendingOrder {
		entry, ok := d.pendingAsks[key]
		if !ok {
			continue
		}
		action := ""
		if len(entry.cards) > 0 {
			action = entry.cards[0].question.Question
		}
		out = append(out, agent.PendingRequest{
			ID:     entry.key,
			Kind:   agent.PermissionKindQuestion,
			Tool:   "AskUserQuestion",
			Action: action,
			Since:  entry.since,
		})
	}
	return out
}

// removePendingAskLocked takes a request out of the queue. Caller
// MUST hold d.pendingMu.
func (d *driver) removePendingAskLocked(ask *pendingAsk) {
	delete(d.pendingAsks, ask.key)
	for i, key := range d.pendingOrder {
		if key == ask.key {
			d.pendingOrder = append(d.pendingOrder[:i], d.pendingOrder[i+1:]...)
			break
		}
	}
}

// writePendingAsk writes the answers of one request back to cc.
//
// The answers are the ones collected for the request: a single
// question keeps the shape encodeUserAnswer produces, several
// questions are written as one batch.
func (d *driver) writePendingAsk(ask *pendingAsk, answers map[int]string) error {
	if ask.TextFallback {
		return d.writeUserText(answers[0])
	}

	if len(ask.cards) == 1 {
		card := ask.cards[0]
		data, err := encodeUserAnswer(ask.ToolUseID,
			askLabels(card.question, answers[0]), card.question.MultiSelect)
		if err != nil {
			return err
		}
		if len(data) == 0 {
			return nil
		}
		return d.writeLine(data)
	}

	batch := make([]string, 0, len(ask.cards))
	for i, card := range ask.cards {
		batch = append(batch, strings.Join(askLabels(card.question, answers[i]), ","))
	}
	data, err := encodeQuestionBatch(ask.ToolUseID, batch)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	return d.writeLine(data)
}

// askLabels are the labels one answer selects. A multi-select
// question takes every label of its comma-separated answer.
func askLabels(q Question, resp string) []string {
	if !q.MultiSelect {
		return []string{resp}
	}
	var out []string
	for _, part := range splitAndTrim(resp, ",") {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// clearPending drops every unanswered request without writing
// anything back: a tool_use that was interrupted or cleared has no
// tool_result to receive.
func (d *driver) clearPending(reason string) {
	d.pendingMu.Lock()
	n := len(d.pendingOrder)
	keys := make([]string, 0, n)
	for _, key := range d.pendingOrder {
		keys = append(keys, key)
	}
	d.pendingAsks = map[string]*pendingAsk{}
	d.pendingOrder = nil
	d.pendingMu.Unlock()
	if n == 0 {
		return
	}
	slog.Default().Warn("claudecode: dropped pending questions",
		"reason", reason, "queue_len", n, "request_ids", keys)
}

// New resets the conversation context on the running session without
// terminating the underlying process. F-34 §3.2.1 + Phase 3 final
// verification 2026-08-04 (live claude binary, stream-json mode):
//
// Claude Code honors the `/clear` slash command when sent as a
// `user`-typed message in stream-json mode. Empirically observed:
//
//   - Round 1 (memory plant): {"type":"user","message":{...,"content":"Remember 77777"}}
//   - Round 2 (recall): assistant returned "77777"
//   - Round 3 (/clear): assistant returned "NONE" (memory cleared)
//
// Therefore: write a properly-structured user message whose content
// is literally "/clear" via writeLine. In-process reset: process
// stays alive, transport stays open, Events() stays open, PID
// stays the same.
// Reset is the agent.driver interface name for New. Implements
// the agent.driver Reset method (F-34).
func (d *driver) Reset(ctx context.Context) error { return d.New(ctx) }

func (d *driver) New(ctx context.Context) error {
	_ = ctx
	if d.closed == nil {
		return fmt.Errorf("claudecode: session not initialized")
	}
	select {
	case <-d.closed:
		return fmt.Errorf("claudecode: session closed")
	default:
	}
	payload := []byte(`{"type":"user","message":{"role":"user","content":"/clear"}}`)
	// The reset is a turn of its own: the flag is raised before the
	// write (the CLI can report a failure before writeLine returns)
	// and the stream pump clears it when the reset is acknowledged.
	d.turnActive.Store(true)
	if err := d.writeLine(payload); err != nil {
		d.turnActive.Store(false)
		return err
	}
	// The old conversation is gone; the questions it raised died with
	// it. The clear happens after the write, so a failed reset leaves
	// the conversation — and the questions it is still waiting on —
	// alone.
	d.clearPending("new")
	return nil
}

// Stop sends a structured interrupt to the claude code child
// via the stream-json stdin wire. The CLI's init event
// advertises the capability `interrupt_receipt_v1`; the
// corresponding input is a control_request with subtype
// "interrupt":
//
//	stdin:  {"type":"control_request","request":{"subtype":"interrupt"}}
//	stdout: {"type":"control_response","response":{"subtype":"success","response":{"still_queued":[]}}}
//	stdout: {"type":"result","is_error":true,"subtype":"error_during_execution",...}
//
// The CLI STAYS ALIVE after the interrupt — it can accept a
// follow-up user message on the same session_id. This is the
// same pattern as codex's `turn/interrupt` and acp's
// `session/cancel`: structured in-band interrupt that keeps
// the process alive so the chat layer's TryFlush picks up
// the next queued prompt on the same session — no
// `--resume`, no respawn, no ghost turn.
//
// (Reverse-engineered empirically against
// anthropics/claude-code 2.1.220 with --input-format
// stream-json --output-format stream-json --verbose. The
// advertised `interrupt_receipt_v1` capability name is the
// official hint.)
//
// Why we changed from SIGINT to control_request:
//
//   - Pre-fix: bridge sent SIGINT via SignalProcessGroup.
//     This terminated the CLI process; chat-layer
//     RestartFromDeath then re-spawned with `--resume
//     <sessionID>`. On a turn that was interrupted mid-
//     flight, `--resume` could hit the "stale resumed turn"
//     state where the CLI accepts the next user message
//     but never produces a turn/completed — the user saw
//     a permanent "Working..." the user could only clear with
//     /stop. The `ErrResumeUnhealthy` + chat-layer retry path
//     was the workaround.
//   - Post-fix: bridge writes the control_request line on
//     stdin. The CLI cancels the in-flight turn, emits
//     control_response + result{error_during_execution},
//     and remains alive for the next turn on the same
//     session. The chat layer never sees a process death;
//     no `--resume`, no respawn. The "stale resumed turn"
//     failure mode is no longer reachable in normal flow.
//
// SIGINT remains as a last-resort fallback, but only when
// the stdin pipe is broken — i.e. writeLine returned an
// error (EPIPE, ErrClosed, etc.). This covers two cases:
//
//  1. CLI died before /stop arrived (OOM, external
//     signal, etc.) — the chat layer's prober will see
//     StatusExited and respawn cleanly via --resume.
//
//  2. A hypothetical older CLI that rejects control_request
//     at the FD level (returns EPIPE) — extremely unlikely;
//     today's claude binary either accepts the write and
//     handles control_request, or stays silent.
//
// It does NOT cover "old CLI that accepts stdin writes but
// doesn't recognize control_request" — that case would
// appear as a successful writeLine followed by no terminal
// event. The turn stays in flight, so the session is never
// reclaimed on its own — the user has to run /stop. There is no
// bridge-side SIGINT trigger for that path because we have no
// reliable way to
// detect "CLI accepted the bytes but didn't understand them" —
// anything we did would either be a no-op (CLI already
// processed-and-discarded the bogus bytes) or a wrong SIGINT on a
// healthy CLI.
//
// Stop is fire-and-forget: it does NOT block waiting for
// the control_response or the result event. The chat
// layer's TryFlush picks up the next queued prompt once
// the translator observes KindPromptEnded (driven by the
// result{error_during_execution} event).
//
// Returns ErrNotSupported if the bridge has not been
// started.
func (d *driver) Stop(ctx context.Context) error {
	_ = ctx
	if d.cmd == nil || d.cmd.Process == nil {
		return agent.ErrNotSupported
	}

	// Fast-path: structured control_request interrupt on
	// stdin. The CLI stays alive; the next user message is
	// accepted on the same session_id. This is the same
	// pattern as codex's turn/interrupt and acp's
	// session/cancel — see the file-level comment at the
	// top of this method for the full wire format.
	//
	// The request carries a top-level request_id like every other
	// control_request the bridge sends: the CLI echoes it back,
	// and an answer without an id could be mistaken for the answer
	// to the liveness probe.
	payload, err := json.Marshal(controlRequestFrame{
		Type:    "control_request",
		Request: map[string]any{"subtype": "interrupt"},
		// The interrupt is fire-and-forget: nothing waits for the
		// answer, but the id keeps it out of the probe's way.
		RequestID: fmt.Sprintf("nightme-interrupt-%d", d.nextControlID.Add(1)),
	})
	if err == nil && d.writeLine(payload) == nil {
		// The turn is over: the questions it raised will never be
		// answered, and a tool_result for an interrupted tool_use is
		// wrong.
		d.clearPending("stop")
		// translator will release IsReady when
		// result{error_during_execution} lands; chat
		// layer's TryFlush picks up the next queued
		// prompt on the same session.
		return nil
	}

	// Fallback: writeLine failed (broken pipe / EPIPE).
	// See the function-level comment for the full set of
	// cases this covers and the ones it deliberately
	// doesn't.
	d.clearPending("stop")
	return agent.SignalProcessGroup(d.cmd.Process, os.Interrupt)
}

// alive reports whether the claudecode bridge is still usable.
// exitDone is closed by the lifecycle goroutine once the child has
// been reaped, so it is authoritative: the bridge is gone even if
// the OS PID has since been recycled. The PID probe is the fallback
// for the window before the reap lands.
func (d *driver) alive() bool {
	select {
	case <-d.exitDone:
		return false
	default:
	}
	return procutil.AlivePID(d.pid) == nil
}

// Keepalive is the driver.Keepalive implementation for the
// claudecode bridge. Detects a dead child from the bridge's own
// signal first (exitDone, closed by the lifecycle goroutine after
// the child is reaped) and falls back to the OS PID probe, then
// invokes onRecover so the chat layer's respawn (which has
// access to the Spawner) can re-spawn the subprocess with the
// saved --resume session_id. See agent.driver.Keepalive for the
// full contract.
//
// The bridge deliberately does NOT hold the Spawner reference —
// respawn is orchestrating it via the chat layer so we don't have
// to plumb Spawner into every bridge constructor. The bridge
// owns the "how do I know I'm dead" question (the child's exit
// signal, with subprocess PID liveness as the fallback); the chat
// layer owns the "how do I rebuild myself" question (Spawner).
func (d *driver) Keepalive(ctx context.Context, onRecover func(context.Context) error) error {
	if d.alive() {
		return nil
	}
	slog.Warn("claudecode: bridge process dead, invoking recovery",
		"pid", d.pid, "agent", d.agentName, "workspace", d.workspace)
	if onRecover == nil {
		return fmt.Errorf("claudecode: bridge process dead (pid=%d) and no recovery callback", d.pid)
	}
	return onRecover(ctx)
}

// probeSubtype is the control_request subtype the liveness probe
// sends. get_usage is answered by the CLI while a turn is running,
// and — unlike interrupt — it changes nothing about the turn.
const probeSubtype = "get_usage"

// controlRequestFrame is the wire shape of the probe. The
// request_id sits at the top level, next to "type" and "request":
// that is the only place the CLI echoes it back, so an id nested
// inside "request" would leave the answer uncorrelatable.
type controlRequestFrame struct {
	Type      string         `json:"type"`
	Request   map[string]any `json:"request"`
	RequestID string         `json:"request_id"`
}

// Ping is the driver.Ping implementation for the claudecode bridge.
// It writes a control_request with the get_usage subtype and waits
// for the matching control_response.
//
// The answer is resolved from the bridge's own pending-probe map
// and is not published as an event: the probe exists to answer "is
// the CLI still responsive", and it must not wait for the event
// pipeline to deliver anything.
//
// The probe never reaches the model's context — the CLI answers it
// on its control channel and emits no result frame for it.
func (d *driver) Ping(ctx context.Context) error {
	if d.stdin == nil {
		return errors.New("claudecode: no stdin")
	}
	requestID := fmt.Sprintf("nightme-probe-%d", d.nextControlID.Add(1))
	answered := make(chan struct{}, 1)

	d.probeMu.Lock()
	if d.pendingProbes == nil {
		d.pendingProbes = make(map[string]chan struct{})
	}
	d.pendingProbes[requestID] = answered
	d.probeMu.Unlock()
	defer func() {
		d.probeMu.Lock()
		delete(d.pendingProbes, requestID)
		d.probeMu.Unlock()
	}()

	payload, err := json.Marshal(controlRequestFrame{
		Type:      "control_request",
		Request:   map[string]any{"subtype": probeSubtype},
		RequestID: requestID,
	})
	if err != nil {
		return fmt.Errorf("claudecode: ping: %w", err)
	}
	if err := d.writeLine(payload); err != nil {
		return fmt.Errorf("claudecode: ping: %w", err)
	}

	select {
	case <-answered:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("claudecode: ping: %w", ctx.Err())
	}
}

// resolveControlResponse matches a control_response frame against the
// pending probes and hands the answer to the waiting probe.
//
// The answer itself does not matter: an error answer ("Unsupported
// control request subtype") still proves the CLI is responsive.
//
// A frame that carries no request_id is matched against the single
// pending probe when there is exactly one — a CLI revision that
// drops the id would otherwise leave every probe to time out.
//
// Every control_request the bridge sends carries a top-level
// request_id (the CLI echoes it back), so an answer without an id
// can only come from a CLI that stopped echoing it.
func (d *driver) resolveControlResponse(ev streamEvent) {
	if ev.Response == nil {
		return
	}
	d.probeMu.Lock()
	var answered chan struct{}
	if id := ev.Response.RequestID; id != "" {
		answered = d.pendingProbes[id]
	} else if len(d.pendingProbes) == 1 {
		for _, ch := range d.pendingProbes {
			answered = ch
		}
	}
	d.probeMu.Unlock()
	if answered == nil {
		return
	}
	select {
	case answered <- struct{}{}:
	default:
	}
}

// and exits cleanly), waits briefly for graceful shutdown, then
// SIGKILLs if necessary. Idempotent. cmd.Wait() is owned by the
// lifecycle goroutine — Close() only nudges the process and waits
// on exitDone for the reap signal. Mirrors dsh / pi / codex /
// opencode.
func (d *driver) Close() error {
	d.signalClose()
	d.closeOnce.Do(func() {
		// The bridge is going away: the questions it still holds
		// will never be answered.
		d.clearPending("close")
		// Wait up to 2s for graceful exit; SIGKILL after. We wait
		// on d.exitDone (closed by lifecycle after cmd.Wait returns)
		// rather than calling cmd.Wait() here — cmd.Wait is owned
		// by lifecycle to guarantee its result + stderr tail are
		// available when emitting EventAgentError.Diagnostic.
		select {
		case <-d.exitDone:
		case <-time.After(2 * time.Second):
			if d.cmd != nil && d.cmd.Process != nil {
				_ = d.cmd.Process.Kill()
			}
			<-d.exitDone
		}
	})
	return nil
}

// signalClose raises the bridge's close signal: d.closed (so
// lifecycle classifies the exit as graceful), stdin EOF, and SIGINT
// to the whole process group so a Bash tool subprocess doesn't keep
// the kernel pipe alive past the CLI's own exit. Idempotent and
// non-blocking apart from the stdin flush.
func (d *driver) signalClose() {
	d.signalOnce.Do(func() {
		close(d.closed)

		// Close stdin so claude sees EOF and exits.
		d.stdinMu.Lock()
		_ = d.stdin.Flush()
		d.stdinMu.Unlock()

		if d.cmd != nil && d.cmd.Process != nil {
			_ = agent.SignalProcessGroup(d.cmd.Process, os.Interrupt)
		}
	})
}

// terminateAfterReadFailure ends the child from a pump that hit a
// read error. It runs detached and never waits on exitDone: lifecycle
// closes exitDone only after pumpWG drains, and a sibling pump parked
// on a full events channel would keep it open forever — waiting here
// would wedge this teardown and, through closeOnce, every later
// Close(). The child still gets a bounded SIGKILL guarantee.
func (d *driver) terminateAfterReadFailure() {
	agent.SafeGo("claudecode:read-failure-teardown", d.teardownAfterReadFailure)
}

// teardownAfterReadFailure is terminateAfterReadFailure's body: raise
// the close signal, then give the child a bounded window to exit
// before SIGKILL. It returns whether or not exitDone ever closes, and
// it leaves closeOnce untouched so a later Close() runs its own wait
// instead of queueing behind this one.
func (d *driver) teardownAfterReadFailure() {
	d.signalClose()
	select {
	case <-d.exitDone:
	case <-time.After(2 * time.Second):
		if d.cmd != nil && d.cmd.Process != nil {
			// The group first: a Bash tool subprocess that ignored
			// SIGINT still holds the stdout / stderr pipes this
			// teardown exists to unblock.
			_ = agent.SignalProcessGroup(d.cmd.Process, os.Kill)
			_ = d.cmd.Process.Kill()
		}
	}
}

// writeLine writes a single JSON line to claude's stdin followed by
// \n. The mutex serializes writes (multiple SendBlocks calls in
// flight).
func (d *driver) writeLine(data []byte) error {
	d.stdinMu.Lock()
	defer d.stdinMu.Unlock()

	if _, err := d.stdin.Write(data); err != nil {
		return fmt.Errorf("claudecode: write stdin: %w", err)
	}
	if _, err := d.stdin.WriteString("\n"); err != nil {
		return fmt.Errorf("claudecode: write newline: %w", err)
	}
	if err := d.stdin.Flush(); err != nil {
		return fmt.Errorf("claudecode: flush stdin: %w", err)
	}
	return nil
}

// armPendingAsk allocates the response channel for an upcoming
// AskUserQuestion card, records the in-flight state in pendingAsks,
// and starts an interceptor goroutine that rewrites every
// EventAgentPermission emitted through `armedEvents` so its
// Permission.ResponseCh points at the channel we just stored and its
// Permission.RequestID names the card the answer belongs to.
//
// Caller pattern (both (a) tool_use and (b) text-fallback paths):
//
//	armedEvents, done := d.armPendingAsk(blockID, questions, textFallback)
//	defer func() {
//	    close(armedEvents)
//	    <-done
//	}()
//	// emit one EventAgentPermission per question into armedEvents.
//
// The questions are the ones that get a card: a question the emitter
// skips must not hold the request open.
//
// The done channel signals when the interceptor goroutine has drained
// and exited — callers MUST wait on it before returning so no event
// is dropped between the emitter and d.events.
//
// The interceptor's d.events send is wrapped in a select that
// guards d.closed — if the bridge dies mid-pump and lifecycle has
// already closed d.events, the goroutine drops the event instead
// of panicking on send-to-closed-channel. Mirrors the panicDeliver
// pattern.
//
// textFallback distinguishes the two interception paths (see
// pendingAsk doc). The wire shape of the eventual reply is decided
// in SendPermissionFor based on this flag — this helper only deals with
// the channel wiring, which is identical for both paths.
func (d *driver) armPendingAsk(blockID string, questions []Question, textFallback bool) (
	armedEvents chan<- agent.AgentEvent, done <-chan struct{},
) {
	respCh := make(chan string, 1)
	intercept := make(chan agent.AgentEvent, 4)
	doneCh := make(chan struct{})

	key := pendingAskKey(blockID, textFallback)
	cards := make([]askCard, 0, len(questions))
	for i, q := range questions {
		cards = append(cards, askCard{
			question: q,
			key:      askCardKey(key, i, len(questions)),
		})
	}
	ask := &pendingAsk{
		key:          key,
		ToolUseID:    blockID,
		TextFallback: textFallback,
		cards:        cards,
		answers:      map[int]string{},
		since:        time.Now(),
		ResponseCh:   respCh,
	}

	d.pendingMu.Lock()
	if existing, ok := d.pendingAsks[key]; ok {
		// The same tool_use came back: it is the same request, so
		// the answers it collected stay and its age does not restart.
		ask.since = existing.since
		for i, answer := range existing.answers {
			ask.answers[i] = answer
		}
	} else {
		d.pendingOrder = append(d.pendingOrder, key)
	}
	d.pendingAsks[key] = ask
	queueLen := len(d.pendingOrder)
	d.pendingMu.Unlock()
	slog.Default().Info("claudecode: question queued",
		"request_id", key, "queue_len", queueLen, "cards", len(cards))

	go func() {
		defer close(doneCh)
		idx := 0
		for ev := range intercept {
			if ev.Kind == agent.EventAgentPermission && ev.Permission != nil {
				ev.Permission.ResponseCh = respCh
				if idx < len(cards) {
					ev.Permission.RequestID = cards[idx].key
					idx++
				}
			}
			// Drop-on-closed, drop-on-full — matches
			// panicDeliver's non-blocking contract. The
			// interceptor must not stall pumpStream if d.events
			// fills up.
			select {
			case d.events <- ev:
			case <-d.closed:
			default:
			}
		}
	}()

	return intercept, doneCh
}

// writeUserText writes the user's selection as a plain user-role text
// message to claude's stdin. Used by the text-fallback path
// (pendingAsk.TextFallback=true) where there is no tool_use_id to
// reply to — claude's text-fallback was designed to consume the
// user's next turn input as the answer, so a user-role text block is
// the correct shape. See docs/bridge/claude.md §6.5.
func (d *driver) writeUserText(text string) error {
	payload := map[string]any{
		"type": "user",
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": text},
			},
		},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("claudecode: marshal user-text reply: %w", err)
	}
	return d.writeLine(b)
}

// ─── resume probe + helpers (package-level) ───

// probeResume monitors the session's stderr stream for resume-rejection
// signals within resumeFallbackTimeout. STDERR-ONLY by design.
func probeResume(ctx context.Context, sess *driver) (string, bool) {
	stderrCh := sess.StderrLines()
	if stderrCh == nil {
		slog.Error("claudecode: session has no stderr channel; resume probe disabled")
		return "", false
	}

	type probeResult struct {
		healthy bool
		reason  string
	}
	done := make(chan probeResult, 1)
	go func() {
		defer close(done)

		safetyCtx, safetyCancel := context.WithTimeout(ctx, resumeFallbackTimeout)
		defer safetyCancel()

		// A closed channel means the drain ended; whether that is a
		// clean EOF or a read failure decides the verdict.
		drained := func() probeResult {
			if err := sess.stderrReadError(); err != nil {
				return probeResult{healthy: false, reason: "stderr_read_failure: " + err.Error()}
			}
			return probeResult{healthy: true, reason: "stderr_drained_no_signal"}
		}

		for {
			select {
			case <-safetyCtx.Done():
				for {
					select {
					case line, ok := <-stderrCh:
						if !ok {
							done <- drained()
							return
						}
						if reason, isBad := classifyStderrLineForResume(line); isBad {
							done <- probeResult{healthy: false, reason: reason}
							return
						}
					default:
						done <- probeResult{healthy: true, reason: "no_stderr_signal_within_window"}
						return
					}
				}
			case line, ok := <-stderrCh:
				if !ok {
					done <- drained()
					return
				}
				if reason, isBad := classifyStderrLineForResume(line); isBad {
					done <- probeResult{healthy: false, reason: reason}
					return
				}
			}
		}
	}()
	res := <-done
	if !res.healthy {
		slog.Warn("claudecode: resume spawn unhealthy",
			"reason", res.reason)
	}
	return res.reason, !res.healthy
}

// classifyStderrLineForResume examines one stderr line and returns
// (reason, true) if it indicates --resume rejection.
func classifyStderrLineForResume(line string) (string, bool) {
	l := strings.ToLower(line)
	if l == "" {
		return "", false
	}
	if strings.Contains(l, "session") && (strings.Contains(l, "not found") ||
		strings.Contains(l, "no conversation found") ||
		strings.Contains(l, "resume requires")) {
		return "stderr_resume_rejection", true
	}
	return "", false
}

// isResumeErrorMessage returns true when the stream-json result
// event's Text looks like claude's "invalid --resume" diagnostic.
func isResumeErrorMessage(text string) bool {
	t := strings.ToLower(text)
	if !strings.Contains(t, "session") {
		return false
	}
	return strings.Contains(t, "not found") ||
		strings.Contains(t, "no conversation found") ||
		strings.Contains(t, "resume requires")
}

// buildArgs concatenates DefaultArgs + extraArgs + cfg.Args, rewriting
// the --permission-mode placeholder baked into DefaultArgs with the
// effective mode from cfg.PermissionMode (PermissionBypass when
// empty). When cfg.SessionID is non-empty, `--resume <id>` is
// appended last.
func buildArgs(extraArgs []string, cfg agent.StartConfig) []string {
	mode := cfg.PermissionMode
	if mode == "" {
		mode = PermissionBypass
	}

	out := make([]string, 0, len(DefaultArgs)+len(extraArgs)+len(cfg.Args)+2)
	for i := 0; i < len(DefaultArgs); i++ {
		if DefaultArgs[i] == "--permission-mode" && i+1 < len(DefaultArgs) {
			out = append(out, "--permission-mode", mode)
			i++
			continue
		}
		out = append(out, DefaultArgs[i])
	}
	out = append(out, extraArgs...)
	out = append(out, cfg.Args...)
	if cfg.SessionID != "" {
		out = append(out, "--resume", cfg.SessionID)
	}
	return out
}

// ─── misc helpers (package-level) ───

// drainStderr reads stderr line-by-line until EOF. Each non-empty
// line is forwarded to lines (best-effort: a slow consumer is
// dropped, never blocked) AND logged AND mirrored into sink (an
// optional ring buffer kept for diagnostic capture on non-graceful
// exit). Lines matching the --resume / MCP failure patterns get
// elevated to Warn so they show up in default-level daemon logs;
// the rest stay at Debug to keep the log readable.
//
// A line the bridge declared fatal is handed to onFatal, which ends
// the turn the CLI abandoned. isFatal is the format the bridge
// declares to the shared contract; onFatal is what it does about a
// line that matches.
//
// A read error (including a line past maxStderrLineBytes) is logged,
// handed to onReadError, and returned so the caller can tear the child
// down. onReadError runs before the lines channel closes, so a
// consumer that reads a closed channel as "drained cleanly" can tell a
// broken drain apart. The lines channel is closed when the drain
// returns, whatever the cause.
func drainStderr(r interface {
	Read(p []byte) (int, error)
}, logger *slog.Logger, lines chan<- string, sink *agent.StderrRingBuffer,
	isFatal agent.FatalStderr, onFatal func(line string), onReadError func(error)) error {
	var readErr error
	defer func() {
		if lines != nil {
			close(lines)
		}
	}()
	// Registered after the close above so it runs first (defers are
	// LIFO): the error is visible before lines reads as drained.
	defer func() {
		if readErr != nil && onReadError != nil {
			onReadError(readErr)
		}
	}()
	if r == nil {
		return nil
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 4096), maxStderrLineBytes)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		if sink != nil {
			// scanner strips the trailing newline; add it back so
			// the ring buffer holds well-formed lines for
			// post-mortem rendering.
			_, _ = sink.Write([]byte(line + "\n"))
		}
		if logger != nil {
			level := slog.LevelDebug
			if isLoudStderr(line) {
				level = slog.LevelWarn
			}
			logger.Log(context.Background(), level, "claudecode stderr", "line", line)
		}
		if lines != nil {
			select {
			case lines <- line:
			default:
				// Probe consumer is slow; drop. We log anyway
				// and the dropped line still surfaces via the
				// elevated logger level.
			}
		}
		if isFatal(line) {
			onFatal(line)
		}
	}
	if err := scanner.Err(); err != nil {
		if logger != nil {
			logger.Warn("claudecode: stderr read error", "err", err)
		}
		readErr = err
	}
	return readErr
}

// isLoudStderr returns true when a stderr line carries a
// resume-rejection or MCP-failure signal that operators need to
// see at default log level.
func isLoudStderr(line string) bool {
	l := strings.ToLower(line)
	if l == "" {
		return false
	}
	if strings.Contains(l, "session") && (strings.Contains(l, "not found") ||
		strings.Contains(l, "no conversation found") ||
		strings.Contains(l, "resume requires")) {
		return true
	}
	if (strings.Contains(l, "mcp") || strings.Contains(l, "tool")) &&
		(strings.Contains(l, "failed") ||
			strings.Contains(l, "timeout") ||
			strings.Contains(l, "refused") ||
			strings.Contains(l, "unreachable") ||
			strings.Contains(l, "error")) {
		return true
	}
	return false
}

func trimTrailingNewline(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

// splitAndTrim splits s by sep and trims whitespace from each piece.
// Empty pieces are removed.
func splitAndTrim(s, sep string) []string {
	parts := splitString(s, sep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = trimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// splitString + trimSpace are tiny helpers to avoid importing strings
// from this file just for two calls.
func splitString(s, sep string) []string {
	if s == "" {
		return nil
	}
	var out []string
	start := 0
	for i := 0; i+len(sep) <= len(s); i++ {
		if s[i:i+len(sep)] == sep {
			out = append(out, s[start:i])
			start = i + len(sep)
			i += len(sep) - 1
		}
	}
	out = append(out, s[start:])
	return out
}

func trimSpace(s string) string {
	start := 0
	end := len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}

// detectBranch returns the current git branch for workspace, or ""
// if the workspace is not a git repo / git is unavailable / the
// command errors out. Uses `git -C ws symbolic-ref --short HEAD`.
func detectBranch(workspace string) string {
	if workspace == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	cmd := proc.New(ctx, "git",
		"-C", workspace,
		"symbolic-ref", "--short", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	branch := trimSpace(string(out))
	if branch == "" || branch == "HEAD" {
		return ""
	}
	return branch
}
