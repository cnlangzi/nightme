package feishu

import (
	"context"
	"strings"
	"testing"
	"time"

	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"

	"github.com/cnlangzi/nightme/internal/messages"
)

// multiChoiceCard is a one-question card whose question takes more
// than one pick.
func multiChoiceCard(requestID string, required bool) *messages.Choice {
	return &messages.Choice{
		Title:     "Action Needed",
		Kind:      messages.ChoiceKindQuestion,
		RequestID: requestID,
		Questions: []messages.ChoiceQuestion{
			{
				ID:       "q1",
				Header:   "Pick",
				Question: "which ones?",
				Options:  qopts("A", "B", "C"),
				Multi:    true,
				Required: required,
			},
		},
	}
}

// multiClick fires a card.action.trigger for the given action.
func multiClick(t *testing.T, a *Adapter, chatID, msgID, requestID, action string, formValue map[string]any) *larkcallback.CardActionTriggerResponse {
	t.Helper()
	callbackAction := &larkcallback.CallBackAction{
		Value:     map[string]any{"action": action, "request_id": requestID},
		FormValue: formValue,
	}
	resp, err := a.handleCardAction(context.Background(), &larkcallback.CardActionTriggerEvent{
		Event: &larkcallback.CardActionTriggerRequest{
			Operator: &larkcallback.Operator{OpenID: "ou"},
			Action:   callbackAction,
			Context:  &larkcallback.Context{OpenChatID: chatID, OpenMessageID: msgID},
		},
	})
	if err != nil {
		t.Fatalf("handleCardAction(%s): %v", action, err)
	}
	return resp
}

func TestBuildInteractiveCard_MultiQuestionHasSubmitAndNoSkipWhenRequired(t *testing.T) {
	card := multiChoiceCard("req-multi", true)
	raw, err := buildInteractiveCard(card)
	if err != nil {
		t.Fatalf("buildInteractiveCard: %v", err)
	}
	if !strings.Contains(raw, `"action":"submit:"`) {
		t.Errorf("multi card must carry a submit action; got %s", raw)
	}
	if strings.Contains(raw, "skip:") {
		t.Errorf("required question must not render Skip; got %s", raw)
	}
	if !strings.Contains(raw, `"name":"submit_multi"`) {
		t.Errorf("multi submit button must have a name; got %s", raw)
	}
}

func TestBuildInteractiveCard_MultiQuestionKeepsSkipWhenOptional(t *testing.T) {
	card := multiChoiceCard("req-multi", false)
	raw, err := buildInteractiveCard(card)
	if err != nil {
		t.Fatalf("buildInteractiveCard: %v", err)
	}
	if !strings.Contains(raw, "skip:") {
		t.Errorf("optional question must keep Skip; got %s", raw)
	}
}

func TestBuildInteractiveCard_RequiredSingleQuestionHasNoSkip(t *testing.T) {
	card := &messages.Choice{
		Title:     "Action Needed",
		Kind:      messages.ChoiceKindQuestion,
		RequestID: "req-required-single",
		Questions: []messages.ChoiceQuestion{
			{ID: "q1", Question: "which?", Options: qopts("A", "B"), Required: true},
		},
	}
	raw, err := buildInteractiveCard(card)
	if err != nil {
		t.Fatalf("buildInteractiveCard: %v", err)
	}
	if strings.Contains(raw, "skip:") {
		t.Errorf("required question must not render Skip; got %s", raw)
	}
}

func TestHandleCardAction_MultiToggleDoesNotAdvance(t *testing.T) {
	a := testAdapter(t)
	const (
		wantMessageID = "om_card_multi"
		wantChatID    = "oc_multi"
		wantRequestID = "req-multi-toggle"
	)
	a.sendFunc = func(_ context.Context, _, _, _, _ string, _ bool) (string, error) {
		return wantMessageID, nil
	}
	var patches patchLog
	a.updateFunc = patches.hook()

	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: wantChatID,
		Choice: multiChoiceCard(wantRequestID, false),
	}); err != nil {
		t.Fatalf("Send(OutChoice): %v", err)
	}

	resp := multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "opt:A", nil)
	if resp == nil || resp.Toast == nil {
		t.Fatal("want toast on toggle")
	}
	card := callbackCardJSON(t, resp)
	if !strings.Contains(card, "✓ A") {
		t.Errorf("toggled option must render as selected; got %s", card)
	}
	if strings.Contains(card, `"tag":"form"`) == false {
		t.Errorf("toggle must keep the card interactive; got %s", card)
	}
	select {
	case <-a.Incoming():
		t.Fatal("toggle must not inbound an answer")
	case <-time.After(50 * time.Millisecond):
	}

	// Clicking the same option again clears it.
	resp = multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "opt:A", nil)
	card = callbackCardJSON(t, resp)
	if strings.Contains(card, "✓ A") {
		t.Errorf("second click must clear the selection; got %s", card)
	}
	if resp.Toast == nil || !strings.Contains(resp.Toast.Content, "已取消") {
		t.Errorf("toast = %+v, want the deselection to be named", resp.Toast)
	}
	select {
	case <-a.Incoming():
		t.Fatal("toggle must not inbound an answer")
	case <-time.After(50 * time.Millisecond):
	}

	_, patched := patches.wait(t, 2)
	if !strings.Contains(patched[0], "✓ A") {
		t.Errorf("PATCH must show the selected option; got %s", patched[0])
	}
	if strings.Contains(patched[1], "✓ A") {
		t.Errorf("PATCH must clear the selection; got %s", patched[1])
	}
}

func TestHandleCardAction_MultiSubmitSendsBatch(t *testing.T) {
	a := testAdapter(t)
	const (
		wantMessageID = "om_card_multi_submit"
		wantChatID    = "oc_multi_submit"
		wantRequestID = "req-multi-submit"
	)
	a.sendFunc = func(_ context.Context, _, _, _, _ string, _ bool) (string, error) {
		return wantMessageID, nil
	}
	a.updateFunc = func(_ context.Context, _, _ string) error { return nil }

	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: wantChatID,
		Choice: multiChoiceCard(wantRequestID, false),
	}); err != nil {
		t.Fatalf("Send(OutChoice): %v", err)
	}

	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "opt:A", nil)
	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "opt:C", nil)
	select {
	case <-a.Incoming():
		t.Fatal("toggles must not inbound an answer")
	case <-time.After(50 * time.Millisecond):
	}

	resp := multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "submit:", nil)
	if resp == nil || resp.Toast == nil {
		t.Fatal("want toast on submit")
	}
	var got messages.InboundMessage
	select {
	case got = <-a.Incoming():
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the batched inbound")
	}
	if got.Action == nil {
		t.Fatal("Action is nil on submit")
	}
	picks := decodePicks(t, got.Action.Option)
	if len(picks) != 1 || picks[0].ID != "q1" {
		t.Fatalf("picks = %+v", picks)
	}
	if len(picks[0].Selected) != 2 || picks[0].Selected[0] != "A" || picks[0].Selected[1] != "C" {
		t.Errorf("selected = %v, want [A C]", picks[0].Selected)
	}
}

func TestHandleCardAction_MultiSubmitKeepsCustomText(t *testing.T) {
	a := testAdapter(t)
	const (
		wantMessageID = "om_card_multi_custom"
		wantChatID    = "oc_multi_custom"
		wantRequestID = "req-multi-custom"
	)
	a.sendFunc = func(_ context.Context, _, _, _, _ string, _ bool) (string, error) {
		return wantMessageID, nil
	}
	a.updateFunc = func(_ context.Context, _, _ string) error { return nil }

	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: wantChatID,
		Choice: multiChoiceCard(wantRequestID, false),
	}); err != nil {
		t.Fatalf("Send(OutChoice): %v", err)
	}

	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "opt:A", nil)
	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "submit:", map[string]any{"custom": "还有别的"})

	var got messages.InboundMessage
	select {
	case got = <-a.Incoming():
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the batched inbound")
	}
	picks := decodePicks(t, got.Action.Option)
	if len(picks) != 1 {
		t.Fatalf("picks = %+v", picks)
	}
	if len(picks[0].Selected) != 1 || picks[0].Selected[0] != "A" {
		t.Errorf("selected = %v, want [A]", picks[0].Selected)
	}
	if picks[0].Custom != "还有别的" {
		t.Errorf("custom = %q", picks[0].Custom)
	}
}

func TestHandleCardAction_RequiredMultiRejectsEmptySubmit(t *testing.T) {
	a := testAdapter(t)
	const (
		wantMessageID = "om_card_multi_required"
		wantChatID    = "oc_multi_required"
		wantRequestID = "req-multi-required"
	)
	a.sendFunc = func(_ context.Context, _, _, _, _ string, _ bool) (string, error) {
		return wantMessageID, nil
	}
	a.updateFunc = func(_ context.Context, _, _ string) error { return nil }

	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: wantChatID,
		Choice: multiChoiceCard(wantRequestID, true),
	}); err != nil {
		t.Fatalf("Send(OutChoice): %v", err)
	}

	resp := multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "submit:", nil)
	if resp == nil || resp.Toast == nil {
		t.Fatal("want toast on rejected submit")
	}
	if resp.Toast.Content == "" {
		t.Error("rejected submit must explain itself")
	}
	select {
	case <-a.Incoming():
		t.Fatal("rejected submit must not inbound an answer")
	case <-time.After(50 * time.Millisecond):
	}
	// The card stays interactive so the user can pick and retry.
	if card := callbackCardJSON(t, resp); !strings.Contains(card, `"tag":"form"`) {
		t.Errorf("rejected submit must keep the form; got %s", card)
	}
}

func TestHandleCardAction_MultiSelectInWizardCard(t *testing.T) {
	a := testAdapter(t)
	const (
		wantMessageID = "om_card_multi_wiz"
		wantChatID    = "oc_multi_wiz"
		wantRequestID = "req-multi-wiz"
	)
	a.sendFunc = func(_ context.Context, _, _, _, _ string, _ bool) (string, error) {
		return wantMessageID, nil
	}
	a.updateFunc = func(_ context.Context, _, _ string) error { return nil }

	card := &messages.Choice{
		Title:     "Action Needed",
		Kind:      messages.ChoiceKindQuestion,
		RequestID: wantRequestID,
		Questions: []messages.ChoiceQuestion{
			{ID: "q-single", Header: "One", Question: "one?", Options: qopts("X", "Y")},
			{ID: "q-multi", Header: "Many", Question: "many?", Options: qopts("A", "B"), Multi: true},
		},
	}
	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: wantChatID,
		Choice: card,
	}); err != nil {
		t.Fatalf("Send(OutChoice): %v", err)
	}

	// The single-select question still advances on the first click.
	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "opt:X", nil)
	select {
	case <-a.Incoming():
		t.Fatal("the first step must not inbound an answer")
	case <-time.After(50 * time.Millisecond):
	}

	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "opt:A", nil)
	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "opt:B", nil)
	select {
	case <-a.Incoming():
		t.Fatal("the multi step must not inbound an answer before submit")
	case <-time.After(50 * time.Millisecond):
	}

	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "submit:", nil)
	var got messages.InboundMessage
	select {
	case got = <-a.Incoming():
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the batched inbound")
	}
	picks := decodePicks(t, got.Action.Option)
	if len(picks) != 2 {
		t.Fatalf("picks = %+v", picks)
	}
	if len(picks[0].Selected) != 1 || picks[0].Selected[0] != "X" {
		t.Errorf("single pick = %+v", picks[0])
	}
	if len(picks[1].Selected) != 2 || picks[1].Selected[0] != "A" || picks[1].Selected[1] != "B" {
		t.Errorf("multi pick = %+v", picks[1])
	}
}

func TestHandleCardAction_OptionalMultiEmptySubmitIsSkip(t *testing.T) {
	a := testAdapter(t)
	const (
		wantMessageID = "om_card_multi_skip"
		wantChatID    = "oc_multi_skip"
		wantRequestID = "req-multi-skip"
	)
	a.sendFunc = func(_ context.Context, _, _, _, _ string, _ bool) (string, error) {
		return wantMessageID, nil
	}
	a.updateFunc = func(_ context.Context, _, _ string) error { return nil }

	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: wantChatID,
		Choice: multiChoiceCard(wantRequestID, false),
	}); err != nil {
		t.Fatalf("Send(OutChoice): %v", err)
	}

	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "submit:", nil)
	var got messages.InboundMessage
	select {
	case got = <-a.Incoming():
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the batched inbound")
	}
	picks := decodePicks(t, got.Action.Option)
	if len(picks) != 1 || picks[0].ID != "q1" {
		t.Fatalf("picks = %+v", picks)
	}
	if len(picks[0].Selected) != 0 || picks[0].Custom != "" {
		t.Errorf("pick = %+v, want an empty answer", picks[0])
	}
}

func TestHandleCardAction_MultiWithOneOptionStillToggles(t *testing.T) {
	a := testAdapter(t)
	const (
		wantMessageID = "om_card_multi_one"
		wantChatID    = "oc_multi_one"
		wantRequestID = "req-multi-one"
	)
	a.sendFunc = func(_ context.Context, _, _, _, _ string, _ bool) (string, error) {
		return wantMessageID, nil
	}
	a.updateFunc = func(_ context.Context, _, _ string) error { return nil }

	card := multiChoiceCard(wantRequestID, false)
	card.Questions[0].Options = qopts("A")
	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: wantChatID,
		Choice: card,
	}); err != nil {
		t.Fatalf("Send(OutChoice): %v", err)
	}

	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "opt:A", nil)
	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "submit:", nil)
	var got messages.InboundMessage
	select {
	case got = <-a.Incoming():
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the batched inbound")
	}
	picks := decodePicks(t, got.Action.Option)
	if len(picks) != 1 || len(picks[0].Selected) != 1 || picks[0].Selected[0] != "A" {
		t.Errorf("picks = %+v, want [A]", picks)
	}
}

func TestHandleCardAction_StaleSubmitDoesNotSkipTheNextQuestion(t *testing.T) {
	a := testAdapter(t)
	const (
		wantMessageID = "om_card_multi_stale"
		wantChatID    = "oc_multi_stale"
		wantRequestID = "req-multi-stale"
	)
	a.sendFunc = func(_ context.Context, _, _, _, _ string, _ bool) (string, error) {
		return wantMessageID, nil
	}
	a.updateFunc = func(_ context.Context, _, _ string) error { return nil }

	card := &messages.Choice{
		Title:     "Action Needed",
		Kind:      messages.ChoiceKindQuestion,
		RequestID: wantRequestID,
		Questions: []messages.ChoiceQuestion{
			{ID: "q-multi", Header: "Many", Question: "many?", Options: qopts("A", "B"), Multi: true},
			{ID: "q-single", Header: "One", Question: "one?", Options: qopts("X", "Y")},
		},
	}
	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: wantChatID,
		Choice: card,
	}); err != nil {
		t.Fatalf("Send(OutChoice): %v", err)
	}

	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "opt:A", nil)
	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "submit:", nil)

	// A Submit left over from the multi step must not answer the
	// single-choice step that follows it.
	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "submit:", nil)
	select {
	case <-a.Incoming():
		t.Fatal("a stale submit must not inbound an answer")
	case <-time.After(50 * time.Millisecond):
	}

	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "opt:X", nil)
	var got messages.InboundMessage
	select {
	case got = <-a.Incoming():
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the batched inbound")
	}
	picks := decodePicks(t, got.Action.Option)
	if len(picks) != 2 {
		t.Fatalf("picks = %+v", picks)
	}
	if len(picks[1].Selected) != 1 || picks[1].Selected[0] != "X" {
		t.Errorf("single pick = %+v, want [X]", picks[1])
	}
}

func TestHandleCardAction_RequiredMultiRefusesSkip(t *testing.T) {
	a := testAdapter(t)
	const (
		wantMessageID = "om_card_multi_skip_required"
		wantChatID    = "oc_multi_skip_required"
		wantRequestID = "req-multi-skip-required"
	)
	a.sendFunc = func(_ context.Context, _, _, _, _ string, _ bool) (string, error) {
		return wantMessageID, nil
	}
	a.updateFunc = func(_ context.Context, _, _ string) error { return nil }

	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: wantChatID,
		Choice: multiChoiceCard(wantRequestID, true),
	}); err != nil {
		t.Fatalf("Send(OutChoice): %v", err)
	}

	multiClick(t, a, wantChatID, wantMessageID, wantRequestID, "skip:", nil)
	select {
	case <-a.Incoming():
		t.Fatal("a required question must not be skipped")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestEncodeQuestionPicks_NarrowsSingleChoice(t *testing.T) {
	card := &messages.Choice{
		Questions: []messages.ChoiceQuestion{{ID: "q1"}},
	}
	wiz := &choiceWizard{Step: 1, Picks: []string{messages.StoreQuestionMulti([]string{"A", "B"}, "")}}
	batch, warning := encodeQuestionPicks(card, wiz)
	if warning == "" {
		t.Error("want a warning for a narrowed single-choice question")
	}
	picks := decodePicks(t, batch)
	if len(picks) != 1 || len(picks[0].Selected) != 1 || picks[0].Selected[0] != "A" {
		t.Errorf("picks = %+v, want only the first option", picks)
	}
}
