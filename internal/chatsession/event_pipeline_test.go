// Package chatsession — the per-AgentSession event pipeline must
// stay live while the chat drains its input queue.
//
// The drain hands the queued batch to the bridge, and the bridge
// does not necessarily answer right away: ACP's session/prompt
// resolves only when the turn settles. A drain that runs on the
// AgentSession's event dispatcher parks that dispatcher for the whole
// turn, and every later event of the AgentSession waits behind it —
// the agent looks silent until the turn ends.
package chatsession

import (
	"context"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/agentsession/agentstest"
)

// TestRouteEvent_QueueDrainDoesNotBlockEventPipeline verifies that
// the prompt-end drain runs off the event dispatcher: while the
// bridge holds the prompt, the next event of the same AgentSession
// still reaches the chat.
func TestRouteEvent_QueueDrainDoesNotBlockEventPipeline(t *testing.T) {
	cs := newChatSessionForTest("cs_test")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	as, fake := makeSpawnedAS(t, cs, "pi", ctx)
	defer as.Shutdown()

	cs.mu.Lock()
	cs.selectedAS = as
	cs.mu.Unlock()

	// The bridge holds the prompt until the test releases it.
	gate := make(chan struct{})
	defer close(gate)
	fake.BlockSend(gate)

	// A queued message, so the prompt-end drain has a batch to hand
	// to the bridge. Pushed straight into the queue: QueueUserMessage
	// would flush it right away.
	if err := cs.queue.Push(makeTestMessage(cs,
		[]agent.ContentBlock{{Type: agent.ContentText, Text: "queued"}}, "m_queued")); err != nil {
		t.Fatalf("Push: %v", err)
	}

	cs.attachAllPendingSubscriptions()

	delivered := make(chan AgentEventEnvelope, 1)
	cs.AgentEventBus.Subscribe(func(env AgentEventEnvelope) bool {
		select {
		case delivered <- env:
		default:
		}
		return false
	})

	// The turn ends: the drain hands the queued message to the
	// bridge, which holds it.
	pushEvent(as, EnrichedEvent{
		ChatID:         cs.ChatID,
		AgentSessionID: as.ID,
		Kind:           KindPromptEnded,
		Prompt: &Prompt{
			ID:            "p-1",
			LastMessageID: "m_queued",
			EndedAt:       time.Now(),
			EndReason:     PromptEndClean,
		},
	})

	if !waitFor(func() bool { return fake.SentCount() == 1 }, 5*time.Second) {
		t.Fatal("the prompt-end drain never reached the bridge")
	}

	// The bridge still holds the prompt. The next event of this
	// AgentSession must reach the chat anyway.
	pushEvent(as, EnrichedEvent{
		ChatID:         cs.ChatID,
		AgentSessionID: as.ID,
		Kind:           KindAgentEvent,
		AgentEvent:     &agent.AgentEvent{Kind: agent.EventAgentText, Text: "after"},
	})

	select {
	case env := <-delivered:
		if env.Event == nil || env.Event.Text != "after" {
			t.Fatalf("delivered event = %+v, want the text event", env.Event)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the event pipeline stalled while the queue drain waited on the bridge")
	}
}

// TestRouteEvent_QueueDrainsDoNotOverlap verifies that two drains
// never run at once: the queue marks a batch in-flight until the
// submit returns, so a second drain that peeked during that window
// would let the first one commit the second one's batch.
func TestRouteEvent_QueueDrainsDoNotOverlap(t *testing.T) {
	cs := newChatSessionForTest("cs_test")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	as, fake := makeSpawnedAS(t, cs, "pi", ctx)
	defer as.Shutdown()

	cs.mu.Lock()
	cs.selectedAS = as
	cs.mu.Unlock()

	gate := make(chan struct{})
	fake.BlockSend(gate)

	cs.attachAllPendingSubscriptions()

	// The first message: the prompt-end drain hands it to the
	// bridge, which holds it.
	if err := cs.queue.Push(makeTestMessage(cs,
		[]agent.ContentBlock{{Type: agent.ContentText, Text: "first"}}, "m_first")); err != nil {
		t.Fatalf("Push: %v", err)
	}
	agentstest.EndPrompt(as, PromptEndClean)
	if !waitFor(func() bool { return fake.SentCount() == 1 }, 5*time.Second) {
		t.Fatal("the first drain never reached the bridge")
	}

	// A second message arrives while the first drain is parked, and
	// a second prompt end asks for another drain.
	if err := cs.queue.Push(makeTestMessage(cs,
		[]agent.ContentBlock{{Type: agent.ContentText, Text: "second"}}, "m_second")); err != nil {
		t.Fatalf("Push: %v", err)
	}
	agentstest.EndPrompt(as, PromptEndClean)

	// The second drain must wait for the first one to hand its batch
	// back — the queue still owns that batch.
	time.Sleep(300 * time.Millisecond)
	if got := fake.SentCount(); got != 1 {
		t.Fatalf("bridge saw %d sends, want 1 — the second drain overlapped the first", got)
	}

	// The bridge lets the first turn go: the first drain commits and
	// the second one picks up what is left.
	close(gate)
	if !waitFor(func() bool { return fake.SentCount() == 2 }, 5*time.Second) {
		t.Fatalf("bridge saw %d sends, want 2", fake.SentCount())
	}
}
