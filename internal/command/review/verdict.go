package review

// The verdict /review judges itself by.
//
// A review finds problems and hands them to the coding agent; the
// fixes land in the turn the findings were queued for. The review
// therefore knows two facts: how many findings it collected, and
// what the workspace holds once those findings were acted on. The
// baseline is the workspace as it is when that turn starts — only
// the turn's effect is measured, so the changes the agent made
// while the findings waited in the queue are not credited to the
// review.
//
// A review that ran is a normal result: its groups finished, its
// findings reached the agent, and the agent's turn did not break.
// What came of the findings is a fact, not a branch — the `addressed`
// fact says whether the workspace carries a new commit or a new change
// since the findings went out. An agent that read the findings and
// judged them unfounded leaves the workspace alone, and that is a
// normal result too.
//
// The verdict speaks only when the turn the findings went into ended
// cleanly. A turn that broke carries its own result, and a workspace
// without a change is what a broken turn looks like — not a fact
// about the findings.

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/pkg/outcome"
)

// verdictGitTimeout bounds the git calls a verdict makes. The
// judgment runs on its own goroutine, but a hung git must not keep
// the message from settling forever.
const verdictGitTimeout = 30 * time.Second

// promptEndBaselineTimeout bounds the baseline read that runs on the
// chat's event pump. The pump carries the agent's events, so a slow
// git must not hold it up: a read that runs out of time leaves the
// baseline unknown, and the review then says nothing about what the
// turn changed.
const promptEndBaselineTimeout = 3 * time.Second

// baselineCell holds the workspace state the queued turn is measured
// against.
//
// The reads that fill it run on two goroutines — the review's own
// goroutine when the findings are queued, and the chat's event pump
// when another turn ends — so the cell has a lock of its own.
type baselineCell struct {
	mu    sync.Mutex
	state workspaceState
}

// set reads the workspace and keeps the result as the baseline.
func (c *baselineCell) set(ctx context.Context, dir string, timeout time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state = readBaseline(ctx, dir, timeout)
}

// get returns the baseline the cell holds.
func (c *baselineCell) get() workspaceState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// selfVerdict watches the turn the findings were queued for.
//
// It does two things. It keeps the baseline — the workspace as it is
// when the turn starts — so the verdict can tell what the turn
// changed. And it holds the message's work until the turn ends, so
// the settled message waits for the turn that carries the findings
// instead of going out while the agent is still working on them.
type selfVerdict struct {
	work      *chatsession.Work
	unsub     func()
	unsubDrop func()
	ctx       context.Context
	workspace string
	runner    string
	findings  int
	once      sync.Once
	baseline  baselineCell
	// onSettled runs when the delivery is over: the turn that carries
	// the findings ended (delivered), or the findings were dropped
	// before they reached the agent (not delivered).
	onSettled func(delivered bool)
}

// watchDelivery takes a share of the message's work and watches the
// turn the findings are queued for.
//
// The subscription happens before the findings are queued: the bus
// calls its subscribers in registration order, and a prompt end that
// races the queueing must not be missed.
//
// The share keeps the message alive until the verdict is on it: the
// settled signal goes out when the last participant releases its
// share.
func watchDelivery(
	ctx context.Context,
	cs *chatsession.ChatSession,
	replyTo, workspace, runner string,
	findings int,
	onSettled func(delivered bool),
) *selfVerdict {
	v := &selfVerdict{
		// The context keeps the review's values but drops its
		// cancellation: the verdict is judged long after the review
		// goroutine returned, and the git calls it makes must not
		// fail because the review's context is done.
		ctx:       context.WithoutCancel(ctx),
		workspace: workspace,
		runner:    runner,
		findings:  findings,
		onSettled: onSettled,
	}
	v.work = cs.Hold(replyTo)
	bus := cs.PromptEndBus
	if bus == nil {
		// No prompt-end will ever be published: the turn the findings
		// went into cannot end. There is nothing to wait for, so the
		// share is given back right away.
		v.once.Do(v.releaseNow)
		return v
	}
	v.unsub = bus.Subscribe(func(e chatsession.PromptEndedEvent) bool {
		if e.UserMsgID != replyTo {
			// Another turn ended. The findings' turn has not started
			// yet, so the workspace now is the state that turn will
			// be measured against.
			v.captureBaseline(promptEndBaselineTimeout)
			return false
		}
		v.once.Do(func() {
			// The turn the findings went into is over: the review is
			// delivered, and its record may go.
			v.settle(true)
			if e.Reason != agent.PromptEndClean {
				// The turn did not end cleanly: the turn's own
				// result is the verdict, and a workspace that
				// carries no change is what a broken turn looks
				// like — not a fact about the findings. Give the
				// share back without saying anything.
				v.releaseNow()
				return
			}
			v.report()
		})
		return false
	})
	// The findings can also leave the queue before they reach the
	// agent — /close and /new drop them. The watch ends with them:
	// the delivery never happened, and its rounds go back into the
	// record.
	if dropBus := cs.MessageStateBus; dropBus != nil {
		v.unsubDrop = dropBus.Subscribe(func(e chatsession.MessageStateEvent) bool {
			if e.UserMsgID != replyTo || e.State != agent.MessageDropped {
				return false
			}
			v.once.Do(func() {
				v.settle(false)
				v.releaseNow()
			})
			return false
		})
	}
	return v
}

// captureBaseline reads the workspace and keeps it as the baseline the
// queued turn is measured against.
func (v *selfVerdict) captureBaseline(timeout time.Duration) {
	v.baseline.set(v.ctx, v.workspace, timeout)
}

// release gives the share of the message's work back without
// reporting a verdict — the path where no turn will run, so there is
// nothing to judge.
func (v *selfVerdict) release() {
	v.once.Do(v.releaseNow)
}

// releaseNow gives the share of the message's work back and drops the
// bus subscription.
func (v *selfVerdict) releaseNow() {
	v.unsubscribe()
	v.work.Release()
}

// settle runs the delivery's own teardown: the delivery is over.
//
// A delivery that reached the agent settles the review: its record
// may go. A delivery that did not leaves the record alone — its
// findings stay there, and the next review hands them over.
func (v *selfVerdict) settle(delivered bool) {
	if v.onSettled != nil {
		v.onSettled(delivered)
	}
}

// unsubscribe drops the bus subscriptions. The handler holds the
// verdict — and through it the workspace and the message's work — so
// it must not outlive the verdict.
func (v *selfVerdict) unsubscribe() {
	if v.unsub != nil {
		v.unsub()
	}
	if v.unsubDrop != nil {
		v.unsubDrop()
	}
}

// report judges the review and puts the verdict on the message's
// work.
//
// The judgment runs on its own goroutine: the bus publishes the
// prompt end on the chat's event pump, and the git calls the
// judgment makes must not hold that pump up.
//
// A workspace that cannot be read leaves the delivery's own verdict
// standing: nothing is known about what the fixes left behind.
func (v *selfVerdict) report() {
	go func() {
		defer v.releaseNow()
		out := v.delivered()
		before := v.baseline.get()
		if before.known {
			ctx, cancel := context.WithTimeout(v.ctx, verdictGitTimeout)
			defer cancel()
			after, err := readWorkspaceState(ctx, v.workspace)
			if err == nil && after.known {
				out = judgeReview(before, after, v.findings, v.runner)
			}
		}
		out.Data[BoolKeyDelivered] = "true"
		v.work.Report(out)
	}()
}

// delivered is the verdict of a delivery the workspace cannot say
// anything about: the findings reached the agent, and nothing else
// is known.
func (v *selfVerdict) delivered() outcome.Outcome {
	data := map[string]string{KeyAgent: v.runner}
	if v.findings > 0 {
		data[KeyFindings] = strconv.Itoa(v.findings)
	}
	return outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: "the review's findings were delivered to the agent",
		Data:       data,
	}
}

// judgeReview decides what the review produced.
//
// A review with no findings did its job — there was nothing to
// change. A review whose findings were addressed left something
// behind: the head moved, or the worktree carries changes that were
// not there before. A review whose findings were not addressed is a
// normal result too: the agent read the findings and left the
// workspace alone. The two cases differ in a fact, not in the status.
//
// The fact is what a consumer reads: the settled outcome keeps the
// words the delivery reported, so the `addressed` fact is the only
// thing that says what came of the findings.
func judgeReview(before, after workspaceState, findings int, runner string) outcome.Outcome {
	data := map[string]string{KeyAgent: runner}
	if findings > 0 {
		data[KeyFindings] = strconv.Itoa(findings)
	}
	if findings == 0 {
		return outcome.Outcome{
			Success:    true,
			Status:     http.StatusOK,
			StatusText: "the review found nothing to fix",
			Data:       data,
		}
	}
	addressed := after.head != before.head || after.status != before.status
	data[BoolKeyAddressed] = strconv.FormatBool(addressed)
	text := "the review's findings were not addressed"
	if addressed {
		text = "the review's findings were addressed"
	}
	return outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: text,
		Data:       data,
	}
}
