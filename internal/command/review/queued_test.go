package review

// The delivery of a review through the chat's message queue.
//
// The findings wait in the queue when the agent session is busy, and
// they become a turn of their own when it is free. The message that
// carried the review settles when that turn ends.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/agentsession"
	"github.com/cnlangzi/nightme/internal/agentsession/agentstest"
	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/command"
	"github.com/cnlangzi/nightme/internal/messages"
	"github.com/cnlangzi/nightme/pkg/outcome"
)

// endPrompt publishes the prompt end of the turn that carries the
// review's findings: the delivery watches the chat's prompt-end bus
// for it.
func endPrompt(t *testing.T, cs *chatsession.ChatSession, msgID string) {
	t.Helper()
	cs.PromptEndBus.Publish(chatsession.PromptEndedEvent{
		ChatID:    cs.ChatID,
		UserMsgID: msgID,
		Reason:    agent.PromptEndClean,
	})
}

// waitForQueueLen waits until the chat's queue holds n messages.
func waitForQueueLen(t *testing.T, cs *chatsession.ChatSession, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for cs.QueueLen() != n {
		if time.Now().After(deadline) {
			t.Fatalf("the chat's queue holds %d messages, want %d", cs.QueueLen(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// dispatchReviewAs dispatches /review under its own message id: every
// command of a chat has its own.
func dispatchReviewAs(t *testing.T, f *Factory, cs *chatsession.ChatSession,
	chatID, msgID string, argv ...string) *command.SlashOutput {
	t.Helper()
	out, err := f.Handle(context.Background(), command.RuntimeServices{}, nil, cs, command.SlashInput{
		ChatID:    chatID,
		UserID:    "test-user",
		Text:      "/" + strings.Join(argv, " "),
		MessageID: msgID,
		Args:      argv,
	})
	if err != nil {
		t.Fatalf("Handle returned error: %v", err)
	}
	if out == nil {
		t.Fatal("Handle returned nil SlashOutput")
	}
	return out
}

// TestHandle_BusyAgentQueuesTheFindings: the agent session is busy
// when the review finishes — the findings wait in the chat's queue
// instead of being refused, and they reach the agent when the busy
// turn ends.
func TestHandle_BusyAgentQueuesTheFindings(t *testing.T) {
	agents := newTestAgents(t)
	starter := &reviewFanoutStarter{
		name: "review-busy-agent",
		groups: []agent.ReviewPlanGroup{
			{Pattern: "**/*.go", Label: "**/*.go", Files: []string{"a.go"}},
		},
	}
	agents.registry.Register(starter)

	em := newRecordingEmitter()
	const chatID = "review-busy-chat"
	cs, asDriver := newContinueChatSession(t, chatID, starter.name, t.TempDir(), em)

	// The agent is busy: a turn is in flight.
	as := cs.SelectedAgentSession()
	agentstest.SetCurrentPrompt(as, &agentsession.Prompt{ID: "p_busy", LastMessageID: "u_busy"})
	agentstest.SetIsReady(as, false)

	f := NewFactory()
	dispatchContinue(t, f, cs, chatID, "review")

	// The findings wait in the chat's queue: the agent has no room
	// for them yet.
	waitForQueueLen(t, cs, 1)
	if blocks := asDriver.blocks(); len(blocks) != 0 {
		t.Fatalf("the findings reached the busy agent: %d blocks", len(blocks))
	}

	// The card says the findings are on their way.
	verdict := em.waitForOutReply(t, "queued for the agent")
	if !strings.Contains(verdict.Text, "| path |") {
		t.Errorf("the queued card carries no findings table:\n%s", verdict.Text)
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

// TestHandle_TheFindingsAreTheirOwnTurn: the findings are a barrier —
// they do not merge with the user messages that wait next to them in
// the queue.
func TestHandle_TheFindingsAreTheirOwnTurn(t *testing.T) {
	agents := newTestAgents(t)
	starter := &reviewFanoutStarter{
		name: "review-barrier-agent",
		groups: []agent.ReviewPlanGroup{
			{Pattern: "**/*.go", Label: "**/*.go", Files: []string{"a.go"}},
		},
	}
	agents.registry.Register(starter)

	em := newRecordingEmitter()
	const chatID = "review-barrier-chat"
	cs, asDriver := newContinueChatSession(t, chatID, starter.name, t.TempDir(), em)

	// The agent is busy: the user message waits in the queue.
	as := cs.SelectedAgentSession()
	agentstest.SetCurrentPrompt(as, &agentsession.Prompt{ID: "p_busy", LastMessageID: "u_busy"})
	agentstest.SetIsReady(as, false)
	if err := cs.QueueUserMessage(chatsession.Message{
		ID:     "u_user",
		ChatID: chatID,
		Blocks: []agent.ContentBlock{{Type: agent.ContentText, Text: "the user's message"}},
	}); err != nil {
		t.Fatalf("QueueUserMessage: %v", err)
	}

	f := NewFactory()
	dispatchContinue(t, f, cs, chatID, "review")
	waitForQueueLen(t, cs, 2)

	// The busy turn ends: the queue drains. The user message is one
	// turn, the findings are another.
	agentstest.EndPrompt(as, agent.PromptEndClean)
	agentstest.WaitReady(as, time.Second)
	if err := cs.TryFlush(); err != nil {
		t.Fatalf("TryFlush: %v", err)
	}
	// The first turn is over: the findings are the next batch.
	agentstest.SetIsReady(as, true)
	if err := cs.TryFlush(); err != nil {
		t.Fatalf("TryFlush: %v", err)
	}
	blocks := waitForBlocks(t, asDriver, 2)
	if !strings.Contains(blocks[0].Text, "the user's message") {
		t.Errorf("the first turn does not carry the user's message:\n%s", blocks[0].Text)
	}
	if !strings.Contains(blocks[1].Text, "the findings of group 1") {
		t.Errorf("the second turn does not carry the findings:\n%s", blocks[1].Text)
	}
}

// TestHandle_TheSettledMessageWaitsForTheTurn: the message that
// carried the review settles when the turn that carries the findings
// ends — and it carries the review's verdict.
func TestHandle_TheSettledMessageWaitsForTheTurn(t *testing.T) {
	agents := newTestAgents(t)
	starter := &reviewFanoutStarter{
		name: "review-settle-agent",
		groups: []agent.ReviewPlanGroup{
			{Pattern: "**/*.go", Label: "**/*.go", Files: []string{"a.go"}},
		},
	}
	agents.registry.Register(starter)

	em := newRecordingEmitter()
	const chatID = "review-settle-chat"
	cs, asDriver := newContinueChatSession(t, chatID, starter.name, t.TempDir(), em)

	f := NewFactory()
	dispatchContinue(t, f, cs, chatID, "review")
	waitForBlocks(t, asDriver, 1)

	// The turn is still running: the message has not settled.
	if got := settledOutcome(em); got != nil {
		t.Fatalf("the message settled before the turn ended: %+v", got)
	}

	endPrompt(t, cs, "msg-1")

	got := waitOutcome(t, em, 5*time.Second)
	if got.Status != 200 {
		t.Errorf("outcome status = %d, want 200", got.Status)
	}
	if got.Data[BoolKeyDelivered] != "true" {
		t.Errorf("the outcome says delivered=%q, want true", got.Data[BoolKeyDelivered])
	}
	if got.Data[BoolKeyQueued] != "true" {
		t.Errorf("the outcome says queued=%q, want true", got.Data[BoolKeyQueued])
	}
	if got.StatusText == "" {
		t.Error("the settled outcome carries no words")
	}
}

// TestHandle_TwoReviewsQueueTwoDocuments: two reviews in a row — each
// document carries the findings of its own round, and neither carries
// the other's.
func TestHandle_TwoReviewsQueueTwoDocuments(t *testing.T) {
	agents := newTestAgents(t)
	starter := &reviewFanoutStarter{
		name: "review-two-rounds-agent",
		groups: []agent.ReviewPlanGroup{
			{Pattern: "**/*.go", Label: "**/*.go", Files: []string{"a.go"}},
		},
		suffix: "of the first round",
	}
	agents.registry.Register(starter)

	em := newRecordingEmitter()
	const chatID = "review-two-rounds-chat"
	cs, asDriver := newContinueChatSession(t, chatID, starter.name, t.TempDir(), em)
	as := cs.SelectedAgentSession()

	f := NewFactory()
	dispatchReviewAs(t, f, cs, chatID, "msg-1", "review")
	waitForBlocks(t, asDriver, 1)

	// The second review runs with its own findings.
	starter.mu.Lock()
	starter.suffix = "of the second round"
	starter.mu.Unlock()
	dispatchReviewAs(t, f, cs, chatID, "msg-2", "review")
	// The first turn is still running: the second delivery waits in
	// the chat's queue.
	waitForQueueLen(t, cs, 1)

	// The first turn ends: the second delivery becomes a turn of its
	// own.
	agentstest.SetIsReady(as, true)
	if err := cs.TryFlush(); err != nil {
		t.Fatalf("TryFlush: %v", err)
	}
	blocks := waitForBlocks(t, asDriver, 2)
	if !strings.Contains(blocks[0].Text, "of the first round") {
		t.Errorf("the first document does not carry the first round:\n%s", blocks[0].Text)
	}
	if strings.Contains(blocks[0].Text, "of the second round") {
		t.Errorf("the first document carries the second round:\n%s", blocks[0].Text)
	}
	if !strings.Contains(blocks[1].Text, "of the second round") {
		t.Errorf("the second document does not carry the second round:\n%s", blocks[1].Text)
	}
	if strings.Contains(blocks[1].Text, "of the first round") {
		t.Errorf("the second document repeats the first round:\n%s", blocks[1].Text)
	}
}

// TestHandle_AbortWithdrawsTheQueuedFindings: the findings of an
// aborted review do not reach the agent — they leave the chat's
// queue — and the message that carried the review settles as aborted.
func TestHandle_AbortWithdrawsTheQueuedFindings(t *testing.T) {
	agents := newTestAgents(t)
	starter := &reviewFanoutStarter{
		name: "review-abort-queued-agent",
		groups: []agent.ReviewPlanGroup{
			{Pattern: "**/*.go", Label: "**/*.go", Files: []string{"a.go"}},
		},
	}
	agents.registry.Register(starter)

	em := newRecordingEmitter()
	const chatID = "review-abort-queued-chat"
	cs, _ := newContinueChatSession(t, chatID, starter.name, t.TempDir(), em)

	// The agent is busy: the findings wait in the queue.
	as := cs.SelectedAgentSession()
	agentstest.SetCurrentPrompt(as, &agentsession.Prompt{ID: "p_busy", LastMessageID: "u_busy"})
	agentstest.SetIsReady(as, false)

	f := NewFactory()
	dispatchReviewAs(t, f, cs, chatID, "msg-1", "review")
	waitForQueueLen(t, cs, 1)

	// The user aborts: the findings leave the queue.
	out := dispatchReviewAs(t, f, cs, chatID, "msg-2", "review", "--abort")
	if !strings.Contains(out.Reply, "withdrew the queued findings") {
		t.Fatalf("the abort did not withdraw the queued findings: %q", out.Reply)
	}
	waitForQueueLen(t, cs, 0)

	// The message that carried the review settles as aborted.
	got := waitOutcome(t, em, 5*time.Second)
	if got.Success {
		t.Errorf("an aborted review is not a success: %+v", got)
	}
	if got.Data[BoolKeyDelivered] != "false" {
		t.Errorf("the outcome says delivered=%q, want false", got.Data[BoolKeyDelivered])
	}

	// The findings stay in the record: the next review hands them
	// over.
	rec, ok := f.lookup(chatID)
	if !ok {
		t.Fatal("the review kept no record")
	}
	if len(rec.findings) != 1 {
		t.Errorf("the record holds %d findings, want the one that was withdrawn", len(rec.findings))
	}
}

// settledOutcome returns the settled outcome the emitter received, if
// there is one.
func settledOutcome(em *recordingEmitter) *outcome.Outcome {
	for _, msg := range em.messages() {
		if msg.Kind == messages.OutMessageSettled {
			return msg.Outcome
		}
	}
	return nil
}

// TestHandle_TheBaselineIsTakenWhenTheFindingsGoOut: the changes the
// agent made while the findings waited in the queue are not credited
// to the review — only the changes of the turn that carries the
// findings count.
func TestHandle_TheBaselineIsTakenWhenTheFindingsGoOut(t *testing.T) {
	dir := initGitRepo(t)
	agents := newTestAgents(t)
	starter := &reviewFanoutStarter{
		name: "review-baseline-agent",
		groups: []agent.ReviewPlanGroup{
			{Pattern: "**/*.go", Label: "**/*.go", Files: []string{"a.go"}},
		},
	}
	agents.registry.Register(starter)

	em := newRecordingEmitter()
	const chatID = "review-baseline-chat"
	cs, asDriver := newContinueChatSession(t, chatID, starter.name, dir, em)

	// The agent is busy: the findings wait in the queue.
	as := cs.SelectedAgentSession()
	agentstest.SetCurrentPrompt(as, &agentsession.Prompt{ID: "p_busy", LastMessageID: "u_busy"})
	agentstest.SetIsReady(as, false)

	f := NewFactory()
	dispatchContinue(t, f, cs, chatID, "review")
	waitForQueueLen(t, cs, 1)

	// The agent commits the fixes of the PREVIOUS round while the
	// findings wait.
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n\n// fixed earlier\n"), 0o644); err != nil {
		t.Fatalf("write the earlier fix: %v", err)
	}
	mustGit(t, dir, "add", "a.go")
	mustGit(t, dir, "commit", "-q", "-m", "fix: the previous round")

	// The busy turn ends: the baseline is taken now, with the earlier
	// fix already in.
	endPrompt(t, cs, "u_busy")
	agentstest.SetIsReady(as, true)
	if err := cs.TryFlush(); err != nil {
		t.Fatalf("TryFlush: %v", err)
	}
	waitForBlocks(t, asDriver, 1)

	// The turn that carries the findings ends without touching the
	// workspace: the earlier fix is not the review's doing.
	endPrompt(t, cs, "msg-1")

	got := waitOutcome(t, em, 5*time.Second)
	assertAddressed(t, got, "false")
}

// TestHandle_DroppedFindingsEndTheWatch: the chat drops the queued
// findings (/close, /new) — the watch ends with them, and their
// rounds go back into the record, so the next review hands them over.
func TestHandle_DroppedFindingsEndTheWatch(t *testing.T) {
	agents := newTestAgents(t)
	starter := &reviewFanoutStarter{
		name: "review-dropped-agent",
		groups: []agent.ReviewPlanGroup{
			{Pattern: "**/*.go", Label: "**/*.go", Files: []string{"a.go"}},
		},
	}
	agents.registry.Register(starter)

	em := newRecordingEmitter()
	const chatID = "review-dropped-chat"
	cs, _ := newContinueChatSession(t, chatID, starter.name, t.TempDir(), em)

	// The agent is busy: the findings wait in the queue.
	as := cs.SelectedAgentSession()
	agentstest.SetCurrentPrompt(as, &agentsession.Prompt{ID: "p_busy", LastMessageID: "u_busy"})
	agentstest.SetIsReady(as, false)

	f := NewFactory()
	dispatchContinue(t, f, cs, chatID, "review")
	waitForQueueLen(t, cs, 1)

	// The chat drops the queue.
	cs.DropQueue()

	// The delivery left the registry.
	f.mu.Lock()
	queued := len(f.queued[chatID])
	f.mu.Unlock()
	if queued != 0 {
		t.Errorf("the delivery stayed in the registry after the drop")
	}

	// The findings went back into the record: the next review hands
	// them over.
	rec, ok := f.lookup(chatID)
	if !ok {
		t.Fatal("the review kept no record")
	}
	if len(rec.queuedRounds) != 0 {
		t.Errorf("the record still marks %d rounds as queued", len(rec.queuedRounds))
	}
	if len(rec.findings) != 1 {
		t.Errorf("the record holds %d findings, want the one that was dropped", len(rec.findings))
	}
}
