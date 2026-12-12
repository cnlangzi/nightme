// Server-initiated request handling for the codex app-server bridge.
//
// App-server pushes 4 kinds of requests that need a response on the
// same id:
//
//   - item/commandExecution/requestApproval → EventAgentPermission (Bash)
//   - item/fileChange/requestApproval       → EventAgentPermission (Patch)
//   - item/permissions/requestApproval      → EventAgentPermission (Permissions)
//   - item/tool/requestUserInput            → EventAgentPermission (AskUserQuestion, multi-question)
//   - item/tool/call                        → response with success:false (tool not available in MVP)
//
// All paths emit EventAgentPermission so the channel layer can render
// a single approval UI (claudecode's AskUserQuestion follows the
// same shape). SendPermission(resp string) on the Agent looks up the
// pending channel by requestId and writes resp to it; this file is
// the producer side.
//
// Concurrency: each server request spawns its own decision goroutine
// so a slow approval does not stall the read pump. The goroutine
// selects on (responseCh | ctx.Done | 5min timer) and writes the
// JSON-RPC response back on the same id.
package codex

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
)

// handleServerRequest dispatches by method. Unknown methods get a
// json-rpc "method not found" (-32601) response so the child is not
// left hanging.
func (s *session) handleServerRequest(method string, rawID, params json.RawMessage) {
	if pendingID(rawID) == "" {
		cLog("server request: missing id", "method", method)
		_ = s.rpc.respondErr(rawID, codeInvalidRequest, "missing request id")
		return
	}
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		s.handleApprovalRequest(method, rawID, params)
	case "item/permissions/requestApproval":
		s.handlePermissionsApproval(rawID, params)
	case "item/tool/requestUserInput":
		s.handleRequestUserInput(rawID, params)
	case "item/tool/call":
		s.handleDynamicToolCall(rawID, params)
	default:
		cLog("server request: unknown method", "method", method)
		_ = s.rpc.respondErr(rawID, codeMethodNotFound, "method not found")
	}
}

// handleApprovalRequest handles commandExecution / fileChange approval.
// Tool name and action are mapped from the wire params; the user sees
// options = ["accept", "decline"].
func (s *session) handleApprovalRequest(method string, rawID, params json.RawMessage) {
	var toolName, action string
	switch method {
	case "item/commandExecution/requestApproval":
		var p commandApprovalParams
		if err := json.Unmarshal(params, &p); err != nil {
			_ = s.rpc.respondErr(rawID, codeParseError, "bad params")
			return
		}
		toolName = "Bash"
		action = "Run command: " + p.Command
		if p.CWD != "" {
			action += "\n(in " + p.CWD + ")"
		}
	case "item/fileChange/requestApproval":
		var p fileChangeApprovalParams
		if err := json.Unmarshal(params, &p); err != nil {
			_ = s.rpc.respondErr(rawID, codeParseError, "bad params")
			return
		}
		toolName = "Patch"
		action = p.Reason
		if action == "" {
			action = "Apply patch"
		}
	}

	s.spawnApproval(rawID, toolName, action, []string{"accept", "decline"},
		agent.PermissionKindApproval,
		func(resp string) {
			decision := "decline"
			if resp == "accept" {
				decision = "accept"
			}
			_ = s.rpc.respond(rawID, map[string]any{"decision": decision})
		})
}

// handlePermissionsApproval handles the umbrella "permissions" gate.
// Same options as a regular approval.
func (s *session) handlePermissionsApproval(rawID, params json.RawMessage) {
	var p permissionsApprovalParams
	if err := json.Unmarshal(params, &p); err != nil {
		_ = s.rpc.respondErr(rawID, codeParseError, "bad params")
		return
	}
	action := p.Reason
	if action == "" {
		action = "Permissions required"
	}
	s.spawnApproval(rawID, "Permissions", action,
		[]string{"accept", "decline"},
		agent.PermissionKindApproval,
		func(resp string) {
			decision := "decline"
			if resp == "accept" {
				decision = "accept"
			}
			_ = s.rpc.respond(rawID, map[string]any{"decision": decision})
		})
}

// handleRequestUserInput forwards the multi-question gate to the
// channel layer as a single EventAgentPermission. The channel must
// understand the inline encoding:
//
//	Action = "<qid1>: <header1> — <question1> [option1 | option2 | ...]\n<qid2>: ..."
//	SendPermission("<qid1>:<labels-逗号分隔>|<qid2>:...")
//
// This keeps AgentPermissionRequest.ResponseCh a single string channel
// while still carrying the per-question answer back to the bridge.
//
// For multi-select questions, the labels are joined with "," in the
// option list display and split back by "," in the response parser.
func (s *session) handleRequestUserInput(rawID, params json.RawMessage) {
	var p requestUserInputParams
	if err := json.Unmarshal(params, &p); err != nil {
		_ = s.rpc.respondErr(rawID, codeParseError, "bad params")
		return
	}
	if len(p.Questions) == 0 {
		_ = s.rpc.respondErr(rawID, codeInvalidRequest, "no questions")
		return
	}

	var actionLines []string
	for _, q := range p.Questions {
		var opts []string
		for _, o := range q.Options {
			opts = append(opts, o.Label)
		}
		multiselect := ""
		if q.MultiSelect {
			multiselect = " (multi)"
		}
		line := fmt.Sprintf("%s%s: %s — %s [%s]",
			q.ID, multiselect, q.Header, q.Question, strings.Join(opts, " | "))
		actionLines = append(actionLines, line)
	}
	action := strings.Join(actionLines, "\n")

	s.spawnApproval(rawID, "AskUserQuestion", action,
		// Option strings exposed to the channel renderer. The channel
		// sends back a string in our internal "<qid>:labels|<qid>:labels"
		// format; we surface a generic "ok" so the renderer has a
		// single primary button.
		[]string{"ok"},
		agent.PermissionKindQuestion,
		func(resp string) {
			answers := parseRequestUserInputResponse(resp, p.Questions)
			_ = s.rpc.respond(rawID, requestUserInputResponseResult{Answers: answers})
		})
}

// handleDynamicToolCall returns a "tool not available" error to the
// child. Matches cc-connect's behaviour — dynamic tools are out of
// scope for the MVP.
func (s *session) handleDynamicToolCall(rawID, _ json.RawMessage) {
	cLog("item/tool/call: returning tool not available")
	_ = s.rpc.respond(rawID, map[string]any{
		"success": false,
		"contentItems": []map[string]any{
			{"type": "inputText", "text": "tool not available in nightme bridge"},
		},
	})
}

// pendingKeyPrefix namespaces the key this bridge answers one
// inbound request by.
const pendingKeyPrefix = "codex:"

// pendingID is the text of a server request id.
//
// The app-server uses numeric ids, so the raw id is kept as it
// arrived: a JSON string id decodes to its content, any other id
// keeps its literal text. Decoding a numeric id into a string would
// fail and leave every concurrent request on the same empty key.
func pendingID(rawID json.RawMessage) string {
	trimmed := bytes.TrimSpace(rawID)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	}
	return string(trimmed)
}

// pendingRequestKey is the key one server request is answered by.
func pendingRequestKey(rawID json.RawMessage) string {
	id := pendingID(rawID)
	if id == "" {
		return ""
	}
	return pendingKeyPrefix + id
}

// pendingApproval is one unanswered server request: the channel the
// answer arrives on plus the metadata the card carries.
type pendingApproval struct {
	ch chan string
	// rawID is the id the app-server expects the response on.
	rawID json.RawMessage
	// reply writes the JSON-RPC response for this request.
	reply func(resp string)
	// replyOnce guards the reply: exactly one response goes out
	// per request id, whichever path resolves it.
	replyOnce sync.Once
	meta      agent.PendingRequest
}

// spawnApproval is the shared plumbing for every approval request:
//
//   - register a pending channel keyed by the request id
//   - emit EventAgentPermission with Tool / Action / Options / ResponseCh
//   - spawn a decision goroutine that waits on (resp | ctx.Done | 5min timer)
//   - the decision goroutine calls reply() with the chosen response, then
//     unregisters the pending channel
//
// reply is called exactly once (the pending channel is buffer 1, and
// the goroutine unregisters on every path).
func (s *session) spawnApproval(
	rawID json.RawMessage,
	tool, action string,
	options []string,
	kind string,
	reply func(resp string),
) {
	id := pendingID(rawID)
	key := pendingRequestKey(rawID)
	ch := make(chan string, 1)
	entry := &pendingApproval{
		ch:    ch,
		rawID: rawID,
		reply: reply,
		meta: agent.PendingRequest{
			ID:     key,
			Kind:   kind,
			Tool:   tool,
			Action: action,
			Since:  time.Now(),
		},
	}
	s.pendingMu.Lock()
	s.pendingApprovals[id] = entry
	s.pendingOrder = append(s.pendingOrder, id)
	s.lastPendingID = id
	queueLen := len(s.pendingOrder)
	s.pendingMu.Unlock()
	slog.Default().Info("codex: permission queued",
		slog.String("request_id", key),
		slog.Int("queue_len", queueLen),
		slog.String("kind", kind))

	s.deliver(agent.AgentEvent{
		Kind: agent.EventAgentPermission,
		Permission: &agent.AgentPermissionRequest{
			Tool:       tool,
			Action:     action,
			Options:    options,
			RequestID:  key,
			ResponseCh: ch,
		},
	})

	// The timeout is read here, not inside the goroutine: the var is
	// swapped by the tests, and a goroutine that outlives the test
	// would read it concurrently.
	timeout := permissionTimeout
	go func() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		var resp string
		select {
		case resp = <-ch:
		case <-s.ctx.Done():
			resp = "decline"
		case <-timer.C:
			resp = "decline"
			slog.Default().Info("codex: approval timed out, defaulting to decline",
				slog.String("tool", tool),
				slog.String("request_id", key))
		}

		s.pendingMu.Lock()
		s.removePendingLocked(id)
		s.pendingMu.Unlock()

		entry.replyOnce.Do(func() { entry.reply(resp) })
	}()
}

// removePendingLocked unregisters one pending request and keeps
// lastPendingID pointing at the newest request that is still
// pending. Caller MUST hold s.pendingMu.
func (s *session) removePendingLocked(id string) {
	delete(s.pendingApprovals, id)
	for i, e := range s.pendingOrder {
		if e == id {
			s.pendingOrder = append(s.pendingOrder[:i], s.pendingOrder[i+1:]...)
			break
		}
	}
	if s.lastPendingID != id {
		return
	}
	s.lastPendingID = ""
	if n := len(s.pendingOrder); n > 0 {
		s.lastPendingID = s.pendingOrder[n-1]
	}
}

// pendingByKey returns the pending request a card names.
func (s *session) pendingByKey(requestID string) (string, *pendingApproval, bool) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	for _, id := range s.pendingOrder {
		entry, ok := s.pendingApprovals[id]
		if !ok {
			continue
		}
		if entry.meta.ID == requestID {
			return id, entry, true
		}
	}
	return "", nil, false
}

// SendPermissionFor answers the one pending request the card was
// raised for and leaves every other entry in place.
func (s *session) SendPermissionFor(requestID, answer string) error {
	if answer == "" {
		answer = "decline"
	}
	id, entry, ok := s.pendingByKey(requestID)
	if !ok {
		s.pendingMu.Lock()
		queueLen := len(s.pendingOrder)
		s.pendingMu.Unlock()
		slog.Default().Warn("codex: no pending request for id",
			slog.String("request_id", requestID),
			slog.Int("queue_len", queueLen))
		return agent.ErrNoPendingRequest
	}
	s.pendingMu.Lock()
	s.removePendingLocked(id)
	queueLen := len(s.pendingOrder)
	s.pendingMu.Unlock()
	slog.Default().Info("codex: permission answered",
		slog.String("request_id", requestID),
		slog.Int("queue_len", queueLen),
		slog.String("by", "id"))

	select {
	case entry.ch <- answer:
	default:
	}
	return nil
}

// PendingRequests returns the unanswered requests, oldest first.
func (s *session) PendingRequests() []agent.PendingRequest {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	out := make([]agent.PendingRequest, 0, len(s.pendingOrder))
	for _, id := range s.pendingOrder {
		if entry, ok := s.pendingApprovals[id]; ok {
			out = append(out, entry.meta)
		}
	}
	return out
}

// clearPending resolves every pending request and unregisters it.
//
// An approval is declined — the app-server needs a response on every
// id it asked for. A question gets a JSON-RPC error instead: a
// decline would answer it with the first option of every question,
// which is the user's decision to make, not the bridge's.
func (s *session) clearPending(reason string) {
	s.pendingMu.Lock()
	entries := make([]*pendingApproval, 0, len(s.pendingOrder))
	keys := make([]string, 0, len(s.pendingOrder))
	for _, id := range s.pendingOrder {
		entry, ok := s.pendingApprovals[id]
		if !ok {
			continue
		}
		entries = append(entries, entry)
		keys = append(keys, entry.meta.ID)
	}
	s.pendingApprovals = map[string]*pendingApproval{}
	s.pendingOrder = nil
	s.lastPendingID = ""
	s.pendingMu.Unlock()

	if len(entries) == 0 {
		return
	}
	slog.Default().Warn("codex: dropped pending requests",
		slog.String("reason", reason),
		slog.Int("queue_len", len(entries)),
		slog.Any("request_ids", keys))

	for _, entry := range entries {
		if entry.meta.Kind == agent.PermissionKindQuestion {
			entry.replyOnce.Do(func() {
				_ = s.rpc.respondErr(entry.rawID, codeInvalidRequest, "request cancelled")
			})
			// Wake the waiting goroutine: its reply is already
			// spent, so it must not answer a second time.
			select {
			case entry.ch <- "decline":
			default:
			}
			continue
		}
		select {
		case entry.ch <- "decline":
		default:
		}
	}
}

// ─── request_user_input helpers ───

// parseRequestUserInputResponse decodes the channel-supplied string
// back into the structured answers map. Encoding:
//
//	"<qid1>:<label>[,<label>...]|<qid2>:<label>[,<label>...]"
//
// Single-select questions: <label>. Multi-select: <label1>,<label2>,...
// Unparseable answers default to the first option for the question so
// we never produce a malformed response to the child.
func parseRequestUserInputResponse(raw string, questions []appServerRequestUserInputQuestion) map[string]requestUserInputAnswer {
	out := make(map[string]requestUserInputAnswer, len(questions))
	if raw == "" {
		return fallbackAnswers(questions)
	}
	parts := strings.Split(raw, "|")
	for _, part := range parts {
		idx := strings.IndexByte(part, ':')
		if idx <= 0 {
			continue
		}
		qid := part[:idx]
		body := part[idx+1:]
		var labels []string
		for _, l := range strings.Split(body, ",") {
			l = strings.TrimSpace(l)
			if l != "" {
				labels = append(labels, l)
			}
		}
		if len(labels) == 0 {
			continue
		}
		out[qid] = requestUserInputAnswer{Answers: labels}
	}
	// Fill in any missing qid with the first option as a safety net.
	for _, q := range questions {
		if _, ok := out[q.ID]; !ok {
			if len(q.Options) > 0 {
				out[q.ID] = requestUserInputAnswer{Answers: []string{q.Options[0].Label}}
			} else {
				out[q.ID] = requestUserInputAnswer{Answers: []string{}}
			}
		}
	}
	return out
}

func fallbackAnswers(questions []appServerRequestUserInputQuestion) map[string]requestUserInputAnswer {
	out := make(map[string]requestUserInputAnswer, len(questions))
	for _, q := range questions {
		if len(q.Options) > 0 {
			out[q.ID] = requestUserInputAnswer{Answers: []string{q.Options[0].Label}}
		} else {
			out[q.ID] = requestUserInputAnswer{Answers: []string{}}
		}
	}
	return out
}

// ─── expose translator field & handleServerRequest on session ───

// errPermissionsReply is a sentinel returned when SendPermission is
// called with no pending approval. The runtime surfaces it as a
// "you didn't have a pending approval" error, not a panic.
var errPermissionsReply = errors.New("codex: no pending approval")
