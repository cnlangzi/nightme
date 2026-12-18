package review

// deliver.go — what a finished review run hands to the chat.
//
// A review is not over when its fan-out ends: a group that failed can
// still be picked up by /review --continue. So the findings of the
// groups that finished wait in the chat's record until every group is
// in. Then the review is delivered — once: one document for the
// agent, one table for the card.
//
// A run that leaves the review pending delivers nothing: the card says
// what is still missing and how to finish it, and the findings wait
// for the round that completes the review.
//
// The findings belong to the conversation the review ran in. When the
// chat moved on while the review ran, they are not handed over: the
// agent would answer a review that belongs to a conversation it never
// saw.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/agentsession"
	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/messages"
	"github.com/cnlangzi/nightme/pkg/outcome"
)

// reviewDelivery is what a finished review run hands to the delivery.
type reviewDelivery struct {
	// ctx is the run's context.
	ctx context.Context
	// cs is the chat session the review ran in.
	cs *chatsession.ChatSession
	// work is the message's work — the outcome rides on it.
	work *chatsession.Work
	// emitter is the chat's emitter: the card.
	emitter messages.Emitter
	// sink is the run's event sink: the thread.
	sink func(agent.AgentEvent)
	// drain empties the sink, so the thread's messages go out before
	// the review's own lines.
	drain func()
	// chatID, replyTo and runner name the chat, the message the
	// review answers and the agent that ran it.
	chatID  string
	replyTo string
	runner  string
	// sendBlocks injects the merged document into the chat's agent
	// session.
	sendBlocks func(context.Context, []agent.ContentBlock, ...agentsession.SendBlocksOption) error
	// rec is the chat's review record, with this run's results merged
	// into it.
	rec reviewRecord
	// result is the fan-out's result — the run metadata the verdict
	// message is stamped with.
	result agent.RunResult
	// data is the outcome data of the run.
	data map[string]string
	// notice is the notice the run sends on its own message — the
	// groups that went silent, for instance. It goes out before the
	// verdict line, which summarizes the run.
	notice string
}

// deliver hands the run's result to the chat.
//
// The review is delivered when every group of it succeeded: the card
// carries the verdict and the findings table, and the agent gets the
// merged document — once. A review that is not over yet delivers
// nothing: the card says what is missing and how to finish it.
//
// The findings belong to the conversation the review ran in. When the
// chat moved on while the review ran, they are not handed over.
func (f *Factory) deliver(d reviewDelivery) {
	pending := d.rec.pending()
	// The context gate: the record belongs to the conversation the
	// review ran in, and the chat's context is the conversation it is
	// in now.
	//
	// A record that never learned a session id — the agent session
	// had not reported one when the round started — cannot say which
	// conversation it belongs to, so the working directory is all it
	// constrains. A conversation that starts after such a round is
	// therefore not detected as a different one.
	moved := !d.rec.context.matches(currentContext(d.cs))
	verdict := newVerdict(d.rec, pending)

	// The end hint goes into the sink BEFORE the drain, so it lands
	// after the groups' findings — the same contract as a plain
	// review.
	sendVerdictHint(d.sink, reviewVerdictHint(d.rec, pending))

	// The sink is drained now: the groups' findings are still queued
	// behind its drain goroutine, and the review's own lines must
	// land after them.
	d.drain()

	// The notice names the groups that went silent — the one thing
	// the user must act on. It goes out as a reply of its own, so it
	// is visible whatever the chat's /think setting says, and before
	// the verdict line that summarizes the run.
	if d.notice != "" {
		sendReviewLine(d.ctx, d.emitter, d.chatID, d.replyTo, d.runner, d.notice)
	}

	// The verdict line — the review's own report of the run. It goes
	// out BEFORE the injected turn: the main agent starts answering
	// as soon as the turn is injected, and the verdict must not land
	// after the answer it summarizes.
	//
	// A failed injection sends one more line after it: the verdict
	// says the review found its findings, the delivery line says the
	// agent never received them.
	//
	// A review that is not over yet carries no table: the table is
	// the review's report, and a partial report reads as a final
	// one.
	digest := ""
	if !pending {
		digest = reviewDigest(d.rec)
	}
	if d.ctx.Err() == nil {
		sendVerdict(d.ctx, d.emitter, d.chatID, d.replyTo, d.runner, d.result,
			verdict, digest)
	}

	d.report(verdict, pending, moved)

	if pending {
		// The review is not over: nothing is injected, and the
		// findings wait in the record for the round that completes
		// the review.
		return
	}

	if moved {
		// The chat moved on while the review ran: the findings are
		// not handed to an agent that never asked for them. The chat
		// says so — the findings stay in the record, and the record
		// is void for a chat that is no longer the conversation it
		// belongs to.
		sendReviewLine(d.ctx, d.emitter, d.chatID, d.replyTo, d.runner, reviewContextMovedNotice)
		return
	}

	// The merged document — rebuilt from the record, so it carries
	// every group's findings, not only this run's. The notices of
	// every round of the review ride along: the agent reads them with
	// the findings.
	formatted := agent.FormatReviewMessage(d.rec.context.cwd, d.runner,
		d.rec.mergedDocument(), d.rec.notes...)
	blocks := []agent.ContentBlock{{
		Type: agent.ContentText,
		Text: formatted + reviewPromptFrame(threadShowsFindings(d.cs)),
	}}

	// The baseline is read HERE — right before the findings go out —
	// so only the injected turn's effect is measured. A change the
	// user made while the review ran is not credited to the review.
	//
	// The self-verdict waits for that turn: it is where the fixes the
	// findings asked for land.
	before := readBaseline(d.ctx, d.rec.context.cwd)
	selfVerdict := watchSelfVerdict(d.ctx, d.cs, d.replyTo, d.rec.context.cwd, d.runner,
		before, len(d.rec.findings))
	injectWork := d.cs.HoldUntilPromptEnd(d.replyTo)
	if err := d.sendBlocks(d.ctx, blocks, agentsession.WithReplyTo(d.replyTo)); err != nil {
		slog.Default().Warn("/review: AS inject failed",
			"agent", d.runner,
			"err", err,
		)
		// The refusal reaches the user through the review's own chat
		// line: the structured outcome is not a candidate, because
		// messages.OutMessageSettled is never rendered to humans.
		if line := injectionRefusalLine(err); line != "" {
			sendReviewLine(d.ctx, d.emitter, d.chatID, d.replyTo, d.runner, line)
		}
		// The findings were produced but never reached the agent —
		// the review is not complete. The findings stay in the
		// record: the next review command delivers them.
		//
		// The report says the findings were not delivered: the
		// delivery's own report said the opposite, and the two merge.
		d.work.Report(outcome.Outcome{
			Success:    false,
			Status:     http.StatusInternalServerError,
			StatusText: "review findings could not be delivered to the agent",
			Data: map[string]string{
				KeyAgent: d.runner, BoolKeyDelivered: "false", BoolKeyPending: "true",
			},
		})
		injectWork.Release()
		// No turn will run, so nothing was fixed: give the share of
		// the message's work back.
		selfVerdict.release()
		return
	}

	// The findings reached the agent: the review is over. The record
	// keeps only the mark that it was delivered — the next review
	// starts from scratch, and its group count is its own.
	f.markDelivered(d.chatID, d.rec.generation)
}

// injectionRefusalLine renders the reason the injection was refused,
// for the chat.
//
// Every refusal earns a line: the findings were produced and the
// agent never received them, and the structured outcome is not
// rendered to humans — messages.OutMessageSettled never reaches the
// chat. A silent failure would leave the user believing the agent
// is already fixing what the review found.
//
// A stalled turn names the commands that end it; a busy one says the
// turn is worth waiting out.
//
// The line rides the review's own chat path (messages.OutReply).
func injectionRefusalLine(err error) string {
	var refused *agentsession.InjectionRefused
	if !errors.As(err, &refused) {
		return ""
	}
	if !refused.Stalled {
		return "The findings were not delivered to the agent: " + refused.Reason +
			". They stay in the review record — run /review again to hand them over."
	}
	return "The findings were not delivered to the agent: " + refused.Reason + "."
}

// reviewContextMovedNotice tells the chat that the findings were not
// handed over: the chat moved on while the review ran.
const reviewContextMovedNotice = "⚠️ the chat moved on while the review ran — " +
	"the findings were not delivered to the agent"

// report tells the message what the run did.
//
// A review that is delivered is a success. A review that is not over
// yet is incomplete: the findings are in, but the review is not — and
// a continuation can finish it. A review whose chat moved on is not
// delivered either: the findings stayed where they were.
//
// The unfinished count is what a continuation can still pick up: the
// groups whose recovery chance is not spent. A group that is spent
// counts as nothing — a continuation would spin on it.
func (d reviewDelivery) report(verdict verdict, pending, moved bool) {
	success := true
	status := http.StatusOK
	summary := "review delivered"
	switch {
	case pending:
		success = false
		status = http.StatusInternalServerError
		summary = fmt.Sprintf("%d of %d groups unfinished", len(verdict.failed), verdict.groups)
		if recoverable := d.rec.recoverableGroups(); recoverable > 0 {
			if recoverable < len(verdict.failed) {
				// Some of the groups are spent: the continuation
				// finishes the others, and the spent ones wait for a
				// new review.
				summary += fmt.Sprintf(" — /review --continue finishes %d of them", recoverable)
			} else {
				summary += " — /review --continue finishes them"
			}
		}
	case moved:
		success = false
		status = http.StatusInternalServerError
		summary = "the review's context changed — the findings were not delivered to the agent"
	}
	data := d.data
	if data == nil {
		data = map[string]string{}
	}
	if verdict.groups > 0 {
		data[KeyUnfinished] = strconv.Itoa(d.rec.recoverableGroups())
	}
	if verdict.findings > 0 {
		data[KeyFindings] = strconv.Itoa(verdict.findings)
	}
	data[BoolKeyDelivered] = strconv.FormatBool(!pending && !moved)
	if pending || moved {
		data[BoolKeyPending] = "true"
	}
	d.work.Report(outcome.Outcome{
		Success:    success,
		Status:     status,
		StatusText: summary,
		Data:       data,
	})
}

// markDelivered empties the chat's record: the review is over, and
// the next round starts from scratch.
//
// Only the mark that the review was delivered stays: a `--continue`
// after the delivery has nothing to pick up, and the next review's
// group count is its own.
//
// The wipe happens only while the record still holds the round that
// was delivered: a newer round that merged while this one was in
// flight owns the record now, and its groups are not this review's.
func (f *Factory) markDelivered(chatID string, generation uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.records[chatID]
	if !ok || rec.generation > generation {
		return
	}
	rec.outcomes = nil
	rec.plan = nil
	rec.findings = nil
	rec.contributions = nil
	rec.notes = nil
	rec.delivered = true
	f.records[chatID] = rec
}
