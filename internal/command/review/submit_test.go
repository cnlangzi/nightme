package review

// Tests for `/review --submit`: the other way out of a review that is
// not over. The groups that failed leave the record for good, and the
// findings of the groups that finished are delivered to the chat's
// agent through the chat's message queue.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/agentsession"
	"github.com/cnlangzi/nightme/internal/agentsession/agentstest"
	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/command"
)

// seedPendingReview gives the chat the record of a review that is not
// over: two groups finished and found something, one failed.
func seedPendingReview(t *testing.T, f *Factory, cs *chatsession.ChatSession, chatID string) {
	t.Helper()
	f.record(chatID, "reviewer", reviewContext{cwd: cs.SelectedCwd()}, reviewRun{
		id: 1,
		outcomes: []reviewOutcome{
			{pattern: "group-1", source: "rules", files: []string{"a.go"}, sessionID: "sess-1"},
			{pattern: "group-2", source: "rules", files: []string{"b.go"}, sessionID: "sess-2"},
			{pattern: "group-3", source: "rules", files: []string{"c.go"}, err: errors.New("group 3 failed")},
		},
		contributions: []reviewContribution{
			{source: "rules", pattern: "group-1", text: "the findings of group 1", findings: []agent.ReviewFinding{{
				Path: "a.go", Line: "1", Severity: agent.SeverityHigh, Content: "the problem in a.go",
			}}},
			{source: "rules", pattern: "group-2", text: "the findings of group 2", findings: []agent.ReviewFinding{{
				Path: "b.go", Line: "2", Severity: agent.SeverityLow, Content: "the problem in b.go",
			}}},
		},
	})
}

// waitForDelivered waits until the chat's record says its findings
// reached the agent.
func waitForDelivered(t *testing.T, f *Factory, chatID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec, ok := f.lookup(chatID)
		if ok && rec.delivered {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the review was not delivered")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestHandle_SubmitDeliversTheFindingsOfTheGroupsThatFinished covers
// R1 and R13: the groups that failed are given up on, the findings of
// the groups that finished are delivered, and the card says which
// groups were abandoned.
func TestHandle_SubmitDeliversTheFindingsOfTheGroupsThatFinished(t *testing.T) {
	agents := newTestAgents(t)
	starter := &reviewFanoutStarter{
		name: "review-submit-agent",
		groups: []agent.ReviewPlanGroup{
			{Pattern: "**/*.go", Label: "**/*.go", Files: []string{"a.go"}},
			{Pattern: "**/*.ts", Label: "**/*.ts", Files: []string{"c.ts"}},
		},
		failed: 1,
	}
	agents.registry.Register(starter)

	em := newRecordingEmitter()
	const chatID = "review-submit-chat"
	cs, asDriver := newContinueChatSession(t, chatID, starter.name, t.TempDir(), em)
	cs.PromptEndBus = nil

	f := NewFactory()
	dispatchContinue(t, f, cs, chatID, "review")
	// The pending verdict is the last thing the review says.
	em.waitForOutReply(t, "/review --continue")
	waitUntilIdle(t, f, chatID)

	// Nothing reached the agent: the review is not over yet.
	if blocks := asDriver.blocks(); len(blocks) != 0 {
		t.Fatalf("the pending review injected %d blocks, want none:\n%s", len(blocks), blocks[0].Text)
	}

	// The user gives up on the failed group and takes what succeeded.
	dispatchContinue(t, f, cs, chatID, "review", "--submit")

	notice := em.waitForOutReply(t, "were abandoned")
	if !strings.Contains(notice.Text, "1 of 2 groups failed and were abandoned") {
		t.Errorf("the notice does not name the abandoned groups:\n%s", notice.Text)
	}
	if !strings.Contains(notice.Text, "the findings of the other 1 were submitted") {
		t.Errorf("the notice does not say what became of the rest:\n%s", notice.Text)
	}

	// The agent got the findings of the group that finished.
	injected := waitForBlocks(t, asDriver, 1)[0].Text
	if !strings.Contains(injected, "the findings of group 2") {
		t.Errorf("the document does not carry the findings of the group that finished:\n%s", injected)
	}
	if strings.Contains(injected, "failed:") {
		t.Errorf("the document still carries the group that was given up on:\n%s", injected)
	}
	assertReviewFixInstruction(t, injected)

	// The card carries the findings of the groups that finished.
	verdict := em.waitForOutReply(t, "review · 1 subagent")
	if !strings.Contains(verdict.Text, "| file2.go:2 |") {
		t.Errorf("the table does not carry the findings of the group that finished:\n%s", verdict.Text)
	}
}

// TestHandle_SubmitIsFinal covers R2: the abandoned groups are gone
// for good — a continuation has nothing left to pick up.
func TestHandle_SubmitIsFinal(t *testing.T) {
	em := newRecordingEmitter()
	const chatID = "review-submit-final-chat"
	cs, _ := newContinueChatSession(t, chatID, "reviewer", t.TempDir(), em)
	cs.PromptEndBus = nil

	f := NewFactory()
	seedPendingReview(t, f, cs, chatID)

	dispatchContinue(t, f, cs, chatID, "review", "--submit")
	waitUntilIdle(t, f, chatID)

	// The failed group left the record.
	rec, ok := f.lookup(chatID)
	if !ok {
		t.Fatal("the record is gone")
	}
	for _, o := range rec.outcomes {
		if o.err != nil {
			t.Errorf("the record still holds the failed group %q", o.pattern)
		}
	}

	// A continuation has nothing to pick up.
	out := dispatchContinue(t, f, cs, chatID, "review", "-c")
	if !strings.Contains(out.Reply, "the last review completed — nothing to continue") {
		t.Errorf("the continuation does not say there is nothing left:\n%s", out.Reply)
	}
}

// TestHandle_SubmitWithoutAReview covers R6: a chat that never ran a
// review has nothing to submit.
func TestHandle_SubmitWithoutAReview(t *testing.T) {
	em := newRecordingEmitter()
	const chatID = "review-submit-empty-chat"
	cs, asDriver := newContinueChatSession(t, chatID, "reviewer", t.TempDir(), em)

	f := NewFactory()
	out := dispatchContinue(t, f, cs, chatID, "review", "--submit")

	if !strings.Contains(out.Reply, "no review to submit") {
		t.Errorf("the reply does not say there is nothing to submit:\n%s", out.Reply)
	}
	if blocks := asDriver.blocks(); len(blocks) != 0 {
		t.Errorf("the submission injected %d blocks, want none", len(blocks))
	}
}

// TestHandle_SubmitInAnotherContext covers R7: the findings of a
// review that ran in another conversation are not this chat's — there
// is nothing to submit.
func TestHandle_SubmitInAnotherContext(t *testing.T) {
	em := newRecordingEmitter()
	const chatID = "review-submit-context-chat"
	cs, asDriver := newContinueChatSession(t, chatID, "reviewer", t.TempDir(), em)

	f := NewFactory()
	seedPendingReview(t, f, cs, chatID)

	// The chat moved on to another workspace.
	if err := cs.SetSelectedCwd(t.TempDir()); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}

	out := dispatchContinue(t, f, cs, chatID, "review", "--submit")

	if !strings.Contains(out.Reply, "no review to submit") {
		t.Errorf("the reply does not say there is nothing to submit:\n%s", out.Reply)
	}
	if blocks := asDriver.blocks(); len(blocks) != 0 {
		t.Errorf("the submission injected %d blocks, want none", len(blocks))
	}
}

// TestHandle_SubmitAfterADeliveredReview covers R8: a review that was
// delivered is not handed over a second time.
func TestHandle_SubmitAfterADeliveredReview(t *testing.T) {
	agents := newTestAgents(t)
	starter := &reviewFanoutStarter{
		name: "review-submit-delivered-agent",
		groups: []agent.ReviewPlanGroup{
			{Pattern: "**/*.go", Label: "**/*.go", Files: []string{"a.go"}},
		},
	}
	agents.registry.Register(starter)

	em := newRecordingEmitter()
	const chatID = "review-submit-delivered-chat"
	cs, asDriver := newContinueChatSession(t, chatID, starter.name, t.TempDir(), em)
	cs.PromptEndBus = nil

	f := NewFactory()
	dispatchContinue(t, f, cs, chatID, "review")
	waitUntilIdle(t, f, chatID)
	waitForDelivered(t, f, chatID)
	waitForBlocks(t, asDriver, 1)

	out := dispatchContinue(t, f, cs, chatID, "review", "--submit")

	if !strings.Contains(out.Reply, "the last review was already submitted") {
		t.Errorf("the reply does not say the review was already submitted:\n%s", out.Reply)
	}
	time.Sleep(100 * time.Millisecond)
	if blocks := asDriver.blocks(); len(blocks) != 1 {
		t.Errorf("the agent received %d blocks, want the one of the review", len(blocks))
	}
}

// TestHandle_SubmitWhileAReviewRuns covers R9: a chat that is running
// a review cannot submit one — the two would fight over the same
// groups.
func TestHandle_SubmitWhileAReviewRuns(t *testing.T) {
	agents := newTestAgents(t)
	starter := &reviewFanoutStarter{
		name: "review-submit-busy-agent",
		groups: []agent.ReviewPlanGroup{
			{Pattern: "**/*.go", Label: "**/*.go", Files: []string{"a.go"}},
		},
		block: make(chan struct{}),
	}
	agents.registry.Register(starter)

	em := newRecordingEmitter()
	const chatID = "review-submit-busy-chat"
	cs, _ := newContinueChatSession(t, chatID, starter.name, t.TempDir(), em)

	f := NewFactory()
	dispatchContinue(t, f, cs, chatID, "review")
	// The plan line means the review is in flight.
	em.waitForOutReply(t, "review · ")

	out := dispatchContinue(t, f, cs, chatID, "review", "--submit")
	if !strings.Contains(out.Reply, "a review is already running in this chat") {
		t.Errorf("the reply does not say the chat is busy:\n%s", out.Reply)
	}

	close(starter.block)
	waitUntilIdle(t, f, chatID)
}

// TestHandle_SubmitWithEveryGroupFailed covers the edge case where
// nothing succeeded: there is nothing to hand over, and the failed
// groups are given up on all the same.
func TestHandle_SubmitWithEveryGroupFailed(t *testing.T) {
	em := newRecordingEmitter()
	const chatID = "review-submit-all-failed-chat"
	cs, asDriver := newContinueChatSession(t, chatID, "reviewer", t.TempDir(), em)
	cs.PromptEndBus = nil

	f := NewFactory()
	f.record(chatID, "reviewer", reviewContext{cwd: cs.SelectedCwd()}, reviewRun{
		id: 1,
		outcomes: []reviewOutcome{
			{pattern: "group-1", source: "rules", files: []string{"a.go"}, err: errors.New("group 1 failed")},
			{pattern: "group-2", source: "rules", files: []string{"b.go"}, err: errors.New("group 2 failed")},
		},
	})

	out := dispatchContinue(t, f, cs, chatID, "review", "--submit")

	if !strings.Contains(out.Reply, "no findings to submit") {
		t.Errorf("the reply does not say there is nothing to submit:\n%s", out.Reply)
	}
	if blocks := asDriver.blocks(); len(blocks) != 0 {
		t.Errorf("the submission injected %d blocks, want none", len(blocks))
	}
	// The failed groups left the record.
	rec, ok := f.lookup(chatID)
	if !ok {
		t.Fatal("the record is gone")
	}
	if len(rec.outcomes) != 0 {
		t.Errorf("the record still holds %d groups, want none", len(rec.outcomes))
	}
}

// TestHandle_SubmitOutcome covers R11 and R12: the settled message
// says the findings were submitted, names the groups that were given
// up on, and carries the count of them.
func TestHandle_SubmitOutcome(t *testing.T) {
	em := newRecordingEmitter()
	const chatID = "review-submit-outcome-chat"
	cs, _ := newContinueChatSession(t, chatID, "reviewer", t.TempDir(), em)
	cs.PromptEndBus = nil

	f := NewFactory()
	seedPendingReview(t, f, cs, chatID)

	// The dispatcher holds the message while the command runs and
	// releases it when the command returns.
	hold := cs.Hold("msg-1")
	ctx := chatsession.WithWork(context.Background(), hold)
	out, err := f.Handle(ctx, command.RuntimeServices{}, nil, cs, command.SlashInput{
		ChatID:    chatID,
		MessageID: "msg-1",
		Text:      "/review --submit",
		Args:      []string{"review", "--submit"},
	})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if out == nil {
		t.Fatal("Handle returned nil SlashOutput")
	}
	hold.Release()
	got := waitOutcome(t, em, 5*time.Second)
	assertOutcome(t, got, http.StatusOK, map[string]string{
		"abandoned":  "1",
		"unfinished": "0",
		"groups":     "2",
		"agent":      "reviewer",
	})
	if !strings.Contains(got.StatusText, "the review's findings were submitted") {
		t.Errorf("the settled message does not say the findings were submitted: %q", got.StatusText)
	}
	if !strings.Contains(got.StatusText, "1 of 3 groups failed and were abandoned") {
		t.Errorf("the settled message does not name the abandoned groups: %q", got.StatusText)
	}
}

// TestHandle_SubmitOnAFinishedReviewChangesNothing: a review whose
// groups all finished is over — its findings are with the agent or on
// their way, and handing them over again would give the agent the
// same document twice.
func TestHandle_SubmitOnAFinishedReviewChangesNothing(t *testing.T) {
	em := newRecordingEmitter()
	const chatID = "review-submit-finished-chat"
	cs, asDriver := newContinueChatSession(t, chatID, "reviewer", t.TempDir(), em)
	cs.PromptEndBus = nil

	f := NewFactory()
	// A review whose groups all finished: its findings are waiting to
	// be handed over.
	f.record(chatID, "reviewer", reviewContext{cwd: cs.SelectedCwd()}, reviewRun{
		id: 1,
		outcomes: []reviewOutcome{
			{pattern: "group-1", source: "rules", files: []string{"a.go"}, sessionID: "sess-1"},
		},
		contributions: []reviewContribution{
			{source: "rules", pattern: "group-1", text: "the findings of group 1", findings: []agent.ReviewFinding{{
				Path: "a.go", Line: "1", Severity: agent.SeverityHigh, Content: "the problem in a.go",
			}}},
		},
	})

	out := dispatchContinue(t, f, cs, chatID, "review", "--submit")

	if !strings.Contains(out.Reply, "the last review was already submitted") {
		t.Errorf("the reply does not say the review was already submitted:\n%s", out.Reply)
	}
	if blocks := asDriver.blocks(); len(blocks) != 0 {
		t.Errorf("the submission delivered %d blocks, want none", len(blocks))
	}
	// The findings stay in the record: the review's own delivery hands
	// them over.
	rec, ok := f.lookup(chatID)
	if !ok {
		t.Fatal("the record is gone")
	}
	if len(rec.findings) != 1 {
		t.Errorf("the record holds %d findings, want the one of the finished review", len(rec.findings))
	}
}

// TestHandle_SubmitQueuesTheFindingsWhenTheAgentIsBusy covers R10:
// the findings wait in the chat's queue instead of being refused, and
// they reach the agent when the busy turn ends.
func TestHandle_SubmitQueuesTheFindingsWhenTheAgentIsBusy(t *testing.T) {
	em := newRecordingEmitter()
	const chatID = "review-submit-busy-agent-chat"
	cs, asDriver := newContinueChatSession(t, chatID, "reviewer", t.TempDir(), em)

	// The agent is busy: a turn is in flight.
	as := cs.SelectedAgentSession()
	agentstest.SetCurrentPrompt(as, &agentsession.Prompt{ID: "p_busy", LastMessageID: "u_busy"})
	agentstest.SetIsReady(as, false)

	f := NewFactory()
	seedPendingReview(t, f, cs, chatID)

	dispatchContinue(t, f, cs, chatID, "review", "--submit")

	// The findings wait in the chat's queue: the agent has no room for
	// them yet.
	waitForQueueLen(t, cs, 1)
	if blocks := asDriver.blocks(); len(blocks) != 0 {
		t.Fatalf("the findings reached the busy agent: %d blocks", len(blocks))
	}

	// The busy turn ends: the findings become a turn of their own.
	agentstest.EndPrompt(as, agent.PromptEndClean)
	agentstest.WaitReady(as, time.Second)
	if err := cs.TryFlush(); err != nil {
		t.Fatalf("TryFlush: %v", err)
	}
	injected := waitForBlocks(t, asDriver, 1)[0].Text
	if !strings.Contains(injected, "the findings of group 1") {
		t.Errorf("the queued findings did not reach the agent:\n%s", injected)
	}
}

// TestHandle_SubmitShortForm covers R5: -s is --submit.
func TestHandle_SubmitShortForm(t *testing.T) {
	em := newRecordingEmitter()
	const chatID = "review-submit-short-chat"
	cs, asDriver := newContinueChatSession(t, chatID, "reviewer", t.TempDir(), em)
	cs.PromptEndBus = nil

	f := NewFactory()
	seedPendingReview(t, f, cs, chatID)

	dispatchContinue(t, f, cs, chatID, "review", "-s")

	notice := em.waitForOutReply(t, "were abandoned")
	if !strings.Contains(notice.Text, "1 of 3 groups failed and were abandoned") {
		t.Errorf("the notice does not name the abandoned groups:\n%s", notice.Text)
	}
	injected := waitForBlocks(t, asDriver, 1)[0].Text
	if !strings.Contains(injected, "the findings of group 1") {
		t.Errorf("the document does not carry the findings of the groups that finished:\n%s", injected)
	}
}
