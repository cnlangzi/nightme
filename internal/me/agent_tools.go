package me

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cnlangzi/nightme/internal/gateway/observe"
	"github.com/cnlangzi/nightme/internal/llm"
	"github.com/cnlangzi/nightme/internal/messages"
	"github.com/cnlangzi/nightme/pkg/outcome"
	"github.com/cnlangzi/nightme/pkg/wfe"
)

// The tools the chat model may call.
const (
	// toolResume runs the step that broke again.
	toolResume = "resume"
	// toolNext says the step is already done.
	toolNext = "next"
	// toolSetOutput writes into the output of a step that ran.
	//
	// The agent knows a fact or a verdict of a step is wrong: the tool
	// is how it says so.
	toolSetOutput = "set_output"
	// toolRunStep names the step the decision model ran.
	//
	// The chat model has no such tool: it repairs a gap and says which
	// way to go. The decision model's action is recorded under this
	// name, so the conversation the chat model reads stays consistent.
	toolRunStep = "run_step"
	// toolInstruct sends a free-form prompt to the coding agent.
	toolInstruct = "instruct"
	// toolAgent asks the thinking of the owner.
	toolAgent = "agent"
	// toolAnswerChoice answers a pending prompt of the chat.
	toolAnswerChoice = "answer_choice"
	// toolAskHuman asks the user.
	toolAskHuman = "ask_human"
	// toolRepoStatus reads the repository facts.
	toolRepoStatus = "repo_status"
	// toolWait waits for a duration before the model looks again.
	toolWait = "wait"
	// toolEndRound ends the round of the job the run is on.
	toolEndRound = "end_round"
	// toolFinish ends the run.
	toolFinish = "finish"
)

// The keys the facts of the output correction carry.
//
// The correction says what it wrote and what the step's verdict is
// now: the model reads both.
const (
	// outcomeKeyStep is the step whose output was written.
	outcomeKeyStep = "step"
	// outcomeKeyKey is the name of the fact that was written.
	outcomeKeyKey = "key"
	// outcomeKeyValue is the value that was written.
	outcomeKeyValue = "value"
	// outcomeKeyStatus is the status the step ended with.
	outcomeKeyStatus = "status"
	// outcomeKeySuccess is whether the step succeeded.
	outcomeKeySuccess = "success"
)

// maxWait is how long one wait may last.
//
// The wait happens inside the agent's turn: the model waits, looks
// again and decides. A wait longer than this would hold the turn for
// too long, so it is cut short.
const maxWait = 10 * time.Minute

// toolError is a failure the model can correct.
//
// It comes back as a tool error result, so the model sees what went
// wrong and tries again. It does not end the run.
type toolError struct{ msg string }

func (e *toolError) Error() string { return e.msg }

// isToolError reports whether the error is one the agent can correct.
//
// A tool error does not end the run: it comes back to the agent, which
// tries again.
func isToolError(err error) bool {
	var te *toolError
	return errors.As(err, &te)
}

// toolErrorf builds a tool error.
func toolErrorf(format string, args ...any) error {
	return &toolError{msg: fmt.Sprintf(format, args...)}
}

// stepResult is the result of a command the run sent to the the
// chat.
//
// The verdict is the outcome contract's own: a status, the words that
// say what happened, and the facts the command reported.
type stepResult struct {
	outcome.Outcome
	// Transcript is the tail of what the coding agent said.
	Transcript string `json:"transcript,omitempty"`
	// entries is the whole transcript of the execution. It is not
	// part of the tool result — the model reads the truncated
	// transcript above — but the run scans every line of it.
	entries []observe.Entry
	// phase says where the command stands.
	phase stepPhase
}

// stepPhase says where a command stands.
type stepPhase int

const (
	// phaseSettled means the command reported a verdict.
	phaseSettled stepPhase = iota
	// phaseWaiting means the command is still running: it has no
	// verdict yet.
	phaseWaiting
	// phaseAbandoned means the operator passed the command over
	// while it was in flight.
	phaseAbandoned
	// phaseInterrupted means the execution of the command is gone.
	phaseInterrupted
)

// toolCatalogue returns the tools the chat model may call.
//
// The nightme commands are tools of their own: they are the only way
// the model runs a command, and each carries the command's own
// description.
func (s *Service) toolCatalogue(r *run) []llm.Tool {
	tools := []llm.Tool{
		{
			Name:        toolResume,
			Description: "Run the step that broke again, after you repaired the gap.",
			Schema:      json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		},
		{
			Name:        toolNext,
			Description: "Skip the step the judgment is about and let the engine continue with the workflow. Name a step to pass the steps of the round over up to it.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"step_id":{"type":"string","description":"the step to pass the steps of the round over to"}},"additionalProperties":false}`),
		},
		{
			Name:        toolSetOutput,
			Description: "Write into the output of a step that ran: one of its facts, or its verdict. The verdict follows from the status: a 2xx is a success, anything else is not. A step that waits for what you write runs again once the condition holds.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"step_id":{"type":"string","description":"the step whose output is written"},"key":{"type":"string","description":"the name of the fact, or status, or statusText"},"value":{"type":"string","description":"the value of the fact"}},"required":["step_id","key","value"],"additionalProperties":false}`),
		},
	}
	tools = append(tools, commandTools(r)...)
	tools = append(tools,
		llm.Tool{
			Name:        toolInstruct,
			Description: "Send a free-form instruction to the coding agent, for the cases the workflow's commands do not cover.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"text":{"type":"string","description":"the instruction"}},"required":["text"],"additionalProperties":false}`),
		},
		llm.Tool{
			Name:        toolAnswerChoice,
			Description: "Answer a prompt the coding agent is waiting for — a permission request or a question.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"choice_id":{"type":"string","description":"the id of the prompt"},"option_id":{"type":"string","description":"the id of the option to pick"}},"required":["choice_id","option_id"],"additionalProperties":false}`),
		},
		llm.Tool{
			Name:        toolAskHuman,
			Description: "Ask the user a question. The run waits for the answer. The operator answers by quoting the question or by picking a button on the run card.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"question":{"type":"string","description":"the question"}},"required":["question"],"additionalProperties":false}`),
		},
		llm.Tool{
			Name:        toolRepoStatus,
			Description: "Read the repository facts of the chat: the branch, whether the tree is dirty, how far the branch is ahead of or behind its upstream and its base branch, and the directory they were read in.",
			Schema:      json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		},
		llm.Tool{
			Name:        toolWait,
			Description: "Wait before you look again — for work that is still running in the background. The duration is a Go duration (\"30s\", \"5m\") and the wait lasts at most 10 minutes.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"duration":{"type":"string","description":"how long to wait, e.g. 30s or 5m"}},"required":["duration"],"additionalProperties":false}`),
		},
		llm.Tool{
			Name:        toolEndRound,
			Description: "End the round of the job the run is on, because there is genuinely nothing left to do in it. The steps of the round that did not run are skipped, and the job starts its next round.",
			Schema:      json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		},
		llm.Tool{
			Name:        toolFinish,
			Description: "End the run and report how it went.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"status":{"type":"string","enum":["done","failed"],"description":"done when the workflow is complete, failed when it cannot go on"},"summary":{"type":"string","description":"what was done"}},"required":["status","summary"],"additionalProperties":false}`),
		},
	)
	if s.hasBrain(r) {
		tools = append(tools, llm.Tool{
			Name:        toolAgent,
			Description: "Ask the owner's thinking about a task. It investigates and comes back with the cause and a recommendation. It changes nothing.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"task":{"type":"string","description":"the question to investigate"}},"required":["task"],"additionalProperties":false}`),
		})
	}
	return tools
}

// commandTools returns the tools of the nightme commands the run may
// issue.
func commandTools(r *run) []llm.Tool {
	out := make([]llm.Tool, 0, len(r.commands))
	for _, c := range r.commands {
		name := toolName(c.Name)
		if name == "" {
			continue
		}
		out = append(out, llm.Tool{
			Name:        name,
			Description: commandDescription(c),
			Schema:      commandSchema(c),
		})
	}
	return out
}

// commandDescription renders what the model reads about a command.
func commandDescription(c CommandInfo) string {
	var b strings.Builder
	if summary := strings.TrimSpace(c.Summary); summary != "" {
		b.WriteString(summary)
	}
	if usage := strings.TrimSpace(c.Usage); usage != "" {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("usage: ")
		b.WriteString(usage)
	}
	if len(c.Subcommands) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("subcommands:")
		for _, s := range c.Subcommands {
			b.WriteString("\n- ")
			b.WriteString(s.Name)
			if summary := strings.TrimSpace(s.Summary); summary != "" {
				b.WriteString(": ")
				b.WriteString(summary)
			}
		}
	}
	return b.String()
}

// commandSchema renders the arguments of a command.
//
// A command with subcommands takes one of them; a command without
// them takes its arguments only. The arguments are always optional.
func commandSchema(c CommandInfo) json.RawMessage {
	props := map[string]any{}
	if len(c.Subcommands) > 0 {
		values := make([]string, 0, len(c.Subcommands))
		for _, s := range c.Subcommands {
			values = append(values, s.Name)
		}
		props["subcommand"] = map[string]any{
			"type":        "string",
			"description": "the subcommand to run",
			"enum":        values,
		}
	}
	props["args"] = map[string]any{
		"type":        "string",
		"description": "the arguments of the command",
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(c.Subcommands) > 0 {
		schema["required"] = []string{"subcommand"}
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
	}
	return raw
}

// runPendingCalls executes the tool calls the model asked for.
//
// The calls run one at a time and in order. A call that asks the user
// suspends the run until the answer arrives; the answer becomes the
// call's result.
//
// Every call is published to the chat: the call before it runs and
// the result after it settles. Both hang under the card the call
// started under — the run may move to another iteration while the
// call runs.
func (s *Service) runPendingCalls(ctx context.Context, r *run) error {
	for len(r.pendingCallList()) > 0 {
		if err := s.checkAlive(ctx, r); err != nil {
			return err
		}
		call := r.pendingCallList()[0]
		// The call hangs under the decision that made it: the call and
		// its result belong under the same card.
		sess := r.decisionSessionRef()
		// The call is counted before it leaves the run: what the run
		// did does not depend on what the chat shows.
		r.countTool(s.now())
		s.publishToolStart(ctx, r, sess, call)
		s.refreshRun(r)
		res, err := s.execTool(ctx, r, call)
		if err != nil {
			var te *toolError
			if errors.As(err, &te) {
				refused := stepResult{Outcome: outcome.Outcome{
					Success:    false,
					Status:     http.StatusBadRequest,
					StatusText: te.Error(),
				}}
				s.publishToolEnd(ctx, r, sess, call, refused, nil)
				s.refreshRun(r)
				s.appendToolResult(r, call, refused, true)
				r.dropPendingCall()
				continue
			}
			s.publishToolEnd(ctx, r, sess, call, stepResult{}, err)
			return err
		}
		if res.phase != phaseWaiting {
			// The call settled. A call whose command is still running
			// has no verdict yet: the result comes when the run picks
			// the command up again.
			s.publishToolEnd(ctx, r, sess, call, res, nil)
			s.refreshRun(r)
		}
		r.dropPendingCall()
		s.appendToolResult(r, call, res, false)
		if r.isFinished() {
			return errFinished
		}
	}
	return nil
}

// execTool runs one tool call.
func (s *Service) execTool(ctx context.Context, r *run, call pendingCall) (stepResult, error) {
	switch call.Name {
	case toolResume:
		return s.toolResume(ctx, r, call)
	case toolNext:
		return s.toolNext(ctx, r, call)
	case toolSetOutput:
		return s.toolSetOutput(ctx, r, call)
	case toolInstruct:
		return s.toolInstruct(ctx, r, call)
	case toolAgent:
		return s.toolAgent(ctx, r, call)
	case toolAnswerChoice:
		return s.toolAnswerChoice(ctx, r, call)
	case toolAskHuman:
		return s.toolAskHuman(ctx, r, call)
	case toolRepoStatus:
		return s.toolRepoStatus(ctx, r, call)
	case toolWait:
		return s.toolWait(ctx, r, call)
	case toolEndRound:
		return s.toolEndRound(ctx, r, call)
	case toolFinish:
		return s.toolFinish(ctx, r, call)
	default:
		if cmd, ok := r.commandFor(call.Name); ok {
			return s.toolCommand(ctx, r, call, cmd)
		}
		return stepResult{}, toolErrorf("there is no tool called %q", call.Name)
	}
}

// judgmentStep returns the step the run is on: the one the judgment
// is about.
//
// The agent names no step: the run knows it, and the engine decides
// what runs next.
func judgmentStep(r *run) (wfe.Step, error) {
	stepID := r.budgetStep()
	if stepID == "" {
		return wfe.Step{}, toolErrorf("the run is not on a step")
	}
	step, ok := r.stepByID(stepID)
	if !ok {
		return wfe.Step{}, toolErrorf("the step %q is not part of this workflow", stepID)
	}
	return step, nil
}

// toolResume runs the step that broke again.
//
// The step is the one the judgment is about: the run knows it, so the
// agent names nothing. Its budget is checked like the budget of any
// other action, and the step's verdict comes back.
func (s *Service) toolResume(ctx context.Context, r *run, _ pendingCall) (stepResult, error) {
	step, err := judgmentStep(r)
	if err != nil {
		return stepResult{}, err
	}
	st, ok := r.stepState(step.ID)
	if !ok {
		// The step never ran: there is nothing to run again.
		return stepResult{}, toolErrorf("the step %q has not run: there is nothing to resume", step.ID)
	}
	if st.Outcome.Succeeded() {
		// The step did its job: there is nothing to repair.
		return stepResult{}, toolErrorf("the step %q did not break: there is nothing to repair", step.ID)
	}
	if !r.runnableStep(step.ID) {
		return stepResult{}, toolErrorf("the step %q cannot run now: it did not run this round and it is not ready", step.ID)
	}
	return s.runStepAgain(ctx, r, step, false)
}

// runStepAgain runs the step again and records its verdict.
//
// The step's budget for the round starts over when the operator asked
// for the step to run again: the chances the agent spent are spent no
// more. The agent's own resume spends nothing: its budget is checked
// like the budget of any other action.
func (s *Service) runStepAgain(ctx context.Context, r *run, step wfe.Step, freshBudget bool) (stepResult, error) {
	if freshBudget {
		r.record(wfe.ActionKindReset, "", step.ID, outcome.Outcome{})
	}
	if err := r.checkStep(step); err != nil {
		return stepResult{}, toolErrorf("%s", err.Error())
	}
	idx := r.stepIndex(step.ID)
	// The card follows the step: the step runs in the job and the
	// round of that step.
	s.switchRoundSession(ctx, r, r.iterationOfStep(idx))
	job := wfe.JobOf(r.workflow, step.ID)
	verdict, err := s.executeStep(ctx, r, job, step)
	if err != nil {
		return stepResult{}, err
	}
	if !verdict.Settled {
		// The step is still running: it has no verdict yet.
		return stepResult{Outcome: noVerdict(verdict.Outcome.StatusText), phase: phaseWaiting}, nil
	}
	r.recordStep(job, step, verdict.Outcome)
	s.refreshRun(r)
	return stepResult{
		Outcome:    verdict.Outcome,
		Transcript: verdict.Transcript,
	}, nil
}

// toolNext skips the step the judgment is about.
//
// The step is the one the run is on: the judgment names it, and the
// run knows it. The step is recorded as skipped — the facts it produced
// are kept, the error goes — and the engine plans the next step.
//
// The agent may name a step instead: the steps of the round from the
// step the run is on up to the step it named are passed over.
func (s *Service) toolNext(ctx context.Context, r *run, call pendingCall) (stepResult, error) {
	if target, ok := callArgOptional(call, "step_id"); ok {
		return s.toolNextThrough(ctx, r, target)
	}
	step, err := judgmentStep(r)
	if err != nil {
		return stepResult{}, err
	}
	st, ok := r.stepState(step.ID)
	if !ok {
		return stepResult{}, toolErrorf("the step %q has not run: there is nothing to skip", step.ID)
	}
	if st.Pending {
		// The step is still running: the work is in flight.
		return stepResult{}, toolErrorf("the step %q is still running: wait for it", step.ID)
	}
	if st.Outcome.Succeeded() {
		// The step did its job: there is nothing to skip.
		return stepResult{}, toolErrorf("the step %q is already done: there is nothing to skip", step.ID)
	}
	res, err := s.skipStep(ctx, r, step, agentSkippedSummary)
	if err != nil {
		return stepResult{}, toolErrorf("%s", err.Error())
	}
	return res, nil
}

// toolNextThrough passes the steps of the round over, up to and
// including the target.
//
// The target is a step the agent names: the steps of the round between
// the step the run is on and the target are passed over, and the engine
// plans the next step.
func (s *Service) toolNextThrough(ctx context.Context, r *run, target string) (stepResult, error) {
	r.mu.Lock()
	from := r.targetStepLocked()
	r.mu.Unlock()
	if from == "" {
		return stepResult{}, toolErrorf("the run is not on a step")
	}
	states, busy, err := s.skipThrough(ctx, r, from, target, agentSkippedSummary, false)
	if err != nil {
		return stepResult{}, toolErrorf("%s", err.Error())
	}
	if busy != "" {
		// The work is in flight: the agent waits for it.
		return stepResult{}, toolErrorf("the step %q is still running: wait for it", busy)
	}
	if len(states) == 0 {
		return stepResult{}, toolErrorf("there is nothing to skip")
	}
	return stepResult{Outcome: states[len(states)-1].Outcome}, nil
}

// toolSetOutput writes into the output of a step.
//
// The engine owns the state: the write goes through the engine, and
// the run's history says what the agent changed. The correction costs
// a chance of the step the run is on: it is work the agent causes.
func (s *Service) toolSetOutput(ctx context.Context, r *run, call pendingCall) (stepResult, error) {
	stepID, err := callArgString(call, "step_id")
	if err != nil {
		return stepResult{}, err
	}
	key, err := callArgString(call, "key")
	if err != nil {
		return stepResult{}, err
	}
	value, err := callArgText(call, "value")
	if err != nil {
		return stepResult{}, err
	}
	before, ok := r.stepState(stepID)
	if ok && isSkippedOutcome(before.Outcome) {
		// The step was passed over: it keeps its record, and the plan
		// does not go back to it.
		return stepResult{}, toolErrorf("the step %q was passed over: it has no output to write", stepID)
	}
	r.mu.Lock()
	err = wfe.SetOutput(r.state, r.workflow, stepID, key, value)
	r.mu.Unlock()
	if err != nil {
		return stepResult{}, toolErrorf("%s", err.Error())
	}
	out, _ := r.stepState(stepID)
	r.record(wfe.ActionKindOutput, "set_output "+stepID+" "+key, r.budgetStep(), out.Outcome)
	// The verdict of the step lives in the history as well: the
	// history and the run state have to agree about it.
	r.setOutcome(stepID, out.Outcome)
	r.markSituation()
	s.refreshRoundTasks(r)
	s.refreshRun(r)
	return stepResult{Outcome: outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: "the output of " + stepID + " was written",
		Data: map[string]string{
			outcomeKeyStep:    stepID,
			outcomeKeyKey:     key,
			outcomeKeyValue:   value,
			outcomeKeyStatus:  strconv.Itoa(out.Outcome.Status),
			outcomeKeySuccess: strconv.FormatBool(out.Outcome.Success),
		},
	}}, nil
}

// skipStep records the step as skipped and returns the outcome.
//
// The facts the step produced are kept, the error goes, and the
// history agrees with the run state: the step is skipped, and the run
// says so.
func (s *Service) skipStep(ctx context.Context, r *run, step wfe.Step, summary string) (stepResult, error) {
	states, _, err := s.skipThrough(ctx, r, step.ID, step.ID, summary, true)
	if err != nil {
		return stepResult{}, err
	}
	if len(states) == 0 {
		return stepResult{}, nil
	}
	return stepResult{Outcome: states[0].Outcome}, nil
}

// skipThrough passes the steps of the range over and records what the
// run did.
//
// The engine owns the state: the steps of the range are recorded as
// skipped there. The history follows the state: the run says which
// steps it passed over, and the checklist of the round follows them.
//
// The step of the range whose work is in flight is named, when there
// is one. A caller that may not pass over a step whose work is in
// flight says so: the range is left alone.
func (s *Service) skipThrough(ctx context.Context, r *run, from, target, summary string, allowInFlight bool) ([]wfe.StepState, string, error) {
	r.mu.Lock()
	states, busy, err := r.skipRangeLocked(from, target, summary, allowInFlight)
	r.mu.Unlock()
	if err != nil {
		return nil, "", err
	}
	for _, st := range states {
		step, ok := r.stepByID(st.ID)
		if !ok {
			continue
		}
		// The history has to agree with the run state: the step is
		// skipped, and the run says so.
		r.recordSkipped(s.stepCommand(r, step), st.ID, st.Outcome)
	}
	r.markSituation()
	s.refreshRoundTasks(r)
	s.refreshRun(r)
	return states, busy, nil
}

// stepCommand renders the command a step runs, the way the run records
// it.
func (s *Service) stepCommand(r *run, step wfe.Step) string {
	if step.Kind() == wfe.StepKindWait {
		return "wait " + step.Wait
	}
	if step.Kind() == wfe.StepKindCmd && step.Message == "" {
		return "cmd " + step.Cmd.Name
	}
	if command := s.evalText(r, stepText(step)); command != "" {
		return command
	}
	return step.ID
}

// toolCommand runs a nightme command as the owner.
func (s *Service) toolCommand(ctx context.Context, r *run, call pendingCall, cmd CommandInfo) (stepResult, error) {
	sub, _ := callArgOptional(call, "subcommand")
	if len(cmd.Subcommands) > 0 {
		if sub == "" {
			return stepResult{}, toolErrorf("%s needs a subcommand", toolName(cmd.Name))
		}
		if !hasSubcommand(cmd, sub) {
			return stepResult{}, toolErrorf("%s has no subcommand %q", toolName(cmd.Name), sub)
		}
	}
	args, _ := callArgOptional(call, "args")
	command := "/" + cmd.Name
	if sub != "" {
		command += " " + sub
	}
	if args != "" {
		command += " " + args
	}
	return s.runStep(ctx, r, command)
}

// hasSubcommand reports whether the command has the subcommand.
func hasSubcommand(cmd CommandInfo, name string) bool {
	for _, s := range cmd.Subcommands {
		if s.Name == name {
			return true
		}
	}
	return false
}

// toolAgent asks the thinking of the owner.
func (s *Service) toolAgent(ctx context.Context, r *run, call pendingCall) (stepResult, error) {
	task, err := callArgString(call, "task")
	if err != nil {
		return stepResult{}, err
	}
	if err := r.checkCommandText(task); err != nil {
		return stepResult{}, toolErrorf("%s", err.Error())
	}
	reply, err := s.askBrain(ctx, r, task)
	if err != nil {
		return stepResult{}, toolErrorf("%s", err.Error())
	}
	summary, transcript := brainSummary(reply)
	data := map[string]string{}
	if reply.Model != "" {
		data[KeyModel] = reply.Model
	}
	return stepResult{
		Outcome: outcome.Outcome{
			Success:    true,
			Status:     http.StatusOK,
			StatusText: summary,
			Data:       data,
		},
		Transcript: transcript,
	}, nil
}

// runStep runs a command of the workflow and records it.
//
// A command that is a step's message is that step running: the run
// state records it, and it is the step's verdict.
//
// A command of the registry that belongs to no step is a repair: it
// counts against the step the run is on, and it never becomes that
// step's verdict.
//
// A command that could not run at all comes back as a tool error: the
// agent reads what went wrong and tries again.
//
// The action is recorded only when the command settled: a step that
// is still running has not been taken yet.
func (s *Service) runStep(ctx context.Context, r *run, command string) (stepResult, error) {
	idx, err := r.checkRun(command)
	if err != nil {
		return stepResult{}, toolErrorf("%s", err.Error())
	}
	// The step's own message is the step running. Anything else is a
	// repair: it counts against the step the run is on and leaves the
	// step's verdict alone.
	owned := r.isStepMessage(idx, command)
	// The card follows the step the command belongs to: the command
	// runs in the job and the round of that step, and the card records
	// where the run is working.
	s.switchRoundSession(ctx, r, r.iterationOfStep(idx))
	step, hasStep := r.stepAt(idx)
	if owned && hasStep && len(step.Agents) > 0 {
		// The step names a chain of agents: the chain is the step's
		// agent policy, so it runs wherever the step's own message
		// runs.
		return s.runStepChain(ctx, r, step, command)
	}
	res, err := s.runCommand(ctx, r, command, false)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return stepResult{}, err
		}
		out := failedOutcome(err.Error(), nil)
		if !hasStep {
			r.record(actionKind(owned), command, r.budgetStep(), out)
			return stepResult{}, toolErrorf("%s", err.Error())
		}
		r.record(actionKind(owned), command, step.ID, out)
		if owned {
			// The step ran: the run state carries the outcome.
			r.recordStep(wfe.JobOf(r.workflow, step.ID), step, out)
		}
		return stepResult{}, toolErrorf("%s", err.Error())
	}
	// No chain covers this command: its result is the run's own, so it
	// is the result that may hold the run up.
	s.pauseForRateLimit(ctx, r, res)
	if res.phase == phaseWaiting {
		// The command is still running: the step has no verdict yet.
		// A repair changes nothing: the command it started is picked
		// up where it left off.
		if owned {
			r.recordPending(wfe.JobOf(r.workflow, step.ID), step)
		}
		return res, nil
	}
	if res.phase == phaseAbandoned || (owned && r.stepSkipped(step.ID)) {
		// The step was passed over while its command was in flight: the
		// verdict that comes late does not put it back into the plan.
		return res, nil
	}
	out := res.Outcome
	if !hasStep {
		// The action still happened, so it is recorded — the budget
		// has to know about it. The command belongs to no step, so it
		// counts against the step the run is on: the step whose
		// command is in flight has none of its own yet.
		r.record(actionKind(owned), command, r.budgetStep(), out)
		return res, nil
	}
	r.record(actionKind(owned), command, step.ID, out)
	if owned {
		// The step ran: the run state carries the outcome, and a cmd
		// step runs its command now that it settled.
		if err := r.settleStep(wfe.JobOf(r.workflow, step.ID), step, out); err != nil {
			return stepResult{}, err
		}
	}
	return res, nil
}

// runStepChain runs the chain of agents of a step the decision model
// ran again.
//
// The chain is the step's agent policy: it runs wherever the step's
// own message runs. The command of the model is the base of the
// attempts.
func (s *Service) runStepChain(ctx context.Context, r *run, step wfe.Step, command string) (stepResult, error) {
	job := wfe.JobOf(r.workflow, step.ID)
	verdict, res, err := s.runMessage(ctx, r, job, step, command)
	if err != nil {
		return stepResult{}, err
	}
	if !verdict.Settled {
		// The command is still running: the step has no verdict yet.
		return res, nil
	}
	r.recordStep(job, step, verdict.Outcome)
	if verdict.Failure != nil {
		// The attempt could not run: the agent reads what went wrong
		// and tries again.
		return stepResult{}, toolErrorf("%s", verdict.Failure.Error())
	}
	return res, nil
}

// actionKind returns the kind an action is recorded as: a command
// that is no step's own message is a repair.
func actionKind(owned bool) wfe.ActionKind {
	if owned {
		return wfe.ActionKindRun
	}
	return wfe.ActionKindCommand
}

// toolInstruct sends a free-form prompt to the coding agent.
func (s *Service) toolInstruct(ctx context.Context, r *run, call pendingCall) (stepResult, error) {
	text, err := callArgString(call, "text")
	if err != nil {
		return stepResult{}, err
	}
	if err := r.checkInstruct(); err != nil {
		return stepResult{}, toolErrorf("%s", err.Error())
	}
	if err := r.checkCommandText(text); err != nil {
		return stepResult{}, toolErrorf("%s", err.Error())
	}
	res, err := s.runCommand(ctx, r, text, true)
	if err != nil {
		return stepResult{}, err
	}
	// No chain covers the instruction: its result is the run's own, so
	// it is the result that may hold the run up.
	s.pauseForRateLimit(ctx, r, res)
	if res.phase != phaseWaiting {
		// The instruction is a repair: it is work the agent causes, so
		// it costs a chance of the step the run is on.
		r.record(wfe.ActionKindInstruct, text, r.budgetStep(), res.Outcome)
	}
	return res, nil
}

// toolAnswerChoice answers a prompt the chat is waiting for.
//
// The answer is a click: the prompt is patched to show the choice,
// and the click reaches the agent the way a person's click reaches
// it.
func (s *Service) toolAnswerChoice(ctx context.Context, r *run, call pendingCall) (stepResult, error) {
	choiceID, err := callArgString(call, "choice_id")
	if err != nil {
		return stepResult{}, err
	}
	optionID, err := callArgString(call, "option_id")
	if err != nil {
		return stepResult{}, err
	}
	if s.cfg.Operator == nil {
		return stepResult{}, toolErrorf("nothing can answer a prompt right now")
	}
	inflight := r.inflightState()
	if inflight == nil {
		return stepResult{}, toolErrorf("no command is running, so there is no prompt to answer")
	}
	ex, ok := s.cfg.Operator.Get(inflight.MsgID)
	if !ok {
		return stepResult{}, toolErrorf("the command is no longer running")
	}
	label := ""
	found := false
	for _, choice := range ex.Choices {
		if choice.RequestID != choiceID {
			continue
		}
		found = true
		for _, opt := range choice.Options {
			if opt.ID == optionID {
				label = opt.Label
				break
			}
		}
		break
	}
	if !found {
		return stepResult{}, toolErrorf("no prompt %q is waiting", choiceID)
	}
	if label == "" {
		return stepResult{}, toolErrorf("the prompt %q has no option %q", choiceID, optionID)
	}
	if err := s.cfg.Operator.Act(ctx, r.chatID, messages.ActionPayload{
		RequestID: choiceID,
		Option:    optionID,
	}); err != nil {
		return stepResult{}, toolErrorf("the prompt could not be answered: %v", err)
	}
	return stepResult{Outcome: outcome.Outcome{Success: true, Status: http.StatusOK, StatusText: "answered: " + label}}, nil
}

// toolAskHuman asks the user and waits for the answer.
func (s *Service) toolAskHuman(ctx context.Context, r *run, call pendingCall) (stepResult, error) {
	question, err := callArgString(call, "question")
	if err != nil {
		return stepResult{}, err
	}
	reply, err := s.askUser(ctx, r, question, nil)
	if err != nil {
		return stepResult{}, err
	}
	return stepResult{Outcome: outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: "the user answered: " + reply,
		Data:       map[string]string{KeyAnswer: reply},
	}}, nil
}

// toolRepoStatus reads the repository facts of the chat.
func (s *Service) toolRepoStatus(ctx context.Context, r *run, _ pendingCall) (stepResult, error) {
	if s.cfg.Git == nil {
		return stepResult{}, toolErrorf("the repository facts are not available")
	}
	dir := s.workDir(r)
	if dir == "" {
		return stepResult{}, toolErrorf("the chat has no working directory")
	}
	facts, err := s.repoFacts(ctx, dir)
	if err != nil {
		return stepResult{}, toolErrorf("the repository facts could not be read: %v", err)
	}
	data := map[string]string{
		outcomeKeyBranch: facts.Branch,
		BoolKeyDirty:     strconv.FormatBool(facts.Dirty),
		KeyCwd:           dir,
	}
	if facts.Upstream != "" {
		data[KeyUpstream] = facts.Upstream
		data[KeyAheadOfUpstream] = strconv.Itoa(facts.AheadOfUpstream)
		data[KeyBehindUpstream] = strconv.Itoa(facts.BehindUpstream)
	}
	if facts.Base != "" {
		data[KeyBase] = facts.Base
		data[KeyAheadOfBase] = strconv.Itoa(facts.AheadOfBase)
		data[KeyBehindBase] = strconv.Itoa(facts.BehindBase)
	}
	summary := facts.Branch
	if facts.Dirty {
		summary += " (dirty)"
	}
	return stepResult{Outcome: outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: summary,
		Data:       data,
	}}, nil
}

// toolWait waits for a duration before the model looks again.
//
// The wait happens inside the agent's turn, so the model can wait and
// then look again without the run going on in the meantime. It
// belongs to the run: `/me stop` and the daemon's shutdown end it at
// once.
func (s *Service) toolWait(ctx context.Context, r *run, call pendingCall) (stepResult, error) {
	text, err := callArgString(call, "duration")
	if err != nil {
		return stepResult{}, err
	}
	d, err := time.ParseDuration(strings.TrimSpace(text))
	if err != nil {
		return stepResult{}, toolErrorf("%q is not a duration: use \"30s\" or \"5m\"", text)
	}
	if d <= 0 {
		return stepResult{}, toolErrorf("the duration must be positive")
	}
	capped := d > maxWait
	if capped {
		d = maxWait
	}

	s.refreshRun(r)
	defer func() {
		s.refreshRun(r)
	}()

	execCtx, cancel := r.runContext(ctx)
	defer cancel()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-execCtx.Done():
		return stepResult{}, execCtx.Err()
	}
	summary := "waited " + d.String()
	if capped {
		summary += " (a wait lasts at most 10 minutes)"
	}
	return stepResult{Outcome: outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: summary,
	}}, nil
}

// toolEndRound ends the round of the job the run is on.
//
// It is the generic signal for "there is nothing left to do here":
// the steps of the round that did not run are skipped, and the job
// starts its next round.
func (s *Service) toolEndRound(ctx context.Context, r *run, _ pendingCall) (stepResult, error) {
	job, round := r.brainIteration()
	if job == "" {
		return stepResult{}, toolErrorf("the run is not on a job yet")
	}
	r.mu.Lock()
	err := wfe.EndRound(r.state, r.workflow, job)
	r.mu.Unlock()
	if err != nil {
		return stepResult{}, toolErrorf("%s", err.Error())
	}
	// The round moved on: the model reads the new situation before it
	// decides again.
	r.markSituation()
	s.refreshRun(r)
	return stepResult{Outcome: outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: fmt.Sprintf("the round %d of %s is over", round, job),
	}}, nil
}

// toolFinish ends the run.
func (s *Service) toolFinish(ctx context.Context, r *run, call pendingCall) (stepResult, error) {
	status, err := callArgString(call, "status")
	if err != nil {
		return stepResult{}, err
	}
	summary, err := callArgString(call, "summary")
	if err != nil {
		return stepResult{}, err
	}
	if err := r.checkFinish(status); err != nil {
		return stepResult{}, toolErrorf("%s", err.Error())
	}
	if status == "failed" {
		// The model says the run did not work: the reason is the
		// error, and the summary says how it ended.
		r.markFinished()
		r.setSummary("the run failed")
		s.finish(r, PhaseFailed, summary)
	} else if r.deferFinish() {
		// A run that waits for a schedule does not end: the workflow is
		// over and the run waits for its next trigger.
		r.setSummary(summary)
		r.markWorkflowOver()
	} else {
		r.markFinished()
		r.setSummary(summary)
		s.finish(r, PhaseDone, "")
	}
	s.refreshRun(r)
	code := http.StatusOK
	if status == "failed" {
		code = http.StatusInternalServerError
	}
	return stepResult{Outcome: outcome.Outcome{
		Success:    status != "failed",
		Status:     code,
		StatusText: summary,
	}}, nil
}

// finishLine renders the summary of a finished run.
func finishLine(r *run, status, summary string) string {
	icon := "✅"
	if status != "done" {
		icon = "❌"
	}
	r.mu.Lock()
	actions := len(r.policy.History)
	s1, s2 := r.system1Decisions, r.system2Decisions
	u1, u2 := r.system1Usage, r.system2Usage
	r.mu.Unlock()
	line := fmt.Sprintf("%s %s · %d actions · system-1: %d decisions, %d tokens · system-2: %d decisions, %d tokens",
		icon, strings.TrimSpace(summary), actions, s1, u1.Total(), s2, u2.Total())
	return line
}

// runCommand sends a command to the chat and waits for it.
//
// A command that is already running is picked up where it left off,
// so a step that came back early — waiting for a prompt, or stalled —
// can be resumed instead of run twice.
//
// The command does not decide to pause the run: the layer that owns the
// result does. A chain of agents swallows a broken attempt and tries
// the next one, so only the chain's final result can hold the run up.
func (s *Service) runCommand(ctx context.Context, r *run, command string, instruct bool) (stepResult, error) {
	res, err := s.runCommandInner(ctx, r, command, instruct)
	if err != nil {
		return res, err
	}
	s.reportOutcome(r, command, res)
	return res, nil
}

// pauseForRateLimit holds the run up when the result says the agent is
// throttled.
//
// The agent is throttled and running the command again makes it worse,
// so the run waits for the operator. Only the owner of the result
// decides: a chain that swallowed a broken attempt goes on with the
// next agent, and a command no chain covers pauses on its own.
func (s *Service) pauseForRateLimit(ctx context.Context, r *run, res stepResult) {
	if !throttled(res) {
		return
	}
	r.requestPause(rateLimitReason)
	s.showStateOnPause(ctx, r)
	s.announcePause(ctx, r, rateLimitReason)
}

// reportOutcome records how a command ended and refreshes the run's
// overview.
func (s *Service) reportOutcome(r *run, command string, res stepResult) {
	r.setTranscript(command, res.Transcript)
	s.refreshRun(r)
}

// runCommandInner sends the command and waits for it.
func (s *Service) runCommandInner(ctx context.Context, r *run, command string, instruct bool) (stepResult, error) {
	if s.cfg.Operator == nil {
		return stepResult{}, errors.New("me: no operator: the chat cannot be driven")
	}
	msgID := ""
	if inflight := r.inflightState(); inflight != nil && inflight.Command == command {
		ex, ok := s.cfg.Operator.Get(inflight.MsgID)
		switch {
		case !ok:
			// The execution is gone: the daemon that carried it is
			// no longer watching it.
			r.clearInflight()
			return stepResult{Outcome: noVerdict("the command was interrupted"), phase: phaseInterrupted}, nil
		case ex.Phase == observe.PhaseSettled:
			r.clearInflight()
			return resultOf(ex), nil
		default:
			msgID = inflight.MsgID
		}
	}
	if msgID == "" {
		id, err := s.speak(ctx, r, command, "")
		if err != nil {
			return stepResult{}, fmt.Errorf("the chat could not run %q: %w", command, err)
		}
		msgID = id
		r.setInflight(&inflightState{MsgID: msgID, Command: command, Instruct: instruct})
		// The state of the run goes to the chat right away: the
		// command is in flight.
		s.refreshRun(r)
	}
	return s.watchCommand(ctx, r, msgID, command)
}

// watchCommand waits for a command to settle.
//
// The run has no clock of its own here: the agent behind the command
// decides when it is done, and its verdict is the verdict. The run
// only watches.
//
// It comes back early when the chat asks something — the agent is
// waiting for an answer, and the model can answer it — and when the
// command was abandoned: the operator passed the step over, and the
// run goes on to its next step.
func (s *Service) watchCommand(ctx context.Context, r *run, msgID, command string) (stepResult, error) {
	ch := r.watchChannel()
	if ch == nil {
		ch = s.cfg.Operator.Watch(msgID)
		r.setWatchChannel(ch)
	}
	// The command can be abandoned while the run watches it.
	abandon := r.abandonChannel()

	for {
		select {
		case <-ctx.Done():
			return stepResult{}, ctx.Err()
		case <-r.ctx.Done():
			return stepResult{}, r.ctx.Err()
		case <-abandon:
			// The command was abandoned: the wait ends, and the run
			// goes on to its next step.
			return stepResult{Outcome: noVerdict("the command was abandoned"), phase: phaseAbandoned}, nil
		case ex, ok := <-ch:
			if !ok {
				// The watcher was closed without a final snapshot.
				ex, found := s.cfg.Operator.Get(msgID)
				if !found {
					r.clearInflight()
					return stepResult{Outcome: noVerdict("the command was interrupted"), phase: phaseInterrupted}, nil
				}
				if ex.Phase != observe.PhaseSettled {
					// The watcher closed while the command was
					// still running. The next attempt watches the
					// execution again.
					r.clearWatch()
					return s.waitingResult("the command is no longer running"), nil
				}
				r.clearInflight()
				return resultOf(ex), nil
			}
			if ex.Phase == observe.PhaseSettled {
				r.clearInflight()
				return resultOf(ex), nil
			}
			if len(ex.Choices) > 0 {
				return s.waitingResult(fmt.Sprintf("the chat is waiting for an answer: %s", ex.Choices[0].Title)), nil
			}
			// The command is still running: the run reads its own facts
			// again now and then. The read is throttled, so a chatty
			// command does not read the repository on every line it
			// produces.
			s.refreshRun(r)
		}
	}
}

// truncate shortens a text to n characters.
func truncate(text string, n int) string {
	if len(text) <= n {
		return text
	}
	return text[:n] + "…"
}

// waitingResult builds the result of a command that is not finished
// yet.
func (s *Service) waitingResult(reason string) stepResult {
	return stepResult{Outcome: noVerdict(reason), phase: phaseWaiting}
}

// resultOf turns a settled execution into the result of a command.
func resultOf(ex observe.Execution) stepResult {
	res := stepResult{Outcome: ex.Outcome}
	res.Transcript = transcriptOf(ex)
	res.entries = ex.Transcript
	return res
}

// transcriptOf renders the transcript of an execution, keeping its
// head and its tail.
//
// A long transcript is cut: the opening lines say what was asked, the
// closing lines say how it ended.
func transcriptOf(ex observe.Execution) string {
	var b strings.Builder
	for i, entry := range ex.Transcript {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(entry.Text)
	}
	text := b.String()
	if len(text) <= transcriptBytes {
		return text
	}
	half := transcriptBytes / 2
	return text[:half] + "\n…\n" + tailText(text, half)
}

// appendToolResult adds the result of a tool call to the
// conversation.
func (s *Service) appendToolResult(r *run, call pendingCall, res stepResult, isError bool) {
	raw, err := json.Marshal(res)
	if err != nil {
		raw = json.RawMessage(`{"status":"error","summary":"the result could not be encoded"}`)
	}
	r.appendMessage(llm.Message{
		Role: llm.RoleTool,
		Parts: []llm.Part{{
			Type:       llm.PartToolResult,
			ToolCallID: call.ID,
			ToolName:   call.Name,
			Text:       string(raw),
			IsError:    isError,
		}},
	})
}

// callArgs reads the arguments of a tool call.
//
// A call that carries no arguments has none: the reader of an
// argument is the one that says the argument is missing.
func callArgs(call pendingCall) (map[string]any, error) {
	if len(call.Args) == 0 {
		return nil, nil
	}
	var args map[string]any
	if err := json.Unmarshal(call.Args, &args); err != nil {
		return nil, toolErrorf("the arguments of %s are not valid JSON", call.Name)
	}
	return args, nil
}

// callArgString reads a string argument of a tool call.
func callArgString(call pendingCall, name string) (string, error) {
	args, err := callArgs(call)
	if err != nil {
		return "", err
	}
	v, ok := args[name]
	if !ok {
		return "", toolErrorf("%s needs the %q argument", call.Name, name)
	}
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return "", toolErrorf("the %q argument of %s must be a non-empty string", name, call.Name)
	}
	return s, nil
}

// callArgText reads a string argument of a tool call.
//
// An empty value is a value: a fact may be empty, and the agent says
// so when it means it.
func callArgText(call pendingCall, name string) (string, error) {
	args, err := callArgs(call)
	if err != nil {
		return "", err
	}
	v, ok := args[name]
	if !ok {
		return "", toolErrorf("%s needs the %q argument", call.Name, name)
	}
	s, ok := v.(string)
	if !ok {
		return "", toolErrorf("the %q argument of %s must be a string", name, call.Name)
	}
	return s, nil
}

// callArgOptional reads a string argument of a tool call that may be
// absent.
//
// An argument that is there but empty reads as absent.
func callArgOptional(call pendingCall, name string) (string, bool) {
	args, err := callArgs(call)
	if err != nil {
		return "", false
	}
	v, ok := args[name]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	trimmed := strings.TrimSpace(s)
	return trimmed, trimmed != ""
}
