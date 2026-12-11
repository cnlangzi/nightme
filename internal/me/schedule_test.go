package me

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/llm"
	"github.com/cnlangzi/nightme/internal/messages"
	"github.com/cnlangzi/nightme/pkg/wfe"
)

// syncBuffer is a log buffer the run and the test may use at the same
// time: the run writes to it from its own goroutine, and the test
// reads it while the run goes on.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write implements io.Writer.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns what has been written so far.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// triggerNow is a NextTrigger that fires the first two triggers at once
// and puts the one after them far away.
//
// The trigger of a schedule is a wall-clock minute: a test does not
// wait for one.
func triggerNow(calls *int) func(wfe.Cron, time.Time) time.Time {
	return func(_ wfe.Cron, from time.Time) time.Time {
		*calls = *calls + 1
		if *calls <= 2 {
			return from.Add(10 * time.Millisecond)
		}
		return from.Add(time.Hour)
	}
}

// triggerOnce is a NextTrigger that fires the first trigger at once and
// puts the one after it far away.
func triggerOnce(calls *int) func(wfe.Cron, time.Time) time.Time {
	return func(_ wfe.Cron, from time.Time) time.Time {
		*calls = *calls + 1
		if *calls == 1 {
			return from.Add(10 * time.Millisecond)
		}
		return from.Add(time.Hour)
	}
}

// waitTriggers waits until the run of a chat has been released by its
// schedule the given number of times, and waits again.
//
// The run has to be waiting: the trigger that ends a pass is followed by
// the wait for the next one.
func waitTriggers(t *testing.T, svc *Service, chatID string, n int) *run {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		svc.mu.Lock()
		r := svc.active[chatID]
		svc.mu.Unlock()
		if r != nil && r.triggerCount() >= n && r.isWaiting() {
			return r
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("the run of %s did not fire %d times", chatID, n)
	return nil
}

// waitPhase waits until the run of a chat stands in the given phase.
func waitPhase(t *testing.T, svc *Service, chatID string, phase Phase) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if svc.Snapshot(chatID).Phase == phase {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("the run of %s did not reach the phase %q", chatID, phase)
}

// TestTheRunWaitsForItsSchedule — a run that follows a schedule is made
// right away, and its workflow runs when the schedule fires.
func TestTheRunWaitsForItsSchedule(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	svc, op := testService(t, dir, noModels())
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 0 * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	// The run waits: no step runs before the schedule fires.
	time.Sleep(100 * time.Millisecond)
	if sent := op.Sent(); len(sent) != 0 {
		t.Errorf("the chat received %v, want no command before the trigger", sent)
	}
	if got := svc.Snapshot("obs-1").Phase; got != PhaseWaiting {
		t.Errorf("the phase of the run is %q, want %q", got, PhaseWaiting)
	}
}

// TestTheChatHoldsOneRunWhileItWaits — a run that waits still holds the
// chat: a second run in the same chat is refused.
func TestTheChatHoldsOneRunWhileItWaits(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	svc, _ := testService(t, dir, noModels())
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 0 * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	_, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 0 * * *",
	})
	if err == nil {
		t.Fatal("the chat started a second run")
	}
	if !strings.Contains(err.Error(), "already has a run") {
		t.Errorf("error = %v, want the clash of the two runs", err)
	}
}

// TestTheStatusOfAWaitingRunShowsTheSchedule — the state of a run that
// waits says what it waits for, and it draws no round.
func TestTheStatusOfAWaitingRunShowsTheSchedule(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	svc, op := testService(t, dir, noModels())
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 0 * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	if err := svc.Status(context.Background(), "obs-1", "om_status"); err != nil {
		t.Fatalf("status: %v", err)
	}
	entries := op.Entries("om_status")
	if len(entries) == 0 {
		t.Fatalf("the status published nothing: %v", op.Emitted())
	}
	var phase, schedule string
	for _, entry := range entries {
		switch {
		case strings.HasPrefix(entry, "schedule:"):
			schedule = entry
		case strings.Contains(entry, "waiting"):
			phase = entry
		}
	}
	if phase == "" {
		t.Errorf("the status carries no phase line: %v", entries)
	}
	if !strings.Contains(phase, "0 0 * * *") {
		t.Errorf("the phase line is %q, want the schedule of the run", phase)
	}
	if schedule == "" {
		t.Errorf("the status carries no schedule: %v", entries)
	}
	if !strings.Contains(schedule, "0 0 * * *") {
		t.Errorf("the schedule is %q, want the expression of the run", schedule)
	}
	if items := op.Checklist("om_status"); len(items) > 0 {
		t.Errorf("the status carries a checklist of %d steps, want none", len(items))
	}
}

// TestTheTriggerRunsTheWorkflowAndTheRunWaitsAgain — the trigger
// releases the workflow, and the run goes on waiting for the next one.
func TestTheTriggerRunsTheWorkflowAndTheRunWaitsAgain(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	calls := 0
	cfg := noModels()
	cfg.NextTrigger = triggerOnce(&calls)
	svc, op := testService(t, dir, cfg)
	runID, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "* * * * *",
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	r := waitTriggers(t, svc, "obs-1", 1)
	if sent := op.Sent(); len(sent) != 1 || sent[0] != "/gtw commit" {
		t.Errorf("the chat received %v, want the command of the workflow", sent)
	}
	// The run is still the run of the chat: it did not end.
	svc.mu.Lock()
	_, running := svc.active["obs-1"]
	svc.mu.Unlock()
	if !running {
		t.Error("the run ended with its workflow")
	}
	if r.id != runID {
		t.Errorf("the run is %q, want the id of the start %q", r.id, runID)
	}
	// The plan card of the run is still the card it was.
	if cards := op.Cards(); len(cards) == 0 {
		t.Error("the run opened no card")
	}
}

// TestTheSecondTriggerRunsTheWorkflowAgain — every trigger runs the
// workflow from the start: the rounds and the steps of the pass that
// ended belong to that pass.
func TestTheSecondTriggerRunsTheWorkflowAgain(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	calls := 0
	cfg := noModels()
	cfg.NextTrigger = triggerNow(&calls)
	svc, op := testService(t, dir, cfg)
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "* * * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	waitTriggers(t, svc, "obs-1", 2)
	sent := op.Sent()
	if len(sent) != 2 {
		t.Fatalf("the chat received %v, want the command of every pass", sent)
	}
	// Every pass opens a card of its own: the round of the second pass
	// is the first one again.
	rounds := op.RoundSessions()
	if len(rounds) != 2 {
		t.Fatalf("the run opened %v, want a card of its own per pass", rounds)
	}
	for _, round := range rounds {
		if !strings.HasPrefix(round, "main · round 1") {
			t.Errorf("the pass ran the round %q, want the first one", round)
		}
	}
	if rounds[0] == rounds[1] {
		t.Errorf("the two passes share the round %q, want a card of its own per pass", rounds[0])
	}
}

// TestARunThatRepeatsUntilTheEndDoesNotWait — a workflow that repeats
// until the run ends never ends on its own: the run does not go back to
// waiting.
func TestARunThatRepeatsUntilTheEndDoesNotWait(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	calls := 0
	cfg := noModels()
	cfg.NextTrigger = triggerNow(&calls)
	svc, op := testService(t, dir, cfg)
	rounds := 0
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work",
		Iterations: &rounds, Schedule: "* * * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	waitSent(t, op, "/gtw commit")
	// The job repeats: the run keeps working and does not wait.
	time.Sleep(100 * time.Millisecond)
	r := chatRun(t, svc, "obs-1")
	if r.isWaiting() {
		t.Error("the run went back to waiting, want it to keep working")
	}
	if got := r.triggerCount(); got != 1 {
		t.Errorf("the run fired %d times, want one", got)
	}
}

// TestTheNextIsRefusedWhileTheRunWaits — a run that waits has no step
// to pass over.
func TestTheNextIsRefusedWhileTheRunWaits(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	svc, _ := testService(t, dir, noModels())
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 0 * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	if _, err := svc.Next(context.Background(), "obs-1", "om_next", ""); err == nil {
		t.Fatal("the next was accepted while the run waits")
	} else if !strings.Contains(err.Error(), "waiting for its schedule") {
		t.Errorf("error = %v, want it to name the wait", err)
	}
}

// TestTheResumeHandsTheControlBackAndTheRunGoesOnWaiting — the control
// comes back and the run waits for the moment it waited for.
func TestTheResumeHandsTheControlBackAndTheRunGoesOnWaiting(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	svc, _ := testService(t, dir, noModels())
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 0 * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	r := chatRun(t, svc, "obs-1")
	next, _ := r.nextTrigger()

	if err := svc.Pause(context.Background(), "obs-1", "om_pause"); err != nil {
		t.Fatalf("pause: %v", err)
	}
	waitPhase(t, svc, "obs-1", PhasePaused)

	d, err := svc.Resume(context.Background(), "obs-1", "om_resume", "")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if !d.Waiting {
		t.Errorf("the resume reported %+v, want the run to go on waiting", d)
	}
	waitPhase(t, svc, "obs-1", PhaseWaiting)

	after, _ := r.nextTrigger()
	if !after.Equal(next) {
		t.Errorf("the run waits for %v, want the moment it waited for (%v)", after, next)
	}
}

// TestAMessageInTheChatPausesTheWaitingRun — a person who takes the
// chat back pauses the run, and the run waits for its schedule when the
// control comes back.
func TestAMessageInTheChatPausesTheWaitingRun(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	svc, _ := testService(t, dir, noModels())
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 0 * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	svc.Seen(&messages.InboundMessage{
		ChatID: "obs-1",
		Text:   "hold on",
		Origin: messages.OriginHuman,
	})
	waitPhase(t, svc, "obs-1", PhasePaused)

	if _, err := svc.Resume(context.Background(), "obs-1", "om_resume", ""); err != nil {
		t.Fatalf("resume: %v", err)
	}
	waitPhase(t, svc, "obs-1", PhaseWaiting)
}

// TestTheStopEndsTheWait — the wait belongs to the run: `/me stop` ends
// it at once, and the record of the session is on its way.
func TestTheStopEndsTheWait(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	svc, op := testService(t, dir, noModels())
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 0 * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	waitRun(t, svc, "obs-1")

	svc.mu.Lock()
	_, running := svc.active["obs-1"]
	svc.mu.Unlock()
	if running {
		t.Error("the chat still holds a run")
	}
	var found bool
	for _, m := range op.EmittedOf(messages.OutResult) {
		if m.Result == string(PhaseStopped) {
			found = true
		}
	}
	if !found {
		t.Errorf("the run published no verdict of its phase: %v", op.EmittedOf(messages.OutResult))
	}
}

// TestTheDaemonShutdownEndsTheWait — the daemon is going away: the wait
// ends at once and the run publishes nothing.
func TestTheDaemonShutdownEndsTheWait(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	svc, op := testService(t, dir, noModels())
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 0 * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	r := chatRun(t, svc, "obs-1")

	if err := svc.Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	waitDone(t, r)

	if sent := op.Sent(); len(sent) != 0 {
		t.Errorf("the chat received %v, want no command", sent)
	}
}

// TestAScheduleThatDoesNotParseIsRefused — a run follows a schedule it
// can read: an expression that does not parse is refused.
func TestAScheduleThatDoesNotParseIsRefused(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	svc, _ := testService(t, dir, noModels())
	_, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 0 0 * * *",
	})
	if err == nil {
		t.Fatal("the run followed a schedule of six fields")
	}
	if !strings.Contains(err.Error(), "5-field cron") {
		t.Errorf("error = %v, want it to name the 5 fields", err)
	}
	if RefusalReason(err) != ReasonBadSchedule {
		t.Errorf("the reason is %q, want %q", RefusalReason(err), ReasonBadSchedule)
	}
}

// TestTheCommandLineReplacesTheScheduleOfTheFile — the expression of
// the command line is the schedule of the run.
func TestTheCommandLineReplacesTheScheduleOfTheFile(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", `title: Do the one thing.
on:
  schedule:
    - cron: "0 3 * * *"
jobs:
  main:
    steps:
      - id: commit
        message: /gtw commit
`)

	svc, _ := testService(t, dir, noModels())
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 4 * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	specs, _ := svc.Schedule("obs-1")
	if len(specs) != 1 || specs[0] != "0 4 * * *" {
		t.Errorf("the schedule of the run is %v, want the one of the command line", specs)
	}
}

// TestTheScheduleOfTheFileIsTheScheduleOfTheRun — a workflow that
// declares a schedule is run by it.
func TestTheScheduleOfTheFileIsTheScheduleOfTheRun(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", `title: Do the one thing.
on:
  schedule:
    - cron: "0 3 * * *"
    - cron: "0 18 * * 5"
jobs:
  main:
    steps:
      - id: commit
        message: /gtw commit
`)

	svc, _ := testService(t, dir, noModels())
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	specs, _ := svc.Schedule("obs-1")
	if len(specs) != 2 || specs[0] != "0 3 * * *" || specs[1] != "0 18 * * 5" {
		t.Errorf("the schedule of the run is %v, want the ones of the file", specs)
	}
}

// TestATriggerThatPassedWhileTheWorkflowRanIsSkipped — the run does not
// queue a trigger it cannot run: the one that passed is skipped, and
// the run says so in the log.
func TestATriggerThatPassedWhileTheWorkflowRanIsSkipped(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	var buf syncBuffer
	calls := 0
	cfg := noModels()
	cfg.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	cfg.NextTrigger = func(_ wfe.Cron, from time.Time) time.Time {
		calls++
		switch calls {
		case 1:
			return from.Add(10 * time.Millisecond)
		case 2:
			// The activation of the next pass passed while the workflow
			// ran.
			return from.Add(-time.Hour)
		default:
			return from.Add(2 * time.Hour)
		}
	}
	svc, op := testService(t, dir, cfg)
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "* * * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	r := waitTriggers(t, svc, "obs-1", 1)
	// The skipped trigger produced no execution.
	if sent := op.Sent(); len(sent) != 1 {
		t.Errorf("the chat received %v, want the command of the one pass", sent)
	}
	if got := r.triggerCount(); got != 1 {
		t.Errorf("the run fired %d times, want one", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(buf.String(), "a trigger was skipped") {
		time.Sleep(2 * time.Millisecond)
	}
	if !strings.Contains(buf.String(), "a trigger was skipped") {
		t.Errorf("the log does not say that the trigger was skipped: %s", buf.String())
	}
}

// TestTheRecordOfTheRunCountsTheTriggers — the record of a run that
// fired says how many times it fired, and it describes the last pass.
func TestTheRecordOfTheRunCountsTheTriggers(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	calls := 0
	cfg := noModels()
	cfg.NextTrigger = triggerNow(&calls)
	svc, op := testService(t, dir, cfg)
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "* * * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitTriggers(t, svc, "obs-1", 2)

	if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	waitRun(t, svc, "obs-1")

	record := recordEntry(t, op)
	if !strings.Contains(record, "triggers:") {
		t.Errorf("the record does not count the triggers: %s", record)
	}
	if !strings.Contains(record, "triggers: 2") {
		t.Errorf("the record counts %q, want the two triggers", record)
	}
}

// TestThePlanCardCarriesTheSchedule — the plan of the run says what it
// waits for.
func TestThePlanCardCarriesTheSchedule(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	svc, op := testService(t, dir, noModels())
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 0 * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	cards := op.Cards()
	if len(cards) == 0 {
		t.Fatal("the run opened no card")
	}
	if !strings.Contains(cards[0].Body, "schedule:") {
		t.Errorf("the plan card carries no schedule: %s", cards[0].Body)
	}
	if !strings.Contains(cards[0].Body, "0 0 * * *") {
		t.Errorf("the plan card carries no expression: %s", cards[0].Body)
	}
}

// TestThePhaseLineOfAWaitingRunNamesTheSchedule — the phase line says
// what the run waits for and when it fires.
func TestThePhaseLineOfAWaitingRunNamesTheSchedule(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	svc, _ := testService(t, dir, noModels())
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 0 * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	r := chatRun(t, svc, "obs-1")
	line := r.phaseLine()
	if !strings.HasPrefix(line, "⏳ waiting") {
		t.Errorf("the phase line is %q, want the mark of the wait", line)
	}
	if !strings.Contains(line, "schedule: 0 0 * * *") {
		t.Errorf("the phase line is %q, want the schedule of the run", line)
	}
	if !strings.Contains(line, "next ") {
		t.Errorf("the phase line is %q, want the next trigger", line)
	}
}

// TestAPendingTriggerOfAnotherExpressionStands — a schedule with two
// expressions keeps the trigger of the one that did not fire: the run
// waits for it as it is.
func TestAPendingTriggerOfAnotherExpressionStands(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", `title: Do the one thing.
on:
  schedule:
    - cron: "0 10 * * *"
    - cron: "30 10 * * *"
jobs:
  main:
    steps:
      - id: commit
        message: /gtw commit
`)

	// The first expression fires at once, the second one a moment
	// later: the run waits for the second one after the first pass.
	calls := 0
	cfg := noModels()
	cfg.NextTrigger = func(_ wfe.Cron, from time.Time) time.Time {
		calls++
		switch calls {
		case 1:
			return from.Add(10 * time.Millisecond)
		case 2:
			return from.Add(40 * time.Millisecond)
		default:
			return from.Add(time.Hour)
		}
	}
	svc, op := testService(t, dir, cfg)
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	waitTriggers(t, svc, "obs-1", 2)
	if sent := op.Sent(); len(sent) != 2 {
		t.Errorf("the chat received %v, want the command of every pass", sent)
	}
}

// TestTheFinishOfTheModelWaitsForTheNextTrigger — the chat model ends
// the workflow: a run that waits for a schedule goes on waiting.
func TestTheFinishOfTheModelWaitsForTheNextTrigger(t *testing.T) {
	dir := t.TempDir()
	// Two jobs are ready once the first one is done: the plan cannot
	// pick one, and the model is asked.
	writeWorkflow(t, dir, "fork", `title: Fork.
jobs:
  one:
    steps:
      - id: first
        message: /gtw first
  two:
    needs: [one]
    steps:
      - id: a
        message: /gtw a
  three:
    needs: [one]
    steps:
      - id: b
        message: /gtw b
`)

	provider := &scriptedProvider{responses: []llm.Response{
		{Message: toolCallMsg("c1", toolFinish, map[string]any{"status": "done", "summary": "the work is done"})},
	}}
	calls := 0
	cfg := Config{Provider: provider}
	cfg.NextTrigger = triggerOnce(&calls)
	svc, op := testService(t, dir, cfg)
	op.steps = []fakeStep{okStep("committed")}

	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "fork", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "* * * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	waitTriggers(t, svc, "obs-1", 1)
	// The run waits for its next trigger: the workflow of the model did
	// not end the run.
	svc.mu.Lock()
	_, running := svc.active["obs-1"]
	svc.mu.Unlock()
	if !running {
		t.Error("the run ended with the workflow of the model")
	}
}

// TestAResumeThatNamesAStepIsRefusedWhileTheRunWaits — a run that waits
// has no step to run again: the command says so.
func TestAResumeThatNamesAStepIsRefusedWhileTheRunWaits(t *testing.T) {
	dir := t.TempDir()
	writeWorkflow(t, dir, "one", oneStepWorkflow)

	svc, _ := testService(t, dir, noModels())
	if _, _, err := svc.StartWorkflow(context.Background(), Request{
		Name: "one", ChatID: "obs-1", Cwd: "/tmp/work", Schedule: "0 0 * * *",
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := svc.Stop(context.Background(), "obs-1", "om_stop"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		waitRun(t, svc, "obs-1")
	}()

	if _, err := svc.Resume(context.Background(), "obs-1", "om_resume", "commit"); err == nil {
		t.Fatal("the resume was accepted while the run waits")
	} else if !strings.Contains(err.Error(), "waiting for its schedule") {
		t.Errorf("error = %v, want it to name the wait", err)
	}
}
