// Tests for the watcher's forensics: the lines that make a stuck
// request traceable from the log alone, and the threshold that
// decides when the user is offered a restart.

package chatsession

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
)

// safeBuffer is a bytes.Buffer that survives the log writes the
// watcher's watchdog goroutine makes while the test reads.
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

func (b *safeBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

// captureLogs redirects the default logger into a buffer for the
// duration of the test.
func captureLogs(t *testing.T, level slog.Level) *safeBuffer {
	t.Helper()
	buf := &safeBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// waitForLog waits until the buffer holds want, or the test gives up.
func waitForLog(t *testing.T, buf *safeBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("logs never mentioned %q; got:\n%s", want, buf.String())
}

// TestPendingRequestThreshold_DefaultIsFiveMinutes pins the shipped
// window: a request that has been waiting four minutes is still
// worth answering, one that has waited six is not.
func TestPendingRequestThreshold_DefaultIsFiveMinutes(t *testing.T) {
	if DefaultPendingRequestTimeout != 5*time.Minute {
		t.Fatalf("DefaultPendingRequestTimeout = %s, want 5m", DefaultPendingRequestTimeout)
	}
	cs, sp, em := newPendingChat(t)

	sp.current().setPending(agent.PendingRequest{
		ID:    "acp:1",
		Kind:  agent.PermissionKindQuestion,
		Tool:  "AskUserQuestion",
		Since: time.Now().Add(-4 * time.Minute),
	})
	cs.CheckPendingRequests(time.Now())
	if cards := confirmationCards(em); len(cards) != 0 {
		t.Fatalf("cards = %d, want none for a request waiting four minutes", len(cards))
	}

	sp.current().setPending(agent.PendingRequest{
		ID:    "acp:1",
		Kind:  agent.PermissionKindQuestion,
		Tool:  "AskUserQuestion",
		Since: time.Now().Add(-6 * time.Minute),
	})
	cs.CheckPendingRequests(time.Now())
	if cards := confirmationCards(em); len(cards) != 1 {
		t.Fatalf("cards = %d, want one for a request waiting six minutes", len(cards))
	}
}

// TestCheckPendingRequests_LogsFirstObservationAndClear pins the two
// lines that turn a stuck request into a readable timeline: the
// moment the watcher first saw it, and the moment it left the
// bridge's queue.
func TestCheckPendingRequests_LogsFirstObservationAndClear(t *testing.T) {
	buf := captureLogs(t, slog.LevelInfo)
	cs, sp, _ := newPendingChat(t)

	sp.current().setPending(agent.PendingRequest{
		ID:     "acp:7",
		Kind:   agent.PermissionKindQuestion,
		Tool:   "AskUserQuestion",
		Action: "answer",
		Since:  time.Now().Add(-2 * time.Minute),
	})
	cs.CheckPendingRequests(time.Now())

	logs := buf.String()
	if !strings.Contains(logs, "pending request observed") {
		t.Fatalf("logs = %q, want the first observation", logs)
	}
	for _, want := range []string{
		"request_id=acp:7",
		"age_ms=",
		"threshold_ms=",
		"kind=question",
		"tool=AskUserQuestion",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs = %q, want them to carry %q", logs, want)
		}
	}

	// A second poll must not repeat the observation.
	buf.Reset()
	cs.CheckPendingRequests(time.Now())
	if strings.Contains(buf.String(), "pending request observed") {
		t.Errorf("logs = %q, want the observation logged once", buf.String())
	}

	// The request is answered: the next poll says so.
	sp.current().setPending()
	buf.Reset()
	cs.CheckPendingRequests(time.Now())
	logs = buf.String()
	if !strings.Contains(logs, "pending request cleared") {
		t.Fatalf("logs = %q, want the request cleared", logs)
	}
	if !strings.Contains(logs, "watched_ms=") {
		t.Errorf("logs = %q, want the watched duration", logs)
	}
}

// TestRaiseHealCard_LogsBeforeAndAfterTheSend pins that the log
// says the card is on its way before it is, so a card that never
// arrives is visible as a stuck send rather than a missing card.
func TestRaiseHealCard_LogsBeforeAndAfterTheSend(t *testing.T) {
	buf := captureLogs(t, slog.LevelWarn)
	cs, sp, _ := newPendingChat(t)

	sp.current().setPending(agent.PendingRequest{
		ID:    "acp:9",
		Kind:  agent.PermissionKindQuestion,
		Tool:  "AskUserQuestion",
		Since: time.Now().Add(-6 * time.Minute),
	})
	cs.CheckPendingRequests(time.Now())

	logs := buf.String()
	if !strings.Contains(logs, "raising the confirmation card") {
		t.Fatalf("logs = %q, want the card announced before it is sent", logs)
	}
	if !strings.Contains(logs, "request_id=acp:9") || !strings.Contains(logs, "age_ms=") {
		t.Errorf("logs = %q, want the request and its age", logs)
	}
	if !strings.Contains(logs, "confirmation card sent") {
		t.Errorf("logs = %q, want the send outcome", logs)
	}
	if !strings.Contains(logs, "send_elapsed_ms=") {
		t.Errorf("logs = %q, want the send duration", logs)
	}
}

// TestCheckPendingRequests_UnkeyedRequestsAreObservedSeparately pins
// that two requests the bridge cannot key are two lines: they share
// no id, so nothing but their own fields tells them apart.
func TestCheckPendingRequests_UnkeyedRequestsAreObservedSeparately(t *testing.T) {
	buf := captureLogs(t, slog.LevelInfo)
	cs, sp, _ := newPendingChat(t)

	sp.current().setPending(
		agent.PendingRequest{Tool: "Bash", Since: time.Now().Add(-time.Minute)},
		agent.PendingRequest{Tool: "Read", Since: time.Now().Add(-2 * time.Minute)},
	)
	cs.CheckPendingRequests(time.Now())

	logs := buf.String()
	if got := strings.Count(logs, "pending request observed"); got != 2 {
		t.Errorf("observation lines = %d, want one per unkeyed request:\n%s", got, logs)
	}
	for _, want := range []string{"tool=Bash", "tool=Read"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs = %q, want them to carry %q", logs, want)
		}
	}
}

// TestCheckPendingRequests_PollWatchdog pins that a poll that stops
// answering says so instead of leaving no trace at all.
func TestCheckPendingRequests_PollWatchdog(t *testing.T) {
	buf := captureLogs(t, slog.LevelWarn)
	prev := pendingPollStallWarn
	pendingPollStallWarn = 20 * time.Millisecond
	t.Cleanup(func() { pendingPollStallWarn = prev })

	cs, sp, _ := newPendingChat(t)
	gate := make(chan struct{})
	sp.current().setPendingGate(gate)

	done := make(chan struct{})
	go func() {
		cs.checkPendingRequestsWatched(time.Now())
		close(done)
	}()

	waitForLog(t, buf, "pending request poll has not returned")
	close(gate)
	<-done

	logs := buf.String()
	if !strings.Contains(logs, "stalled_ms=") {
		t.Errorf("logs = %q, want the stall duration", logs)
	}
	if !strings.Contains(logs, "pending request poll was slow") {
		t.Errorf("logs = %q, want the poll duration once it returned", logs)
	}
}
