package review

// submit.go — /review --submit: deliver what the review found, give
// up on the groups that did not finish.
//
// A review with a group that failed is not over: the findings of the
// groups that finished wait in the chat's record until every group is
// in, and `/review --continue` picks the failed groups up. That is the
// right move when a failed group is worth another try — and the wrong
// one when it is not. A group that ran out of quota or never got past
// the handshake will not do better the second time, and the findings
// of the groups that did work are good work.
//
// `/review --submit` is the other way out: the failed groups leave the
// record for good, and the findings of the groups that finished are
// delivered to the chat's agent through the chat's message queue — the
// same path a review's findings take. Nothing is re-run: the fan-out
// already happened and its results are in the record.
//
// The two ways out are exclusive: a group is either picked up again or
// given up on, never both.

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/command"
	"github.com/cnlangzi/nightme/pkg/outcome"
)

// handleSubmit ends the review of this chat that is not over: the
// groups that failed are given up on, and the findings of the groups
// that finished are delivered to the chat's agent.
//
// The record of the last review holds both: what the groups that
// finished found, and the state of the groups that failed. The failed
// groups leave the record for good — there is no path that brings them
// back — and the findings of the rest go to the agent.
//
// The record belongs to a context: the chat's workspace and the
// conversation of its selected agent session. A record that no longer
// matches is another conversation's — there is nothing to submit.
func (f *Factory) handleSubmit(ctx context.Context, rt command.RuntimeServices,
	cs *chatsession.ChatSession, input command.SlashInput) (*command.SlashOutput, error) {

	chatID := input.ChatID
	replyTo := input.MessageID

	// The chat is marked busy for the whole submission: a continuation
	// that resumed the failed groups would fight over the very groups
	// this command gives up on, and a second submission would hand the
	// findings over twice.
	//
	// The busy check comes before the record: a chat that is running a
	// review is busy whatever its record says — the review in flight is
	// what the user has to wait for.
	if !f.startBusy(chatID) {
		chatsession.ReportOutcome(ctx, command.FailedOutcome(http.StatusConflict,
			"a review is already running in this chat"))
		return command.Reply(ctx, rt, "❌ a review is already running in this chat"), nil
	}
	// From here on the chat counts as busy. Every early return releases
	// the mark; the delivery releases it when it is done.
	release := func() { f.finishReview(chatID) }

	rec, ok := f.lookupCurrent(chatID, cs)
	if !ok {
		release()
		chatsession.ReportOutcome(ctx, command.FailedOutcome(http.StatusNotFound,
			"this chat has no review to submit"))
		return command.Reply(ctx, rt, "❌ no review to submit — run /review first"), nil
	}
	if !rec.pending() {
		// The review is over: every group of it finished, so its
		// findings are with the agent or on their way. The submission
		// is the way out of a review that is NOT over — handing the
		// findings over again would give the agent the same document
		// twice.
		release()
		chatsession.ReportOutcome(ctx, command.SuccessOutcome(
			"the last review was already submitted", nil))
		return command.Reply(ctx, rt, "ℹ️ the last review was already submitted"), nil
	}

	// The failed groups leave the record — for good. Their state, their
	// outputs and their findings go with them.
	rec, abandoned := f.abandonFailedGroups(chatID)
	kept := len(rec.outcomes)
	if kept == 0 {
		// Every group failed: there is nothing to hand over. The failed
		// groups are gone all the same — the user said they give up on
		// them.
		release()
		chatsession.ReportOutcome(ctx, command.FailedOutcome(http.StatusNotFound,
			"this review has no findings to submit"))
		return command.Reply(ctx, rt, "❌ no findings to submit — every group failed"), nil
	}
	if len(rec.deliveryRounds(rec.generation)) == 0 {
		// The findings of the review are already on their way to the
		// agent: handing them over again would give the agent the same
		// document twice.
		release()
		chatsession.ReportOutcome(ctx, command.SuccessOutcome(
			"the last review was already submitted", nil))
		return command.Reply(ctx, rt, "ℹ️ the last review was already submitted"), nil
	}

	// The findings go to the chat's agent session through the chat's
	// message queue — the same path a review's findings take. The agent
	// may be busy: the findings wait in the queue until it is ready,
	// and they become a turn of their own.
	//
	// The delivery outlives the command, so the hold on the message's
	// outcome is taken HERE: the dispatcher's own hold goes away when
	// Handle returns, and a hold taken later would arrive after that
	// release.
	work := cs.Hold(replyTo)

	emitter := cs.Emitter()
	runner := rec.agent
	// The round this delivery belongs to: the rounds the record holds
	// that are not on their way to the agent yet.
	round := rec.generation
	total := kept + abandoned

	// The facts of the submission: the groups that are left, the ones
	// that were given up on, and the work that is not left over — the
	// abandoned groups are gone, so nothing can be picked up any more.
	//
	// One map serves both the command's own verdict and the delivery:
	// the delivery copies it before it adds its own keys, so the two
	// can never drift apart.
	data := map[string]string{
		KeyAgent:      runner,
		KeyGroups:     strconv.Itoa(kept),
		KeyUnfinished: "0",
		KeyAbandoned:  strconv.Itoa(abandoned),
	}

	// The command's own verdict: the findings were submitted. The
	// delivery's own verdict comes later — and it wins when the
	// findings did not make it.
	work.Report(outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: submitOutcomeText(abandoned, total),
		Data:       data,
	})

	go func() {
		// The chat is busy until the findings are on their way: a
		// second submission must not hand them over twice.
		defer work.Release()
		defer f.finishReview(chatID)

		f.deliver(reviewDelivery{
			ctx:     cs.Context(),
			cs:      cs,
			work:    work,
			emitter: emitter,
			// The submission has no fan-out of its own: the thread
			// already carries the findings of the review.
			sink:    func(agent.AgentEvent) {},
			drain:   func() {},
			chatID:  chatID,
			replyTo: replyTo,
			runner:  runner,
			round:   round,
			rec:     rec,
			// The card carries the runner's name, not the model of the
			// run that found the findings: the record keeps no run
			// stamp, and the submission's own notice line carries the
			// same identity.
			result: agent.RunResult{},
			data:   data,
			notice: submitNotice(abandoned, total, kept),
		})
	}()

	return command.Reply(ctx, rt, ""), nil
}

// submitNotice renders the card's line about the groups that were
// given up on: how many failed, and what became of the rest.
//
// A submission that gave up on nothing has nothing to say here: the
// verdict line carries the counts.
func submitNotice(abandoned, total, kept int) string {
	if abandoned == 0 {
		return ""
	}
	return fmt.Sprintf(
		"⚠️ %d of %d groups failed and were abandoned — the findings of the other %d were submitted",
		abandoned, total, kept)
}

// submitOutcomeText renders the words the settled message carries: the
// findings were submitted, and how many groups were given up on.
func submitOutcomeText(abandoned, total int) string {
	text := "the review's findings were submitted"
	if abandoned == 0 {
		return text
	}
	return fmt.Sprintf("%s — %d of %d groups failed and were abandoned", text, abandoned, total)
}
