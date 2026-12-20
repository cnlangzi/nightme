package review

// queued.go — the review deliveries that wait in the chat's message
// queue.
//
// A delivery is not over when it is queued: the findings sit in the
// queue until the agent session picks them up, and the turn they
// carry has to end before the review can say what came of them. The
// registry keeps those deliveries, so `/review --abort` can withdraw
// one — the findings of an aborted review must not reach the agent
// later.

import (
	"slices"

	"github.com/cnlangzi/nightme/internal/chatsession"
)

// deliveryStage is where a delivery is on its way to the agent.
type deliveryStage int

const (
	// stageNew: the delivery is registered; its findings have not gone
	// out yet.
	stageNew deliveryStage = iota
	// stagePushing: the chat is taking the findings now.
	stagePushing
	// stagePushed: the chat has the findings; a turn carries them.
	stagePushed
)

// queuedDelivery is a review delivery on its way to the chat's agent
// session.
type queuedDelivery struct {
	// chatID is the chat the delivery belongs to.
	chatID string
	// msgID is the queue message's id — the /review command's
	// message id.
	msgID string
	// round is the review round the delivery carries.
	round uint64
	// runner is the agent that ran the review.
	runner string
	// work is the message's work: the delivery's outcome rides on it.
	work *chatsession.Work
	// verdict is the watch on the turn the findings went into.
	verdict *selfVerdict
	// rounds are the review rounds the delivery's document carries.
	// A withdrawn delivery puts them back: their findings did not
	// reach the agent.
	rounds map[uint64]bool
	// stage is where the delivery is on its way to the agent.
	stage deliveryStage
	// withdrawn marks a delivery the user aborted: it must not reach
	// the agent, whether it is queued already or still on its way.
	withdrawn bool
}

// registerQueued records a delivery that is on its way to the agent.
//
// The delivery is registered BEFORE it is queued: an abort that
// arrives in between must be able to withdraw it.
func (f *Factory) registerQueued(q *queuedDelivery) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.queued == nil {
		f.queued = make(map[string][]*queuedDelivery)
	}
	f.queued[q.chatID] = append(f.queued[q.chatID], q)
}

// releaseQueued forgets a delivery: its turn ended, or it never
// started.
func (f *Factory) releaseQueued(q *queuedDelivery) {
	f.mu.Lock()
	defer f.mu.Unlock()
	queued := f.queued[q.chatID]
	for i, d := range queued {
		if d != q {
			continue
		}
		queued = slices.Delete(queued, i, i+1)
		if len(queued) == 0 {
			delete(f.queued, q.chatID)
			return
		}
		f.queued[q.chatID] = queued
		return
	}
}

// takeQueued takes the chat's queued deliveries out of the registry.
// The caller decides which of them it withdraws.
func (f *Factory) takeQueued(chatID string) []*queuedDelivery {
	f.mu.Lock()
	defer f.mu.Unlock()
	queued := f.queued[chatID]
	delete(f.queued, chatID)
	return queued
}

// beginPushing records that the chat is taking the delivery's
// message. It reports false when the delivery was withdrawn in the
// meantime — the findings must not go out then.
func (f *Factory) beginPushing(q *queuedDelivery) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if q.withdrawn {
		return false
	}
	q.stage = stagePushing
	return true
}

// markPushed records that the chat has the delivery's message.
func (f *Factory) markPushed(q *queuedDelivery) {
	f.mu.Lock()
	q.stage = stagePushed
	f.mu.Unlock()
}

// stageOf returns where the delivery is on its way to the agent.
func (f *Factory) stageOf(q *queuedDelivery) deliveryStage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return q.stage
}

// withdrawQueued marks a delivery as withdrawn, puts its rounds back
// into the record, and forgets it.
func (f *Factory) withdrawQueued(q *queuedDelivery) {
	f.mu.Lock()
	q.withdrawn = true
	f.putRoundsBack(q.chatID, q.rounds)
	f.mu.Unlock()
	f.releaseQueued(q)
}

// queuedWithdrawn reports whether the user withdrew the delivery.
func (f *Factory) queuedWithdrawn(q *queuedDelivery) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return q.withdrawn
}

// unqueueRounds puts the rounds of a withdrawn delivery back into the
// record: their findings did not reach the agent, so the next
// delivery carries them again.
func (f *Factory) unqueueRounds(q *queuedDelivery) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putRoundsBack(q.chatID, q.rounds)
}

// putRoundsBack drops the rounds from the record's list of rounds
// that are on their way to the agent.
//
// Caller holds the factory's mutex.
func (f *Factory) putRoundsBack(chatID string, rounds map[uint64]bool) {
	if len(rounds) == 0 {
		return
	}
	rec, ok := f.records[chatID]
	if !ok {
		return
	}
	var kept []uint64
	for _, r := range rec.queuedRounds {
		if rounds[r] {
			continue
		}
		kept = append(kept, r)
	}
	rec.queuedRounds = kept
	f.records[chatID] = rec
}
