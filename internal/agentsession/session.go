// Package agentsession — AgentSession (v1.2 per-CLI-process handle).
//
// See docs/SPEC.md v1.2 §1.1 and docs/feat/F-chat-session.md
// for the full model. In v1.2 the AgentSession replaces v1.1's
// Session type for process ownership; the per-chat ChatSession owns
// the pool of AgentSessions.
package agentsession

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/command/services"
	"github.com/cnlangzi/nightme/internal/registry"
)

// Status mirrors registry.Status (kept in sync; do not introduce
// divergence).
type Status = registry.Status

const (
	StatusRunning  = registry.StatusRunning
	StatusDetached = registry.StatusDetached
	StatusExited   = registry.StatusExited
)

// AgentSession represents one CLI process handle inside a
// ChatSession's pool.
//
// Identity: (ChatSessionID, Agent, Cwd) is unique within the pool.
// Agent and Cwd are immutable post-construction; the only way to
// "change" them is to spawn a different AgentSession.
//
// commit 7: actual spawn integration via Spawner. The bridge-level
// handle (agent.Agent) is stored in `handle` and is the
// source of Events / SendBlocks / Close. Lifecycle
// transitions (Running → Exited) are observed via the handle's
// events channel and trigger SetExited on this struct.
//
// Concurrency: ONE mutex (asMu) guards every mutable field on
// this struct. Why: in this codebase every accessor is called by
// either (a) the runtime EventHandler on a single goroutine per
// turn, or (b) lifecycle methods that already serialize on
// Spawn/Close. turnMu at the bridge layer guarantees only one
// prompt is in flight at a time, so writers within one AS never
// overlap meaningfully. Field-level locks added no real
// parallelism — they added reasoning cost (7-way lock ordering)
// for zero throughput benefit. PID() is hot (log lines, footer,
// KillAll fan-out) so asMu is RWMutex; readers can run
// concurrently without contending with each other.
type AgentSession struct {
	// Identity (immutable post-construction).
	ID            string
	ChatSessionID string
	Agent         string
	Cwd           string

	// asMu guards every field below. RWMutex so concurrent readers
	// (Status, Model, ExitCode, Handle, Events, PID) don't contend
	// with each other when no writer is in flight. (F-49 removed
	// CompactionCount from this list — the compaction counter is
	// gone from AgentSession entirely.)
	asMu sync.RWMutex

	// opCtx is the per-AgentSession operation context — owned by
	// THIS AgentSession, not by ChatSession. The chat layer hands
	// us its parent (cs.Context()) and we derive our own ctx from
	// it via Activate(parent). The bridge layer reads OpContext()
	// and derives its own per-call callCtx inside SendBlocks.
	//
	// Lifecycle is internal to AS:
	//   - Activate(parent) — installs a fresh opCtx derived from
	//     parent; called by the runtime when this AS becomes the
	//     active one for a chat (e.g. /use promoted us, or a
	//     freshly-spawned AS needs a ctx to operate under).
	//   - Background() — cancels the current opCtx; called by the
	//     runtime when this AS is being demoted (e.g. /use is
	//     switching to a different agent). The cancel cascades to
	//     any bridge callCtx derived from opCtx, so an in-flight
	//     SendBlocks waiting on a hung prompt RPC wakes up
	//     immediately with ctx.Canceled.
	//
	// The cancel handle is private — external callers must use the
	// methods, not reach into the field. Guarded by asMu.
	opCtx    context.Context
	opCancel context.CancelFunc

	// Lifecycle.
	pid  int    // OS PID, 0 when not running
	stat Status // Running / Detached / Exited

	// Spawn-time args; preserved across respawn.
	args []string

	// Timestamps.
	createdAt time.Time
	lastRunAt time.Time

	// lastEventAt is when the last bridge event arrived on this
	// AS's readpump. The readpump is the only writer; it bumps
	// the field on every event it drains.
	//
	// Purely in-memory: it is the idleness signal for the daemon's
	// idle-CLI reaper, not a persisted fact. A restored AS has no
	// live bridge until it is re-spawned, and the spawn re-arms the
	// clock.
	lastEventAt time.Time

	// Exit code (set when stat == Exited, nil otherwise).
	exitCode *int

	// Agent-session-resume id (e.g. Claude Code's
	// `system/init.session_id`). Captured from EventAgentReady on the
	// first run; persisted via Entry; replayed on the next Spawn as
	// `--resume <id>` (Claude Code currently translates this; other
	// bridges ignore it). Empty when the agent has no resume
	// semantics or has not yet emitted its init event.
	sessionID string

	// handle is the bridge-level live session (returned by
	// Spawner.Spawn). nil until Spawn succeeds. Committed to the
	// caller (readPump) only after SetRunning is called. Type is
	// *agent.Agent (the shared runtime struct); per-bridge
	// state lives in the unexported driver. Tests that need to
	// reach bridge-specific state use Handle().Driver().
	handle *agent.Agent

	// events is a tee of handle.Events() that signals handle-side
	// close (last chan close → SetExited). Created in Spawn; nil
	// before that.
	handleEventsClosed chan struct{}

	// F-45: model captured on first EventAgentReady (e.g.
	// "claude-opus-4-5-20250929"). SetModel is idempotent — empty
	// incoming values do NOT overwrite a previously-captured model.
	// Persisted via Entry → AgentSessionEntry.Model; restored on
	// restart via FromAgentSessionEntry. Empty before the first
	// EventAgentReady lands.
	model string

	// F-61: closedByUser is set by Close() to tell the immediate
	// respawn path "this death was intentional, don't respawn".
	// Stays sticky across the lifetime of the AgentSession;
	// cleared by respawn so a future crash IS recoverable. Without
	// this flag, the F-61 §3.2 Lifecycle handler would race with
	// /close and respawn a bridge the user just asked to close.
	closedByUser bool

	// persist is the registry callback used to write the current
	// entry back to disk. Wired by attachAgentSessionLocked in the
	// chat layer (it has access to asFile). nil is allowed — Submit
	// and endPrompt silently skip persistence when unset (e.g.
	// pre-attachment or test contexts).
	persist func(*registry.AgentSessionEntry) error

	// spawner is the bridge-spawning primitive the chat layer
	// owns. Wired once by SetSpawner after construction; nil
	// means the chat layer hasn't attached this AS yet (or
	// it's a test fake). Required by Submit's Keepalive
	// backstop when the bridge self-reports dead — the chat
	// layer passes respawnFromDeadHandle as the onRecover
	// callback, which uses spawner to fork a fresh bridge.
	spawner Spawner

	// F-53: the in-flight Prompt for this AgentSession, or nil if
	// no Prompt is currently active. Stored on AS (not on
	// ChatSession) because a Prompt is bound to one specific AS
	// for its entire lifetime — see docs/feat/F-53-message-prompt-lifecycle.md
	// §4.2 存储归属.
	//
	// Concurrency (CS-AS 边界重构 Phase 1+): writes happen inside
	// `AgentSession.Submit` and `AgentSession.endPrompt` under
	// `asMu`. Reads from `as.readpumpLoop` also happen under `asMu`
	// for the LastMessageID anchoring. `cs.mu` does NOT touch this
	// field anymore — Phase 0's awkward "currentPrompt 物理上在 AS
	// 但访问必经 cs.mu" coupling is removed.
	//
	// Set to nil by `endPrompt(reason)`.
	currentPrompt *Prompt

	// F-53: monotonic counter for Prompt IDs within this
	// AgentSession. Incremented by `NewPromptID` to produce
	// `<AS.ID>-p<seq>` (e.g. `as_3-p7`). Atomic — ID generation
	// doesn't need to coordinate with anything else.
	promptCounter atomic.Uint64

	// CS-AS 边界重构 Phase 1: AgentSession 自治 readpump + eventQueue.
	//
	// isReady flips true when the AS is ready to accept a new Submit
	// (initial state true; flips false on Submit success; flips true on
	// endPrompt). Exposed via `IsReady()` for ChatSession.TryFlush.
	// Atomic — read concurrently from ChatSession's main loop.
	isReady atomic.Bool

	// eventQueue is the per-AS enriched-event buffer (cap
	// eventQueueCapacity). Push by readpump; drained by the
	// dispatcher goroutine which publishes onto EventBus. Created at
	// construction time, persists for AS lifetime. Closed by
	// `Shutdown()` after readpump exits.
	eventQueue chan EnrichedEvent

	// EventBus is the per-AS pub/sub for EnrichedEvent. The
	// dispatcher goroutine publishes onto it; ChatSession subscribes
	// when it attaches the AS. Owned by the AgentSession, persists
	// for the AS lifetime (survives bridge respawns). Closed by
	// `Shutdown()` after the dispatcher exits.
	//
	// Exposed as a field so callers can use the full EventBus API
	// (Subscribe / Unsubscribe / Len). Publish / Close remain the
	// AgentSession's responsibility; ChatSession should not call
	// them directly.
	EventBus *services.EventBus[EnrichedEvent]

	// readpumpStarted guards single-launch of the readpump goroutine.
	// Set true on first Activate. Re-A activate is a no-op.
	readpumpStarted bool

	// readpumpStop / readpumpDone coordinate orderly shutdown of
	// the readpump goroutine. Stop is closed by Shutdown; Done is
	// closed by the readpump on exit.
	readpumpStop chan struct{}
	readpumpDone chan struct{}

	// dispatchStarted guards single-launch of the dispatcher
	// goroutine that drains eventQueue and publishes onto EventBus.
	dispatchStarted bool

	// dispatchStop / dispatchDone coordinate orderly shutdown of
	// the dispatcher goroutine. Stop is closed by Shutdown after
	// readpumpStop; Done is closed by the dispatcher on exit.
	dispatchStop chan struct{}
	dispatchDone chan struct{}

	// shutdownOnce guards Shutdown's idempotency. The first call
	// closes eventQueue; subsequent calls are no-ops (close-on-
	// closed-channel panic guard).
	shutdownOnce sync.Once

	// shuttingDown marks the AS as past its lifecycle end. Shutdown
	// closes eventQueue, and the readpump is the only writer to it —
	// so no readpump may start once the queue is closed. A respawn
	// that is still in flight when Shutdown lands rolls back
	// instead of installing a bridge nobody reads.
	shuttingDown bool

	// currentPromptOverrideUserMsgID is the readpump's UserMsgID
	// override for the in-flight prompt. See WithReplyTo.
	currentPromptOverrideUserMsgID string

	// promptErr is the failure the in-flight prompt's result
	// reported. It rides on the prompt when the prompt ends, so the
	// layer that settles the message knows what the upstream said —
	// a 429 from the API is a fact, not a line of prose.
	promptErr error

	// Stall detection state (guarded by asMu). See stall.go.
	//
	// stallPromptID names the prompt the current stall episode
	// belongs to; a different prompt means a new episode, and the
	// "already told the user" flag does not carry over.
	stallPromptID string
	// stallReported records that the user was already told about
	// this stall. One notice per episode.
	stallReported bool
	// stallProbeFailed records that the last probe got no answer.
	// A successful probe clears it.
	stallProbeFailed bool
	// stallLastProbeAt is when the last probe was issued.
	stallLastProbeAt time.Time
	// stallSilentSince is how long the in-flight prompt had been
	// silent when the last probe was issued.
	stallSilentSince time.Duration

	// stallSilence is how long the in-flight prompt may go without
	// an event before the monitor probes the bridge. Zero means the
	// production threshold.
	stallSilence time.Duration
	// stallProbeTimeout bounds one probe round-trip. Zero means the
	// production deadline.
	stallProbeTimeout time.Duration
	// stallCheckInterval is how often the monitor looks at the
	// progress clock. Zero means the production period.
	stallCheckInterval time.Duration

	// stallStop / stallDone coordinate the stall monitor goroutine.
	// Stop is closed by Shutdown; Done is closed by the monitor on
	// exit.
	stallStop chan struct{}
	stallDone chan struct{}
}

// sendBlocksOpts is the variadic-arguments receiver for
// AgentSession.SendBlocks.
type sendBlocksOpts struct {
	replyTo string
}

// WithReplyTo makes the readpump stamp messageID as UserMsgID on
// every AgentEvent emitted in response to the next SendBlocks call,
// instead of currentPrompt.LastMessageID. Used by /review so the
// main agent's response to the injected review findings anchors to
// the /review slash command and folds into its placeholder card.
func WithReplyTo(messageID string) SendBlocksOption {
	return func(o *sendBlocksOpts) { o.replyTo = messageID }
}

// SendBlocksOption is the variadic-arguments type for
// AgentSession.SendBlocks.
type SendBlocksOption func(*sendBlocksOpts)

// replyToOverride returns the current override (empty == no
// override; use prompt.LastMessageID).
func (as *AgentSession) replyToOverride() string {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	return as.currentPromptOverrideUserMsgID
}

// replyToOverrideLocked returns the current override. Caller MUST
// hold asMu.
func (as *AgentSession) replyToOverrideLocked() string {
	return as.currentPromptOverrideUserMsgID
}

// clearReplyToOverride resets the override. Called from Submit
// (next user message enters InputBuffer) and endPrompt (current
// prompt settled); the hint must not survive either transition.
func (as *AgentSession) clearReplyToOverride() {
	as.asMu.Lock()
	as.currentPromptOverrideUserMsgID = ""
	as.asMu.Unlock()
}

// newAgentSessionRuntime is the SOLE place that allocates an
// AgentSession's runtime-only fields — the ones that have no
// meaningful "zero value" and MUST be valid before Spawn /
// Activate / the readpump can touch them (channels, atomics,
// contexts, the initial lifecycle state). Both NewAgentSession
// (fresh, in-memory) and FromAgentSessionEntry (restored from
// disk) call this FIRST and then only overlay the fields that are
// specific to their construction path (identity + persisted
// state).
//
// T-alive (2026-08-07) postmortem: eventQueue used to be
// allocated inline in NewAgentSession only. FromAgentSessionEntry
// was written independently and forgot it, leaving every
// post-restart AgentSession with a nil eventQueue — the readpump's
// first `as.eventQueue <- EnrichedEvent{}` then blocked forever
// (send on nil channel), which backed up the bridge's own event
// channel and made a perfectly healthy `claude` child process look
// hung from the outside (SendBlocks succeeded, zero events ever
// surfaced).
//
// This was the SECOND time a runtime field silently diverged
// between the two constructors (isReady missed FromAgentSessionEntry
// first). Recurring pattern: two
// independent struct literals for "the same kind of thing" always
// drift as fields get added. The fix is structural, not another
// diff pass — every future runtime field goes here ONCE, and both
// callers get it automatically. Do NOT construct `&AgentSession{}`
// anywhere else in this package; route through this function.
func newAgentSessionRuntime(id, chatSessionID, agentName, cwd string, opts []AgentSessionOption) *AgentSession {
	var o agentSessionOptions
	for _, opt := range opts {
		opt(&o)
	}
	queueCap := eventQueueCapacity
	if o.eventQueueCapacity > 0 {
		queueCap = o.eventQueueCapacity
	}
	as := &AgentSession{
		ID:            id,
		ChatSessionID: chatSessionID,
		Agent:         agentName,
		Cwd:           cwd,
		stat:          StatusDetached,
		eventQueue:    make(chan EnrichedEvent, queueCap),
		EventBus:      services.NewEventBus[EnrichedEvent](),
	}
	as.pid = 0
	// Not yet activated; flips false on first Submit success (or,
	// for restored ASes, re-armed defensively — see
	// FromAgentSessionEntry / Spawn).
	as.isReady.Store(true)
	// Pre-install a usable opCtx (Background-derived, no cancel —
	// a "do-nothing" ctx). The first Activate(parent) call from the
	// runtime replaces it; in the meantime OpContext() returns this
	// so callers that read it before activation don't observe a
	// nil ctx (the pi bridge calls ctx.Deadline() on entry, so a
	// nil ctx here previously panicked the whole daemon on the
	// first message after a restart).
	as.opCtx = context.Background()
	return as
}

// NewAgentSession creates a new AgentSession in memory. The pool
// caller is responsible for adding it to the ChatSession's pool and
// persisting via registry.AgentSessionFile.
//
// opts lets test/edge-case code override fields that the production
// default would otherwise pin. Currently only the eventQueue
// capacity is exposed (via WithEventQueueCapacity); production
// callers should not pass any options.
func NewAgentSession(id, chatSessionID, agent, cwd string, args []string, opts ...AgentSessionOption) *AgentSession {
	as := newAgentSessionRuntime(id, chatSessionID, agent, cwd, opts)
	as.args = append([]string(nil), args...)
	as.createdAt = time.Now()
	as.lastRunAt = time.Now()
	return as
}

// AgentSessionOption overrides a default field at construction
// time. Used by tests that need a different eventQueue cap (or
// future fields) without mutating shared package state.
type AgentSessionOption func(*agentSessionOptions)

type agentSessionOptions struct {
	// eventQueueCapacity, if > 0, overrides the package default
	// for this AgentSession's eventQueue. The queue is created
	// in newAgentSessionRuntime; passing 0 (or not setting it)
	// uses eventQueueCapacity (the const default).
	eventQueueCapacity int
}

// WithEventQueueCapacity returns an option that sets the
// AgentSession's eventQueue capacity to n. Use this in tests
// to exercise the buffer-cap backpressure path with a small
// queue; production code should not override the default
// (see eventQueueCapacity doc for the worst-case-AS-backlog
// rationale).
func WithEventQueueCapacity(n int) AgentSessionOption {
	return func(o *agentSessionOptions) {
		o.eventQueueCapacity = n
	}
}

// FromAgentSessionEntry reconstructs an AgentSession from persisted
// data. Process is not running on restart — the in-memory handle
// is lost (we don't persist it), so we mark anything persisted as
// StatusRunning as StatusDetached to force a re-spawn on next
// LookupSelectedAgentSession. This prevents the "spawned but
// handle=nil" silent-drop bug where SendBlocks returns
// ErrNotRunning and the default FlushHook ignores it.
//
// Every runtime-only field (eventQueue, isReady, opCtx, pid, stat
// default) comes from newAgentSessionRuntime — see its doc comment
// for why that indirection exists. Only identity + persisted state
// is set here.
func FromAgentSessionEntry(e *registry.AgentSessionEntry) *AgentSession {
	if e == nil {
		return nil
	}
	as := newAgentSessionRuntime(e.ID, e.ChatSessionID, e.Agent, e.Cwd, nil)
	as.args = append([]string(nil), e.Args...)
	as.createdAt = e.CreatedAt
	as.lastRunAt = e.LastRunAt
	as.sessionID = e.SessionID
	as.model = e.Model
	// commit fix-6: any persisted "running" agent is actually dead
	// after daemon restart (the process handle is in-memory only).
	// Demote to Detached so the next LookupSelectedAgentSession will
	// re-spawn. Persisted PID is also stale (newAgentSessionRuntime
	// already zeroed it).
	status := e.Status
	if status == StatusRunning {
		status = StatusDetached
	}
	as.stat = status
	if e.ExitCode != nil {
		as.exitCode = e.ExitCode
	}
	return as
}

// PID returns the current OS process ID (0 if not running).
func (as *AgentSession) PID() int {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	return as.pid
}

// Status returns the current lifecycle state.
func (as *AgentSession) Status() Status {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	return as.stat
}

// NewPromptID (F-53) returns a unique Prompt ID of the form
// `<as.ID>-p<seq>` (e.g. `as_3-p7`). The sequence is monotonic per
// AgentSession (starts at 1; never reused within the daemon's
// lifetime — restored ASes from disk start fresh at 1 again, which
// is acceptable because the ID is only used for log / diagnostics
// correlation, not as a durable key).
//
// Concurrency: safe to call concurrently — backed by an atomic
// counter. The returned ID is reserved at the moment of the call,
// so a subsequent failure to install the Prompt (e.g. SendBlocks
// error) will leave a gap in the sequence. That's intentional —
// the counter tracks "IDs handed out", not "Prompts that
// succeeded".
func (as *AgentSession) NewPromptID() string {
	n := as.promptCounter.Add(1)
	return fmt.Sprintf("%s-p%d", as.ID, n)
}

// CurrentPrompt (F-53) returns the in-flight Prompt for this AS, or
// nil if no Prompt is currently active. Reads happen under
// `ChatSession.mu` (the field is written from
// `defaultPromptHookLocked` and `endPrompt`); callers that already
// hold `cs.mu` may call this directly. Callers that do NOT hold
// `cs.mu` should use `ChatSession.GetCurrentPrompt(as)` instead
// (planned — Phase 0 mostly reads it from inside the locked
// regions of `defaultPromptHookLocked` and `runReadPump`).
//
// CS-AS 边界重构 Phase 1: the field is owned by AgentSession.
// Reads/writes are protected by asMu (used directly inside
// Submit, readpumpLoop, endPrompt). External callers should
// prefer the higher-level API: Submit, IsReady, Events.
func (as *AgentSession) CurrentPrompt() *Prompt {
	// MUST take asMu: Submit installs currentPrompt under
	// asMu.Lock and endPrompt clears it there too, both from other
	// goroutines. Reading the field bare is a data race (caught by
	// TestSubmit_AnchorWriteIsRaceFree under -race).
	//
	// No caller holds asMu when calling this — it is a public
	// accessor used from CS-side code and tests; the internal
	// readpump/endPrompt paths touch as.currentPrompt directly
	// while already holding the lock.
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	return as.currentPrompt
}

// --- per-AS operation context (Background / Activate) -------------

// OpContext returns the per-AgentSession context the bridge layer
// should use as the parent of its per-call callCtx. Lives for the
// duration of one "this AS is active" window — installed by
// Activate(parent) when the runtime promotes this AS to the active
// role, cancelled by Background() when the runtime demotes it (e.g.
// /use switching to a different agent).
//
// Callers MUST NOT cancel the returned ctx — that is the AgentSession's
// responsibility (Background). External code that wants per-turn
// cancellation observes the ctx's Done() channel or derives a child
// with its own deadline; do not reach into the cancel func, which
// is not exposed.
//
// Safe to call concurrently; the underlying context is replaced
// atomically under asMu.
func (as *AgentSession) OpContext() context.Context {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	// Never hand back a nil ctx. Both constructors pre-install one,
	// but callers pass this value straight into bridge code that
	// dereferences it (the pi bridge calls ctx.Deadline() on entry),
	// so a future constructor that forgets would take the daemon down
	// rather than fail locally. Defence in depth for a crash that
	// already happened once.
	if as.opCtx == nil {
		return context.Background()
	}
	return as.opCtx
}

// Background (CS-AS 边界重构 Phase 1) is a no-op.
//
// Phase 0 semantics: cancelled the current opCtx, which caused any
// bridge callCtx derived from opCtx to wake up with ctx.Canceled.
// This was used to "interrupt" an in-flight SendBlocks when /use
// switched active AS.
//
// Phase 1 semantics: /use does NOT cancel the in-flight prompt.
// The old AS continues to run in the background; its readpump
// keeps draining events into eventQueue; ChatSession can resume
// reading from the same channel on re-/use. The Prompt keeps
// running until EventAgentDone/Error/!ok ends it via `endPrompt`.
//
// Reserved as a method (rather than deleted) so callers that
// invoke it don't break at compile time, but the operation is
// intentionally a no-op. Real cancellation happens via Shutdown()
// (whole-AS lifecycle end) or via the underlying handle.Close().
func (as *AgentSession) Background() {
	// no-op: see comment above.
}

// Shutdown (multi-as Phase 1) is the orderly AS lifecycle end. It:
//
//  1. Cancels opCtx (cascades to any bridge callCtx derived from
//     it; an in-flight SendBlocks waiting on a hung prompt RPC
//     wakes up with ctx.Canceled).
//  2. Signals the readpump goroutine to exit via readpumpStop,
//     then waits on readpumpDone.
//  3. Closes the eventQueue channel so the dispatcher sees `!ok`.
//  4. Signals the dispatcher goroutine to exit via dispatchStop,
//     then waits on dispatchDone (so it can publish remaining
//     events onto EventBus before closing it).
//  5. Closes the EventBus so subscribers see Publish as a no-op.
//
// Called by /close, ChatSession shutdown, and AS reaping. NOT
// called by /use (which only changes `cs.selectedAS` — see
// Background).
//
// Distinct from `as.handle.Close()` (which only closes the bridge
// transport; the wrapper-level AS still has readpump + eventQueue
// running until Shutdown is called).
//
// Idempotent: subsequent calls are no-ops (readpumpDone is closed
// once and stays closed).
func (as *AgentSession) Shutdown() {
	as.asMu.Lock()
	// Step 0: mark the AS as past its lifecycle end. A respawn that
	// is in flight right now must not install a bridge whose events
	// nobody reads — eventQueue is about to close, and the readpump
	// is its only writer.
	as.shuttingDown = true
	// Step 1: cancel opCtx
	if as.opCancel != nil {
		as.opCancel()
		as.opCancel = nil
	}
	// Step 2: snapshot readpumpStop / readpumpDone under lock
	stop := as.readpumpStop
	done := as.readpumpDone
	// The stall monitor stops with the readpump. It is a writer of
	// eventQueue (it publishes the stall notice), so it has to be
	// fully stopped before the queue closes below.
	stallStop := as.stallStop
	stallDone := as.stallDone
	// Closing the stop chan wakes the readpump select. The
	// check-and-close runs under asMu so a concurrent Close() (a
	// user /close, or the daemon's idle-CLI reaper) cannot close
	// the same channel twice — that panics.
	if stop != nil {
		select {
		case <-stop:
			// already closed
		default:
			close(stop)
		}
	}
	if stallStop != nil {
		select {
		case <-stallStop:
			// already closed
		default:
			close(stallStop)
		}
	}
	as.asMu.Unlock()

	// Wait for readpump to drain remaining work and exit.
	if done != nil {
		<-done
	}

	// Wait for the stall monitor to exit. A probe in flight is cut
	// short by the opCtx cancellation above, so this wait is short.
	if stallDone != nil {
		<-stallDone
	}

	// Step 3: close eventQueue. Safe to do here because readpump
	// and the stall monitor have exited and won't push more. After
	// this, the dispatcher's `for ev := range eventQueue` returns
	// `!ok` and exits.
	//
	// Note: we close but do NOT nil-out eventQueue. Callers that
	// captured a reference to the channel before Shutdown
	// must still see the closed channel — nil-ing would lose
	// that reference and reads would block forever.
	//
	// Idempotent via sync.Once: double-Shutdown is safe.
	as.shutdownOnce.Do(func() {
		as.asMu.Lock()
		if as.eventQueue != nil {
			close(as.eventQueue)
		}
		as.asMu.Unlock()
	})

	// Step 4: signal dispatcher to stop and wait for it to drain
	// remaining events onto EventBus. dispatcher is lazily started
	// by ensureDispatcher(); on never-published ASes dispatchStop
	// /dispatchDone are nil and we skip the close + wait.
	as.asMu.RLock()
	dStop := as.dispatchStop
	dDone := as.dispatchDone
	as.asMu.RUnlock()
	if dStop != nil {
		select {
		case <-dStop:
			// already closed
		default:
			close(dStop)
		}
	}
	if dDone != nil {
		<-dDone
	}

	// Step 5: close the EventBus so any future Subscribe/Publish
	// calls become no-ops. Existing subscribers that captured the
	// bus before Shutdown retain their unsubscribe funcs (they
	// remain valid even after Close; Close just sets the closed
	// flag).
	if as.EventBus != nil {
		as.EventBus.Close()
	}
}

// IsActivated reports whether Activate has installed a live per-AS
// ctx (i.e. one derived from the ChatSession, with a working cancel).
// A pre-installed Background ctx from either constructor does NOT
// count — it has no cancel, so Background() would be a silent no-op.
//
// Used by ChatSession.selectAgentSessionLocked to make activation
// idempotent: re-activating on every lookup would cancel the
// in-flight turn.
func (as *AgentSession) IsActivated() bool {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	return as.opCancel != nil
}

// Activate installs a fresh per-AS opCtx derived from parent.
// Cancels the previous opCtx first (defensive — should already
// be Background'd by the caller; redundant cancel is a no-op).
// After Activate returns, OpContext() yields the new ctx; the
// old one is dead.
//
// The ONLY caller is ChatSession.selectAgentSessionLocked, which runs on
// every change of active AgentSession. Do not call it from handlers:
// scattering activation is what left non-/use chats with an
// unactivated AS (nil opCtx -> daemon panic on the first message
// after a restart, and a Background() that silently did nothing).
//
// parent comes from ChatSession.Context(); cancelling cs.ctx (via
// cs.ResetContext) cascades through every AS active on that chat,
// providing a clean shutdown path.
func (as *AgentSession) Activate(parent context.Context) {
	as.asMu.Lock()
	// Phase 1: idempotent. Repeated calls (e.g. /use re-promoting
	// the same AS) are no-ops — the first Activate installs opCtx
	// for the AS's whole lifetime. Re-Activate would cancel an
	// in-flight SendBlocks, which is no longer desired (see
	// Background's new no-op semantics).
	if as.opCancel != nil {
		as.asMu.Unlock()
		return
	}
	as.opCtx, as.opCancel = context.WithCancel(parent)
	as.asMu.Unlock()

	// Readpump is started by Spawn (after handle is set), not by
	// Activate. This avoids leaking a polling goroutine on tests
	// that call Activate but never Spawn.
}

// Args returns a defensive copy of the spawn arguments. as.args is
// immutable post-construction today, but Args takes asMu.RLock to
// keep the lock discipline consistent with other readers (e.g.
// SessionID, Model) — protects against any future SetArgs-style
// mutation racing a respawn-time read.
func (as *AgentSession) Args() []string {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	out := make([]string, len(as.args))
	copy(out, as.args)
	return out
}

// CreatedAt returns when this AgentSession was first created.
func (as *AgentSession) CreatedAt() time.Time {
	return as.createdAt
}

// LastRunAt returns when this AgentSession was last touched
// (status change / spawn).
func (as *AgentSession) LastRunAt() time.Time {
	return as.lastRunAt
}

// LastEventAt returns when the last bridge event arrived on this
// AgentSession. Zero until the first event lands after the last
// spawn. The idle-CLI reaper reads it to decide whether a live CLI
// has gone silent for too long.
func (as *AgentSession) LastEventAt() time.Time {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	return as.lastEventAt
}

// noteEvent records the arrival of a bridge event. The readpump is
// the only writer.
//
// The in-flight prompt's progress clock is refreshed in the same
// critical section: the clock belongs to the turn, not to the
// session, so an event that arrives with no prompt installed leaves
// it alone — a stray notice must not make a wedged turn look alive.
func (as *AgentSession) noteEvent() {
	as.asMu.Lock()
	as.lastEventAt = time.Now()
	if p := as.currentPrompt; p != nil {
		p.LastProgressAt = as.lastEventAt
	}
	as.asMu.Unlock()
}

// ExitCode returns the exit code (nil if not exited).
func (as *AgentSession) ExitCode() *int {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	if as.exitCode == nil {
		return nil
	}
	v := *as.exitCode
	return &v
}

// SessionID returns the agent's own session id (e.g. Claude Code's
// `system/init.session_id`) captured on the last run. Empty when
// the agent has no resume semantics or has not yet emitted its
// init event.
// SetPersist wires the registry callback used to flush state
// transitions. Wired by the chat layer at attach time; nil (no
// persistence or pre-attachment) means the lifecycle setters below
// silently skip the write.
func (as *AgentSession) SetPersist(persist func(*registry.AgentSessionEntry) error) {
	as.asMu.Lock()
	defer as.asMu.Unlock()
	as.persist = persist
}

// SetSpawner wires the bridge-spawning primitive the chat
// layer owns. Required for Submit's Keepalive backstop to
// rebuild the bridge after the bridge self-reports dead.
// nil means the chat layer hasn't attached this AS yet (or
// it's a test fake); in that case Submit's recovery path
// returns an error and the caller surfaces it.
func (as *AgentSession) SetSpawner(s Spawner) {
	as.asMu.Lock()
	defer as.asMu.Unlock()
	as.spawner = s
}

func (as *AgentSession) SessionID() string {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	return as.sessionID
}

// SetSessionID records the agent's own session id. Called by the
// runtime's EventHandler when it receives an EventAgentReady with a
// non-empty SessionID. Safe to call concurrently with Spawn /
// SetRunning / SetExited.
func (as *AgentSession) SetSessionID(id string) {
	as.asMu.Lock()
	defer as.asMu.Unlock()
	as.sessionID = id
}

// --- F-45: model metadata API ------------------------------------

// SetModel records the agent's selected model (e.g. Claude Code:
// system/init.model). Idempotent: an empty incoming value does NOT
// overwrite a previously-captured model — bridges may re-emit
// EventAgentReady after a child restart with a blank Model and we don't
// want to wipe the prior capture. Called by the runtime's
// EventHandler closure on EventAgentReady.
//
// Safe to call concurrently with Model() and other lifecycle
// methods.
func (as *AgentSession) SetModel(m string) {
	if m == "" {
		return
	}
	as.asMu.Lock()
	defer as.asMu.Unlock()
	as.model = m
}

// Model returns the captured model name. Empty before the first
// EventAgentReady lands or when the bridge does not report one.
func (as *AgentSession) Model() string {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	return as.model
}

// PersistIfDirty is currently a no-op pass-through (every prior
// caller relied on cumulativeDirty, which is gone with the
// cross-turn usage aggregation). Kept as the single entry point so
// future per-AgentSession dirty state (e.g. status /
// sessionID changes) can hook in without changing call sites.
//
// persist is the registry callback (typically
// Manager.PersistAgentSession). Returns nil when persist is nil.
func (as *AgentSession) PersistIfDirty(persist func(*registry.AgentSessionEntry) error) error {
	if persist == nil {
		return nil
	}
	return persist(as.Entry())
}

// SetRunning marks the AgentSession as running with the given PID.
// Bumps LastRunAt and re-arms the idleness clock.
func (as *AgentSession) SetRunning(pid int) {
	as.asMu.Lock()
	defer as.asMu.Unlock()
	as.pid = pid
	as.stat = StatusRunning
	as.lastRunAt = time.Now()
	as.lastEventAt = as.lastRunAt
	as.exitCode = nil
}

// SetDetached marks the AgentSession as detached (process alive but
// nightme no longer holds it; e.g. after daemon SIGTERM without
// --cleanup). PID is preserved.
func (as *AgentSession) SetDetached() {
	as.asMu.Lock()
	defer as.asMu.Unlock()
	as.stat = StatusDetached
	as.lastRunAt = time.Now()
}

// SetExited marks the AgentSession as exited with the given exit
// code. PID is cleared.
func (as *AgentSession) SetExited(code int) {
	as.asMu.Lock()
	as.pid = 0
	as.stat = StatusExited
	as.lastRunAt = time.Now()
	as.exitCode = &code
	persist := as.persist
	as.asMu.Unlock()

	// Best-effort persistence. Failures fall through — the next
	// status transition will retry.
	if persist != nil {
		if err := persist(as.Entry()); err != nil {
			slog.Warn("agentsession: persist after SetExited failed; JSON may be stale",
				"as_id", as.ID, "err", err)
		}
	}
}

// Entry returns a snapshot of this AgentSession as a registry entry
// (for persistence). All snapshots taken under one asMu RLock so
// the persisted fields are internally consistent at one point in
// time.
func (as *AgentSession) Entry() *registry.AgentSessionEntry {
	as.asMu.RLock()
	stat := as.stat
	lastRun := as.lastRunAt
	resume := as.sessionID
	model := as.model
	var ec *int
	if as.exitCode != nil {
		v := *as.exitCode
		ec = &v
	}
	as.asMu.RUnlock()

	return &registry.AgentSessionEntry{
		ID:            as.ID,
		ChatSessionID: as.ChatSessionID,
		Agent:         as.Agent,
		Cwd:           as.Cwd,
		PID:           as.PID(),
		Status:        stat,
		Args:          as.Args(),
		SessionID:     resume,
		CreatedAt:     as.createdAt,
		LastRunAt:     lastRun,
		ExitCode:      ec,
		Model:         model,
	}
}

// ErrInjectionDuringTurn is returned by SendBlocks(WithReplyTo)
// when a real user turn is mid-flight (currentPrompt set, isReady
// false). The injection would otherwise stamp the user turn's
// trailing events with the override UserMsgID and fold them into
// the wrong card. Callers should drop the injection (the main
// agent will see the prior turn settle before the next user
// message arrives).
//
// The concrete error is an *InjectionRefused, which unwraps to this
// sentinel: callers that only care that the injection was refused
// keep matching on it, while callers that surface a reason to the
// user read it off the refusal.
var ErrInjectionDuringTurn = errors.New("agentsession: SendBlocks(WithReplyTo) refused: user turn in flight")

// InjectionRefused is the error SendBlocks(WithReplyTo) returns when
// it refuses an injection because a user turn is in flight.
//
// Reason says what the user can do about it — a turn that is merely
// busy is worth waiting out, a turn that has stopped making progress
// is worth ending.
type InjectionRefused struct {
	// Reason is the user-facing sentence explaining the refusal.
	Reason string

	// Stalled reports that the in-flight turn had stopped making
	// progress and the bridge had stopped answering the probe.
	// A stalled turn is one /stop or /close can end; a busy one is
	// not.
	Stalled bool
}

func (e *InjectionRefused) Error() string {
	return "agentsession: SendBlocks(WithReplyTo) refused: " + e.Reason
}

// Unwrap keeps errors.Is(err, ErrInjectionDuringTurn) true.
func (e *InjectionRefused) Unwrap() error { return ErrInjectionDuringTurn }

// ErrNotRunning is returned by SendBlocks/Close when called
// before Spawn() succeeds.
var ErrNotRunning = errors.New("chatsession: AgentSession not running (Spawn not called or failed)")

// ErrAgentNotFound is returned by pool-lookup helpers when the
// (agent, cwd) key has no AgentSession. Re-exported from chatsession
// as chatsession.ErrAgentNotFound for back-compat.
var ErrAgentNotFound = errors.New("agentsession: agent not in pool")

// Spawn materializes the bridge-level child process via the given
// Spawner. On success, the AgentSession transitions from
// Detached → Running and PID is set. Spawn is idempotent: a second
// call on an already-running session is a no-op (returns nil).
//
// If a previous spawn left status=Exited (e.g., the child died),
// Spawn acts as Respawn: a fresh child is forked, but the
// AgentSession.ID is preserved (pool identity continuity).
func (as *AgentSession) Spawn(ctx context.Context, spawner Spawner) error {
	if spawner == nil {
		return ErrSpawnerNotSet
	}

	as.asMu.Lock()
	alreadyRunning := as.handle != nil && as.stat == StatusRunning
	if alreadyRunning {
		as.asMu.Unlock()
		return nil
	}
	// Copy out the fields we need under lock; spawner.Spawn may
	// take seconds (fork+exec+handshake RPC), and we don't want to
	// hold asMu across it — EventHandler / readPump / footer
	// renderers would block.
	resume := as.sessionID
	args := append([]string(nil), as.args...)
	// F-61: explicit user-driven spawn overrides any prior /close
	// intent. Without this, after /close the next user message
	// would still see closedByUser=true and... actually respawn's
	// internal rollback handles the race. But clearing here makes
	// the intent explicit: user said "spawn" so spawn we will.
	as.closedByUser = false
	_ = as.pid // respawn will read it under its own RLock
	as.asMu.Unlock()

	// Reap + spawn are owned by respawn (single source of truth);
	// Spawn just delegates. respawn will reap oldPID before launching
	// the new child.
	return as.respawn(ctx, spawner, args, resume)
}

// respawn is the single source of truth for "fork a fresh child and
// wire it into this AgentSession". Both Spawn (cold start / crash
// recovery) and AgentSession.New's PTY fallback (ErrRestartRequired)
// route through here, so reap + spawn + state-update + readpump-start
// live in exactly one place.
//
// Preconditions / contract:
//   - Caller must NOT hold as.asMu (this function takes and releases it).
//   - Caller is responsible for closing any previous handle BEFORE
//     calling. respawn does NOT close the old handle — it only
//     reaps the orphan PID as defense-in-depth (in case Close failed
//     or the runtime crashed and left a child behind).
//   - respawn does NOT touch as.sessionID. The caller decides
//     whether to clear it (New's fallback does; Spawn preserves it
//     so a future Spawn with cfg.SessionID can resume).
//
// On failure respawn marks the session Exited with exitCode=-1 so
// the next caller sees a consistent state instead of a stale
// closed handle left dangling.
func (as *AgentSession) respawn(
	ctx context.Context,
	spawner Spawner,
	args []string,
	sessionID string,
) error {
	// Snapshot the orphan PID + previous stat under lock (no writer in
	// flight yet). prevStat drives the failure-path semantics: only
	// demote Running → Exited; preserve Detached (never ran) and
	// Exited (already exited) so callers can distinguish them.
	as.asMu.RLock()
	oldPID := as.pid
	prevStat := as.stat
	as.asMu.RUnlock()

	// Reap any orphan child from a previous (crashed) runtime before
	// launching. Even when the caller has already Close()'d the
	// previous handle, this catches the case where Close silently
	// failed or the runtime died leaving a child behind.
	if err := reapOrphan(oldPID); err != nil {
		return fmt.Errorf("chatsession: reap orphan pid %d: %w", oldPID, err)
	}

	// Fork+exec+handshake may take seconds; don't hold asMu across it
	// — EventHandler / readPump / footer renderers would block.
	handle, err := spawner.Spawn(ctx, as.Agent, as.Cwd, args, sessionID)
	if err != nil {
		as.asMu.Lock()
		as.handle = nil
		as.pid = 0
		// Only demote Running → Exited. A fresh AS (Detached) that
		// fails to spawn should stay Detached — the test
		// TestAgentSession_SpawnFailureLeavesDetached pins this so
		// callers can tell "we tried and failed" (Running → Exited)
		// apart from "we never even tried successfully" (Detached).
		if prevStat == StatusRunning {
			as.stat = StatusExited
			code := -1
			as.exitCode = &code
		}
		as.lastRunAt = time.Now()
		as.asMu.Unlock()

		// (2026-09-13) Surface the resume-rejection error to the
		// dispatcher instead of silently masking it. The previous
		// "clear sessionID + let the next Spawn be fresh" behavior
		// (added by fix-stop 2026-08-15) hid the original cause:
		// the user's stored sessionId (e.g. session-26c4ff1a-...)
		// was replaced by a fresh d5de9b4e, and the user never
		// knew the original session existed but was rejected.
		//
		// New contract: when session.create returns a different
		// id, the error propagates with the requested id AND the
		// returned id in the message, and the saved sessionId
		// stays unchanged in agent_sessions.json. The dispatcher
		// (and the chat card) render the error. The user can:
		//   - manually inspect /Users/.../agent_sessions.json
		//   - send /new to explicitly start a fresh session
		//     (handled by the dispatcher's own reset path)
		//   - send the same prompt again after the dsh instance
		//     has been restored to a state where the saved id
		//     is recognized (e.g. workspace.create reused the
		//     same cwd row)
		//
		// We do NOT auto-clear and we do NOT auto-retry with a
		// fresh session. The original failure is loud; the user
		// decides how to recover.
		return fmt.Errorf("chatsession: respawn %s at %s: %w", as.Agent, as.Cwd, err)
	}

	as.asMu.Lock()
	as.handle = handle
	as.pid = handle.PID()
	as.stat = StatusRunning
	as.lastRunAt = time.Now()
	as.lastEventAt = as.lastRunAt
	as.exitCode = nil
	// F-61: race-detect against Close() during the spawn. fork+
	// exec+handshake is multi-second; Close() can flip
	// closedByUser=true between our snapshot and here. If so,
	// roll back: close the freshly-spawned bridge, mark Exited.
	//
	// A Shutdown during the same window rolls back for the same
	// reason: its eventQueue is closed, so the replacement bridge
	// would have no reader.
	if as.closedByUser || as.shuttingDown {
		h := as.handle
		as.handle = nil
		as.pid = 0
		as.stat = StatusExited
		code := -1
		as.exitCode = &code
		as.lastRunAt = time.Now()
		as.asMu.Unlock()
		if h != nil {
			_ = h.Close()
		}
		if persist := as.persist; persist != nil {
			if err := persist(as.Entry()); err != nil {
				slog.Warn("agentsession: persist after rollback respawn failed",
					"as_id", as.ID, "err", err)
			}
		}
		return nil
	}
	persist := as.persist
	as.asMu.Unlock()

	// F-61: persist on success so agent_sessions.json reflects
	// the new PID/status immediately (otherwise the previous
	// SetExited writeback sits on disk until the next transition).
	if persist != nil {
		if err := persist(as.Entry()); err != nil {
			slog.Warn("agentsession: persist after respawn success failed; JSON may be stale",
				"as_id", as.ID, "err", err)
		}
	}

	// T-alive (2026-08-07): restore isReady on every Spawn. The
	// disk-restore path (FromAgentSessionEntry) constructs the
	// AgentSession literal-style and never initializes isReady,
	// leaving the atomic.Bool zero value of false. Without this
	// reset, TryFlush SKIPs on every restored chat (reason=
	// as_not_ready) → Submit is never called → the bridge's
	// stdin is never written → claude never sees the prompt.
	// The previous turn's isReady=false (set after a successful
	// Submit) would normally be cleared by endPrompt, but if the
	// prompt never completes (e.g. bridge hangs) the flag stays
	// false; the next Spawn is the right place to re-arm it
	// because "we just transitioned back to Running, ready for
	// the next turn".
	as.isReady.Store(true)

	// Start readpump after handle is set. startReadPump is idempotent
	// (subsequent Spawns / re-activations are no-ops). This is the
	// canonical readpump start point, decoupled from Activate so
	// tests that Activate without Spawn don't leak a polling
	// goroutine.
	//
	// The replacement bridge gets a readpump of its own: the
	// readpump of the bridge it replaces freed the slot when it
	// saw that bridge's events channel close.
	as.startReadPump()
	return nil
}

// Handle returns the bridge-level agent.Agent (nil if not yet
// spawned). Exposed for callers that need direct access (e.g., the
// Handle returns the bridge-level live handle (nil if not yet
// spawned). Production code uses the typed methods on *Agent
// (PID/Events/Send*/Close). Tests that need bridge-specific state
// use Handle().Driver() and type-assert to the bridge's driver
// type.
func (as *AgentSession) Handle() *agent.Agent {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	return as.handle
}

// Events (multi-as Phase 1) returns the per-AS enriched event channel
// for ChatSession. Reads from this channel receive EnrichedEvent
// values (KindAgentEvent / KindPromptEnded / KindLifecycle) instead
// of raw bridge events, with Prompt anchoring already applied.
//
// Implementation: events flow through `as.eventQueue` (filled by the
// read pump, drained by the dispatcher which publishes onto
// `as.EventBus`). `as.Events()` returns `eventQueue` directly so
// callers that read it observe events as soon as the read pump
// pushes them — before the dispatcher publishes them onto the bus.
//
// Subscribers that prefer the bus interface should use
// `as.EventBus.Subscribe(...)` directly. ChatSession's PumpEvents
// keeps using `as.Events()` until S2 replaces it with a bus-based
// subscription on attach.
//
// The returned channel is closed by Shutdown after the readpump
// goroutine exits. Returns nil before the AgentSession is fully
// constructed (defensive — should not happen in production).
func (as *AgentSession) Events() <-chan EnrichedEvent {
	as.asMu.RLock()
	eq := as.eventQueue
	as.asMu.RUnlock()
	return eq
}

// IsReady (CS-AS 边界重构 Phase 1) reports whether the AS can
// accept a new Submit. True when no Prompt is currently in flight
// (currentPrompt == nil). The flag flips false on Submit and true
// again at endPrompt (Spawn also re-arms it).
//
// IsReady does NOT directly track process-alive status — it
// reflects the prompt lifecycle, not the bridge process. If the
// bridge dies between Submit and endPrompt, IsReady stays false
// until the readpump observes the closed events channel and calls
// endPrompt; callers in that small window may observe IsReady=false
// alongside a dead process. ChatSession.TryFlush polls this before
// calling Submit. Atomic load — safe to call concurrently with
// Submit / endPrompt.
func (as *AgentSession) IsReady() bool {
	return as.isReady.Load()
}

// Submit (CS-AS 边界重构 Phase 1) hands a candidate Prompt to the
// bridge. The CS side builds the Prompt (MessageIDs, Blocks) and
// passes it here; AS owns the rest of the lifecycle (ID
// assignment, ack timestamp, currentPrompt install, isReady flip).
//
// Returns:
//   - ErrNotRunning if Spawn has not been called (handle is nil).
//   - The bridge's SendBlocks error (e.g. ctx.Canceled, network
//     failure). On error the commit is rolled back (currentPrompt
//     cleared, isReady flipped back to true) so the queue's
//     Retry/Rewind path on the next TryFlush sees a clean AS.
//
// On success: currentPrompt is set, isReady is false, the readpump
// will start bridging events for this Prompt's lifetime.
//
// Concurrency: asMu briefly during commit, but SendBlocks runs
// outside the lock (it can block on a hung prompt RPC). Two
// concurrent Submits are serialized by the bridge's turnMu
// (pi) or single-threaded access (claudecode / pty).
// Concurrency: asMu briefly during commit, but SendBlocks runs
// outside the lock (it can block on a hung prompt RPC). Two
// concurrent Submits are serialized by the bridge's turnMu
// (pi) or single-threaded access (claudecode / pty).
//
// Ordering — set currentPrompt BEFORE SendBlocks so that any
// response events (assistant / result) observed by the readpump
// after SendBlocks returns are anchored to the user message.
// The previous ordering (SendBlocks → currentPrompt) created a
// race: a sub-millisecond-responding child (the integration
// test's bash mock, or a CLI that hot-caches its prior turn)
// could emit the full assistant + result envelope before
// currentPrompt was committed, in which case the readpump
// stamps UserMsgID="" on those events. If SendBlocks fails after
// the commit, the commit is rolled back (currentPrompt cleared,
// isReady flipped back to true) so the queue's Retry/Rewind
// path on the next TryFlush sees a clean AS.
func (as *AgentSession) Submit(p *Prompt) error {
	as.asMu.RLock()
	h := as.handle
	as.asMu.RUnlock()
	if h == nil {
		return ErrNotRunning
	}

	// Bridge liveness + self-recovery backstop. The bridge's
	// Keepalive encapsulates detection ("is the subprocess /
	// WS host / SDK transport still usable?") and recovery
	// ("if not, invoke onRecover to rebuild"). The recovery
	// callback is wired by the caller (chat layer) because it
	// owns the Spawner. After successful recovery, Keepalive
	// returns nil and Submit proceeds with SendBlocks on the
	// fresh transport.
	//
	// Bounded retry: the chat layer's onRecover is a single
	// spawn attempt (bounded by agentsession.respawn's existing
	// ErrResumeUnhealthy retry). If Keepalive returns a non-nil
	// error here, the bridge couldn't recover — surface it
	// so the user can intervene (/new, /use, manual restart)
	// instead of looping forever.
	if err := h.Keepalive(as.OpContext(), func(ctx context.Context) error {
		return as.respawnFromDeadHandle(ctx)
	}); err != nil {
		return fmt.Errorf("agentsession: Submit keepalive failed: %w", err)
	}

	// Assign IDs / timestamps BEFORE the bridge call. These belong
	// to AS (per the design — see docs/SPEC.md §1.1a).
	p.ID = as.NewPromptID()
	p.AgentSessionID = as.ID
	p.AckedAt = time.Now()
	p.LastProgressAt = time.Now()

	// Debug-only per-message trace (use `Logging.Level: debug` in
	// config to enable). Every user message goes through here, so
	// Info-level would spam the daemon log; SendBlocks failure
	// below stays at Warn since that IS an actionable event.
	slog.Info("agentsession: SendBlocks enter",
		"chat_id", as.ChatSessionID,
		"as_id", as.ID,
		"blocks", len(p.Blocks),
		"prompt_id", p.ID)

	// Commit: install currentPrompt and flip isReady BEFORE the
	// bridge call. See the function-level ordering comment for
	// the rationale (anchor race fix).
	as.asMu.Lock()
	as.currentPrompt = p
	as.currentPromptOverrideUserMsgID = ""
	// The failure the previous turn reported belongs to that turn:
	// the new one starts without it.
	as.promptErr = nil
	as.asMu.Unlock()
	as.isReady.Store(false)

	// SendBlocks can block on a hung prompt RPC; do NOT hold asMu.
	sendStarted := time.Now()
	err := h.SendBlocks(as.OpContext(), p.Blocks)
	if err != nil {
		slog.Warn("chatsession: Submit SendBlocks FAILED",
			"chat_id", as.ChatSessionID,
			"as_id", as.ID,
			"err", err)
		// Roll back the commit. Without this, a failed Submit
		// would leave currentPrompt + isReady=false set, and the
		// next TryFlush would skip (as_not_ready) until something
		// else (e.g. an endPrompt from a stale event) cleared them.
		as.asMu.Lock()
		if as.currentPrompt == p {
			as.currentPrompt = nil
		}
		as.asMu.Unlock()
		as.isReady.Store(true)
		return err
	}
	slog.Info("agentsession: SendBlocks returned",
		"chat_id", as.ChatSessionID,
		"as_id", as.ID,
		"prompt_id", p.ID,
		"wait", time.Since(sendStarted).String())
	return nil
}

// respawnFromDeadHandle is the recovery primitive passed to the
// bridge's Keepalive as onRecover. The bridge has just decided
// it's dead (subprocess PID gone, WS host severed, transport
// nil); we tear down the stale in-memory handle, demote to
// Detached, then respawn via the Spawner so a fresh bridge
// lands on this AS. After this returns nil, Submit's next
// SendBlocks goes to the new handle.

// respawnFromDeadHandle is the recovery primitive passed to the
// bridge's Keepalive as onRecover. The bridge has just decided
// it's dead (subprocess PID gone, WS host severed, transport
// nil); we tear down the stale in-memory handle, demote to
// Detached, then respawn via the Spawner so a fresh bridge
// lands on this AS. After this returns nil, Submit's next
// SendBlocks goes to the new handle.
//
// Differs from the public Spawn method: that one no-ops when
// the AS is already Running (assumes the existing handle is
// fine). Here the bridge has explicitly told us it's NOT fine,
// so we force a demote-then-respawn cycle. Errors propagate up
// to Submit's caller — the chat layer surfaces them rather
// than retrying.
func (as *AgentSession) respawnFromDeadHandle(ctx context.Context) error {
	as.asMu.Lock()
	oldPID := as.pid
	prevStat := as.stat
	as.handle = nil
	as.pid = 0
	if prevStat == StatusRunning {
		as.stat = StatusDetached
	}
	as.lastRunAt = time.Now()
	as.asMu.Unlock()

	// If we held a real subprocess PID, give the kernel a
	// chance to reap it before respawn. For non-subprocess
	// bridges (pty / acp / dsh's WS path) reapOrphan is a
	// no-op because oldPID is 0.
	if err := reapOrphan(oldPID); err != nil {
		return fmt.Errorf("agentsession: reap orphan after dead-handle: %w", err)
	}

	as.asMu.Lock()
	args := append([]string(nil), as.args...)
	resume := as.sessionID
	as.asMu.Unlock()

	// Delegate to respawn for the actual fork+exec+handshake.
	// respawn's own retry handles ErrResumeUnhealthy by
	// clearing sessionID and retrying without --resume.
	return as.respawn(ctx, as.spawner, args, resume)
}

// if Spawn has not been called.
//
// The ctx passed to SendBlocks flows to the bridge's SendBlocks, which
// derives its own per-call callCtx. For AS-owned cancellation semantics
// (i.e. wake any in-flight send when the AS is deactivated), callers
// should pass as.OpContext() — the AS-owned ctx installed by
// Activate(parent).
func (as *AgentSession) SendBlocks(ctx context.Context, blocks []agent.ContentBlock, opts ...SendBlocksOption) error {
	cfg := sendBlocksOpts{}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.replyTo != "" {
		// Refuse the override if a real user turn is in flight.
		// SendBlocks(WithReplyTo) is for slash-command injections
		// (/review) where the slash command's message_id is the
		// anchor the user expects to see in chat. If a prior user
		// turn is still streaming, setting the override here would
		// stamp trailing user-turn events with the injection's
		// replyTo and fold them into the wrong card.
		//
		// The chat-layer TryFlush gates user messages on
		// as.IsReady() before Submit; this guard mirrors that
		// gate for the injection path so injected and user turns
		// cannot interleave their anchors.
		as.asMu.RLock()
		turnInFlight := as.currentPrompt != nil && !as.isReady.Load()
		// The stall verdict belongs to the episode of the turn that
		// is in flight. A turn that started after a stalled one
		// ended must not inherit the previous turn's verdict — the
		// monitor has not seen the new prompt yet.
		stalled := as.stallProbeFailed &&
			as.currentPrompt != nil &&
			as.stallPromptID == as.currentPrompt.ID
		silent := as.stallSilentSince
		as.asMu.RUnlock()
		if turnInFlight {
			return as.injectionRefusal(stalled, silent)
		}
	}
	as.asMu.RLock()
	h := as.handle
	as.asMu.RUnlock()
	if h == nil {
		return ErrNotRunning
	}
	// WithReplyTo is a real turn: the bridge blocks until the
	// prompt response, then emits EventAgentDone. Without a
	// currentPrompt, endPrompt skips and the channel never
	// receives the completion (the /review card stays running).
	var injected *Prompt
	if cfg.replyTo != "" {
		now := time.Now()
		injected = &Prompt{
			ID:             as.NewPromptID(),
			ChatSessionID:  as.ChatSessionID,
			AgentSessionID: as.ID,
			LastMessageID:  cfg.replyTo,
			Blocks:         blocks,
			CreatedAt:      now,
			AckedAt:        now,
			LastProgressAt: now,
			Messages:       []Message{{ID: cfg.replyTo, ChatID: as.ChatSessionID}},
		}
		as.asMu.Lock()
		as.currentPromptOverrideUserMsgID = cfg.replyTo
		as.currentPrompt = injected
		as.asMu.Unlock()
		as.isReady.Store(false)
	}
	err := h.SendBlocks(ctx, blocks)
	if err != nil {
		as.rollbackInjected(injected)
	}
	return err
}

// rollbackInjected drops an injection prompt that never reached
// endPrompt. A prompt endPrompt already cleared is left alone.
func (as *AgentSession) rollbackInjected(p *Prompt) {
	if p == nil {
		return
	}
	as.asMu.Lock()
	if as.currentPrompt == p {
		as.currentPrompt = nil
		as.isReady.Store(true)
	}
	if as.currentPromptOverrideUserMsgID == p.LastMessageID {
		as.currentPromptOverrideUserMsgID = ""
	}
	as.asMu.Unlock()
}

// New delegates to the bridge AgentSession.New(). Returns ErrNotRunning
// if the bridge handle is not currently attached (status is Detached
// or Exited).
//
// F-34: resets the conversation context on the running session.
// Returns one of:
//
//   - nil: bridge handled in-place reset (claudecode's writeLine("/clear"),
//     pi's new_session RPC, acp's session/new, codex's thread reset).
//     AgentSession.ID / Cwd / pool membership are preserved; only
//     the bridge's internal conversation state is cleared. The
//     bridge is expected to emit a fresh EventAgentReady carrying
//     the new SessionID; the runtime's AgentEventBus subscriber
//     captures it via SetSessionID and persists.
//
//   - - agent.ErrRestartRequired: bridge cannot do in-place reset
//     (raw PTY bridge). The CALLER is responsible for the
//     kill-and-respawn fallback — AgentSession.New is deliberately
//     not coupled to a Spawner, because 4/5 bridges never need one.
//     ChatSession.NewActiveAgentSessions handles this case at the
//     chat layer.
//
//   - other errors: bridge tried but failed (transient). Propagated
//     to the caller; InputBuffer is NOT cleared by the wrapper.
func (as *AgentSession) New(ctx context.Context) error {
	as.asMu.RLock()
	h := as.handle
	as.asMu.RUnlock()
	if h == nil {
		return ErrNotRunning
	}
	// The conversation the old session id names is about to be gone.
	// The id is cleared before the bridge resets, so nothing can read
	// it as the id of the current conversation: the new id arrives
	// with the bridge's fresh Ready event.
	//
	// A bridge that fails to reset leaves the old conversation alive:
	// its id goes back, so a later resume still finds the conversation
	// it belongs to.
	previous := as.SessionID()
	as.SetSessionID("")
	if err := h.New(ctx); err != nil {
		as.SetSessionID(previous)
		return err
	}
	return nil
}

// HandlePTYRestart implements the PTY fallback for in-place reset.
// Called by the chat layer when as.New(ctx) returns
// agent.ErrRestartRequired. AS owns the full kill + respawn
// lifecycle so callers don't need to reach into internals
// (asMu, readpumpStarted, respawn).
//
// Preconditions:
//   - as.handle is non-nil (as was previously spawned successfully).
//   - launcher is non-nil (caller's responsibility to inject).
//
// Returns:
//   - nil on success; handle has been swapped and readpump reset.
//   - agent.ErrRestartRequired if launcher is nil (caller's bug).
//   - any error from launcher.Launch (after respawn marks Exited).
func (as *AgentSession) HandlePTYRestart(ctx context.Context, launcher Spawner) error {
	if launcher == nil {
		return agent.ErrRestartRequired
	}
	// Close the old handle. Swallow the close error — respawn is
	// the source of truth for "did reset succeed".
	if h := as.handle; h != nil {
		_ = h.Close()
	}
	// Reset the readpump so a fresh drainer starts on the new handle.
	as.asMu.Lock()
	as.readpumpStarted = false
	as.asMu.Unlock()
	// respawn with empty sessionID — we deliberately want a fresh
	// conversation, not a resume of the previous one.
	if err := as.respawn(ctx, launcher, as.args, ""); err != nil {
		as.SetSessionID("")
		return err
	}
	as.SetSessionID("")
	return nil
}

// Close terminates the bridge child (sends shutdown signal to the
// underlying bridge). Idempotent. Marks status=Exited on success.
//
// fix-bridge-stuck: this method is now AUTHORITATIVE for the
// AgentSession state machine, not a "signal and hope". On entry,
// before invoking the slow bridge Close, we:
//
//  1. close readpumpStop so the per-AS readpump exits — without
//     this, the readpump's `eventQueue <- ...` select would only
//     unblock on readpumpStop (no other code closes it), and a
//     full eventQueue (4096) would wedge the readpump indefinitely
//     while the bridge's events channel is closing.
//  2. wait for readpumpDone so we know the readpump is actually
//     gone before we sync state (otherwise endPrompt below could
//     race with the readpump's own endPrompt on the same prompt).
//  3. set status=Exited BEFORE endPrompt so the chat layer's
//     TryFlush on the resulting KindPromptEnded event skips Submit
//     (sees StatusExited) instead of racing a dying bridge.
//  4. endPrompt(agent.PromptEndUserKilled) clears currentPrompt and
//     flips IsReady=true so the next TryFlush unblocks immediately
//     (after respawn), without waiting for the bridge protocol to
//     emit a terminal event.
//
// close.go still calls SetExited(0) as a safety net — that call is
// idempotent (routeEvent guards with `if as.Status() == StatusExited
// { return }`) so the duplication is harmless.
func (as *AgentSession) Close() error {
	as.asMu.Lock()
	// F-61: mark this death as user-initiated so the Lifecycle
	// handler's immediate-respawn path skips this AS. Without
	// this flag, /close would race with the respawn and leave
	// a freshly-spawned bridge that the user didn't ask for.
	as.closedByUser = true
	h := as.handle
	stop := as.readpumpStop
	done := as.readpumpDone
	// (1)+(2) force the readpump out so eventQueue push can't
	// wedge. Same idempotent close pattern as Shutdown (step 2).
	//
	// The check-and-close runs under asMu so two closers can never
	// both see the channel open and close it twice — closing a
	// closed channel panics. The reaper is a second concurrent
	// caller (a user /close can land on the same session), and the
	// daemon shutdown is a third.
	if stop != nil {
		select {
		case <-stop:
			// already closed (e.g. Shutdown ran first)
		default:
			close(stop)
		}
	}
	as.asMu.Unlock()

	if done != nil {
		<-done
	}

	// Reset readpumpStarted so the next Spawn → startReadPump
	// launches a fresh readpump on the new handle. Without this,
	// startReadPump's idempotency guard sees readpumpStarted=true
	// (set by the first Spawn, never cleared because Close
	// doesn't touch the field) and skips launching — leaving the
	// post-Close respawn's bridge events with no reader. The OLD
	// readpump is dead (we waited on done above), so we MUST mark
	// the slot as available again. Same fix HandlePTYRestart
	// applies for the same reason.
	as.asMu.Lock()
	as.readpumpStarted = false
	as.asMu.Unlock()

	// (3)+(4) sync the state machine. Order matters: SetExited
	// must precede endPrompt so the chat pump's TryFlush on the
	// KindPromptEnded event sees StatusExited and skips Submit.
	as.SetExited(0)
	as.endPrompt(agent.PromptEndUserKilled)

	if h == nil {
		return nil // not running
	}
	return h.Close()
}

// RestartFromDeath (F-61) is the synchronous recovery path called
// from chatsession.routeEvent's KindLifecycle handler. It forks a
// fresh bridge with the SAME sessionID (so --resume picks up the
// user's conversation history from the bridge's JSONL store) and
// re-arms the readpump.
//
// Returns nil on a clean respawn; the AS is then StatusRunning
// and the caller's TryFlush will drain any queued messages. On
// error the AS stays StatusExited; the next user message respawns
// it.
//
// ClosedByUser skips the respawn entirely — the /close path goes
// through here when the bridge actually exits AFTER Close was
// called, and we don't want to undo the user's intent.
//
// Note: any prompt that was in flight on the dead bridge is NOT
// resubmitted. The new bridge resumes the prior session via
// --resume, so the user sees their conversation history but the
// specific turn that was running when the bridge died is gone;
// the chat layer surfaces that as a queue retry on the next
// user-initiated message.
func (as *AgentSession) RestartFromDeath(ctx context.Context, launcher Spawner) error {
	if launcher == nil {
		return ErrSpawnerNotSet
	}
	as.asMu.Lock()
	if as.closedByUser || as.shuttingDown {
		as.asMu.Unlock()
		return nil
	}
	resume := as.sessionID
	args := append([]string(nil), as.args...)
	as.asMu.Unlock()

	if err := as.respawn(ctx, launcher, args, resume); err != nil {
		return err
	}

	// F-61: respawn returned nil. Check whether closedByUser got
	// re-set by a racing Close() during the spawn. If so, respawn
	// already rolled back the bridge and AS is back to Exited —
	// do NOT clear closedByUser (user wants it closed).
	as.asMu.Lock()
	if as.closedByUser {
		// respawn's internal rollback already handled cleanup.
		as.asMu.Unlock()
		return nil
	}
	persist := as.persist
	as.asMu.Unlock()

	if persist != nil {
		if err := persist(as.Entry()); err != nil {
			slog.Warn("agentsession: persist after RestartFromDeath failed",
				"as_id", as.ID, "err", err)
		}
	}
	return nil
}

// Stop halts execution of the in-flight turn on the bridge without
// tearing down the AgentSession. After Stop returns, the bridge's
// responsibility for the old turn is over: the bridge may emit a
// terminal event (EventAgentDone / EventAgentError), exit the child
// process, or neither — the chat layer's TryFlush loop watches
// IsReady() and reschedules the next queued prompt automatically
// once the bridge settles.
//
// Stop is fire-and-forget: it does NOT block waiting for IsReady()
// to flip back. Callers should treat the call as fire-and-forget;
// the chat layer coordinates the turn-end → next-submit transition
// via its existing KindPromptEnded handler.
//
// Bridges that cannot honor Stop return agent.ErrNotSupported; the
// caller can detect with errors.Is and fall back to Close() (full
// /close semantics for this AgentSession).
//
// Returns ErrNotRunning if Spawn has not been called (handle is
// nil). Distinct from Close(): Stop does not change the
// AgentSession's lifecycle status and does not drain the events
// channel — it only signals the bridge to halt its current work.
func (as *AgentSession) Stop(ctx context.Context) error {
	as.asMu.RLock()
	h := as.handle
	as.asMu.RUnlock()
	if h == nil {
		return ErrNotRunning
	}
	return h.Stop(ctx)
}

// newAgentSessionID returns a unique ID for an AgentSession. v1.2
// commit 6 uses a simple counter-based scheme for testability;
// commit 7 may swap to UUID v7.
var agentSessionCounter atomic.Uint64

func newAgentSessionID() string {
	n := agentSessionCounter.Add(1)
	return fmt.Sprintf("as_%d_%d", time.Now().UnixNano(), n)
}

// --- Test-only API --------------------------------------------------
//
// These methods exist so cross-package tests (chatsession package
// in particular) can build up AgentSession state without going
// through Spawn / Spawn-then-kill cycles. Production code MUST NOT
// use them — use Spawn / SetRunning / SetDetached / SetExited /
// SetSessionID / SetModel instead.
//
// Cross-package test callers reach these via the
// internal/agentsession/agentstest package, which keeps every
// test-only symbol out of the production binary's call surface.

// SetHandle injects a bridge handle. Caller is responsible
// for keeping the handle alive for the duration of any usage.
func (as *AgentSession) SetHandle(h *agent.Agent) {
	as.asMu.Lock()
	defer as.asMu.Unlock()
	as.handle = h
}

// SetStatus sets the runtime status directly.
func (as *AgentSession) SetStatus(s Status) {
	as.asMu.Lock()
	defer as.asMu.Unlock()
	as.stat = s
}

// SetPID sets the OS PID directly.
func (as *AgentSession) SetPID(pid int) {
	as.asMu.Lock()
	defer as.asMu.Unlock()
	as.pid = pid
}

// SetCurrentPrompt installs the in-flight Prompt directly. Test
// affordance — production code drives the prompt lifecycle through
// Submit + EndPrompt.
func (as *AgentSession) SetCurrentPrompt(p *Prompt) {
	as.asMu.Lock()
	defer as.asMu.Unlock()
	as.currentPrompt = p
}

// SetIsReady toggles the isReady atomic flag. Test affordance —
// production flips it through Submit / endPrompt.
func (as *AgentSession) SetIsReady(v bool) {
	as.isReady.Store(v)
}
