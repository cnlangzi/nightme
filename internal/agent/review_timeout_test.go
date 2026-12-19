package agent

// The silence threshold of a review group.
//
// A group whose subagent stops producing anything must be closed on
// its own: the run cannot finish without it, and the group must stay
// resumable so the work is not lost.
//
// The threshold alone does not decide: the group's bridge is asked
// first. A bridge that answers is busy, and the group keeps running.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// probeDriver is a bridge whose probe answer the test decides.
type probeDriver struct {
	answer bool
	probes atomic.Int64
}

func (d *probeDriver) SendBlocks(context.Context, []ContentBlock) error { return nil }
func (d *probeDriver) SendPermission(string) error                      { return nil }
func (d *probeDriver) Reset(context.Context) error                      { return nil }
func (d *probeDriver) Close() error                                     { return nil }
func (d *probeDriver) Stop(context.Context) error                       { return ErrNotSupported }
func (d *probeDriver) Keepalive(context.Context, func(context.Context) error) error {
	return nil
}

func (d *probeDriver) Ping(context.Context) error {
	d.probes.Add(1)
	if d.answer {
		return nil
	}
	return errors.New("probe: the bridge does not answer")
}

// blockingProbeDriver holds the probe until the test releases it, so
// the probe can be observed while it is in flight.
type blockingProbeDriver struct {
	release  chan struct{}
	entered  chan struct{}
	finished chan struct{}
	// answer is what the probe returns once it is released.
	answer bool

	enterOnce  sync.Once
	finishOnce sync.Once
}

func (d *blockingProbeDriver) SendBlocks(context.Context, []ContentBlock) error { return nil }
func (d *blockingProbeDriver) SendPermission(string) error                      { return nil }
func (d *blockingProbeDriver) Reset(context.Context) error                      { return nil }
func (d *blockingProbeDriver) Close() error                                     { return nil }
func (d *blockingProbeDriver) Stop(context.Context) error                       { return ErrNotSupported }
func (d *blockingProbeDriver) Keepalive(context.Context, func(context.Context) error) error {
	return nil
}

func (d *blockingProbeDriver) Ping(ctx context.Context) error {
	d.enterOnce.Do(func() { close(d.entered) })
	defer d.finishOnce.Do(func() { close(d.finished) })
	select {
	case <-d.release:
		if d.answer {
			return nil
		}
		return errors.New("probe: the bridge does not answer")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// probeAgent builds an agent whose bridge is the given driver.
func probeAgent(d driver) *Agent {
	return NewAgent(NewInfo("fake", ModeACP, "fake", nil, nil), 1, make(chan AgentEvent, 1), d)
}

// TestDefaultReviewGroupTimeout: the built-in threshold is 30 minutes.
func TestDefaultReviewGroupTimeout(t *testing.T) {
	if DefaultReviewGroupTimeout != 30*time.Minute {
		t.Errorf("DefaultReviewGroupTimeout = %s, want 30m", DefaultReviewGroupTimeout)
	}
}

// TestGroupTimeoutError_IsATimeout: the error carries the group and
// the threshold, and it answers to ErrGroupTimeout.
func TestGroupTimeoutError_IsATimeout(t *testing.T) {
	err := &GroupTimeoutError{Group: "nightme code reviewer", Timeout: 15 * time.Minute}
	if !errors.Is(err, ErrGroupTimeout) {
		t.Error("the timeout error is not ErrGroupTimeout")
	}
	want := `review group "nightme code reviewer" timed out after 15m0s without a heartbeat`
	if err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
}

// TestGroupWatchdog_ClosesTheSilentGroup: the watchdog asks the
// bridge first, and a bridge that does not answer is closed with the
// timeout sentinel.
func TestGroupWatchdog_ClosesTheSilentGroup(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	d := &probeDriver{}
	w := newGroupWatchdog(ctx, "**/*.go", 20*time.Millisecond, cancel, nil)
	defer w.stop()
	w.setHandle(probeAgent(d))

	select {
	case <-ctx.Done():
		if !errors.Is(context.Cause(ctx), ErrGroupTimeout) {
			t.Fatalf("the group's context carries the cause %v, want ErrGroupTimeout",
				context.Cause(ctx))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the watchdog did not close the silent group")
	}
	if d.probes.Load() == 0 {
		t.Error("the watchdog closed the group without asking the bridge")
	}
}

// TestGroupWatchdog_ASilentButAliveGroupKeepsRunning: a bridge that
// answers is busy, not stuck. The group is not closed, the silence
// window starts over, and the reader is told the group is alive.
func TestGroupWatchdog_ASilentButAliveGroupKeepsRunning(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	d := &probeDriver{answer: true}
	var mu sync.Mutex
	var stalls []ReviewGroupStall
	w := newGroupWatchdog(ctx, "**/*.go", 20*time.Millisecond, cancel,
		func(st ReviewGroupStall) {
			mu.Lock()
			defer mu.Unlock()
			stalls = append(stalls, st)
		})
	defer w.stop()
	w.setHandle(probeAgent(d))

	// The window is re-armed after every probe that answers, so the
	// group is probed again and again.
	time.Sleep(150 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatalf("a group whose bridge answers was closed: %v", context.Cause(ctx))
	}

	mu.Lock()
	defer mu.Unlock()
	if len(stalls) < 2 {
		t.Fatalf("the reader was told %d times, want at least 2 (the window starts over)", len(stalls))
	}
	if stalls[0].Group != "**/*.go" {
		t.Errorf("the stall names the group %q, want the group's name", stalls[0].Group)
	}
	if stalls[0].Silent < 20*time.Millisecond {
		t.Errorf("the stall reports %s of silence, want at least the 20ms window", stalls[0].Silent)
	}
	// The silence is measured from the group's last event, so it grows
	// while the group stays quiet.
	if stalls[1].Silent <= stalls[0].Silent {
		t.Errorf("the silence did not grow: %s then %s", stalls[0].Silent, stalls[1].Silent)
	}
}

// TestGroupWatchdog_NoHandleDoesNotTimeOut: a group that has no live
// turn — it is still spawning, or between two turns — has nobody to
// probe. It is not judged.
func TestGroupWatchdog_NoHandleDoesNotTimeOut(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	w := newGroupWatchdog(ctx, "**/*.go", 20*time.Millisecond, cancel, nil)
	defer w.stop()

	time.Sleep(120 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatalf("a group without a live turn was closed: %v", context.Cause(ctx))
	}
}

// TestGroupWatchdog_AReplacedHandleIsNotJudged: a probe that comes
// back after the group's turn changed answered a question about a turn
// that is over.
func TestGroupWatchdog_AReplacedHandleIsNotJudged(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	d := &blockingProbeDriver{
		release:  make(chan struct{}),
		entered:  make(chan struct{}),
		finished: make(chan struct{}),
	}
	w := newGroupWatchdog(ctx, "**/*.go", 20*time.Millisecond, cancel, nil)
	defer w.stop()
	w.setHandle(probeAgent(d))

	<-d.entered
	// The group's turn ends while the probe is in flight, and the
	// probe comes back with no answer.
	w.setHandle(nil)
	close(d.release)

	time.Sleep(120 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatalf("a group whose turn changed was closed: %v", context.Cause(ctx))
	}
}

// TestGroupWatchdog_AnAbortedGroupIsNotATimeout: a group that is
// being closed is not a stuck group.
func TestGroupWatchdog_AnAbortedGroupIsNotATimeout(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	d := &probeDriver{}
	w := newGroupWatchdog(ctx, "**/*.go", 20*time.Millisecond, cancel, nil)
	defer w.stop()
	w.setHandle(probeAgent(d))

	time.Sleep(5 * time.Millisecond)
	cancel(context.Canceled)

	time.Sleep(120 * time.Millisecond)
	if errors.Is(context.Cause(ctx), ErrGroupTimeout) {
		t.Fatalf("an aborted group was recorded as a timeout: %v", context.Cause(ctx))
	}
}

// TestGroupWatchdog_TheProbeDoesNotBlockTheHeartbeat: the probe runs
// outside the lock, so the group's event stream keeps moving while it
// is in flight.
func TestGroupWatchdog_TheProbeDoesNotBlockTheHeartbeat(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	d := &blockingProbeDriver{
		release:  make(chan struct{}),
		entered:  make(chan struct{}),
		finished: make(chan struct{}),
		answer:   true,
	}
	w := newGroupWatchdog(ctx, "**/*.go", 20*time.Millisecond, cancel, nil)
	defer w.stop()
	w.setHandle(probeAgent(d))

	<-d.entered

	beaten := make(chan struct{})
	go func() {
		w.beat()
		close(beaten)
	}()
	select {
	case <-beaten:
	case <-time.After(2 * time.Second):
		t.Fatal("the heartbeat was blocked by the probe")
	}
	close(d.release)
}

// wedgedDriver is a bridge whose control channel never answers: its
// Ping blocks, the way a write to a CLI that stopped reading blocks.
type wedgedDriver struct {
	release chan struct{}
}

func (d *wedgedDriver) SendBlocks(context.Context, []ContentBlock) error { return nil }
func (d *wedgedDriver) SendPermission(string) error                      { return nil }
func (d *wedgedDriver) Reset(context.Context) error                      { return nil }
func (d *wedgedDriver) Close() error                                     { return nil }
func (d *wedgedDriver) Stop(context.Context) error                       { return ErrNotSupported }
func (d *wedgedDriver) Keepalive(context.Context, func(context.Context) error) error {
	return nil
}

func (d *wedgedDriver) Ping(context.Context) error {
	<-d.release
	return nil
}

// TestPing_GivesUpOnAWedgedBridge: a bridge whose control channel is
// stuck must not hold the probe past its deadline — a pipe write is
// not context-aware, so the ping has to walk away from it.
func TestPing_GivesUpOnAWedgedBridge(t *testing.T) {
	d := &wedgedDriver{release: make(chan struct{})}
	defer close(d.release)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	if err := ping(ctx, probeAgent(d)); err == nil {
		t.Fatal("the probe reported an answer from a wedged bridge")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("the probe took %s, want it to give up at its deadline", elapsed)
	}
}

// TestGroupWatchdog_AnAbortedProbeEndsAtOnce: the probe's deadline
// comes from the group's own context, so a group that is being closed
// ends its probe at once.
func TestGroupWatchdog_AnAbortedProbeEndsAtOnce(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	d := &blockingProbeDriver{
		release:  make(chan struct{}),
		entered:  make(chan struct{}),
		finished: make(chan struct{}),
	}
	w := newGroupWatchdog(ctx, "**/*.go", 20*time.Millisecond, cancel, nil)
	defer w.stop()
	w.setHandle(probeAgent(d))

	<-d.entered
	cancel(context.Canceled)

	select {
	case <-d.finished:
	case <-time.After(2 * time.Second):
		t.Fatal("the probe outlived the group it probes")
	}
}

// TestGroupWatchdog_AHeartbeatResetsTheTimer: a group that says
// something inside the window is not closed.
func TestGroupWatchdog_AHeartbeatResetsTheTimer(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	// The window is wide enough that a scheduling hiccup does not
	// close the group, and the loop runs past it: a watchdog that
	// ignored the heartbeats would close the group.
	w := newGroupWatchdog(ctx, "**/*.go", 150*time.Millisecond, cancel, nil)
	defer w.stop()

	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		w.beat()
		time.Sleep(20 * time.Millisecond)
	}
	if ctx.Err() != nil {
		t.Fatalf("a group that keeps beating was closed: %v", context.Cause(ctx))
	}
}

// TestGroupWatchdog_StopDisarmsIt: a group that ended in time is
// never closed by the timer.
func TestGroupWatchdog_StopDisarmsIt(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	w := newGroupWatchdog(ctx, "**/*.go", 20*time.Millisecond, cancel, nil)
	w.stop()

	time.Sleep(80 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatalf("a stopped watchdog closed the group: %v", context.Cause(ctx))
	}
}

// TestWithReviewGroupTimeout_ReachesTheConfig: the threshold travels
// as an option, and "disabled" stays distinguishable from "not set".
func TestWithReviewGroupTimeout_ReachesTheConfig(t *testing.T) {
	cfg := ParseRunOnceOptions(nil)
	if cfg.ReviewGroupTimeout != nil {
		t.Errorf("a run without the option carries a threshold: %v", *cfg.ReviewGroupTimeout)
	}

	cfg = ParseRunOnceOptions([]RunOnceOption{WithReviewGroupTimeout(5 * time.Minute)})
	if cfg.ReviewGroupTimeout == nil {
		t.Fatal("the option did not reach the config")
	}
	if *cfg.ReviewGroupTimeout != 5*time.Minute {
		t.Errorf("the threshold = %s, want 5m", *cfg.ReviewGroupTimeout)
	}

	cfg = ParseRunOnceOptions([]RunOnceOption{WithReviewGroupTimeout(0)})
	if cfg.ReviewGroupTimeout == nil {
		t.Fatal("a disabled timeout did not reach the config")
	}
	if *cfg.ReviewGroupTimeout != 0 {
		t.Errorf("the threshold = %s, want 0", *cfg.ReviewGroupTimeout)
	}
}
