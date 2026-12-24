// Package chatsession — delivery backoff wake-ups.
//
// A failed delivery leaves the message queued and the AgentSession in
// a backoff window. Nothing else would retry it: the queue drains on
// a new message, on a prompt end, or on a bridge replacement — and a
// bridge that keeps failing produces none of those. The wake-up timer
// is what makes the retry happen without the user sending anything.
package chatsession

import (
	"context"
	"time"
)

// drainReasonBackoff is the reason a drain gives when the target
// AgentSession is still inside its delivery backoff. It has the same
// shape as the other drain reasons, so the log line tells the
// backoff apart from "no ready agent session" and "empty queue".
const drainReasonBackoff = "as_backoff"

// retryWakeup is the pending wake-up of one AgentSession. The map
// holds the pointer so a finished wake-up can tell whether it is
// still the current one.
type retryWakeup struct {
	cancel context.CancelFunc
}

// scheduleRetryWakeup arms the wake-up that retries the delivery when
// the AgentSession's backoff expires.
//
// The wake-up is per AgentSession: a chat can hold several, and each
// one's backoff runs on its own clock. Re-arming the same
// AgentSession replaces the previous wake-up — the newer backoff is
// the one that matters.
func (cs *ChatSession) scheduleRetryWakeup(as *AgentSession) {
	if as == nil || cs.IsShuttingDown() {
		return
	}
	notBefore := as.RetryNotBefore()
	if notBefore.IsZero() {
		return
	}
	delay := time.Until(notBefore)
	if delay < 0 {
		delay = 0
	}
	ctx, cancel := context.WithCancel(cs.Context())

	cs.retryMu.Lock()
	if cs.retryWakeups == nil {
		cs.retryWakeups = make(map[string]*retryWakeup)
	}
	if prev, ok := cs.retryWakeups[as.ID]; ok {
		prev.cancel()
	}
	w := &retryWakeup{cancel: cancel}
	cs.retryWakeups[as.ID] = w
	cs.retryMu.Unlock()

	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			// The chat is shutting down, or a newer backoff
			// replaced this wake-up.
		case <-timer.C:
			cs.flushAsync()
		}
		cs.retryMu.Lock()
		if cur, ok := cs.retryWakeups[as.ID]; ok && cur == w {
			delete(cs.retryWakeups, as.ID)
		}
		cs.retryMu.Unlock()
	}()
}

// cancelRetryWakeups stops every pending delivery wake-up of this
// chat. Called when the chat shuts down.
func (cs *ChatSession) cancelRetryWakeups() {
	cs.retryMu.Lock()
	for _, w := range cs.retryWakeups {
		w.cancel()
	}
	cs.retryWakeups = nil
	cs.retryMu.Unlock()
}
