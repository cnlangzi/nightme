// Package me implements the `/me` slash command.
//
// /me starts a workflow in the chat it is typed in. The run then
// works in that chat: every step it takes is a message of the chat,
// and the chat holds the run's overview.
//
// The commands:
//
//	/me start <workflow> [args...] [-i <rounds>] [-s <cron>] — start a workflow
//	/me reply <text>                          — answer the question the run asked
//	/me pause                                 — stop the run after the current step
//	/me resume [<step-id>] [note]             — run a step of the round again
//	/me next [<step-id>] [note]               — skip a step of the round
//	/me stop                                  — stop the run
//	/me status                                — show the state of the run again
//
// The step id of `/me resume` and `/me next` names the step the command
// acts on: the step has to be in the round the run is on, and at or
// after the step the run is on. `/me next` passes the steps of the
// round up to and including the step it names over; `/me resume` runs
// the step it names again, and that step has to have run in the round
// and not have succeeded. A text that names no step is the note of the
// command.
//
// The `-i` flag of `/me start` sets how many rounds every job of the
// workflow runs in that run. The workflow file keeps its own counts.
//
// The `-s` flag of `/me start` sets the cron expression the run waits
// for. It replaces the schedule of the workflow file. A run with a
// schedule is made right away, and its workflow runs when the schedule
// fires.
//
// A workflow's name is the path of its bundle under the workflows
// directory. A name that carries no owner is the workflow of that
// name when there is one, and the project's own namespace otherwise:
// "coder" is the workflow "nightme/coder".
//
// The commands that act on a run — `/me pause`, `/me resume`,
// `/me next`, `/me status` — answer on the card of their own message:
// the answer and the state of the run are one card. They post no reply
// of their own.
package me

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/command"
	mesvc "github.com/cnlangzi/nightme/internal/me"
	"github.com/cnlangzi/nightme/pkg/outcome"
	"github.com/cnlangzi/nightme/pkg/wfe"
)

// The summary of a command that answers with the state of the run: the
// state card is the answer.
const (
	// stateShownSummary is the one-line account of that answer.
	stateShownSummary = "the run's state is shown again"
)

// Factory is the command.SlashCommandFactory for /me.
type Factory struct {
	// ctrl is the personal agent. A nil value means the daemon runs
	// without one.
	ctrl command.MeController
}

// init self-registers the /me builder. SetDeps (called once by the
// orchestrator) supplies the personal agent.
func init() {
	command.RegisterBuilder(func(d command.Deps) command.SlashCommandFactory {
		return NewFactory(d.Me)
	})
}

// NewFactory constructs a Factory.
func NewFactory(ctrl command.MeController) *Factory {
	return &Factory{ctrl: ctrl}
}

// Spec implements command.SlashCommandFactory.
func (f *Factory) Spec() command.Spec {
	return command.Spec{
		Name:     "me",
		Summary:  "Run a workflow: /me start <workflow> [args...] [-i <rounds>] [-s <cron>]",
		Usage:    "/me start <workflow> [args...] [-i <rounds>] [-s <cron>]\n/me reply <text>\n/me pause\n/me resume [<step-id>] [note]\n/me next [<step-id>] [note]\n/me stop\n/me status",
		Category: "agent",
		Subcommands: []command.SubcommandSpec{
			{Name: "start", Summary: "Start a workflow in this chat. -i sets the rounds. -s sets the cron expression the run waits for. A name without an owner is the project's own: coder is nightme/coder."},
			{Name: "reply", Summary: "Answer the question the run asked."},
			{Name: "pause", Summary: "Stop the run after the current step."},
			{Name: "resume", Summary: "Run the step that broke again. Name the step to say which one you mean."},
			{Name: "next", Summary: "Skip the steps of the round up to and including the step you name, or the step the run is on."},
			{Name: "stop", Summary: "Stop the run of this chat."},
			{Name: "status", Summary: "Show the state of the run again."},
		},
	}
}

// startCmdSpec declares /me start's argv grammar. The shared lexer
// (command.ParseCmdArgs) enforces the "unknown flag" / arity contract,
// and a lone long-form dash token ("--", "—") hands the rest of the
// command line to the workflow.
//
// The schedule is a greedy flag: the cron expression has spaces in it,
// and the lexer has no quotes to keep them together. The flag takes the
// rest of the command line, so the arguments of the workflow and its
// round count come before it.
var startCmdSpec = command.CmdSpec{
	Name:  "/me start",
	Usage: "/me start <workflow> [args...] [-i <rounds>] [-s <cron>]",
	Flags: map[string]command.FlagSpec{
		"-i":           {Name: "iterations", TakesValue: true},
		"--iterations": {Name: "iterations", TakesValue: true},
		"-s":           {Name: "schedule", TakesValue: true, Greedy: true},
		"--schedule":   {Name: "schedule", TakesValue: true, Greedy: true},
	},
	MinArgs: 1,
	MaxArgs: command.UnboundedArgs,
}

// Handle implements command.SlashCommandFactory.
func (f *Factory) Handle(ctx context.Context, rt command.RuntimeServices,
	mgr *chatsession.Manager, cs *chatsession.ChatSession, input command.SlashInput) (*command.SlashOutput, error) {

	if f.ctrl == nil {
		chatsession.ReportOutcome(ctx, command.FailedOutcome(http.StatusBadRequest, "the personal agent is not available"))
		return command.Reply(ctx, rt, "❌ The personal agent is not available in this daemon."), nil
	}
	if len(input.Args) < 2 {
		return command.Reply(ctx, rt, "Usage: "+f.Spec().Usage), nil
	}

	switch strings.ToLower(input.Args[1]) {
	case "start":
		return f.start(ctx, rt, cs, input)
	case "reply":
		return f.reply(ctx, rt, input)
	case "pause":
		return f.pause(ctx, rt, input)
	case "resume":
		return f.resume(ctx, rt, input)
	case "next":
		return f.next(ctx, rt, input)
	case "stop":
		return f.stop(ctx, rt, input)
	case "status":
		return f.status(ctx, rt, input)
	default:
		chatsession.ReportOutcome(ctx, command.FailedOutcome(http.StatusBadRequest, "the command line is not valid"))
		return command.Reply(ctx, rt, "❌ Unknown /me subcommand: "+input.Args[1]+"\nUsage: "+f.Spec().Usage), nil
	}
}

// start runs a workflow in this chat.
func (f *Factory) start(ctx context.Context, rt command.RuntimeServices,
	cs *chatsession.ChatSession, input command.SlashInput) (*command.SlashOutput, error) {

	args, err := parseStartArgs(input.Args[2:])
	if err != nil {
		chatsession.ReportOutcome(ctx, command.FailedOutcome(http.StatusBadRequest, "the command line is not valid"))
		return command.Reply(ctx, rt, "❌ "+err.Error()), nil
	}
	cwd, failOut := command.RequireActiveCwd(cs)
	if failOut != nil {
		chatsession.ReportOutcome(ctx, command.FailedOutcome(http.StatusBadRequest, "the command needs an active workspace"))
		return failOut, nil
	}

	runID, workflow, err := f.ctrl.StartWorkflow(ctx, command.MeRequest{
		Name:       args.parsed.Arg(0),
		Args:       args.parsed.Args[1:],
		Iterations: args.iterations,
		Schedule:   args.schedule,
		ChatID:     input.ChatID,
		Cwd:        cwd,
		Owner:      input.UserID,
		Commands:   commandInfos(command.Default().SpecsVisible()),
		Agent:      cs.SelectedAgent(),
		MessageID:  input.MessageID,
	})
	if err != nil {
		chatsession.ReportOutcome(ctx, command.FailedOutcome(refusalStatus(err), "the workflow could not be started"))
		return command.Reply(ctx, rt, "❌ "+err.Error()), nil
	}
	data := map[string]string{KeyWorkflow: workflow, KeyRunID: runID}
	if args.iterations != nil {
		data[KeyIterations] = strconv.Itoa(*args.iterations)
	}
	// The schedule of the run is a fact of the start: the run waits for
	// it before its workflow runs.
	if specs, next := f.ctrl.Schedule(input.ChatID); len(specs) > 0 {
		data[KeySchedule] = strings.Join(specs, ", ")
		data[KeyNextRunAt] = next.Format(mesvc.NextRunAtLayout)
	}
	chatsession.ReportOutcome(ctx, outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: "started " + workflow,
		Data:       data,
	})
	// The run's own card carries the acknowledgement: one command posts
	// one card.
	return &command.SlashOutput{Consumed: true}, nil
}

// startArgs is what the command line of /me start asks for.
type startArgs struct {
	// parsed holds the positional args and the flags of the line.
	parsed command.ParsedArgs
	// iterations is the round count the line asks for. It is nil when
	// the line names none.
	iterations *int
	// schedule is the cron expression the line asks for. It is empty
	// when the line names none.
	schedule string
}

// parseStartArgs reads the command line of /me start: the positional
// args, the round count and the schedule the line asks for.
//
// A count that is not a whole number >= 0 is refused: the workflow
// file's own counts are the fallback, not a mistyped number. A count
// of zero means the job repeats until the run ends — the same meaning
// `iterations: 0` has in the file.
//
// A schedule that is not a standard 5-field cron expression is refused:
// the run has nothing to wait for.
func parseStartArgs(argv []string) (startArgs, error) {
	parsed, err := command.ParseCmdArgs(argv, startCmdSpec)
	if err != nil {
		return startArgs{}, err
	}
	out := startArgs{parsed: parsed}
	if parsed.Has("iterations") {
		raw := strings.TrimSpace(parsed.Value("iterations"))
		rounds, err := strconv.Atoi(raw)
		if err != nil || rounds < 0 {
			return startArgs{}, fmt.Errorf("the round count must be a whole number >= 0, got %q%s",
				raw, startCmdSpec.UsageTail())
		}
		out.iterations = &rounds
	}
	if parsed.Has("schedule") {
		schedule := strings.TrimSpace(parsed.Value("schedule"))
		if _, err := wfe.ParseCron(schedule); err != nil {
			return startArgs{}, fmt.Errorf("%s%s", err.Error(), startCmdSpec.UsageTail())
		}
		out.schedule = schedule
	}
	return out, nil
}

// reply hands the user's answer to the run.
func (f *Factory) reply(ctx context.Context, rt command.RuntimeServices, input command.SlashInput) (*command.SlashOutput, error) {
	text := replyText(input.Text)
	if text == "" {
		chatsession.ReportOutcome(ctx, command.FailedOutcome(http.StatusBadRequest, "the command line is not valid"))
		return command.Reply(ctx, rt, "Usage: /me reply <text>"), nil
	}
	if err := f.ctrl.Reply(ctx, input.ChatID, text); err != nil {
		chatsession.ReportOutcome(ctx, command.FailedOutcome(http.StatusInternalServerError, "the reply could not be delivered"))
		return command.Reply(ctx, rt, "❌ "+err.Error()), nil
	}
	chatsession.ReportOutcome(ctx, outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: "the reply was delivered",
	})
	return command.Reply(ctx, rt, "✅ The reply was delivered."), nil
}

// pause stops the run after the step it is on.
func (f *Factory) pause(ctx context.Context, rt command.RuntimeServices, input command.SlashInput) (*command.SlashOutput, error) {
	if err := f.ctrl.Pause(ctx, input.ChatID, input.MessageID); err != nil {
		chatsession.ReportOutcome(ctx, command.FailedOutcome(http.StatusInternalServerError, "the run could not be paused"))
		return command.Reply(ctx, rt, "❌ "+err.Error()), nil
	}
	chatsession.ReportOutcome(ctx, outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: "the run pauses after the current step",
	})
	return &command.SlashOutput{Consumed: true}, nil
}

// resume runs a step of the round again.
//
// The command decides at command time what it does with that step: it
// promises a retry only when the step ran and did not succeed. A step
// that is still running, that succeeded, or that the plan runs anyway
// is answered with the reason.
//
// The step the operator names is the step the command acts on: the
// text after the subcommand names it when its first token is a step of
// the workflow. The step has to have run in the round and not have
// succeeded: a step that has passed, that did its job or that has not
// run is refused.
func (f *Factory) resume(ctx context.Context, rt command.RuntimeServices, input command.SlashInput) (*command.SlashOutput, error) {
	text := decisionText(input.Text)
	d, err := f.ctrl.Resume(ctx, input.ChatID, input.MessageID, text)
	if err != nil {
		chatsession.ReportOutcome(ctx, command.FailedOutcome(refusalStatus(err), err.Error()))
		return command.Reply(ctx, rt, "❌ "+err.Error()), nil
	}
	if d.Waiting {
		chatsession.ReportOutcome(ctx, outcome.Outcome{
			Success:    true,
			Status:     http.StatusOK,
			StatusText: "the run goes on waiting for its schedule",
		})
		return &command.SlashOutput{Consumed: true}, nil
	}
	if !d.Act {
		nothingDone(ctx, d.Step)
		return &command.SlashOutput{Consumed: true}, nil
	}
	chatsession.ReportOutcome(ctx, outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: "the step runs again",
		Data:       map[string]string{KeyStep: d.Step},
	})
	return &command.SlashOutput{Consumed: true}, nil
}

// next skips the steps of the round up to a step.
//
// The command decides at command time what it does with that step: it
// promises a skip only when there is a step to pass over. A step that
// succeeded is answered with the reason.
//
// The step the operator names is the step the command acts on: the
// text after the subcommand names it when its first token is a step of
// the workflow. The steps of the round up to and including it are
// passed over.
func (f *Factory) next(ctx context.Context, rt command.RuntimeServices, input command.SlashInput) (*command.SlashOutput, error) {
	text := decisionText(input.Text)
	d, err := f.ctrl.Next(ctx, input.ChatID, input.MessageID, text)
	if err != nil {
		chatsession.ReportOutcome(ctx, command.FailedOutcome(refusalStatus(err), err.Error()))
		return command.Reply(ctx, rt, "❌ "+err.Error()), nil
	}
	if !d.Act {
		nothingDone(ctx, d.Step)
		return &command.SlashOutput{Consumed: true}, nil
	}
	chatsession.ReportOutcome(ctx, outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: "the step is skipped",
		Data:       map[string]string{KeyStep: d.Step},
	})
	return &command.SlashOutput{Consumed: true}, nil
}

// nothingDone reports a command that had nothing to decide.
//
// The outcome is a noop: the request was valid, and there was nothing
// to do to the step. The card of the command says what did not happen,
// so the operator can tell that their command did nothing.
func nothingDone(ctx context.Context, step string) {
	chatsession.ReportOutcome(ctx, command.SuccessOutcome(stateShownSummary, map[string]string{KeyStep: step}))
}

// refusalStatus maps a refusal onto the status of the outcome that
// reports it.
//
// The chat holds no run: the run is not there (404). The run waits
// for an answer: it asked a question of its own (409). The step the
// command named cannot be moved: the command line asked for something
// the plan does not have (400). The schedule cannot be followed: the
// command line asked for something the run cannot wait for (400).
// Anything else is a failure of the command itself.
func refusalStatus(err error) int {
	switch mesvc.RefusalReason(err) {
	case mesvc.ReasonNoRun:
		return http.StatusNotFound
	case mesvc.ReasonNotPaused:
		return http.StatusConflict
	case mesvc.ReasonBadTarget, mesvc.ReasonBadSchedule:
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// stop stops the run of this chat.
//
// The record of the session is on its way: the run posts it once it
// has unwound. It rides on the card of this message, so the stop and
// the record are one card.
func (f *Factory) stop(ctx context.Context, rt command.RuntimeServices, input command.SlashInput) (*command.SlashOutput, error) {
	if err := f.ctrl.Stop(ctx, input.ChatID, input.MessageID); err != nil {
		chatsession.ReportOutcome(ctx, command.FailedOutcome(http.StatusInternalServerError, "the run could not be stopped"))
		return command.Reply(ctx, rt, "❌ "+err.Error()), nil
	}
	chatsession.ReportOutcome(ctx, outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: "the run was stopped",
	})
	return command.Reply(ctx, rt, "⏹ The run was stopped — the record is on its way. The turn of the chat agent goes on."), nil
}

// status shows the state of the run again.
//
// The state hangs under the message the command was typed in: the
// phase of the run, the tree of the rounds and the checklist of the
// round are on the card of that message. A chat without a run has no
// state to show.
func (f *Factory) status(ctx context.Context, rt command.RuntimeServices, input command.SlashInput) (*command.SlashOutput, error) {
	err := f.ctrl.Status(ctx, input.ChatID, input.MessageID)
	if err == nil {
		chatsession.ReportOutcome(ctx, outcome.Outcome{
			Success:    true,
			Status:     http.StatusOK,
			StatusText: stateShownSummary,
		})
		// The state is on the card of the command: the command posts no
		// reply of its own.
		return &command.SlashOutput{Consumed: true}, nil
	}
	if !errors.Is(err, mesvc.ErrNoRun) {
		chatsession.ReportOutcome(ctx, command.FailedOutcome(http.StatusInternalServerError, "the run's state could not be shown"))
		return command.Reply(ctx, rt, "❌ "+err.Error()), nil
	}
	// The personal agent cannot start a run at all: the reply says why,
	// so the operator knows the difference between a chat that has no
	// run and a daemon that cannot make one.
	if reason := f.ctrl.DisabledReason(); reason != "" {
		chatsession.ReportOutcome(ctx, command.FailedOutcome(http.StatusBadRequest, reason))
		return command.Reply(ctx, rt, "This chat has no run in it. — me is disabled: "+reason), nil
	}
	chatsession.ReportOutcome(ctx, command.SuccessOutcome("this chat has no run in it", nil))
	return command.Reply(ctx, rt, "This chat has no run in it."), nil
}

// replyText returns the text of a /me reply: everything after the
// "reply" token, with the spacing the user typed.
//
// The command name and the subcommand are skipped as tokens, so any
// spacing between them is tolerated.
func replyText(text string) string {
	rest := skipToken(text)
	if rest == "" {
		return ""
	}
	rest = skipToken(rest)
	return strings.TrimSpace(rest)
}

// decisionText returns the text of a /me resume or a /me next:
// everything after the subcommand token.
//
// The personal agent reads the step the command acts on out of it: the
// text names a step when its first token is a step of the workflow, and
// the rest of it is the note of the command.
func decisionText(text string) string {
	rest := skipToken(text)
	if rest == "" {
		return ""
	}
	rest = skipToken(rest)
	return strings.TrimSpace(rest)
}

// skipToken drops the first whitespace-separated token of a text.
func skipToken(text string) string {
	rest := strings.TrimLeft(text, " \t")
	idx := strings.IndexAny(rest, " \t\r\n")
	if idx < 0 {
		return ""
	}
	return rest[idx:]
}

// controller adapts the personal agent to the command package's
// view of a run.
type controller struct {
	svc *mesvc.Service
}

// NewController adapts a personal agent to the command package's
// view of a run.
func NewController(svc *mesvc.Service) command.MeController {
	if svc == nil {
		return nil
	}
	return &controller{svc: svc}
}

// StartWorkflow implements command.MeController.
func (c *controller) StartWorkflow(ctx context.Context, req command.MeRequest) (string, string, error) {
	return c.svc.StartWorkflow(ctx, mesvc.Request{
		Name:       req.Name,
		Args:       req.Args,
		Iterations: req.Iterations,
		Schedule:   req.Schedule,
		ChatID:     req.ChatID,
		Cwd:        req.Cwd,
		Owner:      req.Owner,
		Commands:   req.Commands,
		Agent:      req.Agent,
		MessageID:  req.MessageID,
	})
}

// Schedule implements command.MeController.
func (c *controller) Schedule(chatID string) ([]string, time.Time) {
	return c.svc.Schedule(chatID)
}

// commandInfos renders the registered commands as the personal agent
// reads them.
//
// A hidden subcommand stays hidden: the run has no use for it.
func commandInfos(specs []command.Spec) []mesvc.CommandInfo {
	out := make([]mesvc.CommandInfo, 0, len(specs))
	for _, spec := range specs {
		info := mesvc.CommandInfo{
			Name:    spec.Name,
			Summary: spec.Summary,
			Usage:   spec.Usage,
		}
		for _, sub := range spec.Subcommands {
			if sub.Hidden {
				continue
			}
			info.Subcommands = append(info.Subcommands, mesvc.CommandInfo{
				Name:    sub.Name,
				Summary: sub.Summary,
				Usage:   sub.Usage,
			})
		}
		out = append(out, info)
	}
	return out
}

// Reply implements command.MeController.
func (c *controller) Reply(ctx context.Context, chatID, text string) error {
	return c.svc.Reply(ctx, chatID, text)
}

// Pause implements command.MeController.
func (c *controller) Pause(ctx context.Context, chatID, messageID string) error {
	return c.svc.Pause(ctx, chatID, messageID)
}

// Resume implements command.MeController.
func (c *controller) Resume(ctx context.Context, chatID, messageID, note string) (mesvc.OperatorDecision, error) {
	return c.svc.Resume(ctx, chatID, messageID, note)
}

// Next implements command.MeController.
func (c *controller) Next(ctx context.Context, chatID, messageID, note string) (mesvc.OperatorDecision, error) {
	return c.svc.Next(ctx, chatID, messageID, note)
}

// Stop implements command.MeController.
func (c *controller) Stop(ctx context.Context, chatID, messageID string) error {
	return c.svc.Stop(ctx, chatID, messageID)
}

// Status implements command.MeController.
func (c *controller) Status(ctx context.Context, chatID, messageID string) error {
	return c.svc.Status(ctx, chatID, messageID)
}

// DisabledReason implements command.MeController.
func (c *controller) DisabledReason() string {
	return c.svc.DisabledReason()
}
