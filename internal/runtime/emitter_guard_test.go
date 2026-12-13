// Tests for the outbound send guard: a send that hangs must not hold
// the event pump, and a stalled send must leave a trace.

package runtime

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/messages"
)

// safeBuffer is a bytes.Buffer that survives the log writes the
// guard's watchdog goroutine makes while the test reads.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// guardEmitter is an Emitter whose behaviour each test scripts.
type guardEmitter func(ctx context.Context, msg messages.OutboundMessage) (string, error)

func (f guardEmitter) Send(ctx context.Context, msg messages.OutboundMessage) (string, error) {
	return f(ctx, msg)
}

// TestGuardedEmitter_BlockedSendIsDropped pins that a send that never
// comes back costs one message, not the whole pump: the guard
// returns, and the next send goes through.
func TestGuardedEmitter_BlockedSendIsDropped(t *testing.T) {
	prev := sendDeadline
	sendDeadline = 50 * time.Millisecond
	t.Cleanup(func() { sendDeadline = prev })

	var calls atomic.Int64
	inner := guardEmitter(func(ctx context.Context, _ messages.OutboundMessage) (string, error) {
		if calls.Add(1) == 1 {
			<-ctx.Done()
			return "", ctx.Err()
		}
		return "om_second", nil
	})

	em := newGuardedEmitter(inner, slog.New(slog.NewTextHandler(&safeBuffer{}, nil)))
	if _, err := em.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: "oc_test",
	}); err == nil {
		t.Fatal("the blocked send returned no error")
	}

	id, err := em.Send(context.Background(), messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: "oc_test",
	})
	if err != nil {
		t.Fatalf("the send after the blocked one failed: %v", err)
	}
	if id != "om_second" {
		t.Errorf("id = %q, want the message the second send created", id)
	}
}

// TestGuardedEmitter_CancelledParentIsNotATimeout pins that a
// session closing mid-send reads as the cancellation it is, not as a
// stall the guard invented.
func TestGuardedEmitter_CancelledParentIsNotATimeout(t *testing.T) {
	prev := sendDeadline
	sendDeadline = time.Minute
	t.Cleanup(func() { sendDeadline = prev })

	inner := guardEmitter(func(ctx context.Context, _ messages.OutboundMessage) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})

	em := newGuardedEmitter(inner, slog.New(slog.NewTextHandler(&safeBuffer{}, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()

	_, err := em.Send(ctx, messages.OutboundMessage{
		Kind:   messages.OutChoice,
		ChatID: "oc_test",
	})
	if err == nil {
		t.Fatal("the cancelled send returned no error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the caller's cancellation", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want it not to read as a deadline", err)
	}
}

// TestGuardedEmitter_WatchdogLogsTheStall pins that a send that runs
// long says so, with enough context to find the turn it belongs to.
func TestGuardedEmitter_WatchdogLogsTheStall(t *testing.T) {
	buf := &safeBuffer{}
	logger := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	prevWatchdog := sendWatchdog
	sendWatchdog = 30 * time.Millisecond
	prevDeadline := sendDeadline
	sendDeadline = 300 * time.Millisecond
	t.Cleanup(func() {
		sendWatchdog = prevWatchdog
		sendDeadline = prevDeadline
	})

	inner := guardEmitter(func(ctx context.Context, _ messages.OutboundMessage) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})

	em := newGuardedEmitter(inner, logger)
	if _, err := em.Send(context.Background(), messages.OutboundMessage{
		Kind:      messages.OutChoice,
		ChatID:    "oc_test",
		ReplyTo:   "om_user_1",
		SessionID: "sess_1",
	}); err == nil {
		t.Fatal("the blocked send returned no error")
	}

	logs := buf.String()
	for _, want := range []string{
		"outbound send has not returned",
		"kind=choice",
		"chat_id=oc_test",
		"user_msg_id=om_user_1",
		"session_id=sess_1",
		"stalled_ms=",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs = %q, want them to carry %q", logs, want)
		}
	}
}
