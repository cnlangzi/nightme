// review_timeout.go — the silence threshold of a review group.
//
// A review fan-out runs one subagent per group. A subagent that wedges
// — its process is alive but it stopped producing anything — would hold
// its session open forever: the run never finishes, the group's
// findings never arrive, and the group is never recorded as failed, so
// `/review --continue` has nothing to pick up.
//
// The threshold is a silence window, not a deadline: every event on the
// group's session stream is a heartbeat that resets it. A group that
// says nothing for longer than the window is closed, the run reports
// it, and the group stays resumable.
//
// The heartbeat counts events, not progress. A bridge that batches its
// output produces nothing while it works — one long generation, one
// long command — so a busy group looks exactly like a group that is
// stuck. The window therefore does not close the group on its own: it
// asks the bridge whether it still answers. A bridge that answers is
// busy and the group keeps running with a fresh window; a bridge that
// does not answer is stuck, and only then is the group closed.
//
// The watchdog lives here, next to the fan-out core, because "one group
// = one subagent" only exists there. The shared session drain
// (drainSessionEvents) serves /gtw commit and /gtw pr as well, and
// must not learn about review semantics.

package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// DefaultReviewGroupTimeout is the silence threshold a review group
// gets when the caller does not pass one.
//
// It is long enough to cover the silent window of one LLM call plus a
// tool round: a healthy turn can be quiet for half an hour, because a
// long generation produces no events while it works.
const DefaultReviewGroupTimeout = 30 * time.Minute

// reviewProbeTimeout bounds one probe round-trip.
//
// The real CLIs answer in milliseconds (measured: 89 ms for the codex
// app-server, 90 ms for a warm Claude Code); half a minute leaves room
// for a loaded machine without letting a dead bridge hold the group
// open for long.
const reviewProbeTimeout = 30 * time.Second

// ErrGroupTimeout marks a review group whose subagent went silent.
//
// It is the sentinel errors.Is looks for: a group's failure is a
// timeout when the group's own context was closed by the watchdog.
var ErrGroupTimeout = errors.New("review group timed out")

// GroupTimeoutError reports that one review group's subagent produced
// no heartbeat for longer than the threshold.
type GroupTimeoutError struct {
	// Group is the group's reader-facing name (see ReviewGroupName).
	Group string
	// Timeout is the silence threshold that fired.
	Timeout time.Duration
}

// Error renders the timeout as the group's failure. It is what the
// merged review text carries inline, and what the main agent reads.
func (e *GroupTimeoutError) Error() string {
	return fmt.Sprintf("review group %q timed out after %s without a heartbeat",
		e.Group, e.Timeout)
}

// Unwrap makes errors.Is(err, ErrGroupTimeout) true for the error.
func (e *GroupTimeoutError) Unwrap() error { return ErrGroupTimeout }

// WithReviewGroupTimeout sets the per-group silence threshold of a
// review fan-out.
//
// d <= 0 disables the timeout. Not passing the option keeps
// DefaultReviewGroupTimeout.
//
// The option is consumed by the fan-out core and is not forwarded to
// the group's turn: the threshold belongs to the fan-out, not to the
// turn it runs.
func WithReviewGroupTimeout(d time.Duration) RunOnceOption {
	return func(c *runOnceConfig) { c.ReviewGroupTimeout = &d }
}

// groupWatchdog closes a review group whose subagent went silent.
//
// The timer is armed once and re-armed by its own fire handler: a beat
// inside the window pushes the next expiry to lastBeat + timeout, so
// the group is closed exactly when the silence reaches the threshold
// and not one timer tick later.
//
// The window alone does not close the group — see fire.
type groupWatchdog struct {
	// ctx is the group's own context. The probe derives its deadline
	// from it, so a group that is being closed ends its probe at once.
	ctx context.Context
	// group is the group's reader-facing name — what a stall report
	// names.
	group string
	// timeout is the silence window.
	timeout time.Duration
	// cancel closes the group's context with ErrGroupTimeout.
	cancel context.CancelCauseFunc
	// onStall reports a group that went quiet but is still alive.
	onStall func(ReviewGroupStall)

	mu sync.Mutex
	// timer is the AfterFunc timer that fires the check.
	timer *time.Timer
	// lastBeat is when the group was last heard from. The window is
	// measured from it.
	lastBeat time.Time
	// lastEvent is when the group last produced an event. It differs
	// from lastBeat: a probe that answered re-arms the window without
	// the group having said anything, and a stall report says how long
	// the group has been quiet — not how long the window has been open.
	lastEvent time.Time
	// stopped marks a disarmed watchdog: the group ended in time, or
	// the timeout already fired.
	stopped bool
	// handle is the group's live agent — the one the probe asks
	// whether it still answers. nil while the group has no live turn:
	// it is still spawning, or between two turns.
	handle *Agent
	// generation counts the handle changes. A probe that comes back
	// after the handle changed answered a question about a turn that is
	// over.
	generation uint64
}

// newGroupWatchdog arms the watchdog of one group.
//
// ctx is the group's own context, cancel the way the group is closed,
// onStall the report of a group that is quiet but alive.
//
// The watchdog is armed under its own lock: the timer may fire before
// this function returns, and the handler waits for the lock — it must
// not see a half-built watchdog.
func newGroupWatchdog(ctx context.Context, group string, timeout time.Duration,
	cancel context.CancelCauseFunc, onStall func(ReviewGroupStall),
) *groupWatchdog {
	w := &groupWatchdog{
		ctx:     ctx,
		group:   group,
		timeout: timeout,
		cancel:  cancel,
		onStall: onStall,
	}
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastBeat = now
	w.lastEvent = now
	w.timer = time.AfterFunc(timeout, w.fire)
	return w
}

// setHandle takes the group's live agent. A nil agent means the
// group's turn is over: there is nobody left to probe.
func (w *groupWatchdog) setHandle(a *Agent) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.handle = a
	w.generation++
}

// beat records a heartbeat: the group's silence window starts over.
//
// It runs on the group's drain goroutine, so it must not block.
func (w *groupWatchdog) beat() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	now := time.Now()
	w.lastBeat = now
	w.lastEvent = now
}

// stop disarms the watchdog. A group that ended in time is never
// closed by the timer.
func (w *groupWatchdog) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	w.stopped = true
	w.timer.Stop()
}

// fire is the timer callback: the group's silence reached the
// threshold.
//
// The threshold alone does not decide anything: a bridge that batches
// its output produces no events while it works, so a busy group looks
// like a stuck one. The handler asks the bridge before it closes the
// group:
//
//   - The bridge answers: it is busy. The group keeps running, the
//     window starts over, and the reader learns that the group is
//     quiet but alive.
//   - The bridge does not answer: it is stuck. The group is closed
//     with ErrGroupTimeout.
//   - There is no bridge to ask — the group has no live turn: the
//     group is not judged at all, and the window starts over.
//
// A group without a live turn is a group that is still spawning (the
// bridge's own handshake bounds the spawn) or a group between two
// turns. Judging it would close a group that is on its way up, so the
// watchdog does not. A spawn that never finishes is a broken bridge,
// and the run ends when the user aborts it.
//
// The probe runs outside the lock: beat() runs on the group's drain
// goroutine, and a lock held across the probe would stall the group's
// event stream.
//
// The close happens under the lock, so the watchdog and the caller
// that stops it agree on who won: whichever of them takes the lock
// first decides whether the group is closed.
func (w *groupWatchdog) fire() {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return
	}
	if left := w.timeout - time.Since(w.lastBeat); left > 0 {
		w.timer.Reset(left)
		w.mu.Unlock()
		return
	}
	handle := w.handle
	generation := w.generation
	beatAt := w.lastBeat
	w.mu.Unlock()

	if handle == nil {
		// Nobody to ask: the group has no live turn. It is not judged.
		w.rearm()
		return
	}

	probeCtx, cancelProbe := context.WithTimeout(w.ctx, reviewProbeTimeout)
	err := ping(probeCtx, handle)
	cancelProbe()

	w.mu.Lock()
	switch {
	case w.stopped:
		w.mu.Unlock()
		return
	case w.ctx.Err() != nil:
		// The group is being closed anyway — the user aborted, the
		// run is over. A group that is on its way out is not a stuck
		// group, and it is not a busy one either.
		w.stopped = true
		w.mu.Unlock()
		return
	case w.generation != generation:
		// The group's turn changed while the probe was in flight: the
		// answer was about a turn that is over.
		w.rearmLocked()
		w.mu.Unlock()
		return
	case !w.lastBeat.Equal(beatAt):
		// The group produced an event while the probe was in flight:
		// it is alive.
		w.rearmLocked()
		w.mu.Unlock()
		return
	case err == nil:
		// The bridge answered: it is busy, not stuck.
		w.rearmLocked()
		w.mu.Unlock()
		w.report()
		return
	default:
		// The bridge did not answer: it is stuck.
		w.stopped = true
		w.cancel(ErrGroupTimeout)
		w.mu.Unlock()
	}
}

// rearm starts the silence window over without judging the group.
func (w *groupWatchdog) rearm() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	w.rearmLocked()
}

// rearmLocked starts the silence window over. The caller holds the
// lock.
func (w *groupWatchdog) rearmLocked() {
	w.lastBeat = time.Now()
	w.timer.Reset(w.timeout)
}

// report tells the reader that the group is quiet but alive.
//
// The silence is measured from the group's last event, not from the
// window: a group that answered three probes in a row has been quiet
// for three windows, and the reader is told so.
func (w *groupWatchdog) report() {
	if w.onStall == nil {
		return
	}
	w.mu.Lock()
	silent := time.Since(w.lastEvent)
	w.mu.Unlock()
	if silent >= time.Second {
		// A message that says "silent for 30m0.003s" says nothing the
		// reader did not already know.
		silent = silent.Truncate(time.Second)
	}
	w.onStall(ReviewGroupStall{Group: w.group, Silent: silent})
}

// ping asks the bridge whether it still answers, and gives up when
// the probe's deadline passes.
//
// The ping runs in its own goroutine: a bridge whose stdin pipe is
// full can wedge the probe's write (a pipe write is not
// context-aware), and the watchdog has to be able to move on — a
// blocked probe would leave the group without a watchdog. The
// abandoned goroutine ends when the bridge closes its transport, which
// the closing of the group brings about.
//
// The chat turn's stall monitor answers a wedged bridge the same way
// (see internal/agentsession).
func ping(ctx context.Context, a *Agent) error {
	answered := make(chan error, 1)
	go func() { answered <- a.Ping(ctx) }()
	select {
	case err := <-answered:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
