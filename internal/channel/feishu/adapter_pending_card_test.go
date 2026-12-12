// Tests for the card snapshot a click carries back: a click whose
// request is gone can still tell the agent what was asked.

package feishu

import (
	"context"
	"testing"
	"time"

	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"

	"github.com/cnlangzi/nightme/internal/messages"
)

func TestHandleCardAction_OptCarriesTheClickedCard(t *testing.T) {
	a := testAdapter(t)

	const (
		wantChatID    = "oc_chat_pending"
		wantMessageID = "om_card_pending"
	)

	a.sendFunc = func(_ context.Context, _, _, _, _ string, _ bool) (string, error) {
		return wantMessageID, nil
	}
	var patches patchLog
	a.updateFunc = patches.hook()

	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: wantChatID,
		Choice: &messages.Choice{
			Title:     "Action Needed",
			Body:      "AskUserQuestion",
			Options:   qopts("postgres", "sqlite"),
			RequestID: "acp:7",
		},
	}); err != nil {
		t.Fatalf("Send(OutChoice): %v", err)
	}

	if _, err := a.handleCardAction(context.Background(), &larkcallback.CardActionTriggerEvent{
		Event: &larkcallback.CardActionTriggerRequest{
			Action: &larkcallback.CallBackAction{
				Value: map[string]any{
					"action":     "opt:postgres",
					"request_id": "acp:7",
				},
			},
			Context: &larkcallback.Context{
				OpenChatID:    wantChatID,
				OpenMessageID: wantMessageID,
			},
		},
	}); err != nil {
		t.Fatalf("handleCardAction: %v", err)
	}

	var got messages.InboundMessage
	select {
	case got = <-a.Incoming():
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for inbound Action")
	}
	if got.Action == nil {
		t.Fatal("Action is nil")
	}
	if got.Action.RequestID != "acp:7" {
		t.Errorf("RequestID = %q, want acp:7", got.Action.RequestID)
	}
	if got.Action.Card == nil {
		t.Fatal("Card is nil; the click carries no snapshot of what was asked")
	}
	if got.Action.Card.Body != "AskUserQuestion" {
		t.Errorf("Card.Body = %q, want the rendered card", got.Action.Card.Body)
	}
	if len(got.Action.Card.Options) != 2 {
		t.Errorf("Card.Options = %+v, want the rendered options", got.Action.Card.Options)
	}
}
