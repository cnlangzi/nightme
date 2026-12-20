// Package agentsession — the prompt-end anchor of a turn.
//
// Every turn of the chat's agent session ends with a prompt-end
// event, and the event carries the message the turn belonged to. The
// chat layer waits on it: the message that carried the turn settles
// when the turn ends.
//
// Nothing overrides that anchor: the prompt's LastMessageID is the
// message, and the prompt-end event carries it verbatim.

package agentsession

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
)

// TestEndPrompt_WithoutCurrentPromptStillPublishes — a terminal event
// publishes KindPromptEnded even when no prompt is installed: the
// completion has to reach the channel either way.
func TestEndPrompt_WithoutCurrentPromptStillPublishes(t *testing.T) {
	as := makeBareAgentSession(t, "cursor", "/tmp")

	got := make(chan EnrichedEvent, 1)
	as.EventBus.Subscribe(func(e EnrichedEvent) bool {
		if e.Kind == KindPromptEnded {
			got <- e
		}
		return false
	})
	as.endPrompt(agent.PromptEndClean)

	select {
	case e := <-got:
		if e.UserMsgID != "" {
			t.Fatalf("UserMsgID = %q, want empty (no prompt carried a message)", e.UserMsgID)
		}
		if e.Prompt == nil {
			t.Fatal("the prompt-end event carries no prompt")
		}
		if e.PromptEnded == nil || e.PromptEnded.EndReason != agent.PromptEndClean {
			t.Fatalf("ended = %+v", e.PromptEnded)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("KindPromptEnded was not published")
	}
	if !as.IsReady() {
		t.Fatal("IsReady false after endPrompt")
	}
}

// TestEndPrompt_CarriesThePromptAnchor — the prompt-end of a turn
// carries the message the turn belonged to.
func TestEndPrompt_CarriesThePromptAnchor(t *testing.T) {
	as := makeBareAgentSession(t, "claude", "/tmp")
	p := &Prompt{ID: "p_turn", LastMessageID: "u_turn"}
	as.SetCurrentPrompt(p)

	as.EndPrompt(agent.PromptEndClean)

	if p.LastMessageID != "u_turn" {
		t.Fatalf("prompt LastMessageID = %q, want u_turn", p.LastMessageID)
	}
}

// TestEndPrompt_CarriesThePromptAnchorOnEveryReason — the anchor
// survives a non-clean end too: a turn that was stopped or killed
// still has to be recognisable by its message, or the settled signal
// would wait for a prompt-end that never comes.
func TestEndPrompt_CarriesThePromptAnchorOnEveryReason(t *testing.T) {
	for _, reason := range []agent.PromptEndReason{
		agent.PromptEndClean,
		agent.PromptEndError,
		agent.PromptEndUserStopped,
		agent.PromptEndUserKilled,
		agent.PromptEndProcessDied,
	} {
		as := makeBareAgentSession(t, "claude", "/tmp")
		p := &Prompt{ID: "p_turn", LastMessageID: "u_turn"}
		as.SetCurrentPrompt(p)

		as.EndPrompt(reason)

		if p.LastMessageID != "u_turn" {
			t.Errorf("reason %s: prompt LastMessageID = %q, want u_turn", reason, p.LastMessageID)
		}
	}
}

// TestClose_DeliversTheKilledPromptEnd checks that closing a
// session still delivers the prompt-end of the turn it killed.
//
// Close() stops the readpump BEFORE ending the prompt, so the
// prompt-end push races a closed stop channel. When the event was
// dropped, the message that carried the turn never settled — the
// chat layer waits on that prompt-end to close the message out.
func TestClose_DeliversTheKilledPromptEnd(t *testing.T) {
	as := NewAgentSession("as_kill", "cs_kill", "pi", "/tmp", nil)

	var got atomic.Int32
	as.EventBus.Subscribe(func(ev EnrichedEvent) bool {
		if ev.Kind == KindPromptEnded {
			got.Store(1)
		}
		return false
	})

	// A spawned session has a live readpump stop channel — Close()
	// closes it before ending the prompt.
	as.asMu.Lock()
	as.readpumpStop = make(chan struct{})
	as.asMu.Unlock()

	as.SetCurrentPrompt(&Prompt{ID: "p_inflight", LastMessageID: "om_inflight"})
	if err := as.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && got.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if got.Load() == 0 {
		t.Fatal("the killed turn's prompt-end never reached the event bus")
	}
}
