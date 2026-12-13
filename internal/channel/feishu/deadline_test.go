// Tests for the outbound deadlines: every send is bounded, a
// deadline is final, and the choice cards that block the agent are
// traced in the log.

package feishu

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/messages"
)

// TestSendContent_TimedOutSendIsNotRetried pins the two halves of
// the bound: the call comes back within the attempt timeout, and it
// comes back once — a deadline is final, because the request may
// already have reached Feishu.
func TestSendContent_TimedOutSendIsNotRetried(t *testing.T) {
	a := testAdapter(t)
	prev := feishuCallTimeout
	feishuCallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { feishuCallTimeout = prev })

	calls := 0
	a.sendFunc = func(ctx context.Context, _, _, _, _ string, _ bool) (string, error) {
		calls++
		<-ctx.Done()
		return "", ctx.Err()
	}

	started := time.Now()
	_, err := a.sendContent(context.Background(), "oc_test", "text", `{"text":"hi"}`, "", false)
	elapsed := time.Since(started)

	if err == nil {
		t.Fatal("sendContent returned no error for a send that never came back")
	}
	if calls != 1 {
		t.Errorf("send calls = %d, want 1 (a timeout is not retried)", calls)
	}
	if elapsed > 5*time.Second {
		t.Errorf("elapsed = %s, want the call bounded by the attempt timeout", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want a deadline error", err)
	}
}

// TestSendContent_TimedOutSendIsLogged pins that the timeout says
// which call ran out of time, on which chat, and for which message
// type.
func TestSendContent_TimedOutSendIsLogged(t *testing.T) {
	a := testAdapter(t)
	var buf bytes.Buffer
	a.SetLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	prev := feishuCallTimeout
	feishuCallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { feishuCallTimeout = prev })

	a.sendFunc = func(ctx context.Context, _, _, _, _ string, _ bool) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}

	if _, err := a.sendContent(context.Background(), "oc_test", "text", `{"text":"hi"}`, "", false); err == nil {
		t.Fatal("sendContent returned no error for a send that never came back")
	}

	logs := buf.String()
	for _, want := range []string{
		"feishu: outbound call timed out",
		"op=send",
		"chat_id=oc_test",
		"msg_type=text",
		"elapsed_ms=",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs = %q, want them to carry %q", logs, want)
		}
	}
}

// TestSendContent_CallerDeadlineWins pins that the bound never
// extends what the caller asked for: a caller that brings its own
// earlier deadline keeps it.
func TestSendContent_CallerDeadlineWins(t *testing.T) {
	a := testAdapter(t)

	calls := 0
	a.sendFunc = func(ctx context.Context, _, _, _, _ string, _ bool) (string, error) {
		calls++
		<-ctx.Done()
		return "", ctx.Err()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	started := time.Now()
	if _, err := a.sendContent(ctx, "oc_test", "text", `{"text":"hi"}`, "", false); err == nil {
		t.Fatal("sendContent returned no error for a send that never came back")
	}
	elapsed := time.Since(started)

	if elapsed > 5*time.Second {
		t.Errorf("elapsed = %s, want the caller's deadline to win", elapsed)
	}
	if calls != 1 {
		t.Errorf("send calls = %d, want 1 (a timeout is not retried)", calls)
	}
}

// TestSend_ChoiceCardIsLogged pins that the card that blocks the
// agent until the user answers leaves a trace: which request it
// belongs to, how big it was, and how long the send took.
func TestSend_ChoiceCardIsLogged(t *testing.T) {
	a := testAdapter(t)
	var buf bytes.Buffer
	a.SetLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	a.sendFunc = func(_ context.Context, _, _, _, _ string, _ bool) (string, error) {
		return "om_card_test", nil
	}

	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: "oc_test",
		Choice: &messages.Choice{
			Title:     "Action Needed",
			Body:      "Allow Bash?",
			Options:   messages.ChoiceOptionsFromLabels([]string{"allow", "deny"}),
			RequestID: "acp:7",
		},
	}); err != nil {
		t.Fatalf("Send(OutChoice): %v", err)
	}

	logs := buf.String()
	for _, want := range []string{
		"kind=send_choice_card",
		"request_id=acp:7",
		"options=2",
		"elapsed_ms=",
		"id=om_card_test",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs = %q, want them to carry %q", logs, want)
		}
	}
}

// TestSend_ChoiceCardFailureIsLogged — a card that never reached the
// chat says so on the failure line.
func TestSend_ChoiceCardFailureIsLogged(t *testing.T) {
	a := testAdapter(t)
	var buf bytes.Buffer
	a.SetLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	a.sendFunc = func(_ context.Context, _, _, _, _ string, _ bool) (string, error) {
		return "", errors.New("feishu: create failed")
	}

	if _, err := a.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: "oc_test",
		Choice: &messages.Choice{
			Title:     "Action Needed",
			Options:   messages.ChoiceOptionsFromLabels([]string{"allow"}),
			RequestID: "acp:8",
		},
	}); err == nil {
		t.Fatal("Send(OutChoice) returned no error for a failed send")
	}

	logs := buf.String()
	if !strings.Contains(logs, "feishu: outgoing failed") {
		t.Errorf("logs = %q, want the failed send logged", logs)
	}
	for _, want := range []string{"kind=send_choice_card", "request_id=acp:8"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs = %q, want them to carry %q", logs, want)
		}
	}
}
