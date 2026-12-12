// permissions.go — approval / question request handling.
//
// The respondable gate is the dsh host $events waterfall
// (approval/request, user-questions/request), keyed on the
// waterfall's eventId. session/event approval/asked is an audit
// echo and must not register a second pending entry.
//
// SendPermission pops pendingOrder[0] and POSTs
// /api/$events/result with the typed outcome envelope.
// SendPermissionFor answers the one request a card names, so a
// click reaches the request it was raised for even when another
// request sits in front of it. Both build the envelope from the
// entry's own question batch.
//
// Question requests reuse the same plumbing. The runtime sees them
// as EventAgentPermission with Questions populated; Feishu renders
// a one-shot card (len<=1) or an in-card wizard (len>1). The
// answer is POSTed as a QuestionAnswer batch (dsh-api.md §2.12.2).
//
// Concurrency: the pendingMu lock guards map reads/writes. The
// response channel is buffered (1); SendPermission is the only
// writer, the runtime is the only reader. Lifecycle fail-path
// (driver.lifecycle) sends "declined" to all pending entries
// before closing the bridge so runtime handlers don't hang.
package dsh

import (
	"fmt"
	"strings"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/dsh/host"
	"github.com/cnlangzi/nightme/internal/messages"
)

// permissionTimeout bounds an unanswered approval. After this
// duration, lifecycle / a watchdog sends "declined" so the
// runtime isn't stuck. 5 minutes matches codex / pi / claudecode.
const permissionTimeout = 5 * time.Minute

// pendingKeyPrefix namespaces the key this bridge answers one
// inbound request by.
const pendingKeyPrefix = "dsh:"

// pendingRequestKey is the key for one host waterfall frame: the
// frame's eventId, which is what /api/$events/result is keyed on.
func pendingRequestKey(frameRpcID string) string {
	if frameRpcID == "" {
		return ""
	}
	return pendingKeyPrefix + frameRpcID
}

// pendingApproval is one unanswered host waterfall request: the
// response channel plus the metadata the card carries.
type pendingApproval struct {
	ch   chan string
	meta agent.PendingRequest
}

// registerApproval mints a respCh, registers it under id (with
// insertion order tracked in pendingOrder for stable SendPermission
// routing — Go map iteration is randomized), spawns the timeout
// watchdog, and returns the channel. The caller wraps it in an
// EventAgentPermission and delivers to the runtime.
//
// Call sites (handleApprovalRequested / handleQuestionRequested)
// share this so the timeout semantics are identical: if neither
// SendPermission nor the bridge-shutdown path consumes the channel
// within permissionTimeout, we silently write "declined" so the
// model doesn't hang waiting for a user who never replies.
//
// meta carries the card metadata; the caller fills it in because the
// kind and the question batch are known at the call site.
func (d *driver) registerApproval(id string, meta agent.PendingRequest) chan string {
	respCh := make(chan string, 1)
	d.pendingMu.Lock()
	d.pendingApprovals[id] = &pendingApproval{ch: respCh, meta: meta}
	d.pendingOrder = append(d.pendingOrder, id)
	queueLen := len(d.pendingOrder)
	d.pendingMu.Unlock()
	slogDefault().Info("dsh: permission queued",
		"session_id", d.sessionID, "request_id", meta.ID,
		"queue_len", queueLen, "kind", meta.Kind)

	go func(approvalID string, ch chan string) {
		select {
		case <-ch:
			return
		case <-time.After(permissionTimeout):
		case <-d.closed:
			return
		}
		d.pendingMu.Lock()
		if pending, ok := d.pendingApprovals[approvalID]; ok && pending.ch == ch {
			d.dropPendingLocked(approvalID, "declined")
		}
		d.pendingMu.Unlock()
	}(id, respCh)
	return respCh
}

// removeFromPendingOrderLocked removes the first occurrence of id
// from pendingOrder. Caller MUST hold d.pendingMu.
func (d *driver) removeFromPendingOrderLocked(id string) {
	for i, e := range d.pendingOrder {
		if e == id {
			d.pendingOrder = append(d.pendingOrder[:i], d.pendingOrder[i+1:]...)
			return
		}
	}
}

// handleApprovalRequested is the approval entry. The host
// waterfall path (approval/request, demuxed in host_waterfall.go)
// builds a muxApprovalRequested-shaped value from the waterfall
// envelope and lands here, so the bridge has a single emit point
// for the permission event.
//
// The respond key is frameRpcID (the host pendingApprovals map),
// NOT payload.approvalId (audit-only) — frameRpcID is the
// waterfall's eventId, which is what /api/$events/result is keyed
// on.
func (d *driver) handleApprovalRequested(frameRpcID string, ar muxApprovalRequested) {
	if frameRpcID == "" {
		dLog("dsh: approval/requested missing frame rpcId, skipping")
		return
	}
	meta := agent.PendingRequest{
		ID:     pendingRequestKey(frameRpcID),
		Kind:   agent.PermissionKindApproval,
		Tool:   ar.ToolName,
		Action: ar.Reason,
		Since:  time.Now(),
	}
	respCh := d.registerApproval(frameRpcID, meta)
	d.deliver(agent.AgentEvent{
		Kind: agent.EventAgentPermission,
		Permission: &agent.AgentPermissionRequest{
			Tool:       ar.ToolName,
			Action:     ar.Reason,
			Options:    []string{approvalAllowOnce, approvalReject},
			Kind:       agent.PermissionKindApproval,
			RequestID:  meta.ID,
			ResponseCh: respCh,
		},
	})
}

// handleQuestionRequested is the user-questions entry. The host
// waterfall path (user-questions/request, demuxed in
// host_waterfall.go) builds a muxQuestionRequested-shaped value
// from the waterfall envelope and lands here, so the bridge has a
// single emit point for the question batch.
//
// dsh web's AskUserQuestion UX is a batch: host matchesQuestions
// requires answers.length == questions.length, each answer.id
// echoing the question id, in order. We therefore keep the batch
// on AgentPermissionRequest.Questions and only put the first
// question's labels in Options (one-shot / non-wizard channels).
// Feishu pages len>1 as an in-card wizard and POSTs the full
// batch (nm-q: prefix) only after the last step. A plain label
// still maps onto the matching question in questionAnswerFor;
// unmatched text becomes custom on the first question.
//
// `frameRpcID` is the waterfall's eventId — /api/$events/result is
// keyed on this, NOT on qr.SessionID+":q" (the OLD wrong key).
func (d *driver) handleQuestionRequested(frameRpcID string, qr muxQuestionRequested) {
	if len(qr.Questions) == 0 {
		// dsh sometimes emits a question/requested frame with an
		// empty Questions slice (e.g. a no-op placeholder). Don't
		// index into the empty slice below — log and skip.
		dLog("dsh: question/requested with empty Questions, skipping")
		return
	}

	// Render Action as "<header> — <question> [<opt1> | <opt2> | ...]"
	// (matches codex §6.3 inline encoding so channels don't need
	// to change). Multi-select questions keep their own flag on the
	// question; the action string stays the same for every kind.
	var action strings.Builder
	for i, q := range qr.Questions {
		if i > 0 {
			action.WriteString("\n")
		}
		if q.Header != "" {
			action.WriteString(q.Header)
			action.WriteString(" — ")
		}
		action.WriteString(q.Question)
		if len(q.Options) > 0 {
			action.WriteString(" [")
			action.WriteString(strings.Join(optionLabels(q.Options), " | "))
			action.WriteString("]")
		}
	}

	// The question batch is stored before the request is registered:
	// an answer that arrives right after the registration must find
	// the batch of its own frame.
	d.pendingMu.Lock()
	d.pendingQuestions[frameRpcID] = qr.Questions
	d.pendingMu.Unlock()
	respCh := d.registerApproval(frameRpcID, agent.PendingRequest{
		ID:     pendingRequestKey(frameRpcID),
		Kind:   agent.PermissionKindQuestion,
		Tool:   "question",
		Action: action.String(),
		Since:  time.Now(),
	})

	qs := make([]agent.AgentPermissionQuestion, len(qr.Questions))
	for i, q := range qr.Questions {
		qs[i] = agent.AgentPermissionQuestion{
			ID:       q.ID,
			Header:   q.Header,
			Question: q.Question,
			Options:  optionLabels(q.Options),
			Multi:    q.Multi,
		}
	}
	firstOpts := qs[0].Options

	d.deliver(agent.AgentEvent{
		Kind: agent.EventAgentPermission,
		Permission: &agent.AgentPermissionRequest{
			Tool:       "question",
			Action:     action.String(),
			Options:    firstOpts,
			Questions:  qs,
			Kind:       agent.PermissionKindQuestion,
			RequestID:  pendingRequestKey(frameRpcID),
			ResponseCh: respCh,
		},
	})
}

// questionAnswerFor maps a single user reply (clicked label or
// typed text) onto the AskUserQuestionAnswer batch host
// matchesQuestions expects. A label that appears in a question's
// options is selected on that question; remaining questions get
// empty selected. A reply that matches no option becomes custom
// on the first question (empty selected — host rejects custom
// combined with selected on non-multi questions).
func questionAnswerFor(qs []questionPayload, resp string) (host.QuestionAnswer, error) {
	if len(qs) == 0 {
		return host.QuestionAnswer{}, fmt.Errorf("dsh: empty question batch")
	}
	picks, err := messages.DecodeQuestionPicks(resp)
	if err != nil {
		return host.QuestionAnswer{}, err
	}
	if picks == nil {
		picks = plainQuestionPicks(qs, resp)
	}
	return questionAnswerFromPicks(qs, picks)
}

func plainQuestionPicks(qs []questionPayload, resp string) []messages.QuestionPick {
	for _, q := range qs {
		for _, opt := range q.Options {
			if opt.Label == resp {
				return []messages.QuestionPick{{ID: q.ID, Selected: []string{resp}}}
			}
		}
	}
	return []messages.QuestionPick{{ID: qs[0].ID, Custom: resp}}
}

func questionAnswerFromPicks(qs []questionPayload, picks []messages.QuestionPick) (host.QuestionAnswer, error) {
	byID := make(map[string]messages.QuestionPick, len(picks))
	for _, p := range picks {
		byID[p.ID] = p
	}
	answers := make([]host.QuestionAnswerItem, len(qs))
	for i, q := range qs {
		if q.ID == "" {
			return host.QuestionAnswer{}, fmt.Errorf("dsh: question %d missing id", i)
		}
		item := host.QuestionAnswerItem{ID: q.ID, Selected: []string{}}
		if p, ok := byID[q.ID]; ok {
			switch {
			case q.Multi:
				// A multi-select question takes both the picked
				// options and the free text.
				if len(p.Selected) > 0 {
					item.Selected = append([]string(nil), p.Selected...)
				}
				item.Custom = p.Custom
			case p.Custom != "":
				item.Custom = p.Custom
			case len(p.Selected) > 0:
				item.Selected = append([]string(nil), p.Selected...)
			}
		}
		answers[i] = item
	}
	return host.QuestionAnswer{Answers: answers}, nil
}

// Dashboard / Feishu labels for a host waterfall approval. Host
// wire vocabulary is allowed-once | rejected; these are the
// user-facing buttons (matching dsh ApprovalPanel).
const (
	approvalAllowOnce = "Allow once"
	approvalReject    = "Reject"
)

// handleApprovalResolved and handleQuestionResolved were removed in
// the dsh 0.1.2-rc.1 bridge: the mux approval/resolved and
// question/resolved frames dsh used to emit are no longer sent on
// the wire. The audit pair (approval/asked + approval/decided
// session events) is split:
//   - approval/asked is an echo; dispatch.go::handleApprovalAsked
//     logs + drops (no AgentEvent — the runtime already saw
//     EventAgentPermission from the host waterfall path).
//   - approval/decided is the resolution; dispatch.go::
//     handleApprovalDecided emits EventAgentPermissionSettled so
//     the runtime can PATCH the still-live Feishu card.
// Host waterfall cancellation comes through host/cancel on the
// host stream and is dropped via dropPendingByRPCID directly from
// handleHostFrame (see host_waterfall.go).

// dropPendingByRPCID removes the pending channel under rpcID and
// drains "settled" into it (best-effort, non-blocking). Used by
// the host waterfall cancel path and any future host-driven
// audit-close that needs to clear a pending entry by the frame
// rpcId the server correlates the answer with.
func (d *driver) dropPendingByRPCID(rpcID string) bool {
	d.pendingMu.Lock()
	defer d.pendingMu.Unlock()
	return d.dropPendingLocked(rpcID, "settled")
}

func (d *driver) dropPendingLocked(rpcID, notify string) bool {
	entry, ok := d.pendingApprovals[rpcID]
	if !ok {
		return false
	}
	delete(d.pendingApprovals, rpcID)
	delete(d.pendingQuestions, rpcID)
	d.removeFromPendingOrderLocked(rpcID)
	if entry.ch != nil && notify != "" {
		select {
		case entry.ch <- notify:
		default:
		}
	}
	return true
}
