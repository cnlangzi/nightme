// Tests for the answer card the watcher re-sends when a request goes
// unanswered, and for the decline it sends when nobody answers it.

package chatsession

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/messages"
)

// questionRequest is a pending request the bridge keeps its payload
// for — the shape the ACP bridge reports.
func questionRequest() agent.PendingRequest {
	return agent.PendingRequest{
		ID:   "acp:1",
		Kind: agent.PermissionKindQuestion,
		Tool: "AskUserQuestion",
		Request: &agent.AgentPermissionRequest{
			Tool:    "AskUserQuestion",
			Action:  "Which database?",
			Options: []string{"postgres", "sqlite"},
			Questions: []agent.AgentPermissionQuestion{
				{ID: "q1", Question: "Which database?", Options: []string{"postgres", "sqlite"}},
			},
			Kind:      agent.PermissionKindQuestion,
			RequestID: "acp:1",
		},
	}
}

// questionCards returns the question cards the chat sent.
func questionCards(em *testEmitter) []messages.Choice {
	var out []messages.Choice
	for _, msg := range em.Sent {
		if msg.Kind == messages.OutChoice && msg.Choice != nil && msg.Choice.Kind == messages.ChoiceKindQuestion {
			out = append(out, *msg.Choice)
		}
	}
	return out
}

// TestCheckPendingRequests_ResendsTheAnswerCard pins R4: a request
// the bridge keeps its payload for is answered by the user, so the
// card the user answers is re-sent instead of a confirmation card
// about a stuck session.
func TestCheckPendingRequests_ResendsTheAnswerCard(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	cs.WithPendingRequestTimeout(time.Minute)
	now := time.Now()
	pending := questionRequest()
	pending.Since = now.Add(-90 * time.Second)
	sp.current().setPending(pending)

	cs.CheckPendingRequests(now)

	cards := confirmationCards(em)
	if len(cards) != 1 {
		t.Fatalf("cards = %d, want the re-sent answer card", len(cards))
	}
	card := cards[0]
	if card.Kind != messages.ChoiceKindQuestion {
		t.Errorf("Kind = %v, want a question card", card.Kind)
	}
	if len(card.Questions) != 1 || card.Questions[0].Question != "Which database?" {
		t.Errorf("Questions = %+v, want the original question", card.Questions)
	}
	if len(card.Options) != 2 || card.Options[0].Label != "postgres" {
		t.Errorf("Options = %+v, want the original options", card.Options)
	}
	if strings.Contains(card.Title, "stuck") || strings.Contains(card.Body, "stuck") {
		t.Errorf("card = %+v, want the question and not a stuck-session notice", card)
	}
	if strings.Contains(replies(em), "stuck") {
		t.Errorf("replies = %q, want no stuck-session notice", replies(em))
	}
}

// TestCheckPendingRequests_ResentCardAnswersItsOwnRequest pins R3:
// the card names the request it re-sends, so a click answers that
// request and leaves the others alone.
func TestCheckPendingRequests_ResentCardAnswersItsOwnRequest(t *testing.T) {
	mgr, cs, sp, em := newPendingChatWithManager(t)
	cs.WithPendingRequestTimeout(time.Minute)
	now := time.Now()
	first := questionRequest()
	first.Since = now.Add(-90 * time.Second)
	second := agent.PendingRequest{
		ID:    "acp:2",
		Kind:  agent.PermissionKindApproval,
		Tool:  "Bash",
		Since: now.Add(-90 * time.Second),
	}
	sp.current().setPending(first, second)

	cs.CheckPendingRequests(now)

	cards := questionCards(em)
	if len(cards) != 1 {
		t.Fatalf("question cards = %d, want one", len(cards))
	}
	asID, key, ok := agent.ParseKeyedChoiceRequestID(cards[0].RequestID)
	if !ok {
		t.Fatalf("RequestID = %q, want a keyed card id", cards[0].RequestID)
	}
	if key != "acp:1" {
		t.Errorf("key = %q, want acp:1", key)
	}
	if asID != cs.SelectedAgentSession().ID {
		t.Errorf("as_id = %q, want %q", asID, cs.SelectedAgentSession().ID)
	}
	if err := mgr.SendPermissionFor(cs.ChatID, asID, key, "postgres"); err != nil {
		t.Fatalf("SendPermissionFor: %v", err)
	}
	got := sp.current().answeredByKey()
	if len(got) != 1 || got[0] != "acp:1=postgres" {
		t.Fatalf("answers = %v, want only the re-sent request answered", got)
	}
}

// TestCheckPendingRequests_ResendsOneCardPerRequest pins R5: one
// re-sent card per request, however often the watcher polls.
func TestCheckPendingRequests_ResendsOneCardPerRequest(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	cs.WithPendingRequestTimeout(time.Minute)
	now := time.Now()
	pending := questionRequest()
	pending.Since = now.Add(-90 * time.Second)
	sp.current().setPending(pending)

	for i := 0; i < 5; i++ {
		cs.CheckPendingRequests(now.Add(time.Duration(i) * time.Minute))
	}
	if cards := questionCards(em); len(cards) != 1 {
		t.Fatalf("question cards = %d, want one", len(cards))
	}
}

// TestCheckPendingRequests_DeclinesAnUnansweredRequest pins R6: a
// request nobody answered by the second threshold is declined, so the
// agent stops waiting for it. The answer says "nobody answered" — it
// is never one of the request's own options.
func TestCheckPendingRequests_DeclinesAnUnansweredRequest(t *testing.T) {
	cs, sp, _ := newPendingChat(t)
	cs.WithPendingRequestTimeout(time.Minute)
	now := time.Now()
	pending := questionRequest()
	pending.Since = now.Add(-90 * time.Second)
	sp.current().setPending(pending)

	// Past the first threshold but short of the second: the card is
	// re-sent, the request still waits.
	cs.CheckPendingRequests(now)
	if got := sp.current().answeredByKey(); len(got) != 0 {
		t.Fatalf("answers = %v, want none before the second threshold", got)
	}

	cs.CheckPendingRequests(now.Add(2 * time.Minute))
	got := sp.current().answeredByKey()
	if len(got) != 1 || got[0] != "acp:1=" {
		t.Fatalf("answers = %v, want the request declined with an empty answer", got)
	}
}

// TestCheckPendingRequests_FreshRequestIsLeftAlone pins that a
// request the user still has time to answer is left alone.
func TestCheckPendingRequests_FreshRequestIsLeftAlone(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	cs.WithPendingRequestTimeout(time.Minute)
	now := time.Now()
	pending := questionRequest()
	pending.Since = now.Add(-10 * time.Second)
	sp.current().setPending(pending)

	cs.CheckPendingRequests(now)

	if cards := confirmationCards(em); len(cards) != 0 {
		t.Fatalf("cards = %d, want none for a request the user still has time to answer", len(cards))
	}
	if got := sp.current().answeredByKey(); len(got) != 0 {
		t.Fatalf("answers = %v, want none", got)
	}
}

// TestCheckPendingRequests_CardThatDidNotArriveIsSentAgain pins that a
// card the chat could not deliver is sent again: the user has no card
// to answer, so the request keeps its re-send budget.
func TestCheckPendingRequests_CardThatDidNotArriveIsSentAgain(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	cs.WithPendingRequestTimeout(time.Minute)
	now := time.Now()
	pending := questionRequest()
	pending.Since = now.Add(-90 * time.Second)
	sp.current().setPending(pending)

	em.SendErr = errors.New("channel unreachable")
	cs.CheckPendingRequests(now)
	if cards := questionCards(em); len(cards) != 1 {
		t.Fatalf("question cards = %d, want the failed attempt", len(cards))
	}

	em.SendErr = nil
	cs.CheckPendingRequests(now.Add(time.Minute))
	if cards := questionCards(em); len(cards) != 2 {
		t.Fatalf("question cards = %d, want the card sent again", len(cards))
	}
}

// TestCheckPendingRequests_FirstObservationGetsItsOwnWindow pins that
// a request the watcher sees for the first time long after it was
// queued is not declined in the same pass that re-sends its card: the
// card would arrive already dead.
func TestCheckPendingRequests_FirstObservationGetsItsOwnWindow(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	cs.WithPendingRequestTimeout(time.Minute)
	now := time.Now()
	pending := questionRequest()
	pending.Since = now.Add(-30 * time.Minute)
	sp.current().setPending(pending)

	cs.CheckPendingRequests(now)

	if cards := questionCards(em); len(cards) != 1 {
		t.Fatalf("question cards = %d, want the re-sent answer card", len(cards))
	}
	if got := sp.current().answeredByKey(); len(got) != 0 {
		t.Fatalf("answers = %v, want the request left to the card", got)
	}

	// A threshold after the card went out, the request is declined.
	cs.CheckPendingRequests(now.Add(time.Minute))
	got := sp.current().answeredByKey()
	if len(got) != 1 || got[0] != "acp:1=" {
		t.Fatalf("answers = %v, want the request declined after the card's window", got)
	}
}

// TestCheckPendingRequests_AnsweredRequestIsNotDeclined pins R6: a
// request the user answered is gone from the bridge's queue, so the
// watcher never declines it.
func TestCheckPendingRequests_AnsweredRequestIsNotDeclined(t *testing.T) {
	cs, sp, _ := newPendingChat(t)
	cs.WithPendingRequestTimeout(time.Minute)
	now := time.Now()
	pending := questionRequest()
	pending.Since = now.Add(-3 * time.Minute)
	sp.current().setPending(pending)

	// The user answers before the watcher polls again.
	sp.current().setPending()

	cs.CheckPendingRequests(now)
	if got := sp.current().answeredByKey(); len(got) != 0 {
		t.Fatalf("answers = %v, want none for an answered request", got)
	}
}

// TestCheckPendingRequests_UnkeyedRequestIsLeftAlone pins that a
// request the bridge cannot answer by key is neither re-sent nor
// declined: nothing could answer it.
func TestCheckPendingRequests_UnkeyedRequestIsLeftAlone(t *testing.T) {
	cs, sp, em := newPendingChat(t)
	cs.WithPendingRequestTimeout(time.Minute)
	now := time.Now()
	pending := questionRequest()
	pending.ID = ""
	pending.Since = now.Add(-3 * time.Minute)
	sp.current().setPending(pending)

	cs.CheckPendingRequests(now)
	if cards := confirmationCards(em); len(cards) != 0 {
		t.Fatalf("cards = %d, want none for a request without a key", len(cards))
	}
	if got := sp.current().answeredByKey(); len(got) != 0 {
		t.Fatalf("answers = %v, want none for a request without a key", got)
	}
}
