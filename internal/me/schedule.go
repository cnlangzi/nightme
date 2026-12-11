// schedule.go — the schedule a run waits for.
//
// A run that follows a schedule is a runtime that lives: the schedule
// says when the workflow of the run runs, and the run is there between
// two triggers.
//
// The schedule belongs to the run: it lives in the memory of the daemon
// and goes when the daemon goes. A trigger that passed while the run was
// busy — the workflow was running, or the operator held the run — is
// skipped: a run does not queue a trigger it cannot run.
package me

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cnlangzi/nightme/internal/llm"
	"github.com/cnlangzi/nightme/pkg/wfe"
)

// NextRunAtLayout is how a moment of the schedule is written.
//
// The moment is the wall clock of the daemon: the cron expression is
// read in the local timezone, so the time is the one the operator reads
// off their own clock.
const NextRunAtLayout = "2006-01-02 15:04"

// cronEntry is one cron expression of the schedule of a run.
type cronEntry struct {
	// spec is the expression itself.
	spec string
	// cron is the parsed expression.
	cron wfe.Cron
	// next is when the expression fires next. It is the zero time when
	// the expression never fires again.
	next time.Time
}

// effectiveSchedule returns the cron expressions the run waits for.
//
// The expression of the command line replaces the ones of the file: the
// operator named the schedule the run follows. Without one the file's
// own expressions stand.
func effectiveSchedule(wf *wfe.Workflow, override string) []string {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return []string{trimmed}
	}
	out := make([]string, 0, len(wf.On.Schedule))
	for _, entry := range wf.On.Schedule {
		out = append(out, strings.TrimSpace(entry.Cron))
	}
	return out
}

// setSchedule gives the run the schedule it waits for.
//
// Every expression is read at once: an expression that does not parse is
// a schedule the run cannot follow, and one that never fires is a
// schedule with no trigger at all.
func (s *Service) setSchedule(r *run, specs []string, now time.Time) error {
	entries := make([]cronEntry, 0, len(specs))
	for _, spec := range specs {
		trimmed := strings.TrimSpace(spec)
		if trimmed == "" {
			return &Refusal{Reason: ReasonBadSchedule, Message: "the schedule of the run is empty"}
		}
		c, err := wfe.ParseCron(trimmed)
		if err != nil {
			return &Refusal{Reason: ReasonBadSchedule, Message: err.Error()}
		}
		next := s.nextTriggerAt(c, now)
		if next.IsZero() {
			return &Refusal{
				Reason:  ReasonBadSchedule,
				Message: fmt.Sprintf("the schedule %q never fires", trimmed),
			}
		}
		entries = append(entries, cronEntry{spec: trimmed, cron: c, next: next})
	}
	r.mu.Lock()
	r.schedule = entries
	if len(entries) > 0 {
		r.waiting = true
		r.phase = PhaseWaiting
	}
	r.mu.Unlock()
	return nil
}

// isWaiting reports whether the run waits for its schedule.
//
// A run that waits has no step to act on: its workflow has not started,
// or the pass that ran is over.
func (r *run) isWaiting() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.waitingLocked()
}

// waitingLocked reports whether the run waits for its schedule. The
// caller holds the lock.
func (r *run) waitingLocked() bool {
	return r.waiting
}

// nextTriggerAt returns when the expression fires next after the
// reference time.
func (s *Service) nextTriggerAt(cron wfe.Cron, from time.Time) time.Time {
	if s.cfg.NextTrigger != nil {
		return s.cfg.NextTrigger(cron, from)
	}
	return cron.Next(from)
}

// hasSchedule reports whether the run waits for a schedule.
func (r *run) hasSchedule() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.schedule) > 0
}

// scheduleSpecs returns the cron expressions the run waits for.
func (r *run) scheduleSpecs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.scheduleSpecListLocked()
}

// scheduleSpecListLocked returns the cron expressions the run waits for.
// The caller holds the lock.
func (r *run) scheduleSpecListLocked() []string {
	out := make([]string, 0, len(r.schedule))
	for _, entry := range r.schedule {
		out = append(out, entry.spec)
	}
	return out
}

// scheduleEntries returns the expressions of the schedule with the time
// each of them fires next.
func (r *run) scheduleEntries() []cronEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]cronEntry(nil), r.schedule...)
}

// nextTrigger returns when the run fires next.
//
// The second result is false when the schedule has no trigger left: the
// run waits for nothing.
func (r *run) nextTrigger() (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next, ok := r.nextTriggerLocked()
	return next, ok
}

// nextTriggerLocked returns when the run fires next. The caller holds
// the lock.
func (r *run) nextTriggerLocked() (time.Time, bool) {
	var next time.Time
	for _, entry := range r.schedule {
		if entry.next.IsZero() {
			continue
		}
		if next.IsZero() || entry.next.Before(next) {
			next = entry.next
		}
	}
	if next.IsZero() {
		return time.Time{}, false
	}
	return next, true
}

// advanceSchedule moves every expression whose activation passed to its
// next one.
//
// An expression whose activation is still to come keeps it: the run
// waits for it as it is. An activation that passed while the run was
// busy is skipped: the run does not queue a trigger it cannot run, and
// it says so in the log.
func (s *Service) advanceSchedule(r *run, now time.Time) {
	r.mu.Lock()
	entries := append([]cronEntry(nil), r.schedule...)
	r.mu.Unlock()
	for i := range entries {
		entry := &entries[i]
		if entry.next.IsZero() || entry.next.After(now) {
			// The activation is still to come: it stands.
			continue
		}
		// The activation passed and the run did not act on it: it is
		// skipped, and the run waits for the one after it.
		at := entry.next
		for {
			s.logger.Info("me: a trigger was skipped",
				"run_id", r.id, "cron", entry.spec, "at", at.Format(time.RFC3339))
			at = s.nextTriggerAt(entry.cron, at)
			if at.IsZero() || at.After(now) {
				break
			}
		}
		entry.next = at
	}
	r.mu.Lock()
	r.schedule = entries
	r.mu.Unlock()
}

// awaitTrigger waits until the schedule of the run fires.
//
// A run without a schedule goes on at once. A run with one waits: the
// trigger releases the workflow, and the wait ends when the operator
// pauses the run or when the run ends.
func (s *Service) awaitTrigger(ctx context.Context, r *run) error {
	if !r.hasSchedule() {
		return nil
	}
	for {
		next, ok := r.nextTrigger()
		if !ok {
			// The schedule has no trigger left: the run waits for the
			// operator, and only the operator ends it.
			r.setPhase(PhaseWaiting)
			if _, err := s.waitForTrigger(ctx, r, time.Time{}); err != nil {
				return err
			}
			if err := s.checkGate(ctx, r); err != nil {
				return err
			}
			continue
		}
		r.setPhase(PhaseWaiting)
		s.refreshRun(r)
		if now := s.now(); !next.After(now) {
			// The trigger passed while the run waited: it is skipped,
			// and the run waits for the one after it.
			s.advanceSchedule(r, now)
			continue
		}
		fired, err := s.waitForTrigger(ctx, r, next)
		if err != nil {
			return err
		}
		if !fired {
			// The operator took the run: the wait goes on when the
			// control comes back.
			if err := s.checkGate(ctx, r); err != nil {
				return err
			}
			continue
		}
		s.fireTrigger(r, next)
		s.logger.Info("me: the schedule released the workflow",
			"run_id", r.id,
			"schedule", strings.Join(r.scheduleSpecs(), ", "),
			"at", next.Format(time.RFC3339))
		return nil
	}
}

// waitForTrigger waits until the run's next trigger.
//
// The wait ends when the trigger arrives, when the operator pauses the
// run, or when the run ends. A trigger of the zero time never arrives:
// the wait then ends only when the operator pauses or the run ends.
func (s *Service) waitForTrigger(ctx context.Context, r *run, next time.Time) (bool, error) {
	var fired <-chan time.Time
	if !next.IsZero() {
		d := next.Sub(s.now())
		if d < 0 {
			d = 0
		}
		timer := time.NewTimer(d)
		defer timer.Stop()
		fired = timer.C
	}
	execCtx, cancel := r.runContext(ctx)
	defer cancel()
	select {
	case <-fired:
		return true, nil
	case <-r.pauseCh:
		return false, nil
	case <-execCtx.Done():
		return false, execCtx.Err()
	}
}

// fireTrigger records that the schedule released the workflow.
//
// The expressions that fired wait for their next activation: the run
// never acts on the same activation twice.
func (s *Service) fireTrigger(r *run, at time.Time) {
	r.mu.Lock()
	entries := append([]cronEntry(nil), r.schedule...)
	r.mu.Unlock()
	for i := range entries {
		if entries[i].next.IsZero() || !entries[i].next.Equal(at) {
			continue
		}
		entries[i].next = s.nextTriggerAt(entries[i].cron, at)
	}
	r.mu.Lock()
	r.triggers++
	r.waiting = false
	r.phase = PhaseRunning
	r.schedule = entries
	r.mu.Unlock()
}

// triggerCount returns how many times the schedule released the
// workflow.
func (r *run) triggerCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.triggers
}

// deferFinish reports whether the run waits for its next trigger
// instead of ending.
//
// A run that waits for a schedule is a runtime that lives: the workflow
// ends, the run goes on. A workflow that repeats until the run ends
// never ends on its own, so there is nothing to wait for either.
func (r *run) deferFinish() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.schedule) == 0 {
		return false
	}
	for _, job := range r.workflow.JobOrder() {
		if r.workflow.Jobs[job].Rounds() == 0 {
			return false
		}
	}
	return true
}

// markWorkflowOver records that the workflow of the run is over and the
// run waits for its next trigger.
func (r *run) markWorkflowOver() {
	r.mu.Lock()
	r.workflowOver = true
	r.mu.Unlock()
}

// workflowOverValue reports whether the workflow of the run is over and
// the run waits for its next trigger.
func (r *run) workflowOverValue() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.workflowOver
}

// resetForTrigger rebuilds the execution state of the run for its next
// pass.
//
// The run keeps its identity: the same id, the same card, the same
// counts. The workflow runs again from the start, with a state and a
// policy of its own — the rounds, the steps and the budgets of the pass
// that ended belong to that pass.
func (s *Service) resetForTrigger(ctx context.Context, r *run) {
	// The sessions of the pass that ended go with it: the card of the
	// round says how the round came to, and the next pass opens cards
	// of its own.
	s.closeRoundSession(ctx, r)
	s.closeDecisionSession(ctx, r)
	s.closeBrain(r)

	now := s.now()
	r.mu.Lock()
	r.state = newRunState(r.id, r.workflow.Name, r.cwd, r.workflow.Values, now)
	r.policy = s.newPolicy(r.workflow, nil, r.commands)
	r.judgment = ""
	r.judgmentStep = ""
	r.runningStep = ""
	r.directive = nil
	r.pendingCalls = nil
	r.ask = nil
	r.inflight = nil
	r.messages = nil
	r.situationIdx = -1
	r.roundSessions = map[iteration]*session{}
	r.roundRecords = nil
	r.transcripts = nil
	r.roundUsage = llm.Usage{}
	r.roundAnswers = 0
	r.finished = false
	r.spentLimit = false
	r.summary = ""
	r.endReason = ""
	r.workflowOver = false
	r.question = ""
	r.waiting = true
	r.phase = PhaseWaiting
	r.mu.Unlock()
	s.advanceSchedule(r, now)
}
