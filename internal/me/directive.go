package me

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/cnlangzi/nightme/internal/llm"
	"github.com/cnlangzi/nightme/pkg/outcome"
	"github.com/cnlangzi/nightme/pkg/wfe"
)

// The directives the operator can give a run.
//
// A directive is the operator's decision for the run's next turn. The
// run carries it and its loop applies it: running a step takes as long
// as the work takes, so the decision cannot be carried out in the
// command's own goroutine.
const (
	// directiveResume runs the step the run is on again.
	directiveResume = "resume"
	// directiveNext skips the step the run is on.
	directiveNext = "next"
)

// operatorCallID is the id the operator's action is recorded under.
//
// The operator's action is a synthetic assistant tool call: the chat
// model reads it as one more step of the run.
const operatorCallID = "operator"

// The reason codes the operator's commands report.
//
// A program branches on the code; the message beside it is for the
// operator.
const (
	// ReasonNoRun says the chat holds no run.
	ReasonNoRun = "no_run"
	// ReasonNotPaused says the run waits for an answer: it asked the
	// operator a question, and `/me reply` is the way to answer it.
	ReasonNotPaused = "not_paused"
	// ReasonBadTarget says the step the command named cannot be
	// moved: it belongs to another job, it has passed, or it did its
	// job already.
	ReasonBadTarget = "bad_target"
	// ReasonBadSchedule says the schedule the command named cannot be
	// followed: the expression does not parse, or it never fires.
	ReasonBadSchedule = "bad_schedule"
)

// reasonError is the generic reason code: the failure has no code of
// its own.
const reasonError = "error"

// Refusal is a command the operator's run refused.
//
// The reason code is stable: a program branches on it and never reads
// the message.
type Refusal struct {
	// Reason is the code of the refusal.
	Reason string
	// Message says what went wrong, in words.
	Message string
}

// Error implements the error interface.
func (e *Refusal) Error() string { return e.Message }

// RefusalReason returns the reason code of a refusal, or an empty
// string when the error is not one.
func RefusalReason(err error) string {
	var refusal *Refusal
	if errors.As(err, &refusal) {
		return refusal.Reason
	}
	return ""
}

// directive is the operator's decision for the run's next turn.
//
// The step is part of the decision: the operator was told which step
// the command acts on, and the run acts on that one.
type directive struct {
	// Kind is the decision: "resume" or "next".
	Kind string `json:"kind"`
	// Step is the id of the step the decision acts on.
	Step string `json:"step,omitempty"`
	// From is the id of the step the run was on when the decision was
	// taken. A decision that passes a range of steps over starts
	// there.
	From string `json:"from,omitempty"`
	// Through says the decision passes the steps of the round over up
	// to and including Step.
	Through bool `json:"through,omitempty"`
}

// OperatorDecision is what an operator's command did with the step the
// run is on.
//
// The command decides at command time: it acts on the step only when
// there is something to do. A command that acts on nothing holds no
// decision, and says why.
type OperatorDecision struct {
	// Step is the id of the step the command acted on — or the step it
	// looked at when it acted on none.
	Step string
	// Act reports whether the command acted on the step: it runs again,
	// or it is skipped.
	Act bool
	// Why says why the command acted on nothing. The reply of the
	// command names the step and says what did not happen.
	Why string
	// Through says the command passes a range of steps over: the steps
	// of the round from the step the run was on up to and including
	// Step.
	Through bool
	// skippedNow reports that the step was skipped at once: its work was
	// in flight, and the command the run waits for was abandoned. The
	// run holds no decision for it: the step is skipped already.
	skippedNow bool
	// Waiting reports that the command handed the control back to a run
	// that waits for its schedule: there was no step to act on, and the
	// run goes on waiting.
	Waiting bool
	// from is the id of the step the run was on when the decision was
	// taken.
	from string
}

// The reasons a command acts on nothing.
//
// A reason names the state of the step the command looked at. The
// reply of the command reads it: the operator cannot tell that their
// command did nothing from the state of the run alone.
const (
	// reasonSucceeded says the step did its job.
	reasonSucceeded = "already succeeded"
	// reasonRunning says the work of the step is in flight.
	reasonRunning = "is still running"
	// reasonSkipped says the step was passed over already.
	reasonSkipped = "is already skipped"
	// reasonCannotRun says the step cannot run again.
	reasonCannotRun = "cannot run again"
	// reasonNotRun says the step has not run yet.
	reasonNotRun = "has not run"
	// reasonWorking says the run is working on the step on its own.
	reasonWorking = "is being worked on"
	// reasonCannotSkip says the step could not be passed over.
	reasonCannotSkip = "cannot be skipped"
)

// prepareDecision records the operator's decision for the run's next
// turn and hands the control back to the run.
//
// It reports what the command did with the step the run is on, and
// whether the run was waiting at the gate: a run that waits for the
// operator has to be woken, a run that is working goes on by itself.
//
// The text is what the operator typed after the subcommand. Its first
// token is the step the command acts on when the workflow has a step
// with that id; the rest of the text is the note. A first token the
// workflow does not know makes the whole text the note.
//
// The command hands the control back either way: a run that waits for
// the operator goes on. A command that acts on nothing records no
// decision: the plan runs the step it was going to run anyway. A
// decision the run still holds — one it has not taken yet — is the
// run's own: this command does not touch it.
//
// The decision is refused when the run waits for an answer: that
// state has its own command, `/me reply`.
func (r *run) prepareDecision(kind, text string) (OperatorDecision, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// A run that waits for its schedule has no step to act on: the
	// command is about the wait, not about a step.
	if r.waitingLocked() {
		return r.prepareWaitingDecisionLocked(kind, text)
	}

	target, note := r.splitTargetLocked(text)
	d, err := r.decideDirectiveLocked(kind, target)
	if err != nil {
		return OperatorDecision{}, false, err
	}

	// A pause that has not taken effect yet is taken back: the run
	// goes on.
	paused := r.paused
	r.pauseRequested = false
	r.paused = false
	r.pauseReason = ""
	r.drainPause()
	r.phase = PhaseRunning
	if d.Act && !d.skippedNow {
		r.directive = &directive{Kind: kind, Step: d.Step, From: d.from, Through: d.Through}
	}
	// The note is the operator's instruction: it joins the
	// conversation the chat model reads.
	if strings.TrimSpace(note) != "" {
		r.messages = append(r.messages, llm.Message{
			Role:  llm.RoleUser,
			Parts: []llm.Part{{Type: llm.PartText, Text: note}},
		})
	}
	return d, paused, nil
}

// prepareWaitingDecisionLocked records the operator's decision for a
// run that waits for its schedule.
//
// The run has no step to act on: `/me next` is refused, and `/me resume`
// hands the control back. The run goes on waiting for the moment it was
// waiting for — the schedule does not move because the operator said
// something.
//
// The caller holds the lock.
func (r *run) prepareWaitingDecisionLocked(kind, text string) (OperatorDecision, bool, error) {
	target, note := r.splitTargetLocked(text)
	if target != "" {
		// The command named a step: the run has none to act on.
		return OperatorDecision{}, false, &Refusal{
			Reason:  ReasonBadTarget,
			Message: "the run is waiting for its schedule: there is no step to " + directiveVerb(kind),
		}
	}
	if kind == directiveNext {
		return OperatorDecision{}, false, &Refusal{
			Reason:  ReasonBadTarget,
			Message: "the run is waiting for its schedule: there is no step to skip",
		}
	}
	// The control comes back: the run goes on waiting.
	paused := r.paused
	r.pauseRequested = false
	r.paused = false
	r.pauseReason = ""
	r.phase = PhaseWaiting
	r.drainPause()
	// The note is the operator's instruction: it joins the
	// conversation the chat model reads.
	if strings.TrimSpace(note) != "" {
		r.messages = append(r.messages, llm.Message{
			Role:  llm.RoleUser,
			Parts: []llm.Part{{Type: llm.PartText, Text: note}},
		})
	}
	return OperatorDecision{Waiting: true}, paused, nil
}

// splitTarget reads the step the operator named out of the text of the
// command.
//
// The target is a positional argument: the first token of the text is
// the target when the workflow has a step with that id, and the rest
// of the text is the note. A first token the workflow does not know
// makes the whole text the note: the command reads what it always
// read.
//
// The caller holds the lock.
func (r *run) splitTargetLocked(text string) (string, string) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", ""
	}
	first, rest := splitToken(trimmed)
	if first == "" || wfe.StepByID(r.workflow, first) == nil {
		return "", trimmed
	}
	return first, strings.TrimSpace(rest)
}

// skipRange passes the steps of the range over and records them.
//
// The range, the steps whose work is in flight and the record of the
// skip are one thing: they happen under the run's lock.
//
// The step of the range whose work is in flight is named, when there
// is one. A caller that may not pass over a step whose work is in
// flight says so: the range is left alone and the step is named.
//
// The caller holds the lock.
func (r *run) skipRangeLocked(from, target, summary string, allowInFlight bool) ([]wfe.StepState, string, error) {
	steps, err := wfe.SkipRange(r.state, r.workflow, from, target)
	if err != nil {
		return nil, "", err
	}
	busy := ""
	for _, step := range steps {
		if r.stepInFlightLocked(step.ID) {
			busy = step.ID
			break
		}
	}
	if busy != "" && !allowInFlight {
		// The work is in flight: the range is left alone.
		return nil, busy, nil
	}
	return wfe.SkipSteps(r.state, r.workflow, steps, summary), busy, nil
}

// splitToken splits the first whitespace-separated token off a text.
func splitToken(text string) (string, string) {
	idx := strings.IndexAny(text, " \t\r\n")
	if idx < 0 {
		return text, ""
	}
	return text[:idx], text[idx+1:]
}

// decideDirectiveLocked says what the operator's command will do with
// the step it named, or with the step the run is on. The caller holds
// the lock.
//
// A command that names a step moves the plan to it: the steps of the
// round between the step the run is on and the step the operator named
// are passed over. A command that names no step acts on the step the
// run is on, as it always did.
func (r *run) decideDirectiveLocked(kind, target string) (OperatorDecision, error) {
	if r.ask != nil {
		return OperatorDecision{}, &Refusal{
			Reason:  ReasonNotPaused,
			Message: "this run is waiting for an answer: use /me reply <text>",
		}
	}
	if target != "" {
		return r.decideTargetLocked(kind, target)
	}
	return r.decideCurrentLocked(kind)
}

// decideCurrentLocked says what the operator's command will do with
// the step the run is on. The caller holds the lock.
//
// The command acts only on a step that ran and did not succeed, and
// only when that step may run again: that is the step the run's own
// execution layer acts on, so the promise the command makes and the
// action the run performs agree. A step that succeeded, that was
// passed over already, or that the plan runs anyway has nothing to
// decide: the command holds no decision, and says why.
//
// A step whose work is in flight is the exception: `/me next` passes
// it over. A step that is stuck in a retry loop is exactly the step
// the operator has to be able to pass over.
//
// A run that is working decides for itself: there is nothing for the
// operator to decide there either.
//
// The run refuses a decision while it waits for an answer: that state
// has its own command, `/me reply`.
func (r *run) decideCurrentLocked(kind string) (OperatorDecision, error) {
	stepID := r.targetStepLocked()
	if stepID == "" || r.stepIndex(stepID) < 0 {
		return OperatorDecision{}, &Refusal{
			Reason:  reasonError,
			Message: "there is no step to " + directiveVerb(kind),
		}
	}

	d := OperatorDecision{Step: stepID}
	// The work of the step is in flight: its command was sent to the
	// chat and has not come back. The step cannot run again, and
	// `/me next` passes it over anyway — when the command can be
	// abandoned.
	if r.stepInFlightLocked(stepID) {
		if kind == directiveNext && r.canAbandonCommandLocked(stepID) {
			d.Act = true
			d.skippedNow = true
			return d, nil
		}
		d.Why = reasonRunning
		return d, nil
	}
	st, ran := r.stepStateLocked(stepID)
	if ran && r.stepSkippedLocked(stepID) {
		// The step was passed over already: there is nothing to skip.
		d.Why = reasonSkipped
		return d, nil
	}
	if ran && st.Outcome.Succeeded() {
		// The step did its job: there is nothing to repair, and
		// nothing to skip.
		d.Why = reasonSucceeded
		return d, nil
	}
	// The run is working: it decides for itself.
	if !r.pausePendingLocked() {
		d.Why = reasonWorking
		return d, nil
	}
	if ran {
		// The step ran and did not succeed: it is the step a decision
		// acts on. `/me resume` needs a step that may run again: a
		// step of an earlier round cannot, the plan has moved on
		// without it.
		if kind == directiveNext {
			d.Act = true
			return d, nil
		}
		if !r.runnableStepLocked(stepID) {
			d.Why = reasonCannotRun
			return d, nil
		}
		d.Act = true
		return d, nil
	}
	// The step has not run: the plan runs it. `/me next` passes it
	// over anyway — the operator asked for it.
	if kind == directiveNext {
		d.Act = true
		return d, nil
	}
	d.Why = reasonNotRun
	return d, nil
}

// decideTargetLocked says what the operator's command will do with the
// step it named. The caller holds the lock.
//
// The step is named by its id: the run knows where it stands, and the
// command moves the plan to the step the operator named. The steps of
// the round between the step the run is on and the step the operator
// named are passed over.
//
// The command refuses a target it cannot move: a step of another job,
// a step that has passed, a step that did its job already, and a step
// of the range whose work is in flight and is not a chat command.
func (r *run) decideTargetLocked(kind, target string) (OperatorDecision, error) {
	from := r.targetStepLocked()
	if from == "" || r.stepIndex(from) < 0 {
		return OperatorDecision{}, &Refusal{
			Reason:  reasonError,
			Message: "there is no step to " + directiveVerb(kind),
		}
	}
	steps, err := wfe.SkipRange(r.state, r.workflow, from, target)
	if err != nil {
		return OperatorDecision{}, &Refusal{Reason: ReasonBadTarget, Message: err.Error()}
	}
	if kind == directiveResume {
		if err := r.checkResumableLocked(target); err != nil {
			return OperatorDecision{}, &Refusal{Reason: ReasonBadTarget, Message: err.Error()}
		}
	}
	// A step of the range that is running: the run cannot go on while
	// it runs, unless the command it waits for may be abandoned.
	for _, step := range steps {
		if !r.stepInFlightLocked(step.ID) {
			continue
		}
		if !r.canAbandonCommandLocked(step.ID) {
			return OperatorDecision{}, &Refusal{
				Reason:  ReasonBadTarget,
				Message: fmt.Sprintf("the step %q is still running and it is not a chat command", step.ID),
			}
		}
	}
	d := OperatorDecision{Step: target, from: from}
	if kind == directiveNext {
		d.Through = true
		for _, step := range steps {
			if r.stepInFlightLocked(step.ID) {
				// The run waits for the command the step sent: the
				// skip cannot wait for the run's next turn.
				d.Act = true
				d.skippedNow = true
				return d, nil
			}
		}
	}
	// The run is working: it decides for itself.
	if !r.pausePendingLocked() {
		d.Why = reasonWorking
		// The step the run works on is the one the command looks at:
		// the step the operator named is not the one in flight.
		d.Step = from
		return d, nil
	}
	d.Act = true
	return d, nil
}

// checkResumableLocked says whether the step may run again. The
// caller holds the lock.
//
// A step that has not run has nothing to run again, and a step that
// did its job has nothing to repair.
func (r *run) checkResumableLocked(stepID string) error {
	st, ran := r.stepStateLocked(stepID)
	if !ran {
		return fmt.Errorf("the step %q has not run", stepID)
	}
	if st.Pending {
		return fmt.Errorf("the step %q is still running", stepID)
	}
	if st.Outcome.Succeeded() {
		return fmt.Errorf("the step %q already succeeded", stepID)
	}
	if !r.runnableStepLocked(stepID) {
		return fmt.Errorf("the step %q cannot run again", stepID)
	}
	return nil
}

// directiveVerb renders what the directive does, for the messages the
// operator reads.
func directiveVerb(kind string) string {
	if kind == directiveNext {
		return "skip"
	}
	return "resume"
}

// takeDirective takes the operator's decision and forgets it.
//
// A decision is taken once: the loop applies it on its next turn.
func (r *run) takeDirective() *directive {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.directive
	r.directive = nil
	return d
}

// targetStep returns the step the run is on: the subject of the last
// judgment, or the step the run worked on when it has no judgment.
func (r *run) targetStep() (wfe.Step, bool) {
	r.mu.Lock()
	stepID := r.targetStepLocked()
	r.mu.Unlock()
	if stepID == "" {
		return wfe.Step{}, false
	}
	return r.stepByID(stepID)
}

// targetStepLocked returns the id of the step the run is on. The
// caller holds the lock.
//
// The judgment names the step it is about. A run that has no judgment
// — the operator took the chat back, the agent was throttled — is on
// the step it ran last, when that step did not succeed: the operator
// took the chat back over that step. A run whose last step succeeded
// is on the first step of the plan's ready set.
//
// It is not the step whose budget bounds the run: that one names the
// step that ran last once that step succeeded, and the operator would
// act on the wrong step.
func (r *run) targetStepLocked() string {
	if r.judgmentStep != "" {
		return r.judgmentStep
	}
	if id := r.policy.CurrentStepID(); id != "" && !r.stepSucceededLocked(id) {
		return id
	}
	if ids := r.readyStepIDsLocked(); len(ids) > 0 {
		return ids[0]
	}
	return ""
}

// stepSucceededLocked reports whether the step ended ok. The caller
// holds the lock.
func (r *run) stepSucceededLocked(stepID string) bool {
	for _, st := range r.state.Steps {
		if st.ID == stepID {
			return st.Outcome.Succeeded()
		}
	}
	return false
}

// stepInFlightLocked reports whether the work of the step is in
// flight: its command was sent to the chat and has not come back.
//
// The caller holds the lock.
func (r *run) stepInFlightLocked(stepID string) bool {
	if r.runningStep == stepID {
		// The run is executing the step: its command is on its way.
		return true
	}
	// The step started and has not settled: its command waits for an
	// answer.
	st, ok := r.stepStateLocked(stepID)
	return ok && st.Pending
}

// canAbandonCommandLocked reports whether the run can be told that the
// command of the step was abandoned: the run waits for that command.
//
// Only a chat command can be abandoned. A shell, a wait or an action
// belongs to the run itself, and the run cannot go on while it runs.
//
// The caller holds the lock.
func (r *run) canAbandonCommandLocked(stepID string) bool {
	if r.inflight == nil {
		// The run waits for no command: there is nothing to abandon.
		return false
	}
	if r.runningStep == stepID {
		// The run is executing the step: its command is on its way.
		return true
	}
	// The step started and has not settled: its command waits for an
	// answer.
	st, ok := r.stepStateLocked(stepID)
	return ok && st.Pending
}

// stepSkipped reports whether the step was passed over: the operator
// or the agent skipped it.
//
// A step that was passed over keeps its record: the verdict that
// arrives late does not put it back into the plan.
func (r *run) stepSkipped(stepID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stepSkippedLocked(stepID)
}

// stepSkippedLocked reports whether the step was passed over. The
// caller holds the lock.
func (r *run) stepSkippedLocked(stepID string) bool {
	st, ok := r.stepStateLocked(stepID)
	return ok && isSkippedOutcome(st.Outcome)
}

// isSkippedOutcome reports whether the outcome says the step was passed
// over.
func isSkippedOutcome(out outcome.Outcome) bool {
	if !out.Success {
		return false
	}
	switch out.StatusText {
	case operatorSkippedSummary, agentSkippedSummary:
		return true
	}
	return false
}

// setRunningStep records the step whose work is in flight.
func (r *run) setRunningStep(stepID string) {
	r.mu.Lock()
	r.runningStep = stepID
	r.mu.Unlock()
}

// clearRunningStep forgets the step whose work is in flight.
func (r *run) clearRunningStep() {
	r.mu.Lock()
	r.runningStep = ""
	r.mu.Unlock()
}

// wake tells the run that the operator is waiting for it.
//
// The signal is buffered: the run may not have reached the gate yet.
func (r *run) wake() {
	select {
	case r.unpause <- struct{}{}:
	default:
	}
}

// drainUnpause forgets a wake that came before the run waited.
//
// The operator's decision takes the pause back and wakes the run. A
// wake that arrives before the run reaches the gate is stale: the
// pause it belonged to is gone, and the next pause must not be
// swallowed by it.
func (r *run) drainUnpause() {
	select {
	case <-r.unpause:
	default:
	}
}

// applyDirective carries out the operator's decision.
//
// The decision is applied at the start of a turn, before the plan runs:
// the plan then sees the state the decision left behind.
func (s *Service) applyDirective(ctx context.Context, r *run) error {
	d := r.takeDirective()
	if d == nil {
		return nil
	}
	// The decision is taken once: the run no longer carries it.
	switch d.Kind {
	case directiveResume:
		return s.applyResume(ctx, r, d.Step)
	case directiveNext:
		if d.Through {
			return s.applySkipThrough(ctx, r, d.From, d.Step)
		}
		return s.applyNext(ctx, r, d.Step)
	}
	return nil
}

// applySkipThrough passes the steps of the round over, up to and
// including the target.
//
// The steps of the range are recorded as skipped: the facts they
// produced are kept, the errors go, and the plan goes on with the
// workflow.
func (s *Service) applySkipThrough(ctx context.Context, r *run, from, target string) error {
	if from == "" || target == "" {
		return nil
	}
	states, _, err := s.skipThrough(ctx, r, from, target, operatorSkippedSummary, true)
	if err != nil || len(states) == 0 {
		return nil
	}
	res := stepResult{Outcome: states[len(states)-1].Outcome}
	s.recordOperatorAction(r, toolNext, map[string]any{"step_id": target}, res)
	return nil
}

// applyResume runs the step the decision names again.
//
// The step's budget for the round starts over: the operator asked for
// the step to run again, and the chances the agent spent are spent no
// more.
//
// A step that has not run yet, that is still running or that succeeded
// has nothing to retry: the decision is dropped and the plan goes on.
func (s *Service) applyResume(ctx context.Context, r *run, stepID string) error {
	if stepID == "" {
		return nil
	}
	step, ok := r.stepByID(stepID)
	if !ok {
		return nil
	}
	st, ok := r.stepState(step.ID)
	if !ok || st.Pending || st.Outcome.Succeeded() {
		return nil
	}
	if !r.runnableStep(step.ID) {
		return nil
	}
	res, err := s.runStepAgain(ctx, r, step, true)
	if err != nil {
		if isToolError(err) {
			// The step may not run now: the plan goes on and the model
			// decides what happens next.
			return nil
		}
		return err
	}
	s.recordOperatorAction(r, toolResume, nil, res)
	return nil
}

// applyNext skips the step the decision names.
//
// The step is recorded as skipped: the facts it produced are kept, the
// error goes, and the plan goes on with the workflow.
//
// A step that is still running is left alone: the work is in flight.
// A step that did its job is left alone too: there is nothing to skip.
func (s *Service) applyNext(ctx context.Context, r *run, stepID string) error {
	if stepID == "" {
		return nil
	}
	step, ok := r.stepByID(stepID)
	if !ok {
		return nil
	}
	st, ran := r.stepState(step.ID)
	if ran {
		if st.Pending {
			return nil
		}
		if st.Outcome.Succeeded() {
			return nil
		}
	}
	res, err := s.skipStep(ctx, r, step, operatorSkippedSummary)
	if err != nil {
		// The step was not passed over: the command records nothing.
		return nil
	}
	s.recordOperatorAction(r, toolNext, nil, res)
	return nil
}

// skipRunningStep skips the step whose work is in flight.
//
// The step is recorded as skipped: the facts it produced are kept, the
// plan goes on. The command the run waits for is abandoned: the wait
// ends at once, and the run goes on to its next step.
//
// The command itself is not cancelled: the chat owns it, and what it
// produces lands in the chat when it finishes.
func (s *Service) skipRunningStep(ctx context.Context, r *run, stepID string) {
	step, ok := r.stepByID(stepID)
	if !ok {
		return
	}
	res, err := s.skipStep(ctx, r, step, operatorSkippedSummary)
	if err != nil {
		// The step was not passed over: the command records nothing
		// and the run goes on waiting for the command.
		return
	}
	s.recordOperatorAction(r, toolNext, nil, res)
	r.abandonCommand()
}

// skipThroughNow passes the steps of the range over at once.
//
// The run waits for the command the step sent, and a decision that
// waited for the run's next turn would wait for the command to finish.
// The steps of the range are recorded as skipped at once, and the
// command the run waits for is abandoned.
//
// It reports why the range was not passed over, when it was not: a
// range that cannot be passed over leaves the run waiting for its
// command.
func (s *Service) skipThroughNow(ctx context.Context, r *run, d OperatorDecision) string {
	states, _, err := s.skipThrough(ctx, r, d.from, d.Step, operatorSkippedSummary, true)
	if err != nil {
		return skipReason(err)
	}
	if len(states) == 0 {
		return reasonCannotSkip
	}
	res := stepResult{Outcome: states[len(states)-1].Outcome}
	s.recordOperatorAction(r, toolNext, map[string]any{"step_id": d.Step}, res)
	r.abandonCommand()
	return ""
}

// skipReason renders why a range was not passed over.
func skipReason(err error) string {
	var skipErr *wfe.SkipError
	if errors.As(err, &skipErr) {
		return skipErr.Reason
	}
	return reasonCannotSkip
}

// recordOperatorAction records what the operator did in the
// conversation the chat model reads.
//
// The action is a synthetic assistant tool call with its result: the
// model sees what the operator did when it takes over.
func (s *Service) recordOperatorAction(r *run, tool string, args map[string]any, res stepResult) {
	if args == nil {
		args = map[string]any{}
	}
	recordSyntheticCall(r, operatorCallID, tool, args)
	s.appendToolResult(r, pendingCall{ID: operatorCallID, Name: tool}, res, false)
}
