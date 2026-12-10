package telegram

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/messages"
)

// multiChoiceCard is a one-question card whose question takes more
// than one pick.
func multiChoiceCard(requestID string, required bool) *messages.Choice {
	return &messages.Choice{
		RequestID: requestID,
		Kind:      messages.ChoiceKindQuestion,
		Title:     "Pick",
		Questions: []messages.ChoiceQuestion{
			{
				ID:       "q1",
				Question: "which ones?",
				Options:  []messages.ChoiceOption{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}},
				Multi:    true,
				Required: required,
			},
		},
	}
}

// multiCallback fires a callback query with the given callback_data.
func multiCallback(t *testing.T, a *Adapter, state *ChoiceState, data string) {
	t.Helper()
	a.handleCallbackQuery(context.Background(), &CallbackQuery{
		ID:      "cb-" + data,
		From:    User{ID: 7},
		Message: &Message{MessageID: state.MessageID, Chat: Chat{ID: 100}},
		Data:    data,
	})
}

// keyboardButtons flattens the inline keyboard of a choice state.
func keyboardButtons(t *testing.T, a *Adapter, state *ChoiceState) []map[string]any {
	t.Helper()
	keyboard := a.choiceKeyboard(state)
	raw, err := json.Marshal(keyboard["inline_keyboard"])
	if err != nil {
		t.Fatalf("marshal keyboard: %v", err)
	}
	var rows [][]map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("unmarshal keyboard: %v", err)
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, row...)
	}
	return out
}

func TestChoiceKeyboard_MultiUsesToggleAndSubmit(t *testing.T) {
	a, _ := newTestAdapter(t)
	state := &ChoiceState{
		RequestID: "req-multi",
		Step:      0,
		Picks:     []string{""},
		Choice:    multiChoiceCard("req-multi", false),
	}
	buttons := keyboardButtons(t, a, state)
	var toggleData []string
	submit := false
	for _, button := range buttons {
		data, _ := button["callback_data"].(string)
		switch {
		case strings.HasPrefix(data, "t:"):
			toggleData = append(toggleData, data)
		case strings.HasPrefix(data, "s:"):
			submit = true
		}
	}
	if len(toggleData) != 2 {
		t.Fatalf("toggle buttons = %v, want 2", toggleData)
	}
	if !submit {
		t.Error("multi question must carry a submit button")
	}
}

func TestChoiceKeyboard_MultiMarksSelectedOption(t *testing.T) {
	a, _ := newTestAdapter(t)
	state := &ChoiceState{
		RequestID: "req-multi",
		Step:      0,
		Picks:     []string{messages.StoreQuestionMulti([]string{"a"}, "")},
		Choice:    multiChoiceCard("req-multi", false),
	}
	buttons := keyboardButtons(t, a, state)
	for _, button := range buttons {
		text, _ := button["text"].(string)
		data, _ := button["callback_data"].(string)
		if data == "t:"+shortID("req-multi")+":0" && !strings.HasPrefix(text, "✓") {
			t.Errorf("selected option = %q, want a check mark", text)
		}
		if data == "t:"+shortID("req-multi")+":1" && strings.HasPrefix(text, "✓") {
			t.Errorf("unselected option = %q, want no check mark", text)
		}
	}
}

func TestAdapter_HandleCallback_MultiTogglePersists(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.config.PollingTimeout = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer func() { _ = a.Stop(context.Background()) }()
	_ = a.Start(ctx)

	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		ChatID: "100",
		Kind:   messages.OutChoice,
		Choice: multiChoiceCard("req-multi", false),
	}); err != nil {
		t.Fatalf("send choice: %v", err)
	}
	state, _ := a.state.choiceByRequestID("req-multi")
	multiCallback(t, a, state, "t:"+shortID("req-multi")+":0")
	select {
	case msg := <-a.Incoming():
		t.Fatalf("toggle must not inbound an answer: %+v", msg)
	case <-time.After(50 * time.Millisecond):
	}

	stored, ok := a.state.choiceByRequestID("req-multi")
	if !ok {
		t.Fatal("choice state lost")
	}
	m, ok := messages.ParseStoredQuestionMulti(stored.Picks[0])
	if !ok {
		t.Fatalf("slot = %q, want a multi slot", stored.Picks[0])
	}
	if len(m.Selected) != 1 || m.Selected[0] != "a" {
		t.Errorf("selected = %v, want [a]", m.Selected)
	}

	// The state survives a daemon restart.
	if err := a.state.putTopic(&TopicState{
		ChatID:               stored.ChatID,
		TopicID:              stored.TopicID,
		PlaceholderMessageID: stored.MessageID,
	}); err != nil {
		t.Fatalf("putTopic: %v", err)
	}
	reloaded, err := newStateStore(filepath.Join(a.dataDir, "telegram_state.json"))
	if err != nil {
		t.Fatalf("newStateStore: %v", err)
	}
	persisted, ok := reloaded.choiceByRequestID("req-multi")
	if !ok {
		t.Fatal("choice state did not survive the restart")
	}
	m, ok = messages.ParseStoredQuestionMulti(persisted.Picks[0])
	if !ok {
		t.Fatalf("persisted slot = %q, want a multi slot", persisted.Picks[0])
	}
	if len(m.Selected) != 1 || m.Selected[0] != "a" {
		t.Errorf("persisted selected = %v, want [a]", m.Selected)
	}
}

func TestAdapter_HandleCallback_MultiSubmitSendsBatch(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.config.PollingTimeout = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer func() { _ = a.Stop(context.Background()) }()
	_ = a.Start(ctx)

	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		ChatID: "100",
		Kind:   messages.OutChoice,
		Choice: multiChoiceCard("req-multi", false),
	}); err != nil {
		t.Fatalf("send choice: %v", err)
	}
	state, _ := a.state.choiceByRequestID("req-multi")
	multiCallback(t, a, state, "t:"+shortID("req-multi")+":0")
	multiCallback(t, a, state, "t:"+shortID("req-multi")+":1")
	select {
	case msg := <-a.Incoming():
		t.Fatalf("toggle must not inbound an answer: %+v", msg)
	case <-time.After(50 * time.Millisecond):
	}

	multiCallback(t, a, state, "s:"+shortID("req-multi"))
	select {
	case msg := <-a.Incoming():
		if msg.Action == nil {
			t.Fatalf("expected action, got %+v", msg)
		}
		picks, err := messages.DecodeQuestionPicks(msg.Action.Option)
		if err != nil {
			t.Fatalf("decode picks: %v", err)
		}
		if len(picks) != 1 || picks[0].ID != "q1" {
			t.Fatalf("picks = %+v", picks)
		}
		if len(picks[0].Selected) != 2 || picks[0].Selected[0] != "a" || picks[0].Selected[1] != "b" {
			t.Errorf("selected = %v, want [a b]", picks[0].Selected)
		}
	case <-time.After(time.Second):
		t.Fatal("no inbound after submit")
	}
}

func TestAdapter_HandleCallback_RequiredMultiRejectsEmptySubmit(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.config.PollingTimeout = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer func() { _ = a.Stop(context.Background()) }()
	_ = a.Start(ctx)

	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		ChatID: "100",
		Kind:   messages.OutChoice,
		Choice: multiChoiceCard("req-multi", true),
	}); err != nil {
		t.Fatalf("send choice: %v", err)
	}
	state, _ := a.state.choiceByRequestID("req-multi")
	multiCallback(t, a, state, "s:"+shortID("req-multi"))
	select {
	case msg := <-a.Incoming():
		t.Fatalf("rejected submit must not inbound an answer: %+v", msg)
	case <-time.After(50 * time.Millisecond):
	}
	stored, _ := a.state.choiceByRequestID("req-multi")
	if stored.Settled {
		t.Error("rejected submit must not settle the prompt")
	}
}

func TestAdapter_HandleCallback_StaleSubmitDoesNotSkipTheNextQuestion(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.config.PollingTimeout = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer func() { _ = a.Stop(context.Background()) }()
	_ = a.Start(ctx)

	card := &messages.Choice{
		RequestID: "req-stale",
		Kind:      messages.ChoiceKindQuestion,
		Title:     "Pick",
		Questions: []messages.ChoiceQuestion{
			{ID: "q1", Question: "many?", Options: []messages.ChoiceOption{{ID: "a", Label: "A"}}, Multi: true},
			{ID: "q2", Question: "one?", Options: []messages.ChoiceOption{{ID: "x", Label: "X"}}},
		},
	}
	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		ChatID: "100",
		Kind:   messages.OutChoice,
		Choice: card,
	}); err != nil {
		t.Fatalf("send choice: %v", err)
	}
	state, _ := a.state.choiceByRequestID("req-stale")
	multiCallback(t, a, state, "t:"+shortID("req-stale")+":0")
	multiCallback(t, a, state, "s:"+shortID("req-stale"))

	// A Submit left over from the multi step must not answer the
	// single-choice step that follows it.
	multiCallback(t, a, state, "s:"+shortID("req-stale"))
	select {
	case msg := <-a.Incoming():
		t.Fatalf("a stale submit must not inbound an answer: %+v", msg)
	case <-time.After(50 * time.Millisecond):
	}

	multiCallback(t, a, state, "c:"+shortID("req-stale")+":0")
	select {
	case msg := <-a.Incoming():
		if msg.Action == nil {
			t.Fatalf("expected action, got %+v", msg)
		}
		picks, err := messages.DecodeQuestionPicks(msg.Action.Option)
		if err != nil {
			t.Fatalf("decode picks: %v", err)
		}
		if len(picks) != 2 {
			t.Fatalf("picks = %+v", picks)
		}
		if len(picks[1].Selected) != 1 || picks[1].Selected[0] != "x" {
			t.Errorf("single pick = %+v, want [x]", picks[1])
		}
	case <-time.After(time.Second):
		t.Fatal("no inbound after the single-choice pick")
	}
}

func TestAdapter_HandleCallback_MultiToggleTwiceUnselects(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.config.PollingTimeout = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer func() { _ = a.Stop(context.Background()) }()
	_ = a.Start(ctx)

	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		ChatID: "100",
		Kind:   messages.OutChoice,
		Choice: multiChoiceCard("req-multi", false),
	}); err != nil {
		t.Fatalf("send choice: %v", err)
	}
	state, _ := a.state.choiceByRequestID("req-multi")
	multiCallback(t, a, state, "t:"+shortID("req-multi")+":0")
	multiCallback(t, a, state, "t:"+shortID("req-multi")+":0")

	stored, _ := a.state.choiceByRequestID("req-multi")
	m, ok := messages.ParseStoredQuestionMulti(stored.Picks[0])
	if !ok {
		t.Fatalf("slot = %q, want a multi slot", stored.Picks[0])
	}
	if len(m.Selected) != 0 {
		t.Errorf("selected = %v, want empty", m.Selected)
	}
}
