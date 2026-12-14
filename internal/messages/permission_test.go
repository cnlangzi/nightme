// Tests for the card a permission request becomes.

package messages

import (
	"testing"

	"github.com/cnlangzi/nightme/internal/agent"
)

// TestChoiceFromPermission_Question pins the mapping of a
// questionnaire onto a card: the question and its options, and the
// key the bridge answers the request by.
func TestChoiceFromPermission_Question(t *testing.T) {
	card := ChoiceFromPermission("chat1", "as1", &agent.AgentPermissionRequest{
		Tool:      "AskUserQuestion",
		Action:    "Which database?",
		Options:   []string{"postgres", "sqlite"},
		OptionIDs: []string{"pg", "lite"},
		Questions: []agent.AgentPermissionQuestion{
			{
				ID:       "q1",
				Header:   "DB",
				Question: "Which database?",
				Options:  []string{"postgres", "sqlite"},
				Multi:    true,
				Required: true,
			},
		},
		Kind:      agent.PermissionKindQuestion,
		RequestID: "acp:1",
	})
	if card == nil {
		t.Fatal("ChoiceFromPermission returned no card")
	}
	if card.Kind != ChoiceKindQuestion {
		t.Errorf("Kind = %v, want a question card", card.Kind)
	}
	if card.Title != "Action Needed" {
		t.Errorf("Title = %q, want Action Needed", card.Title)
	}
	if card.Body != "AskUserQuestion: Which database?" {
		t.Errorf("Body = %q, want the tool and the action", card.Body)
	}
	if len(card.Questions) != 1 {
		t.Fatalf("Questions = %+v, want the asked question", card.Questions)
	}
	q := card.Questions[0]
	if q.ID != "q1" || q.Header != "DB" || q.Question != "Which database?" {
		t.Errorf("question = %+v, want the asked question", q)
	}
	if !q.Multi || !q.Required {
		t.Errorf("question = %+v, want the multi and required flags", q)
	}
	if len(q.Options) != 2 || q.Options[0].ID != "postgres" || q.Options[0].Label != "postgres" {
		t.Errorf("question options = %+v, want the offered options", q.Options)
	}
	if len(card.Options) != 2 || card.Options[0].Label != "postgres" {
		t.Errorf("Options = %+v, want the first question's options", card.Options)
	}
	asID, key, ok := agent.ParseKeyedChoiceRequestID(card.RequestID)
	if !ok || asID != "as1" || key != "acp:1" {
		t.Errorf("RequestID = %q, want a card naming as1 / acp:1", card.RequestID)
	}
}

// TestChoiceFromPermission_Approval pins the mapping of a tool
// approval onto a card: the option ids the agent wants back, the
// labels a human reads.
func TestChoiceFromPermission_Approval(t *testing.T) {
	card := ChoiceFromPermission("chat1", "as1", &agent.AgentPermissionRequest{
		Tool:      "Bash",
		Action:    "run ls",
		Options:   []string{"Allow once", "Reject"},
		OptionIDs: []string{"allow_once", "reject"},
		Kind:      agent.PermissionKindApproval,
		RequestID: "acp:2",
	})
	if card == nil {
		t.Fatal("ChoiceFromPermission returned no card")
	}
	if card.Kind != ChoiceKindPermission {
		t.Errorf("Kind = %v, want a permission card", card.Kind)
	}
	if card.Title != "Waiting for approval" {
		t.Errorf("Title = %q, want Waiting for approval", card.Title)
	}
	if len(card.Options) != 2 {
		t.Fatalf("Options = %+v, want the offered options", card.Options)
	}
	if card.Options[0].ID != "allow_once" || card.Options[0].Label != "Allow once" {
		t.Errorf("option = %+v, want the id and the label", card.Options[0])
	}
}

// TestChoiceFromPermission_UnkeyedRequest pins that a request the
// bridge cannot answer by key gets a card id that claims no request.
func TestChoiceFromPermission_UnkeyedRequest(t *testing.T) {
	card := ChoiceFromPermission("chat1", "as1", &agent.AgentPermissionRequest{
		Tool:    "Bash",
		Options: []string{"Allow once"},
	})
	if card == nil {
		t.Fatal("ChoiceFromPermission returned no card")
	}
	if _, _, ok := agent.ParseKeyedChoiceRequestID(card.RequestID); ok {
		t.Errorf("RequestID = %q, want an id that claims no request", card.RequestID)
	}
}

// TestChoiceFromPermission_NilRequest — a request that is not there
// has no card.
func TestChoiceFromPermission_NilRequest(t *testing.T) {
	if card := ChoiceFromPermission("chat1", "as1", nil); card != nil {
		t.Errorf("card = %+v, want none", card)
	}
}
