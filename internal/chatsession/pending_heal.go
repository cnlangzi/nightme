// Package chatsession — pending-request healing.
//
// A bridge can hold a request it owes the agent — a permission card,
// a questionnaire — long after the turn that raised it stopped
// caring. The bridge process is alive and answers pings, so the
// stall detector reports nothing; the user sees a session that
// accepts clicks but never moves on.
//
// The watcher below asks every AgentSession of the chat what it still
// owes. A request the bridge keeps its payload for is a question the
// user can still answer: the watcher re-sends the answer card, and a
// request nobody answers by the second threshold is declined so the
// agent stops waiting for it.
//
// A request the bridge keeps no payload for cannot be re-sent — the
// chat knows neither the question nor its options. There the watcher
// asks the user whether to restart the session instead. Restarting
// kills a process, so it is never automatic: the click closes the
// bridge handle and lets the existing readpump → lifecycle →
// RestartFromDeath → TryFlush chain do the recovery.
package chatsession

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/messages"
)

const (
	// DefaultPendingRequestTimeout is how long a request may stay
	// unanswered before the user is offered a session restart.
	DefaultPendingRequestTimeout = 5 * time.Minute

	// pendingRequestPollInterval is how often the watcher looks at
	// the bridges' pending queues.
	pendingRequestPollInterval = 30 * time.Second

	// maxHealCardsPerRequest bounds the confirmation cards one
	// request can raise, so an absent user is not buried in them.
	maxHealCardsPerRequest = 2

	// healRespawnWait bounds how long the restart path waits for the
	// death → respawn chain before reporting what it saw.
	healRespawnWait = 15 * time.Second
	healPollGap     = 100 * time.Millisecond
)

// pendingPollStallWarn is how long one poll of the bridges' pending
// queues may take before the watcher says so. A poll that blocks
// this long is stuck on a bridge that does not answer — the same
// shape as the outbound stall it exists to detect.
var pendingPollStallWarn = 15 * time.Second

// HealRequestIDPrefix marks a click on a confirmation card. Such a
// click is answered by the chat layer and must never reach a bridge's
// pending queue — a confirmation card queued behind the request it
// is about to replace would reproduce the failure it exists to fix.
const HealRequestIDPrefix = "heal:"

// The options a confirmation card offers.
const (
	HealOptionRestart = "restart-session"
	HealOptionNotNow  = "not-now"
)

// healEpisode is what the chat remembers about one unanswered
// request: how many confirmation cards it raised, whether the answer
// card was re-sent, and whether the user declined. It is forgotten
// the moment the request leaves the bridge's queue.
type healEpisode struct {
	cards      int
	lastCardAt time.Time
	declined   bool
	// capped is set once the card budget is spent, so the
	// "no longer asking" notice goes out once and not on every poll.
	capped bool
	// resent marks that the answer card was re-sent for this
	// request.
	resent bool
	// resentAt is when the re-sent card reached the chat. The
	// request is not declined before it has had a threshold to be
	// answered in.
	resentAt time.Time
	// degraded marks that the request was declined because nobody
	// answered it.
	degraded bool
}

// healObservation is what the watcher remembers about a pending
// request it has seen: who owes it, and since when the watcher
// first saw it. It is the source of the "first seen" and "cleared"
// lines that make a stuck request traceable from the log alone.
type healObservation struct {
	asID      string
	requestID string
	firstSeen time.Time
}

func healRequestID(asID, requestID string) string {
	return HealRequestIDPrefix + asID + ":" + requestID
}

// parseHealRequestID splits a confirmation card's id back into the
// AgentSession and the request it was raised for.
func parseHealRequestID(requestID string) (asID, pendingID string, ok bool) {
	rest, found := strings.CutPrefix(requestID, HealRequestIDPrefix)
	if !found {
		return "", "", false
	}
	asID, pendingID, found = strings.Cut(rest, ":")
	if !found || asID == "" || pendingID == "" {
		return "", "", false
	}
	return asID, pendingID, true
}

func episodeKey(asID, requestID string) string { return asID + "\x00" + requestID }

// WithPendingRequestTimeout sets how long a request may stay
// unanswered before the user is offered a restart. A non-positive
// value restores the default.
func (cs *ChatSession) WithPendingRequestTimeout(d time.Duration) *ChatSession {
	if cs == nil {
		return cs
	}
	if d <= 0 {
		d = DefaultPendingRequestTimeout
	}
	cs.mu.Lock()
	cs.pendingRequestTimeout = d
	cs.mu.Unlock()
	return cs
}

func (cs *ChatSession) pendingRequestThreshold() time.Duration {
	cs.mu.RLock()
	d := cs.pendingRequestTimeout
	cs.mu.RUnlock()
	if d <= 0 {
		return DefaultPendingRequestTimeout
	}
	return d
}

// WatchPendingRequests polls the chat's AgentSessions until ctx is
// cancelled. One pass is CheckPendingRequests.
func (cs *ChatSession) WatchPendingRequests(ctx context.Context) {
	ticker := time.NewTicker(pendingRequestPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cs.checkPendingRequestsWatched(time.Now())
		}
	}
}

// checkPendingRequestsWatched runs one poll under a watchdog. A poll
// that does not come back within pendingPollStallWarn is stuck — on a
// bridge that stopped answering PendingRequests, or on a
// confirmation card whose send has not returned. The card's own
// lines (raising the confirmation card / confirmation card sent)
// say which of the two it was.
func (cs *ChatSession) checkPendingRequestsWatched(now time.Time) {
	started := time.Now()
	timer := time.AfterFunc(pendingPollStallWarn, func() {
		slog.Warn("chatsession: pending request poll has not returned",
			"chat_id", cs.ChatID,
			"stalled_ms", time.Since(started).Milliseconds(),
			"queue_len", cs.queueLen())
	})
	cs.CheckPendingRequests(now)
	timer.Stop()
	if elapsed := time.Since(started); elapsed > pendingPollStallWarn {
		slog.Warn("chatsession: pending request poll was slow",
			"chat_id", cs.ChatID,
			"elapsed_ms", elapsed.Milliseconds(),
			"queue_len", cs.queueLen())
	}
}

// CheckPendingRequests is one pass of the watcher: it re-sends the
// answer card for every request that has been unanswered longer than
// the threshold, declines the ones nobody answered by the second
// threshold, and forgets the requests that have been answered or
// dropped.
func (cs *ChatSession) CheckPendingRequests(now time.Time) {
	threshold := cs.pendingRequestThreshold()
	em := cs.Emitter()
	seen := make(map[string]struct{})
	observed := make(map[string]struct{})
	for _, as := range cs.Pool() {
		h := as.Handle()
		if h == nil {
			continue
		}
		for _, pending := range h.PendingRequests() {
			observed[observationKey(as.ID, pending)] = struct{}{}
			cs.notePendingObservation(as, pending, now, threshold)
			if pending.ID == "" {
				// A request the bridge cannot key cannot be
				// healed by key; leave it to the FIFO path.
				continue
			}
			seen[episodeKey(as.ID, pending.ID)] = struct{}{}
			if pending.Since.IsZero() || now.Sub(pending.Since) < threshold {
				continue
			}
			cs.healOverdueRequest(as, pending, em, now, threshold)
		}
	}
	cs.forgetHealEpisodes(seen)
	cs.forgetObservations(observed, now)
}

// healOverdueRequest deals with a request the bridge still owes the
// agent.
//
// A request the bridge keeps its payload for is one the user can
// still answer: the answer card is re-sent, and a request nobody
// answers by the second threshold is declined so the agent stops
// waiting for it. A request without a payload cannot be re-sent — the
// chat knows neither the question nor its options — so there the user
// is offered a session restart instead.
func (cs *ChatSession) healOverdueRequest(as *AgentSession, pending agent.PendingRequest, em messages.Emitter, now time.Time, threshold time.Duration) {
	if pending.Request == nil {
		cs.raiseHealCard(as, pending, em, now, threshold)
		return
	}
	cs.resendAnswerCard(as, pending, em, now, threshold)
	cs.degradeUnansweredRequest(as, pending, now, threshold)
}

// observationKey identifies one pending request for the watcher's
// first-observation log. A keyed request is named by its id; an
// unkeyed one by the fields that describe it, so two unkeyed
// requests of the same session do not collapse into one line.
func observationKey(asID string, pending agent.PendingRequest) string {
	if pending.ID != "" {
		return episodeKey(asID, pending.ID)
	}
	return episodeKey(asID, "\x00"+pending.Tool+"|"+pending.Action+"|"+
		pending.Since.UTC().Format(time.RFC3339Nano))
}

// notePendingObservation records the moment the watcher first saw a
// pending request and logs it. Every request the bridge owes gets
// exactly one such line, so the log alone says when the request was
// queued and how long it has been waiting.
func (cs *ChatSession) notePendingObservation(as *AgentSession, pending agent.PendingRequest, now time.Time, threshold time.Duration) {
	key := observationKey(as.ID, pending)
	cs.healMu.Lock()
	if cs.healObservations == nil {
		cs.healObservations = make(map[string]healObservation)
	}
	if _, ok := cs.healObservations[key]; ok {
		cs.healMu.Unlock()
		return
	}
	cs.healObservations[key] = healObservation{
		asID:      as.ID,
		requestID: pending.ID,
		firstSeen: now,
	}
	cs.healMu.Unlock()

	age := time.Duration(0)
	if !pending.Since.IsZero() {
		age = now.Sub(pending.Since)
	}
	slog.Info("chatsession: pending request observed",
		"chat_id", cs.ChatID,
		"as_id", as.ID,
		"request_id", pending.ID,
		"kind", pending.Kind,
		"tool", pending.Tool,
		"action", pending.Action,
		"since", pendingSince(pending),
		"age_ms", age.Milliseconds(),
		"threshold_ms", threshold.Milliseconds(),
		"queue_len", cs.queueLen())
}

// forgetObservations drops the records of the requests that left the
// bridges' queues and says how long they were watched.
func (cs *ChatSession) forgetObservations(observed map[string]struct{}, now time.Time) {
	cs.healMu.Lock()
	defer cs.healMu.Unlock()
	for key, obs := range cs.healObservations {
		if _, ok := observed[key]; ok {
			continue
		}
		delete(cs.healObservations, key)
		slog.Info("chatsession: pending request cleared",
			"chat_id", cs.ChatID,
			"as_id", obs.asID,
			"request_id", obs.requestID,
			"watched_ms", now.Sub(obs.firstSeen).Milliseconds(),
			"queue_len", cs.queueLen())
	}
}

// pendingSince renders a request's enqueue time for the log. A
// request that never reported one has no timestamp to show.
func pendingSince(pending agent.PendingRequest) string {
	if pending.Since.IsZero() {
		return ""
	}
	return pending.Since.UTC().Format(time.RFC3339)
}

// raiseHealCard asks the user whether to restart the session, until
// the card budget for this request is spent.
func (cs *ChatSession) raiseHealCard(as *AgentSession, pending agent.PendingRequest, em messages.Emitter, now time.Time, threshold time.Duration) {
	key := episodeKey(as.ID, pending.ID)
	cs.healMu.Lock()
	if cs.healEpisodes == nil {
		cs.healEpisodes = make(map[string]*healEpisode)
	}
	ep := cs.healEpisodes[key]
	if ep == nil {
		ep = &healEpisode{}
		cs.healEpisodes[key] = ep
	}
	if ep.declined {
		cs.healMu.Unlock()
		return
	}
	if !ep.lastCardAt.IsZero() && now.Sub(ep.lastCardAt) < threshold {
		// The previous card is still on screen; asking again
		// before it has had the threshold to be answered is spam.
		cs.healMu.Unlock()
		return
	}
	if ep.cards >= maxHealCardsPerRequest {
		capped := ep.capped
		ep.capped = true
		cs.healMu.Unlock()
		if capped {
			return
		}
		slog.Warn("chatsession: unanswered request out of confirmation cards",
			"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID,
			"queue_len", cs.queueLen())
		cs.sendReply(em, "The agent is still waiting for an answer and this session cannot move on. "+
			"Use /close and /use to restart it, or send a message to retry.")
		return
	}
	ep.lastCardAt = now
	cs.healMu.Unlock()

	age := time.Duration(0)
	if !pending.Since.IsZero() {
		age = now.Sub(pending.Since)
	}
	slog.Warn("chatsession: raising the confirmation card",
		"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID,
		"kind", pending.Kind, "tool", pending.Tool,
		"since", pendingSince(pending),
		"age_ms", age.Milliseconds(), "threshold_ms", threshold.Milliseconds(),
		"queue_len", cs.queueLen())
	if em == nil {
		slog.Warn("chatsession: confirmation card not sent, no emitter",
			"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID)
		return
	}
	sentAt := time.Now()
	_, err := em.Send(cs.Context(), messages.OutboundMessage{
		ChatID: cs.ChatID,
		Kind:   messages.OutChoice,
		Choice: &messages.Choice{
			RequestID: healRequestID(as.ID, pending.ID),
			Kind:      messages.ChoiceKindDecision,
			Title:     "Session is stuck on an unanswered question",
			Body: "The agent has been waiting for an answer since " +
				pending.Since.UTC().Format(time.RFC3339) +
				" and the session cannot move on. Restarting the session resumes the " +
				"conversation and sends the messages queued behind it.",
			Options: []messages.ChoiceOption{
				{ID: HealOptionRestart, Label: "Restart session"},
				{ID: HealOptionNotNow, Label: "Not now"},
			},
		},
	})
	if err != nil {
		slog.Warn("chatsession: confirmation card send failed",
			"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID,
			"send_elapsed_ms", time.Since(sentAt).Milliseconds(), "err", err)
		return
	}
	slog.Warn("chatsession: confirmation card sent",
		"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID,
		"send_elapsed_ms", time.Since(sentAt).Milliseconds())
	// The budget is spent by cards the user can actually see.
	cs.healMu.Lock()
	if ep := cs.healEpisodes[key]; ep != nil {
		ep.cards++
	}
	cs.healMu.Unlock()
	slog.Warn("chatsession: pending request timed out",
		"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID,
		"queue_len", cs.queueLen())
}

// resendAnswerCard re-sends the card the user answers a request
// with.
//
// The card the bridge raised travels the agent event path. A request
// whose card never arrived leaves the user with nothing to answer,
// while the card is only a projection of the request itself — so the
// watcher rebuilds it from the bridge's own queue and sends it from
// the chat's goroutine, a path that does not depend on the agent
// events still flowing.
//
// One card per request: a second one would only put a duplicate in
// the chat.
func (cs *ChatSession) resendAnswerCard(as *AgentSession, pending agent.PendingRequest, em messages.Emitter, now time.Time, threshold time.Duration) {
	key := episodeKey(as.ID, pending.ID)
	cs.healMu.Lock()
	if cs.healEpisodes == nil {
		cs.healEpisodes = make(map[string]*healEpisode)
	}
	ep := cs.healEpisodes[key]
	if ep == nil {
		ep = &healEpisode{}
		cs.healEpisodes[key] = ep
	}
	if ep.resent {
		cs.healMu.Unlock()
		return
	}
	ep.resent = true
	cs.healMu.Unlock()

	card := messages.ChoiceFromPermission(cs.ChatID, as.ID, pending.Request)
	if card == nil {
		return
	}
	// The card must answer the request it re-sends, so its id names
	// the key the bridge answers that request by.
	requestID := agent.KeyedChoiceRequestID(as.ID, pending.ID)
	if requestID == "" {
		slog.Warn("chatsession: answer card not re-sent, the request has no key",
			"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID)
		return
	}
	card.RequestID = requestID

	age := time.Duration(0)
	if !pending.Since.IsZero() {
		age = now.Sub(pending.Since)
	}
	slog.Warn("chatsession: re-sending the answer card",
		"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID,
		"kind", pending.Kind, "tool", pending.Tool,
		"since", pendingSince(pending),
		"age_ms", age.Milliseconds(), "threshold_ms", threshold.Milliseconds(),
		"card_request_id", card.RequestID,
		"queue_len", cs.queueLen())
	if em == nil {
		slog.Warn("chatsession: answer card not sent, no emitter",
			"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID)
		cs.markAnswerCardNotSent(key)
		return
	}
	sentAt := time.Now()
	_, err := em.Send(cs.Context(), messages.OutboundMessage{
		ChatID: cs.ChatID,
		Kind:   messages.OutChoice,
		Choice: card,
	})
	if err != nil {
		slog.Warn("chatsession: answer card send failed",
			"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID,
			"send_elapsed_ms", time.Since(sentAt).Milliseconds(), "err", err)
		cs.markAnswerCardNotSent(key)
		return
	}
	slog.Warn("chatsession: answer card sent",
		"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID,
		"send_elapsed_ms", time.Since(sentAt).Milliseconds())
	cs.healMu.Lock()
	if ep := cs.healEpisodes[key]; ep != nil {
		ep.resentAt = now
	}
	cs.healMu.Unlock()
}

// markAnswerCardNotSent gives the request its re-send budget back:
// a card that never reached the chat is not a card the user has.
func (cs *ChatSession) markAnswerCardNotSent(key string) {
	cs.healMu.Lock()
	if ep := cs.healEpisodes[key]; ep != nil {
		ep.resent = false
	}
	cs.healMu.Unlock()
}

// degradeUnansweredRequest declines a request nobody answered, so
// the agent stops waiting for it.
//
// A timeout on a request is a cancellation, not an agreement: the
// empty answer says "nobody answered", and the bridge turns it into
// the protocol's own refusal — a decline where the protocol has one,
// a voided request where it does not. The request is never answered
// with one of its options.
//
// The card the user answers gets a window of its own: the request is
// not declined before it has had a threshold since the card went out.
// A request the watcher sees for the first time long after it was
// queued would otherwise be declined in the same pass that re-sends
// its card, and the card would arrive already dead.
func (cs *ChatSession) degradeUnansweredRequest(as *AgentSession, pending agent.PendingRequest, now time.Time, threshold time.Duration) {
	if pending.Since.IsZero() {
		return
	}
	age := now.Sub(pending.Since)
	if age < 2*threshold {
		return
	}
	key := episodeKey(as.ID, pending.ID)
	cs.healMu.Lock()
	if cs.healEpisodes == nil {
		cs.healEpisodes = make(map[string]*healEpisode)
	}
	ep := cs.healEpisodes[key]
	if ep == nil {
		ep = &healEpisode{}
		cs.healEpisodes[key] = ep
	}
	if ep.degraded {
		cs.healMu.Unlock()
		return
	}
	if !ep.resentAt.IsZero() && now.Sub(ep.resentAt) < threshold {
		cs.healMu.Unlock()
		return
	}
	ep.degraded = true
	cs.healMu.Unlock()

	h := as.Handle()
	if h == nil {
		slog.Warn("chatsession: unanswered request not declined, no live bridge",
			"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID,
			"queue_len", cs.queueLen())
		return
	}
	slog.Warn("chatsession: declining an unanswered request",
		"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID,
		"kind", pending.Kind, "tool", pending.Tool,
		"since", pendingSince(pending),
		"age_ms", age.Milliseconds(), "threshold_ms", threshold.Milliseconds(),
		"queue_len", cs.queueLen())
	sentAt := time.Now()
	if err := h.SendPermissionFor(pending.ID, ""); err != nil {
		slog.Warn("chatsession: declining an unanswered request failed",
			"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID,
			"send_elapsed_ms", time.Since(sentAt).Milliseconds(), "err", err)
		return
	}
	slog.Warn("chatsession: unanswered request declined, the agent may continue",
		"chat_id", cs.ChatID, "as_id", as.ID, "request_id", pending.ID,
		"send_elapsed_ms", time.Since(sentAt).Milliseconds())
}

// forgetHealEpisodes drops the records of the requests that are no
// longer pending — answered, cleared by the bridge, or gone with
// their AgentSession.
func (cs *ChatSession) forgetHealEpisodes(seen map[string]struct{}) {
	cs.healMu.Lock()
	for key := range cs.healEpisodes {
		if _, ok := seen[key]; !ok {
			delete(cs.healEpisodes, key)
		}
	}
	cs.healMu.Unlock()
}

// AnswerHealRequest handles a click on a confirmation card. It
// reports whether the click was a confirmation card at all; a click
// this chat does not recognise as one is not claimed.
func (cs *ChatSession) AnswerHealRequest(requestID, option string) bool {
	asID, pendingID, ok := parseHealRequestID(requestID)
	if !ok {
		return false
	}
	em := cs.Emitter()
	cs.healMu.Lock()
	ep := cs.healEpisodes[episodeKey(asID, pendingID)]
	if ep == nil {
		cs.healMu.Unlock()
		slog.Warn("chatsession: confirmation click for a request that is no longer pending",
			"chat_id", cs.ChatID, "as_id", asID, "request_id", pendingID,
			"queue_len", cs.queueLen())
		cs.sendReply(em, "That question is no longer pending, so there is nothing to restart.")
		return true
	}
	// Restarting kills a process, so only the option that says so
	// does it; anything else leaves the session alone.
	if option != HealOptionRestart {
		ep.declined = true
		cs.healMu.Unlock()
		slog.Info("chatsession: session restart declined",
			"chat_id", cs.ChatID, "as_id", asID, "request_id", pendingID,
			"queue_len", cs.queueLen())
		cs.sendReply(em, "Leaving the session as it is. It stays stuck until you restart it.")
		return true
	}
	delete(cs.healEpisodes, episodeKey(asID, pendingID))
	cs.healMu.Unlock()

	cs.restartWedgedSession(asID, pendingID, em)
	return true
}

// restartWedgedSession closes the bridge handle and lets the existing
// death → respawn chain rebuild the session, then reports what
// happened. AgentSession.Close is deliberately not called: it marks
// the session as closed by the user, which suppresses the respawn.
func (cs *ChatSession) restartWedgedSession(asID, pendingID string, em messages.Emitter) {
	as := cs.LookupAS(asID)
	if as == nil {
		slog.Warn("chatsession: session restart requested for an unknown agent session",
			"chat_id", cs.ChatID, "as_id", asID, "request_id", pendingID,
			"queue_len", cs.queueLen())
		cs.sendReply(em, "That session is gone, so there is nothing to restart.")
		return
	}
	h := as.Handle()
	if h == nil {
		slog.Warn("chatsession: session restart requested with no live bridge",
			"chat_id", cs.ChatID, "as_id", asID, "request_id", pendingID,
			"queue_len", cs.queueLen())
		cs.sendReply(em, "That session has no running agent. Send a message to start it again.")
		return
	}
	// The card was raised on an earlier poll: the request may have
	// been answered since. Restarting a session that is no longer
	// wedged would kill a healthy turn, so the bridge's own queue is
	// the last word on whether the request is still owed.
	if !stillPending(h, pendingID) {
		slog.Warn("chatsession: session restart requested for a request that was answered",
			"chat_id", cs.ChatID, "as_id", asID, "request_id", pendingID,
			"queue_len", cs.queueLen())
		cs.sendReply(em, "That question has been answered, so the session is not stuck. Nothing was restarted.")
		return
	}
	if err := h.Close(); err != nil {
		slog.Warn("chatsession: closing the wedged bridge failed",
			"chat_id", cs.ChatID, "as_id", asID, "request_id", pendingID, "err", err)
	}

	ctx := cs.Context()
	deadline := time.Now().Add(healRespawnWait)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if next := as.Handle(); next != nil && next != h {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(healPollGap):
		}
	}
	respawned := as.Status() == StatusRunning && as.Handle() != nil && as.Handle() != h
	slog.Info("chatsession: wedged session restart",
		"chat_id", cs.ChatID, "as_id", asID, "request_id", pendingID,
		"queue_len", cs.queueLen(), "respawned", respawned)
	if respawned {
		// The messages that queued behind the wedged turn belong to
		// the new bridge. The flush that ran while the old one was
		// dying wrote them into a dead process, so the queue is
		// flushed once more now that the session is back.
		if err := cs.TryFlush(); err != nil {
			slog.Warn("chatsession: flushing the queued messages after the restart failed",
				"chat_id", cs.ChatID, "as_id", asID, "request_id", pendingID,
				"queue_len", cs.queueLen(), "err", err)
		}
		cs.sendReply(em, "Session restarted. The messages queued behind it are being sent.")
		return
	}
	cs.sendReply(em, "The session was restarted but has not come back yet. Send a message to retry.")
}

// stillPending reports whether the bridge still owes the agent the
// request under this key.
func stillPending(h *agent.Agent, requestID string) bool {
	for _, pending := range h.PendingRequests() {
		if pending.ID == requestID {
			return true
		}
	}
	return false
}

func (cs *ChatSession) queueLen() int {
	if cs == nil || cs.queue == nil {
		return 0
	}
	return cs.queue.Len()
}

func (cs *ChatSession) sendReply(em messages.Emitter, text string) {
	if em == nil {
		return
	}
	if _, err := em.Send(cs.Context(), messages.OutboundMessage{
		ChatID: cs.ChatID,
		Kind:   messages.OutReply,
		Text:   text,
	}); err != nil {
		slog.Warn("chatsession: reply send failed", "chat_id", cs.ChatID, "err", err)
	}
}

// forwardStaleAnswer keeps an answer whose request is gone: the user
// is told, and the questionnaire plus the answer go to the agent as
// an ordinary message so nothing the user wrote is lost.
func (cs *ChatSession) forwardStaleAnswer(requestID, option string, card *messages.Choice) {
	asID := ""
	if as := cs.SelectedAgentSession(); as != nil {
		asID = as.ID
	}
	msg := Message{
		ID:         fmt.Sprintf("heal-answer:%s:%s", asID, agent.CardNonce()),
		ChatID:     cs.ChatID,
		Blocks:     []agent.ContentBlock{{Type: agent.ContentText, Text: staleAnswerText(card, option)}},
		ReceivedAt: time.Now(),
	}
	if err := cs.QueueUserMessage(msg); err != nil {
		slog.Warn("chatsession: forwarding a stale answer failed",
			"chat_id", cs.ChatID, "as_id", asID, "request_id", requestID, "err", err)
		// The user must not be told the answer was kept when the
		// queue had no room for it.
		cs.sendReply(cs.Emitter(), "That question is no longer waiting for an answer, and your choice "+
			"could not be delivered to the agent or queued. Please send it again as a message.")
		return
	}
	cs.sendReply(cs.Emitter(), "That question is no longer waiting for an answer, so your choice "+
		"could not be delivered to it. I forwarded it to the agent as a normal message.")
	slog.Warn("chatsession: answer forwarded as a message; its request is gone",
		"chat_id", cs.ChatID, "as_id", asID, "request_id", requestID,
		"queue_len", cs.queueLen())
}

// staleAnswerText is the message the agent receives in place of the
// answer it can no longer be given: why the answer arrived this way,
// the questionnaire as the user saw it, and what was picked.
func staleAnswerText(card *messages.Choice, option string) string {
	var b strings.Builder
	b.WriteString("[NightMe] The question this answer belongs to is no longer pending, " +
		"so the answer could not be delivered to it. Forwarding it as a normal message.\n")
	if card != nil {
		if card.Body != "" {
			b.WriteString("\nQuestion: " + card.Body + "\n")
		}
		for _, q := range card.Questions {
			b.WriteString("\nQuestion: " + q.Question + "\n")
			if labels := choiceOptionLabels(q.Options); labels != "" {
				b.WriteString("Options: " + labels + "\n")
			}
		}
	}
	b.WriteString("\nMy answer: " + answerSummary(card, option) + "\n")
	return b.String()
}

func choiceOptionLabels(options []messages.ChoiceOption) string {
	labels := make([]string, 0, len(options))
	for _, o := range options {
		label := o.Label
		if label == "" {
			label = o.ID
		}
		if label != "" {
			labels = append(labels, label)
		}
	}
	return strings.Join(labels, " / ")
}

// answerSummary renders the picked answer. A multi-question wizard
// sends a batch payload; it is rendered per question so the agent
// reads answers, not a wire encoding.
func answerSummary(card *messages.Choice, option string) string {
	picks, err := messages.DecodeQuestionPicks(option)
	if err != nil || len(picks) == 0 {
		return option
	}
	parts := make([]string, 0, len(picks))
	for _, pick := range picks {
		answer := strings.Join(pick.Selected, ", ")
		if pick.Custom != "" {
			if answer != "" {
				answer += " + "
			}
			answer += pick.Custom
		}
		if answer == "" {
			answer = "(skipped)"
		}
		question := pick.ID
		if card != nil {
			for _, q := range card.Questions {
				if q.ID == pick.ID && q.Question != "" {
					question = q.Question
					break
				}
			}
		}
		parts = append(parts, question+" -> "+answer)
	}
	return strings.Join(parts, "; ")
}
