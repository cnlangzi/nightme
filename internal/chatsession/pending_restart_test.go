// Tests for the restart the confirmation card asks for: the session
// comes back, and the messages that queued behind the wedged turn go
// to the bridge that replaced it.

package chatsession

import (
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/agentsession/agentstest"
)

// TestAnswerHealRequest_RestartSendsQueuedMessagesToTheNewBridge
// pins that the messages queued behind a wedged turn reach the bridge
// that replaced the wedged one. The flush that runs while the old
// bridge is dying writes into a dead process, so the queue has to be
// flushed again once the session is back.
func TestAnswerHealRequest_RestartSendsQueuedMessagesToTheNewBridge(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	sp.current().setPending(overdueRequest())
	cs.CheckPendingRequests(time.Now())
	card := confirmationCards(em)[0]
	wedged := sp.current()

	// The agent is in a turn, so the message the user sends waits in
	// the queue instead of going to the bridge.
	as := cs.SelectedAgentSession()
	if err := as.Submit(&Prompt{Blocks: []agent.ContentBlock{{Text: "in-flight"}}}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := cs.QueueUserMessage(Message{
		ID:         "m-queued",
		ChatID:     cs.ChatID,
		Blocks:     []agent.ContentBlock{{Type: agent.ContentText, Text: "queued behind the wedged turn"}},
		ReceivedAt: time.Now(),
	}); err != nil {
		t.Fatalf("QueueUserMessage: %v", err)
	}
	if cs.QueueLen() != 1 {
		t.Fatalf("queue len = %d, want the message waiting", cs.QueueLen())
	}
	// The wedged bridge refuses the write: it is dying.
	wedged.failSend = true
	// The bridge that replaces it refuses its first write: it is
	// not accepting writes yet, so the queue has to be flushed again
	// once the session is back.
	sp.failSends = 1
	// The refused write puts the delivery into a backoff, and the
	// queue waits for it. The production backoff is a second; the
	// test does not need to wait that long.
	agentstest.SetRetryBaseDelay(as, 20*time.Millisecond)

	if !cs.AnswerHealRequest(card.RequestID, HealOptionRestart) {
		t.Fatal("AnswerHealRequest did not claim the click")
	}

	if sp.count() < 2 {
		t.Fatalf("spawns = %d, want the session respawned", sp.count())
	}
	replacement := sp.at(1)
	if replacement == nil {
		t.Fatal("the replacement bridge is missing")
	}
	if !waitFor(func() bool {
		return strings.Contains(replacement.sentText(), "queued behind the wedged turn")
	}, 5*time.Second) {
		t.Errorf("the new bridge received %q, want the queued message", replacement.sentText())
	}
	if got := wedged.sentText(); strings.Contains(got, "queued behind the wedged turn") {
		t.Errorf("the wedged bridge received %q, want the queued message to wait for the new bridge", got)
	}
}
