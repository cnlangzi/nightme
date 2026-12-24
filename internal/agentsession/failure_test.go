// Package agentsession — delivery failure recovery tests.
//
// A bridge that keeps failing with the same error is replaced; a
// message that fails differently every time is not. The delivery
// backs off while the failure lasts, and the user is told only when
// the automatic recovery did not work.
package agentsession

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/cnlangzi/nightme/internal/agent"
)

// failingDriver is a bridge driver whose prompt delivery always
// fails with a fixed error. It counts the closes so a test can prove
// that the bridge handle was replaced.
type failingDriver struct {
	mu     sync.Mutex
	err    error
	sends  int
	closes int
}

func (d *failingDriver) SendBlocks(context.Context, []agent.ContentBlock) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sends++
	return d.err
}

func (d *failingDriver) SendPermission(string) error { return nil }
func (d *failingDriver) Reset(context.Context) error { return nil }

func (d *failingDriver) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closes++
	return nil
}

func (d *failingDriver) Stop(context.Context) error { return nil }

func (d *failingDriver) Keepalive(context.Context, func(context.Context) error) error {
	return nil
}

func (d *failingDriver) Ping(context.Context) error { return nil }

// setErr changes the error the next deliveries fail with.
func (d *failingDriver) setErr(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err = err
}

// closeCount reports how often the bridge handle was closed.
func (d *failingDriver) closeCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closes
}

// failingSession returns an AgentSession whose bridge rejects every
// prompt with the given error, plus the driver behind it.
//
// The bridge has no child process: the PID stays 0 so the respawn
// path has no orphan to reap.
func failingSession(t *testing.T, err error) (*AgentSession, *failingDriver) {
	t.Helper()
	as := makeBareAgentSession(t, "claude", "/tmp")
	d := &failingDriver{err: err}
	as.asMu.Lock()
	as.handle = agent.NewAgent(
		agent.NewInfo("claude", agent.ModeACP, "claude", nil, nil),
		0, make(chan agent.AgentEvent, 4), d)
	as.stat = StatusRunning
	as.asMu.Unlock()
	t.Cleanup(as.Shutdown)
	return as, d
}

// failingSpawner hands out one failing bridge per spawn and records
// the resume id it was called with.
type failingSpawner struct {
	mu       sync.Mutex
	drives   []*failingDriver
	resumeID string
}

func (s *failingSpawner) Spawn(_ context.Context, _, _ string, _ []string, sessionID string) (*agent.Agent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumeID = sessionID
	d := &failingDriver{err: errors.New("bridge/acp: session/prompt: boom")}
	s.drives = append(s.drives, d)
	return agent.NewAgent(
		agent.NewInfo("claude", agent.ModeACP, "claude", nil, nil),
		0, make(chan agent.AgentEvent, 4), d), nil
}

func (s *failingSpawner) lastDriver() *failingDriver {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.drives) == 0 {
		return nil
	}
	return s.drives[len(s.drives)-1]
}

// failDelivery drives one failed delivery attempt.
func failDelivery(t *testing.T, as *AgentSession) {
	t.Helper()
	err := as.Submit(&Prompt{
		LastMessageID: "u_1",
		Blocks:        []agent.ContentBlock{{Type: agent.ContentText, Text: "hi"}},
	})
	if err == nil {
		t.Fatal("the delivery was expected to fail")
	}
}

// TestDeliveryFailure_CountsConsecutiveSameTextFailures — the count
// follows the error text: the same text adds to it, a different text
// starts over, and a successful delivery clears it.
func TestDeliveryFailure_CountsConsecutiveSameTextFailures(t *testing.T) {
	as, d := failingSession(t, errors.New("boom"))

	failDelivery(t, as)
	if got := as.TurnFailures(); got != 1 {
		t.Fatalf("after one failure the count is %d, want 1", got)
	}
	failDelivery(t, as)
	failDelivery(t, as)
	if got := as.TurnFailures(); got != 3 {
		t.Fatalf("after three same-text failures the count is %d, want 3", got)
	}

	// A different error is a different story: the count starts over.
	d.setErr(errors.New("another boom"))
	failDelivery(t, as)
	if got := as.TurnFailures(); got != 1 {
		t.Fatalf("after a failure with another text the count is %d, want 1", got)
	}

	// A working bridge ends the episode.
	d.setErr(nil)
	if err := as.Submit(&Prompt{
		LastMessageID: "u_2",
		Blocks:        []agent.ContentBlock{{Type: agent.ContentText, Text: "hi"}},
	}); err != nil {
		t.Fatalf("the delivery was expected to succeed: %v", err)
	}
	if got := as.TurnFailures(); got != 0 {
		t.Fatalf("after a successful delivery the count is %d, want 0", got)
	}
}

// TestDeliveryFailure_ReplacesTheBridgeAfterThreeSameTextFailures —
// the third failure with the same text closes the bridge handle. The
// AgentSession itself stays open: the respawn must not be suppressed.
func TestDeliveryFailure_ReplacesTheBridgeAfterThreeSameTextFailures(t *testing.T) {
	as, d := failingSession(t, errors.New("boom"))
	spawner := &failingSpawner{}
	as.SetSpawner(spawner)
	as.SetSessionID("sess-1")

	failDelivery(t, as)
	failDelivery(t, as)
	if got := d.closeCount(); got != 0 {
		t.Fatalf("the bridge was closed after two failures (%d closes)", got)
	}
	failDelivery(t, as)

	if got := d.closeCount(); got != 1 {
		t.Fatalf("the bridge was closed %d times, want 1", got)
	}

	// The respawn is not suppressed: AgentSession.Close was not
	// called, so the session is not closed by the user.
	if err := as.RestartFromDeath(context.Background(), spawner); err != nil {
		t.Fatalf("RestartFromDeath: %v", err)
	}
	if spawner.resumeID != "sess-1" {
		t.Fatalf("the respawn carried the resume id %q, want %q", spawner.resumeID, "sess-1")
	}
}

// TestDeliveryFailure_CountResetsWithTheBridgeGeneration — the
// failure count belongs to the bridge, not to the message: a new
// bridge starts from zero and gets its own verdict.
func TestDeliveryFailure_CountResetsWithTheBridgeGeneration(t *testing.T) {
	as, d := failingSession(t, errors.New("boom"))
	spawner := &failingSpawner{}
	as.SetSpawner(spawner)

	failDelivery(t, as)
	failDelivery(t, as)
	failDelivery(t, as)
	if got := d.closeCount(); got != 1 {
		t.Fatalf("the first bridge was closed %d times, want 1", got)
	}
	if err := as.RestartFromDeath(context.Background(), spawner); err != nil {
		t.Fatalf("RestartFromDeath: %v", err)
	}
	if got := as.TurnFailures(); got != 0 {
		t.Fatalf("after the replacement the count is %d, want 0", got)
	}

	// The new bridge fails the same way: it earns its own
	// replacement, not the old bridge's verdict.
	next := spawner.lastDriver()
	failDelivery(t, as)
	failDelivery(t, as)
	failDelivery(t, as)
	if got := next.closeCount(); got != 1 {
		t.Fatalf("the second bridge was closed %d times, want 1", got)
	}
	if got := as.EpisodeReplacements(); got != 2 {
		t.Fatalf("the episode replaced %d bridges, want 2", got)
	}
}

// TestDeliveryFailure_ReplacesAtMostThreeTimesPerEpisode — the
// episode stops replacing bridges after three; the delivery keeps
// backing off.
func TestDeliveryFailure_ReplacesAtMostThreeTimesPerEpisode(t *testing.T) {
	as, d := failingSession(t, errors.New("boom"))
	spawner := &failingSpawner{}
	as.SetSpawner(spawner)

	for i := 0; i < 3; i++ {
		failDelivery(t, as)
		failDelivery(t, as)
		failDelivery(t, as)
		if err := as.RestartFromDeath(context.Background(), spawner); err != nil {
			t.Fatalf("RestartFromDeath: %v", err)
		}
	}
	if got := as.EpisodeReplacements(); got != 3 {
		t.Fatalf("the episode replaced %d bridges, want 3", got)
	}

	// The fourth replacement is refused: the bridge stays open.
	before := d.closeCount()
	failDelivery(t, as)
	failDelivery(t, as)
	failDelivery(t, as)
	if got := d.closeCount(); got != before {
		t.Fatalf("the bridge was closed %d times after the cap, want 0", got)
	}
	if got := as.EpisodeReplacements(); got != 3 {
		t.Fatalf("the episode replaced %d bridges after the cap, want 3", got)
	}
	// The backoff keeps growing.
	if as.RetryDelay() <= 0 {
		t.Fatal("the delivery backoff stopped growing after the cap")
	}
}

// TestDeliveryFailure_BackoffSequence — the retry interval starts at
// one second, doubles every time, and stops at one minute.
func TestDeliveryFailure_BackoffSequence(t *testing.T) {
	want := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		32 * time.Second,
		60 * time.Second,
		60 * time.Second,
		60 * time.Second,
	}
	current := time.Duration(0)
	for i, w := range want {
		current = nextRetryDelay(0, current)
		if current != w {
			t.Fatalf("retry interval %d is %s, want %s", i+1, current, w)
		}
	}
}

// TestDeliveryFailure_BackoffSurvivesTheReplacement — replacing the
// bridge does not restart the backoff: the episode is still failing.
func TestDeliveryFailure_BackoffSurvivesTheReplacement(t *testing.T) {
	as, _ := failingSession(t, errors.New("boom"))

	failDelivery(t, as)
	if got := as.RetryDelay(); got != time.Second {
		t.Fatalf("the first retry interval is %s, want 1s", got)
	}
	failDelivery(t, as)
	failDelivery(t, as)
	if got := as.RetryDelay(); got != 4*time.Second {
		t.Fatalf("the retry interval after the replacement is %s, want 4s", got)
	}
	if as.RetryNotBefore().IsZero() {
		t.Fatal("the replacement cleared the retry deadline")
	}
}

// TestDeliveryFailure_SuccessClearsTheBackoff — a delivery that
// works ends the episode: the next one goes out immediately.
func TestDeliveryFailure_SuccessClearsTheBackoff(t *testing.T) {
	as, d := failingSession(t, errors.New("boom"))

	failDelivery(t, as)
	if as.RetryNotBefore().IsZero() {
		t.Fatal("the failed delivery left no retry deadline")
	}
	d.setErr(nil)
	if err := as.Submit(&Prompt{
		LastMessageID: "u_2",
		Blocks:        []agent.ContentBlock{{Type: agent.ContentText, Text: "hi"}},
	}); err != nil {
		t.Fatalf("the delivery was expected to succeed: %v", err)
	}
	if got := as.RetryDelay(); got != 0 {
		t.Fatalf("the retry interval after a success is %s, want 0", got)
	}
	if !as.RetryNotBefore().IsZero() {
		t.Fatalf("the retry deadline after a success is %s, want none", as.RetryNotBefore())
	}
}

// TestDeliveryFailure_NotifiesOnceOnTheSecondReplacement — the user
// hears about it when the recovery did not work: the second
// replacement of an episode.
func TestDeliveryFailure_NotifiesOnceOnTheSecondReplacement(t *testing.T) {
	as, _ := failingSession(t, errors.New("boom"))
	spawner := &failingSpawner{}
	as.SetSpawner(spawner)
	notices := collectNotices(as)

	// The first replacement is a silent recovery.
	failDelivery(t, as)
	failDelivery(t, as)
	failDelivery(t, as)
	select {
	case ev := <-notices:
		t.Fatalf("a notice was published after the first replacement: %+v", ev)
	default:
	}
	if err := as.RestartFromDeath(context.Background(), spawner); err != nil {
		t.Fatalf("RestartFromDeath: %v", err)
	}

	// The second replacement is not.
	failDelivery(t, as)
	failDelivery(t, as)
	failDelivery(t, as)
	ev := waitNotice(t, notices)
	if ev.AgentEvent == nil || ev.AgentEvent.Text == "" {
		t.Fatal("the notice carries no text")
	}
	if ev.UserMsgID != "u_1" {
		t.Fatalf("the notice is anchored on %q, want %q", ev.UserMsgID, "u_1")
	}

	// The episode does not repeat itself.
	failDelivery(t, as)
	select {
	case ev := <-notices:
		t.Fatalf("a second notice was published in the same episode: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestDeliveryFailure_NotifiesAgainAfterASuccess — a new episode may
// tell the user again.
func TestDeliveryFailure_NotifiesAgainAfterASuccess(t *testing.T) {
	as, _ := failingSession(t, errors.New("boom"))
	spawner := &failingSpawner{}
	as.SetSpawner(spawner)
	notices := collectNotices(as)

	failDelivery(t, as)
	failDelivery(t, as)
	failDelivery(t, as)
	if err := as.RestartFromDeath(context.Background(), spawner); err != nil {
		t.Fatalf("RestartFromDeath: %v", err)
	}
	failDelivery(t, as)
	failDelivery(t, as)
	failDelivery(t, as)
	waitNotice(t, notices)

	// The bridge recovers: the episode ends. The fresh bridge is the
	// one that works — the replaced one is gone.
	if err := as.RestartFromDeath(context.Background(), spawner); err != nil {
		t.Fatalf("RestartFromDeath: %v", err)
	}
	spawner.lastDriver().setErr(nil)
	if err := as.Submit(&Prompt{
		LastMessageID: "u_2",
		Blocks:        []agent.ContentBlock{{Type: agent.ContentText, Text: "hi"}},
	}); err != nil {
		t.Fatalf("the delivery was expected to succeed: %v", err)
	}

	// The next episode may notify again.
	spawner.lastDriver().setErr(errors.New("boom"))
	failDelivery(t, as)
	failDelivery(t, as)
	failDelivery(t, as)
	if err := as.RestartFromDeath(context.Background(), spawner); err != nil {
		t.Fatalf("RestartFromDeath: %v", err)
	}
	failDelivery(t, as)
	failDelivery(t, as)
	failDelivery(t, as)
	waitNotice(t, notices)
}

// TestDeliveryFailure_NotifiesWhenTheRespawnFails — recovery that
// cannot happen is told to the user.
func TestDeliveryFailure_NotifiesWhenTheRespawnFails(t *testing.T) {
	as, _ := failingSession(t, errors.New("boom"))
	notices := collectNotices(as)

	if !as.NotifyDeliveryFailure() {
		t.Fatal("the failed respawn published no notice")
	}
	waitNotice(t, notices)

	// One notice per episode.
	if as.NotifyDeliveryFailure() {
		t.Fatal("the episode published a second notice")
	}
	select {
	case ev := <-notices:
		t.Fatalf("a second notice was published in the same episode: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestDeliveryFailure_NoticeText — the notice says what happened and
// what the user can do, in English ASCII.
func TestDeliveryFailure_NoticeText(t *testing.T) {
	text := deliveryFailureNoticeText
	for _, want := range []string{"failing", "restart", "/stop", "/close"} {
		if !strings.Contains(text, want) {
			t.Errorf("the notice does not mention %q: %s", want, text)
		}
	}
	for _, r := range text {
		if r > unicode.MaxASCII {
			t.Fatalf("the notice carries a non-ASCII rune %q: %s", r, text)
		}
	}
}

// TestDeliveryFailure_StaysQuietWhenTheBridgeRecovers — a single
// failure, a failure that happens once, and a bridge that works
// after the replacement: none of them is worth a word to the user.
func TestDeliveryFailure_StaysQuietWhenTheBridgeRecovers(t *testing.T) {
	as, d := failingSession(t, errors.New("boom"))
	spawner := &failingSpawner{}
	as.SetSpawner(spawner)
	notices := collectNotices(as)

	// A single failure.
	failDelivery(t, as)

	// The same bridge works the next time.
	d.setErr(nil)
	if err := as.Submit(&Prompt{
		LastMessageID: "u_2",
		Blocks:        []agent.ContentBlock{{Type: agent.ContentText, Text: "hi"}},
	}); err != nil {
		t.Fatalf("the delivery was expected to succeed: %v", err)
	}

	// The replacement, and a bridge that works after it.
	d.setErr(errors.New("boom"))
	failDelivery(t, as)
	failDelivery(t, as)
	failDelivery(t, as)
	if err := as.RestartFromDeath(context.Background(), spawner); err != nil {
		t.Fatalf("RestartFromDeath: %v", err)
	}
	next := spawner.lastDriver()
	next.setErr(nil)
	if err := as.Submit(&Prompt{
		LastMessageID: "u_3",
		Blocks:        []agent.ContentBlock{{Type: agent.ContentText, Text: "hi"}},
	}); err != nil {
		t.Fatalf("the delivery was expected to succeed: %v", err)
	}

	select {
	case ev := <-notices:
		t.Fatalf("a notice was published although the bridge recovered: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestDeliveryFailure_LeavesAClosedSessionAlone — a session the user
// closed is left alone: it gets no replacement bridge and no notice.
func TestDeliveryFailure_LeavesAClosedSessionAlone(t *testing.T) {
	as, d := failingSession(t, errors.New("boom"))
	notices := collectNotices(as)

	// The user closes the session.
	if err := as.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closed := d.closeCount()

	failDelivery(t, as)
	failDelivery(t, as)
	failDelivery(t, as)

	if got := d.closeCount(); got != closed {
		t.Fatalf("the closed bridge was closed %d more times, want 0", got-closed)
	}
	select {
	case ev := <-notices:
		t.Fatalf("a closed session published a notice: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestDeliveryFailure_LeavesATornDownSessionAlone — a session the
// daemon is tearing down is left alone too.
func TestDeliveryFailure_LeavesATornDownSessionAlone(t *testing.T) {
	as, d := failingSession(t, errors.New("boom"))
	notices := collectNotices(as)

	as.Shutdown()
	closed := d.closeCount()

	failDelivery(t, as)
	failDelivery(t, as)
	failDelivery(t, as)

	if got := d.closeCount(); got != closed {
		t.Fatalf("the torn-down bridge was closed %d more times, want 0", got-closed)
	}
	select {
	case ev := <-notices:
		t.Fatalf("a torn-down session published a notice: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

// logCapture records the log records the code under test writes.
type logCapture struct {
	mu      sync.Mutex
	records []slog.Record
}

func (c *logCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *logCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	c.records = append(c.records, r.Clone())
	c.mu.Unlock()
	return nil
}

func (c *logCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *logCapture) WithGroup(string) slog.Handler      { return c }

// levels returns the levels of the records with the given message.
func (c *logCapture) levels(message string) []slog.Level {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []slog.Level
	for _, r := range c.records {
		if r.Message == message {
			out = append(out, r.Level)
		}
	}
	return out
}

// TestDeliveryFailure_LogsTheFirstFailureLoudly — a bridge that
// fails every attempt writes one WARN line, not one per attempt.
func TestDeliveryFailure_LogsTheFirstFailureLoudly(t *testing.T) {
	as, _ := failingSession(t, errors.New("boom"))
	cap := &logCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(cap))
	t.Cleanup(func() { slog.SetDefault(prev) })

	failDelivery(t, as)
	failDelivery(t, as)
	failDelivery(t, as)

	levels := cap.levels("chatsession: Submit SendBlocks FAILED")
	if len(levels) != 3 {
		t.Fatalf("the failure was logged %d times, want 3", len(levels))
	}
	if levels[0] != slog.LevelWarn {
		t.Errorf("the first failure is logged at %s, want WARN", levels[0])
	}
	for i, lvl := range levels[1:] {
		if lvl != slog.LevelDebug {
			t.Errorf("the repeated failure %d is logged at %s, want DEBUG", i+2, lvl)
		}
	}
}
