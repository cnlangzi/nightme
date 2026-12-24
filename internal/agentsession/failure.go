// Package agentsession — delivery failure recovery.
//
// A delivery attempt can fail against a bridge that is still alive:
// the CLI answers the control channel but rejects every prompt with
// the same error. The bridge never dies, so the death → respawn chain
// never fires, and the queue hands the same broken bridge the same
// message again and again.
//
// This file holds the state that tells the two situations apart.
// Consecutive failures with the SAME error text on one bridge mean
// the bridge is broken: it gets replaced. Failures with a different
// text every time mean the message itself is the problem: the bridge
// stays and the delivery backs off.
//
// The state lives on the AgentSession because the AgentSession knows
// which bridge it is talking to. The queue and the flush schedule stay
// with the ChatSession.
package agentsession

import (
	"log/slog"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
)

// Delivery recovery tuning.
//
// The thresholds are constants rather than configuration: the
// trade-off is fixed, and a user with an unusually slow agent can
// still end the turn with /stop.
//
//   - turnFailureThreshold is how many consecutive failures with the
//     same error text mark one bridge as broken.
//   - retryBaseDelay / retryMaxDelay bound the delivery backoff.
//   - maxReplacementsPerEpisode caps how many bridges one failing
//     episode may replace — a message that fails the same way every
//     time would otherwise respawn bridges forever.
//   - notifyReplacementCount is the replacement that tells the user:
//     the first one is a silent recovery, the second one means the
//     recovery did not work.
const (
	turnFailureThreshold      = 3
	retryBaseDelay            = 1 * time.Second
	retryMaxDelay             = 60 * time.Second
	maxReplacementsPerEpisode = 3
	notifyReplacementCount    = 2
)

// nextRetryDelay returns the backoff interval that follows current.
//
// base is the first wait; every later wait doubles and never grows
// past retryMaxDelay. A base of zero means the production value.
func nextRetryDelay(base, current time.Duration) time.Duration {
	if base <= 0 {
		base = retryBaseDelay
	}
	if current <= 0 {
		return base
	}
	next := current * 2
	if next > retryMaxDelay {
		return retryMaxDelay
	}
	return next
}

// deliveryFailureNoticeText is what the user reads when the agent
// keeps failing and the automatic recovery did not help.
//
// The text is English and ASCII: the daemon speaks one language to
// its users, and the notice travels channels that render it verbatim.
// It says three things — the agent keeps failing, a restart was
// attempted, and what the user can do about it.
const deliveryFailureNoticeText = "This agent keeps failing with the same error on every attempt. " +
	"I restarted it and it still fails. Run /stop, or /close and send your message again."

// noteDeliveryFailure records a failed delivery attempt and decides
// what happens next.
//
// It counts the consecutive failures with the same error text on the
// current bridge, moves the delivery backoff forward, and replaces
// the bridge when the same error keeps coming back.
//
// The bridge handle is closed OUTSIDE asMu: Close blocks on the
// transport, and asMu is the AgentSession's hot path. The handle is
// captured under the lock — reading as.handle after unlocking could
// pick up a bridge that a respawn installed in the meantime.
//
// failed is the handle the delivery went to. Only that bridge is
// closed, and only while it is still the current one: a respawn that
// landed in the meantime installed a healthy bridge, and that one
// must survive.
//
// Returns true when this was the first failure of the episode: the
// caller logs the first one loudly and the rest quietly.
func (as *AgentSession) noteDeliveryFailure(err error, p *Prompt, failed *agent.Agent) bool {
	text := err.Error()
	now := time.Now()

	as.asMu.Lock()
	if text == as.turnFailureText {
		as.turnFailures++
	} else {
		as.turnFailures = 1
		as.turnFailureText = text
	}
	as.episodeFailures++
	first := as.episodeFailures == 1

	as.retryDelay = nextRetryDelay(as.retryBase, as.retryDelay)
	as.retryNotBefore = now.Add(as.retryDelay)
	if p != nil {
		as.failureAnchor = p.LastMessageID
		as.failurePromptID = p.ID
	}

	var doomed *agent.Agent
	notify := false
	// A session the user closed, and a session the daemon is
	// tearing down, are left alone: neither gets a replacement
	// bridge, and neither gets a notice.
	if as.turnFailures >= turnFailureThreshold &&
		as.replacementArmed &&
		!as.shuttingDown &&
		!as.closedByUser &&
		as.episodeReplacements < maxReplacementsPerEpisode {
		current := as.handle
		if current != nil && current == failed {
			as.episodeReplacements++
			// This bridge has had its chance. The next bridge
			// gets a fresh verdict when it is installed.
			as.replacementArmed = false
			doomed = current
			if as.episodeReplacements >= notifyReplacementCount {
				notify = true
			}
		}
	}
	replacements := as.episodeReplacements
	as.asMu.Unlock()

	if doomed != nil {
		slog.Warn("agentsession: replacing a bridge that keeps failing",
			"as_id", as.ID,
			"chat_id", as.ChatSessionID,
			"replacements", replacements,
			"err", text)
		// Only the bridge handle is closed. AgentSession.Close is
		// deliberately not called: it marks the session as closed
		// by the user, which suppresses the respawn.
		if err := doomed.Close(); err != nil {
			slog.Warn("agentsession: closing the failing bridge failed",
				"as_id", as.ID,
				"chat_id", as.ChatSessionID,
				"err", err)
		}
	}
	if notify {
		as.publishDeliveryFailureNotice()
	}
	return first
}

// noteDeliverySuccess ends the failure episode: the bridge works, so
// the backoff is over and the next episode starts from zero.
func (as *AgentSession) noteDeliverySuccess() {
	as.ResetDeliveryFailures()
}

// ResetDeliveryFailures clears the delivery-failure state: the
// backoff, the failure count and the episode counters.
//
// A successful delivery ends the episode this way, and so does the
// clearing of the queue the backoff was holding back — the messages
// the backoff waited for are gone.
func (as *AgentSession) ResetDeliveryFailures() {
	as.asMu.Lock()
	as.turnFailures = 0
	as.turnFailureText = ""
	as.episodeFailures = 0
	as.episodeReplacements = 0
	as.episodeNotified = false
	as.retryDelay = 0
	as.retryNotBefore = time.Time{}
	as.asMu.Unlock()
}

// publishDeliveryFailureNotice tells the user that the agent keeps
// failing and that the automatic recovery did not help.
//
// The notice rides the bridge's own notice path — an
// agent.EventAgentNotice, which the outbound translation renders as
// an ordinary reply — anchored to the message whose delivery failed.
//
// One notice per failure episode: the episode ends with the next
// successful delivery.
func (as *AgentSession) publishDeliveryFailureNotice() bool {
	as.asMu.Lock()
	if as.episodeNotified || as.shuttingDown || as.closedByUser {
		as.asMu.Unlock()
		return false
	}
	as.episodeNotified = true
	anchor := as.failureAnchor
	promptID := as.failurePromptID
	as.asMu.Unlock()

	ev := agent.AgentEvent{
		Kind: agent.EventAgentNotice,
		Text: deliveryFailureNoticeText,
	}
	enriched := EnrichedEvent{
		ChatID:         as.ChatSessionID,
		AgentSessionID: as.ID,
		UserMsgID:      anchor,
		PromptID:       promptID,
		Kind:           KindAgentEvent,
		AgentEvent:     &ev,
	}

	as.ensureDispatcher()
	// The read lock keeps Shutdown from closing the event queue
	// while the notice is on its way in.
	as.asMu.RLock()
	stop := as.readpumpStop
	select {
	case as.eventQueue <- enriched:
	case <-stop:
		// Shutdown won the race; the notice is dropped.
	}
	as.asMu.RUnlock()
	return true
}

// NotifyDeliveryFailure tells the user that the agent keeps failing
// and that recovery did not help. Returns true when a notice was
// published — one per failure episode.
func (as *AgentSession) NotifyDeliveryFailure() bool {
	return as.publishDeliveryFailureNotice()
}

// TurnFailures returns the number of consecutive failures with the
// same error text on the current bridge.
func (as *AgentSession) TurnFailures() int {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	return as.turnFailures
}

// RetryNotBefore returns the earliest moment the next delivery
// attempt may run. Zero when no backoff is active.
func (as *AgentSession) RetryNotBefore() time.Time {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	return as.retryNotBefore
}

// RetryDelay returns the current delivery backoff interval.
func (as *AgentSession) RetryDelay() time.Duration {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	return as.retryDelay
}

// EpisodeReplacements returns how many bridges were replaced inside
// the current failure episode.
func (as *AgentSession) EpisodeReplacements() int {
	as.asMu.RLock()
	defer as.asMu.RUnlock()
	return as.episodeReplacements
}
