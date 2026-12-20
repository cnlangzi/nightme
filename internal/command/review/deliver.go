package review

// deliver.go — what a finished review run hands to the chat.
//
// A review is not over when its fan-out ends: a group that failed can
// still be picked up by /review --continue. So the findings of the
// groups that finished wait in the chat's record until every group is
// in. Then the review is delivered — once: one document for the
// agent, one table for the card.
//
// The document reaches the agent through the chat's message queue.
// The queue is the chat's own path for "the agent is busy": the
// findings wait in it until the agent session is ready, and they
// become a turn of their own — a barrier, so they are not merged
// with the messages that wait next to them. A direct hand-over would
// have no place to wait: the agent session refuses a turn while
// another one is in flight, and the findings would be lost.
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
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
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
	// round is the review round this run belongs to. It says which
	// rounds the delivery carries: the ones the record holds that
	// are not on their way to the agent yet.
	round uint64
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
	// The findings are on their way to the agent only when the review
	// is over and the chat is still the conversation it ran in.
	verdict := newVerdict(d.rec, pending, !pending && !moved)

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
	// out BEFORE the findings are handed over: the main agent starts
	// answering as soon as the turn is submitted, and the verdict must
	// not land after the answer it summarizes.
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

	switch {
	case pending:
		// The review is not over: nothing is handed over, and the
		// findings wait in the record for the round that completes
		// the review.
		d.reportUnfinished(verdict)
		return
	case moved:
		// The chat moved on while the review ran: the findings are
		// not handed to an agent that never asked for them. The chat
		// says so — the findings stay in the record, and the record
		// is void for a chat that is no longer the conversation it
		// belongs to.
		sendReviewLine(d.ctx, d.emitter, d.chatID, d.replyTo, d.runner, reviewContextMovedNotice)
		d.reportMoved()
		return
	}

	f.queueDelivery(d, verdict)
}

// queueDelivery hands the findings to the chat's agent session
// through the chat's message queue.
//
// The watch on the turn goes up BEFORE the findings are queued: the
// prompt-end bus calls its subscribers in registration order, and a
// prompt end that races the queueing must not be missed.
//
// The document is rebuilt from the record, so it carries every group's
// findings, not only this run's. The notices of every round of the
// review ride along: the agent reads them with the findings.
func (f *Factory) queueDelivery(d reviewDelivery, verdict verdict) {
	queued := &queuedDelivery{
		chatID: d.chatID,
		msgID:  d.replyTo,
		runner: d.runner,
		work:   d.work,
	}
	watch := watchDelivery(d.ctx, d.cs, d.replyTo, d.rec.context.cwd, d.runner,
		len(d.rec.findings), func(delivered bool) {
			// The delivery is over: it leaves the registry.
			f.releaseQueued(queued)
			if !delivered {
				// The findings never reached the agent: their rounds
				// go back into the record, so the next delivery
				// carries them.
				f.unqueueRounds(queued)
				return
			}
			// The turn the findings went into is over: the review is
			// delivered, and the record may go.
			f.markDelivered(d.chatID, d.round)
		})
	queued.verdict = watch

	// The delivery is registered BEFORE it is queued: an abort that
	// arrives in between must be able to withdraw it.
	f.registerQueued(queued)

	// The document: the findings of the rounds that are not on their
	// way to the agent yet. A review and the continuation that
	// finishes it are two rounds of one delivery; two reviews are
	// two deliveries.
	doc, notes, ok := f.takeDocument(queued, d.round)
	if !ok {
		f.releaseQueued(queued)
		watch.release()
		d.reportNotQueued()
		return
	}
	formatted := agent.FormatReviewMessage(d.rec.context.cwd, d.runner, doc, notes...)
	blocks := []agent.ContentBlock{{
		Type: agent.ContentText,
		Text: formatted + reviewPromptFrame(threadShowsFindings(d.cs)),
	}}

	// The baseline is read HERE — right before the findings go out —
	// so only the turn they are handed to is measured. A change the
	// agent made while the findings waited in the queue is not
	// credited to the review.
	watch.captureBaseline(baselineTimeout)

	if !f.beginPushing(queued) {
		// The user aborted while the document was being built: the
		// findings must not reach the agent, and they go back into the
		// record.
		f.unqueueRounds(queued)
		watch.release()
		return
	}

	// The findings ride the chat's queue as a barrier: the message
	// becomes a turn of its own, and the turn anchors on the
	// /review command's message id.
	err := d.cs.QueueUserMessage(chatsession.Message{
		ID:         d.replyTo,
		ChatID:     d.chatID,
		Blocks:     blocks,
		Kind:       chatsession.MessageKindQueue,
		ReceivedAt: time.Now(),
	})
	if err != nil {
		slog.Default().Warn("/review: the findings could not be queued",
			"agent", d.runner,
			"err", err,
		)
		f.withdrawQueued(queued)
		watch.release()
		d.reportNotQueued()
		return
	}
	f.markPushed(queued)

	if f.queuedWithdrawn(queued) {
		// The user aborted while the findings were on their way: they
		// must not reach the agent, and they go back into the record.
		f.unqueueRounds(queued)
		d.cs.RemoveQueuedMessage(queued.msgID)
		return
	}

	d.reportQueued(verdict)

	if d.cs.PromptEndBus == nil {
		// No prompt end will ever be published: no turn will report
		// that the findings were delivered. The delivery's own verdict
		// is the last word.
		d.reportDelivered()
		f.markDelivered(d.chatID, d.round)
		f.releaseQueued(queued)
	}
}

// reviewContextMovedNotice tells the chat that the findings were not
// handed over: the chat moved on while the review ran.
const reviewContextMovedNotice = "⚠️ the chat moved on while the review ran — " +
	"the findings were not delivered to the agent"

// reportUnfinished reports a review that is not over yet.
//
// The findings are in, but the review is not — and a continuation can
// finish it. The unfinished count is what a continuation can still
// pick up: the groups whose recovery chance is not spent. A group
// that is spent counts as nothing — a continuation would spin on it.
func (d reviewDelivery) reportUnfinished(verdict verdict) {
	summary := fmt.Sprintf("%d of %d groups unfinished", len(verdict.failed), verdict.groups)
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
	data := d.outcomeData(verdict)
	data[BoolKeyDelivered] = "false"
	data[BoolKeyPending] = "true"
	data[BoolKeyQueued] = "false"
	d.work.Report(outcome.Outcome{
		Success:    false,
		Status:     http.StatusInternalServerError,
		StatusText: summary,
		Data:       data,
	})
}

// reportMoved reports a review whose chat moved on while it ran: the
// findings stayed where they were.
func (d reviewDelivery) reportMoved() {
	data := d.outcomeData(newVerdict(d.rec, false, false))
	data[BoolKeyDelivered] = "false"
	data[BoolKeyPending] = "true"
	data[BoolKeyQueued] = "false"
	d.work.Report(outcome.Outcome{
		Success:    false,
		Status:     http.StatusInternalServerError,
		StatusText: "the review's context changed — the findings were not delivered to the agent",
		Data:       data,
	})
}

// reportNotQueued reports a delivery that never reached the chat's
// queue: the findings stay in the record, and the next review command
// hands them over.
//
// The card already said the findings were on their way — the chat
// says so too, so the user is not left believing the agent is fixing
// what the review found.
func (d reviewDelivery) reportNotQueued() {
	sendReviewLine(d.ctx, d.emitter, d.chatID, d.replyTo, d.runner,
		"The findings were not delivered to the agent. They stay in the review record — "+
			"run /review again to hand them over.")
	data := d.outcomeData(newVerdict(d.rec, false, false))
	data[BoolKeyDelivered] = "false"
	data[BoolKeyPending] = "true"
	data[BoolKeyQueued] = "false"
	d.work.Report(outcome.Outcome{
		Success:    false,
		Status:     http.StatusInternalServerError,
		StatusText: "the review findings could not be handed over to the agent",
		Data:       data,
	})
}

// reportDelivered reports the delivery's own verdict: the findings
// reached the agent.
//
// It is the path of a chat that never publishes a prompt end: there
// is no turn to judge, so the delivery says what it knows.
func (d reviewDelivery) reportDelivered() {
	data := d.outcomeData(newVerdict(d.rec, false, false))
	data[BoolKeyDelivered] = "true"
	d.work.Report(outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: "the review's findings were delivered to the agent",
		Data:       data,
	})
}

// reportQueued reports the facts of a queued delivery: the review's
// groups, its findings, and the fact that the findings are on their
// way to the agent.
//
// The stage carries no verdict of its own — the status is zero and
// the words are empty — so the verdict that comes when the findings'
// turn ends decides what the message says, whichever order the two
// arrive in.
func (d reviewDelivery) reportQueued(verdict verdict) {
	data := d.outcomeData(verdict)
	data[BoolKeyQueued] = "true"
	d.work.Report(outcome.Outcome{
		Success:    true,
		Status:     0,
		StatusText: "",
		Data:       data,
	})
}

// outcomeData is the run's outcome data with the counts the review
// knows: the groups a continuation can still pick up, and the
// findings the review collected.
func (d reviewDelivery) outcomeData(verdict verdict) map[string]string {
	data := map[string]string{}
	for k, v := range d.data {
		data[k] = v
	}
	if verdict.groups > 0 {
		data[KeyUnfinished] = strconv.Itoa(d.rec.recoverableGroups())
	}
	if verdict.findings > 0 {
		data[KeyFindings] = strconv.Itoa(verdict.findings)
	}
	return data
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
	rec.queuedRounds = nil
	rec.delivered = true
	f.records[chatID] = rec
}

// takeDocument renders the document of the rounds that are not on
// their way to the agent yet, and marks them handed over.
//
// The rounds a delivery carries are the ones the record holds that
// are not queued yet and are not newer than the delivery's own
// round: a review and the continuation that finishes it are two
// rounds of one delivery, while two reviews are two deliveries.
//
// The delivery keeps the rounds it took: a delivery that is withdrawn
// puts them back.
func (f *Factory) takeDocument(q *queuedDelivery, round uint64) (string, []string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.records[q.chatID]
	if !ok {
		return "", nil, false
	}
	rounds := rec.deliveryRounds(round)
	if len(rounds) == 0 {
		return "", nil, false
	}
	doc := rec.document(rounds)
	for r := range rounds {
		rec.queuedRounds = append(rec.queuedRounds, r)
	}
	q.rounds = rounds
	f.records[q.chatID] = rec
	return doc, rec.notes, true
}
