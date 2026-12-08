package claudecode

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/cnlangzi/nightme/internal/agent"
)

// streamState holds per-session scratch state that needs to
// survive across translate() calls. The toolUseArgs map is
// the only field for now — see F-34 review P0-2.
//
// Per Claude Code's stream-json protocol, tool_use blocks live
// in assistant-role messages and tool_result blocks live in
// user-role messages, correlated by tool_use_id. The args map
// MUST be session-scoped (not per-message), so a tool_result in
// user-message N can look up the args recorded when its matching
// tool_use was seen in assistant-message N-1.
//
// streamState is owned by pumpStream (one per session) and
// passed by pointer into each translate() call; translate MUST
// NOT mutate it other than through the documented hooks
// (assistant branch → record args; user branch → read args;
// result branch → clear the turn flag).
type streamState struct {
	toolUseArgs map[string]string

	// turnActive is the bridge's "the CLI is working on a user turn"
	// flag. The driver raises it when it writes a user message;
	// translate clears it when the turn's result arrives. The stderr
	// drain reads it to tell a turn failure apart from a line the
	// CLI printed outside a turn. nil when the caller does not track
	// turns.
	turnActive *atomic.Bool

	// pendingTools is keyed by tool_use_id and records the most
	// recent pending tool call we observed. We keep the full
	// pendingTool (name + raw input JSON) rather than only the
	// input string so that:
	//   (a) the F-34 P0-2 type-aware summary still gets the
	//       args (replacing the prior toolUseArgs map);
	//   (b) the F-38 task tool parser can re-parse the input
	//       after the matching tool_result lands, without
	//       duplicating assistant/user branches.
	//
	// Entries are removed in the user/tool_result branch once
	// the corresponding result has been processed. Bridges MUST
	// NOT keep entries around between turns.
	pendingTools map[string]pendingTool

	// tasks is the provider-session-normalised task list. It is
	// owned by the claudecode bridge (see task.go) and used to
	// emit full AgentTaskListEvent snapshots on EventAgentTaskCreate /
	// EventAgentTaskUpdate. Map key is the provider-assigned task ID.
	tasks     map[string]agent.AgentTaskItem
	taskOrder []string

	// bgTasks is the session's table of the tasks the CLI reported
	// (see bgtask.go). It maps a task id to the task's description
	// so the notice that a task finished can name it.
	bgTasks *bgTaskTable

	// onControlResponse resolves a control_response frame against
	// the bridge's pending-probe map. nil when the caller has no
	// probe path (the fixture-driven tests); the frame is then
	// dropped.
	//
	// The answer is not published as an event: the probe does not
	// wait for the event pipeline to deliver anything.
	onControlResponse func(streamEvent)

	// apiErr is the upstream failure the current turn reported.
	// The CLI puts the HTTP status on the assistant frame of the
	// turn that hit the failure; the result frame that closes the
	// turn may carry no status of its own.
	apiErr *agent.APIError
}

// streamOption customizes the per-session state pumpStream builds.
type streamOption func(*streamState)

// withControlResponder installs the callback that resolves
// control_response frames against the bridge's pending-probe map.
func withControlResponder(fn func(streamEvent)) streamOption {
	return func(state *streamState) { state.onControlResponse = fn }
}

// pendingTool records a tool_use block that has not yet been
// matched with its tool_result. The Name + Input are needed both
// for the generic tool summary (OutToolEnd.Args) and for the
// F-38 task tool parser.
type pendingTool struct {
	Name  string
	Input json.RawMessage
}

// resetTasksForNewTurn clears the bridge's task state so a new
// turn (or resumed session) starts with an empty list. PumpStream
// already creates a fresh streamState per session, but the
// system/init event handler also calls this defensively so
// resumed Claude sessions — where pumpStream may reuse state
// across resumes — begin clean. Lives in stream.go to keep
// all task-map mutation in one place; the body is small enough
// to inline without a separate file hop.
func resetTasksForNewTurn(state *streamState) {
	if state == nil {
		return
	}
	state.tasks = make(map[string]agent.AgentTaskItem)
	state.taskOrder = nil
	state.apiErr = nil
}

// streamEvent is the on-the-wire JSON shape emitted by Claude Code in
// --output-format stream-json mode. Only the fields we consume are
// modeled; unknown fields are ignored by the decoder (json.Unmarshal is
// permissive by default for extra keys).
//
// Schema source: experimentally verified against Claude Code 2.1.220
// (npm/native install) and cross-referenced with cc-connect's
// internal/agent/claudecode/session.go. The schema is not officially
// documented by Anthropic; we treat unknown fields as forward-compatible.
type streamEvent struct {
	Type      string        `json:"type"`
	Subtype   string        `json:"subtype,omitempty"`
	Message   *assistantMsg `json:"message,omitempty"`
	SessionID string        `json:"session_id,omitempty"`

	// model appears at the top level on system/init and result events
	// (assistant.message.model is the same field on assistant events).
	// extractModel probes both spots; the top-level field is the
	// authoritative source for init events.
	Model string `json:"model,omitempty"`

	// result fields
	Result     string `json:"result,omitempty"`
	DurationMs int64  `json:"duration_ms,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`

	// Origin tags the turn a result frame belongs to. The CLI opens
	// a turn for every background task that finished and marks that
	// turn's result with kind "task-notification".
	Origin *resultOrigin `json:"origin,omitempty"`

	// task frames (system): the CLI's report of the work it
	// delegates. task_started opens a task, task_notification closes
	// it. TaskID names the task across the two frames.
	TaskID         string `json:"task_id,omitempty"`
	IsBackgrounded bool   `json:"is_backgrounded,omitempty"`
	Status         string `json:"status,omitempty"`
	Description    string `json:"description,omitempty"`

	// Summary is the CLI's one-line report of what the task did. It
	// arrives with the task's completion frame.
	Summary string `json:"summary,omitempty"`

	// conversation_reset only — the id assigned to the freshly
	// cleared transcript. Diagnostic; the authoritative SessionID
	// arrives in the immediately-following system/init.
	NewConversationID string `json:"new_conversation_id,omitempty"`

	// result.usage / result.modelUsage — kept as RawMessage so the
	// decoder is permissive (extra keys / unexpected shapes are dropped
	// silently). decodeUsage / decodeCostUSD shape them into
	// agent.UsageInfo when translate() emits EventUsage.
	Usage      json.RawMessage `json:"usage,omitempty"`
	ModelUsage json.RawMessage `json:"modelUsage,omitempty"`

	// control_response only — the answer to a control_request the
	// bridge sent. The request_id inside it names the probe the
	// answer belongs to.
	Response *controlResponse `json:"response,omitempty"`

	// apiErrorFields is the upstream failure the frame reports. The
	// result frame carries the status; the assistant frame of the
	// same turn may have carried it earlier.
	apiErrorFields
}

// apiErrorFields is the upstream failure a frame reports.
//
// Claude Code reports an API failure with its HTTP status. The
// stream-json wire spells the fields in snake_case and the transcript
// the CLI writes to disk spells them in camelCase, so both spellings
// are read.
type apiErrorFields struct {
	APIErrorStatusSnake *int   `json:"api_error_status,omitempty"`
	APIErrorStatusCamel *int   `json:"apiErrorStatus,omitempty"`
	IsAPIMessageSnake   *bool  `json:"is_api_error_message,omitempty"`
	IsAPIMessageCamel   *bool  `json:"isApiErrorMessage,omitempty"`
	APIErrorSnake       string `json:"api_error,omitempty"`
	APIErrorCamel       string `json:"apiError,omitempty"`
	ErrorDetailsSnake   string `json:"error_details,omitempty"`
	ErrorDetailsCamel   string `json:"errorDetails,omitempty"`
}

// status returns the HTTP status the frame reported, or zero when it
// reported none.
func (f apiErrorFields) status() int {
	if f.APIErrorStatusSnake != nil {
		return *f.APIErrorStatusSnake
	}
	if f.APIErrorStatusCamel != nil {
		return *f.APIErrorStatusCamel
	}
	return 0
}

// isAPIMessage reports whether the frame says it carries an API
// error.
func (f apiErrorFields) isAPIMessage() bool {
	if f.IsAPIMessageSnake != nil {
		return *f.IsAPIMessageSnake
	}
	if f.IsAPIMessageCamel != nil {
		return *f.IsAPIMessageCamel
	}
	return false
}

// code returns the CLI's own code for the failure.
func (f apiErrorFields) code() string {
	if f.APIErrorSnake != "" {
		return f.APIErrorSnake
	}
	return f.APIErrorCamel
}

// details returns the upstream's own words about the failure.
func (f apiErrorFields) details() string {
	if f.ErrorDetailsSnake != "" {
		return f.ErrorDetailsSnake
	}
	return f.ErrorDetailsCamel
}

// apiError renders the failure the fields report, or nil when they
// report none.
func (f apiErrorFields) apiError() *agent.APIError {
	if f.status() == 0 && !f.isAPIMessage() {
		return nil
	}
	return &agent.APIError{
		Status:  f.status(),
		Code:    f.code(),
		Message: f.details(),
	}
}

// richerAPIError picks the failure that says more.
//
// The CLI reports the API failure either on the frame or inside the
// message it carries, and the two do not always carry the same
// fields: one may name the status while the other only says that
// there was an error.
func richerAPIError(a, b *agent.APIError) *agent.APIError {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case a.Status != 0:
		return a
	}
	return b
}

// apiErrorOf builds the error an error result frame reports.
//
// The frame carries the upstream's own status when the CLI knew it;
// the assistant frame of the same turn may have carried it earlier,
// so the remembered one is the fallback. The CLI's own words are the
// message when it sent no details of its own, and its own code — the
// result's subtype — is the code when it named no other.
//
// The remembered failure belongs to the turn that reported it: it is
// consumed here, so the next turn does not inherit it.
func apiErrorOf(ev streamEvent, state *streamState) error {
	status := ev.apiErrorFields.status()
	code := ev.apiErrorFields.code()
	details := ev.apiErrorFields.details()
	if state != nil && state.apiErr != nil {
		if status == 0 {
			status = state.apiErr.Status
		}
		if code == "" {
			code = state.apiErr.Code
		}
		if details == "" {
			details = state.apiErr.Message
		}
		state.apiErr = nil
	}
	if code == "" {
		code = ev.Subtype
	}
	if details == "" {
		details = ev.Result
	}
	if status == 0 && code == "" && details == "" {
		return fmt.Errorf("claudecode: the turn failed")
	}
	return &agent.APIError{Status: status, Code: code, Message: details}
}

// controlResponse is the payload of a control_response frame.
//
// The CLI echoes the request_id of the control_request it answers,
// but only when the id sat at the top level of the request —
// nested inside "request" the answer carries no id at all.
type controlResponse struct {
	Subtype   string          `json:"subtype,omitempty"`
	RequestID string          `json:"request_id,omitempty"`
	Error     string          `json:"error,omitempty"`
	Result    json.RawMessage `json:"response,omitempty"`
}

type assistantMsg struct {
	ID      string         `json:"id,omitempty"`
	Role    string         `json:"role,omitempty"`
	Model   string         `json:"model,omitempty"`
	Content []contentBlock `json:"content,omitempty"`

	// apiErrorFields is the upstream failure the assistant message
	// carries. The CLI reports an API failure on the assistant frame
	// of the turn that hit it.
	apiErrorFields
}

// resultOrigin is the origin tag of a result frame. The CLI opens a
// turn for every background task that finished and marks that turn's
// result with kind "task-notification".
type resultOrigin struct {
	Kind string `json:"kind,omitempty"`
}

// notificationOriginKind is the origin kind of the turn the CLI opens
// for a background task that finished.
const notificationOriginKind = "task-notification"

// isNotificationTurn reports whether a result frame belongs to the
// turn the CLI opened for a finished background task — a turn of its
// own, not the user's.
func isNotificationTurn(origin *resultOrigin) bool {
	return origin != nil && origin.Kind == notificationOriginKind
}

// syntheticModel is the model name Claude Code stamps on messages it
// fabricates locally rather than receiving from the API (empty-turn
// placeholders, interrupt notices, API-error surfaces).
const syntheticModel = "<synthetic>"

// noContentPlaceholder is the text Claude Code substitutes for an
// assistant turn that produced no output at all. Local slash commands
// executed over stream-json stdin always land here: the command runs,
// no assistant text is generated, and the CLI still emits one
// assistant message so the transcript stays well-formed.
const noContentPlaceholder = "(no content)"

// isSyntheticNoContent reports whether a text block is Claude Code's
// zero-information placeholder for an empty assistant turn. Both the
// synthetic model marker AND the literal placeholder text are required
// so a real model answering "(no content)" is never swallowed.
//
// Matching is strict (==, no TrimSpace). The contract is: only the
// byte sequence the CLI emits is dropped; whitespace-padded variants
// like " (no content)" or "(no content)\n" flow through to the
// channel — they are vanishingly rare and "be lenient" is the wrong
// failure mode (silent data loss is worse than a stray character).
//
// This is the /new path: AgentSession.New → driver.New writes
// `{"type":"user","message":{"role":"user","content":"/clear"}}` to
// the CLI's stdin, and the CLI answers with conversation_reset +
// system/init + a synthetic "(no content)" assistant message +
// result{result:""}. Only the assistant message has user-visible
// content, and it says nothing — dropping it here keeps /new to a
// single receipt card.
func isSyntheticNoContent(model, text string) bool {
	return model == syntheticModel && text == noContentPlaceholder
}

// contentBlock is the union shape for assistant message content. The
// Type field discriminates; only fields relevant to that type are set.
type contentBlock struct {
	Type string `json:"type"`

	// text / thinking
	Text     string `json:"text,omitempty"`
	Thinking string `json:"thinking,omitempty"`

	// tool_use
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`

	// tool_result (in user-role message)
	ToolUseID string `json:"tool_use_id,omitempty"`
	// Content is the tool's result payload. In Claude Code's
	// stream-json schema this can be a plain JSON string OR a
	// nested array of content blocks (multi-modal). We accept it
	// as RawMessage and stringify at emit time so the renderer
	// can surface a single-line summary in the rolling log.
	Content json.RawMessage `json:"content,omitempty"`
	IsError bool            `json:"is_error,omitempty"`
}

// maxStreamLineBytes caps a single stream-json line the bridge reads
// from the CLI's stdout. Without --include-partial-messages every
// assistant message — tool_result payloads included — arrives as one
// whole JSON line, so a long task routinely exceeds any small cap;
// bufio.Scanner cannot resynchronise after a token-too-long error and
// the rest of the turn is lost. The scanner buffer grows on demand, so
// the cap is a memory ceiling, not an allocation.
const maxStreamLineBytes = 32 * 1024 * 1024

// pumpStream reads one JSON event per line from r and translates each
// into an agent.AgentEvent on events. It returns when r returns io.EOF
// or a permanent read error; a read error is returned to the caller so
// the driver can tear the child down instead of leaving a CLI that
// blocks forever on a stdout pipe nobody reads.
//
// Malformed lines are logged and skipped (do NOT abort the session —
// Claude Code may emit non-JSON noise during startup banner / hooks).
//
// On normal EOF, a final EventAgentDone is emitted with the captured exit
// code (-1 if not yet observed). The events channel is then closed.
//
// Permissions (AskUserQuestion) are routed through askHandler if non-nil;
// otherwise they fall through to EventAgentPermission with a default set of
// options. See ask.go for the dual-path (tool_use + text fallback)
// detection logic.
//
// armPendingAskFn is the (b) text-fallback path's bridge back to the
// driver: it allocates the response channel, records the in-flight
// pendingAsk with TextFallback=true, and starts an interceptor that
// rewrites the emitted EventAgentPermission's ResponseCh. The (a)
// tool_use path uses askHandler for the same wiring with
// TextFallback=false. See claudecode.go::armPendingAsk and docs/bridge/claude.md §5.5.
//
// agentName + workspace are stamped onto the EventAgentReady payload by
// translate (so channel-layer receipts can render the "Agent ·
// name | cwd · path" foot note). They are immutable for the
// session's lifetime and don't need a mutex.
//
// turnActive is the driver's "the CLI is working on a user turn" flag.
// translate clears it when the turn's result arrives, so the stderr
// drain can tell a turn failure apart from a line the CLI printed
// outside a turn. nil disables the tracking.
//
// opts carry the session-scoped hooks the driver installs — today
// the control_response resolver that answers the liveness probe.
func pumpStream(
	r io.Reader,
	events chan<- agent.AgentEvent,
	askHandler askHandlerFunc,
	armPendingAskFn armPendingAskFn,
	turnActive *atomic.Bool,
	agentName, workspace, branch string,
	logger *slog.Logger,
	opts ...streamOption,
) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxStreamLineBytes)

	// streamState holds per-session scratch state that needs to
	// survive across translate() calls. The toolUseArgs map is
	// the only field for now — see F-34 review P0-2.
	//
	// Per Claude Code's stream-json protocol, tool_use blocks
	// live in assistant-role messages and tool_result blocks live
	// in user-role messages, correlated by tool_use_id. The args
	// map MUST be session-scoped, not per-message, so a tool_result
	// in user-message N can look up the args recorded when its
	// matching tool_use was seen in assistant-message N-1.
	state := &streamState{
		toolUseArgs:  make(map[string]string),
		pendingTools: make(map[string]pendingTool),
		tasks:        make(map[string]agent.AgentTaskItem),
		turnActive:   turnActive,
		// The task table names a task in the notice that reports it
		// finished.
		bgTasks: newBgTaskTable(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(state)
		}
	}

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var ev streamEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			if logger != nil {
				logger.Warn("claudecode: invalid json event",
					"err", err,
					"line", truncateForLog(string(line), 200))
			}
			continue
		}

		translate(ev, state, events, askHandler, armPendingAskFn, agentName, workspace, branch, logger)
	}

	if err := scanner.Err(); err != nil {
		if logger != nil {
			logger.Warn("claudecode: stream read error", "err", err)
		}
		events <- agent.AgentEvent{
			Kind: agent.EventAgentError,
			Err:  fmt.Errorf("claudecode stream: %w", err),
		}
		return err
	}
	return nil
}

// translate converts one streamEvent into AgentEvent(s) on events.
// Returns nothing — events that don't map to AgentEvent (e.g. unknown
// type) are silently dropped (logged at debug).
//
// agentName + workspace are stamped onto the EventAgentReady payload so
// channel-layer receipts can render the "Agent · name | cwd · path"
// foot note. Both are immutable for the session's lifetime.
func translate(ev streamEvent, state *streamState, events chan<- agent.AgentEvent, askHandler askHandlerFunc, armPendingAskFn armPendingAskFn, agentName, workspace, branch string, logger *slog.Logger) {
	switch ev.Type {
	case "system":
		// system/init is informational; we surface it via EventAgentReady
		// so the channel can echo a "session <id> · model <name>"
		// header AND have access to SessionID for /resume. Other
		// subtypes (e.g. status, hook_progress) are ignored.
		if ev.Subtype == "init" {
			// A conversation boundary: whatever turn the CLI was
			// working on is over. The flag is raised when the
			// bridge writes a user message and dropped when the
			// turn's result arrives — the init frame bounds it
			// for the turns that end without a result.
			if state.turnActive != nil {
				state.turnActive.Store(false)
			}
			// F-38: a fresh Claude session means a fresh task
			// list. Clear any prior tasks so the next TaskCreate
			// emits a clean snapshot rather than a stale union.
			// pumpStream spawns a new streamState per session
			// (cold path), so this is also a belt-and-braces guard
			// for the resume path where streamState is reused.
			resetTasksForNewTurn(state)
			events <- agent.AgentEvent{
				Kind:      agent.EventAgentReady,
				SessionID: ev.SessionID,
				Model:     extractModel(ev),
				AgentName: agentName,
				Workspace: workspace,
				Branch:    branch,
			}
		}

		// The CLI's report of the work it delegates. A task that
		// starts and a task that finishes are each one ordinary
		// notice in the chat — they say nothing about the turn in
		// flight, so they end nothing.
		switch ev.Subtype {
		case "task_started":
			if notice, ok := state.bgTaskStarted(ev); ok {
				emitNotice(events, notice)
			}
		case "task_notification":
			if notice, ok := state.bgTaskFinished(ev); ok {
				emitNotice(events, notice)
			}
		}

	case "assistant":
		if ev.Message == nil {
			return
		}
		// The CLI reports an upstream failure on the assistant frame
		// of the turn that hit it. The status is kept for the result
		// frame that closes the turn.
		if apiErr := richerAPIError(ev.Message.apiErrorFields.apiError(), ev.apiErrorFields.apiError()); apiErr != nil {
			state.apiErr = apiErr
		}
		for _, block := range ev.Message.Content {
			switch block.Type {
			case "text":
				if block.Text == "" {
					continue
				}
				// Claude Code renders an assistant turn that produced
				// no text as a SYNTHETIC message whose single text
				// block is the literal placeholder "(no content)"
				// (model: "<synthetic>", usage all-zero). The most
				// common producer is a local slash command executed
				// over stream-json stdin — i.e. exactly what
				// driver.New writes for /new ("/clear"). Forwarding
				// it posts a content-free bubble to the chat right
				// after the /new receipt card.
				//
				// Gated on model == "<synthetic>" so a real model
				// that legitimately answers "(no content)" still
				// reaches the user. Other synthetic messages
				// (interrupt notices, API errors) carry real text
				// and are deliberately NOT filtered here.
				if isSyntheticNoContent(ev.Message.Model, block.Text) {
					continue
				}
				// TEXT-FALLBACK (F-24 §5.3 / docs §5.5): when
				// AskUserQuestion isn't exposed as a tool_use,
				// Claude Code falls back to rendering a markdown
				// question with "please pick one". Detect that
				// pattern and emit EventAgentPermission instead of
				// EventAgentText so the channel renders a proper
				// interactive card.
				//
				// armPendingAskFn arms pendingAsk with
				// TextFallback=true so the eventual SendPermission
				// reply is written as a user-role text message
				// (claudecode.go::writeUserText) rather than a
				// tool_result — there is no tool_use_id to bind to
				// on this path.
				if q := detectAskInText(block.Text); q != nil && armPendingAskFn != nil {
					armedEvents, done := armPendingAskFn("", q.MultiSelect, true)
					emitAskFromText(*q, armedEvents, logger)
					close(armedEvents)
					<-done
				} else {
					events <- agent.AgentEvent{
						Kind: agent.EventAgentText,
						Text: block.Text,
					}
				}

			case "thinking":
				// Thinking blocks surface as EventAgentThinking
				// so the gateway routes them to OutThinking
				// directly — no string-prefix sniffing. Empty
				// blocks (Claude Code can emit a zero-length
				// thinking delta) are skipped.
				if strings.TrimSpace(block.Thinking) == "" {
					continue
				}
				events <- agent.AgentEvent{
					Kind: agent.EventAgentThinking,
					Text: block.Thinking,
				}

			case "tool_use":
				// F-34 review P0-2: tool_use blocks live in
				// assistant-role messages; their matching
				// tool_result blocks arrive later in user-role
				// messages. Record the raw input JSON here so
				// the user-role handler can stamp it onto
				// EventAgentToolEnd.Args for the type-aware summary
				// (and so the F-38 task tool parser can re-parse
				// the input after the result lands).
				if state != nil {
					inputCopy := make([]byte, len(block.Input))
					copy(inputCopy, block.Input)
					state.toolUseArgs[block.ID] = string(block.Input)
					state.pendingTools[block.ID] = pendingTool{
						Name:  block.Name,
						Input: inputCopy,
					}
				}
				handleToolUse(block, state, events, askHandler, logger)

			default:
				if logger != nil {
					logger.Debug("claudecode: unknown assistant block type",
						"type", block.Type)
				}
			}
		}

	case "user":
		// user-role messages in stream-json carry two shapes:
		//
		//   (a) tool_result blocks — echoed back so the model sees
		//       its own tool calls. Surface as EventAgentToolEnd with the
		//       tool_use_id stored on the ID field so start/end can
		//       be correlated.
		//
		//   (b) plain text blocks — only emitted when Claude Code is
		//       started with --replay-user-messages, OR by a
		//       third-party bridge that mimics the same shape. Each
		//       becomes an EventAgentText with a "[你] " prefix so the
		//       channel can render the user's own input distinctly
		//       from the assistant's replies.
		//
		//       DefaultArgs no longer passes --replay-user-messages
		//       to Claude Code (F-25 v1.1 rolling-log fix), so this
		//       branch is currently unreachable for the upstream
		//       Claude Code. We keep the parser for defensive
		//       compatibility with legacy sessions / future protocol
		//       revisions.
		if ev.Message == nil {
			return
		}
		for _, block := range ev.Message.Content {
			switch block.Type {
			case "tool_use":
				handleToolUse(block, state, events, askHandler, logger)
			case "tool_result":
				// F-38: route the result through the task tool
				// parser first. A successful task operation emits
				// EventAgentTaskCreate / EventAgentTaskUpdate and suppresses
				// the generic ToolEnd. A failure, unknown shape,
				// or non-task tool falls through to the existing
				// generic ToolEnd emission.
				if handled, taskEv := applyTaskToolResult(state, block, logger); handled {
					if taskEv != nil {
						events <- *taskEv
					}
					continue
				}

				// F-34 review P0-2: look up the raw input
				// JSON that the assistant-role message recorded
				// when the matching tool_use block was seen.
				// Without this correlation the Feishu adapter
				// has no way to render "Read /a/b.go" — only
				// "Read" with empty args.
				var args string
				if state != nil {
					args = state.toolUseArgs[block.ToolUseID]
				}
				events <- agent.AgentEvent{
					Kind: agent.EventAgentToolEnd,
					ToolEnd: &agent.AgentToolEndEvent{
						ID:     block.ToolUseID,
						Name:   block.Name,
						Args:   args,
						Output: stringifyToolResult(block.Content),
					},
				}
			case "text":
				if block.Text == "" {
					continue
				}
				events <- agent.AgentEvent{
					Kind: agent.EventAgentText,
					Text: "[你] " + block.Text,
				}
			}
		}

	case "result":
		// A result frame the CLI opened for a background task that
		// finished belongs to that task, not to the user's turn.
		// The frame is dropped whole — no result card, no turn end —
		// so the background line never meets the main turn. The
		// main turn's own result frame ends the turn as it always
		// did; the bridge withholds nothing.
		if isNotificationTurn(ev.Origin) {
			return
		}
		// A result event has three sub-shapes — handled in order:
		//
		//   1. subtype "compact" / "compaction" — MID-TURN context
		//      compaction. NOT a turn end: subsequent assistant /
		//      tool events continue the same turn. Emit
		//      EventAgentCompaction and return without EventAgentDone.
		//
		//   2. final assistant reply + token usage — text lives in
		//      ev.Result; usage lives in ev.Usage / ev.ModelUsage.
		//      Both are co-located on the same wire event, so we
		//      emit ONE EventAgentResult with Result.Usage attached. The
		//      runtime accumulates Usage on the same dispatch,
		//      before stamping StatusBar — no separate
		//      EventUsage kind and no buffer needed. We emit even
		//      when Result is empty AND IsError=true so the header
		//      can flip to an error state.
		//
		//   3. terminal — EventAgentDone{ExitCode: 0}. ExitCode stays
		//      zero on the wire; IsError travels on the
		//      EventAgentResult payload instead.
		if ev.Subtype == "compact" || ev.Subtype == "compaction" {
			// F-49 compaction tracking removed: bridges no longer emit a
			// dedicated event for context compaction. Runtime is a
			// pure pass-through; the per-cycle counter / footer 🗜 N
			// rendering was dropped across the runtime.
			return
		}
		// The turn is over: the CLI sends nothing more for it.
		// Clearing the flag keeps a fatal line the CLI prints after
		// the turn from ending a turn that already closed.
		if state.turnActive != nil {
			state.turnActive.Store(false)
		}
		// Decode usage once and share the *UsageInfo pointer
		// across EventAgentResult (when text/error makes one) and
		// EventAgentDone. Both events are derived from the same wire
		// envelope so identical pointers reflect that fact and we
		// avoid a redundant JSON round-trip per turn.
		//
		// F-52: Usage rides on AgentDoneEvent so the runtime can read
		// it uniformly from the universal prompt-end signal
		// regardless of whether the bridge emitted a result-
		// bearing EventAgentResult. For one-shot bridges (Claude Code)
		// EventAgentDone here marks process exit; for long-lived
		// bridges it marks turn end.
		usage := decodeUsage(ev.Usage, ev.ModelUsage)
		if ev.Result != "" || ev.IsError {
			// Text dup fix: assistant text blocks already streamed
			// the reply as EventAgentText; result.result would be
			// a verbatim duplicate. Clear Text on the success path
			// and keep it on the error path — error turns carry a
			// result.result that never went through an assistant
			// block (e.g. error_max_turns description).
			result := &agent.AgentResultEvent{
				DurationMs: ev.DurationMs,
				Subtype:    ev.Subtype,
			}
			if ev.IsError {
				result.Text = ev.Result
			}
			// Attach usage from the same wire event. The previous
			// design emitted a separate EventUsage here; runtime
			// buffering was needed to re-stamp the OutResult footer.
			// Co-locating the usage on AgentResultEvent removes that
			// path entirely (calc-then-reply invariant now holds by
			// construction — usage IS on the result event).
			result.Usage = usage
			evResult := agent.AgentEvent{
				Kind:   agent.EventAgentResult,
				Result: result,
			}
			// agent.go documents that EventAgentResult.Err is
			// populated on error turns so channels can render the
			// error indicator without parsing Subtype. pi/codex
			// follow the same contract — without this the feishu
			// adapter's `if msg.Err != nil` branch never fires on
			// claudecode error results.
			//
			// The error carries the upstream's HTTP status when the
			// CLI reported one: the layers above branch on the
			// number instead of on the words.
			if ev.IsError {
				evResult.Err = apiErrorOf(ev, state)
			}
			events <- evResult
		}
		events <- agent.AgentEvent{
			Kind: agent.EventAgentDone,
			Done: &agent.AgentDoneEvent{
				ExitCode: 0,
				Usage:    usage,
			},
		}

	case "control_request":
		// Claude Code emits control_request (subtype: can_use_tool)
		// when started with --permission-prompt-tool stdio. We
		// currently spawn with --permission-mode bypassPermissions,
		// which bypasses this path entirely — so a control_request
		// reaching us is unexpected. Log at debug for visibility
		// without taking action; the future stdio-permission mode
		// will hook this case to emit EventAgentPermission.
		if logger != nil {
			logger.Debug("claudecode: control_request received (unhandled under bypassPermissions)")
		}

	case "control_response":
		// The answer to a control_request the bridge sent — today
		// the liveness probe's get_usage request.
		//
		// The frame is handed to the bridge's pending-probe map and
		// is NOT published to the event channel: the probe must not
		// wait for the event pipeline to deliver anything. The
		// stream loop that reads the answer also reads the events,
		// so a fully blocked event channel can still delay it.
		if state.onControlResponse != nil {
			state.onControlResponse(ev)
		}

	case "conversation_reset":
		// Claude Code emits this right after a local slash command
		// over stream-json stdin resets the conversation (the
		// /clear path used by /new via driver.New). Carries the
		// new_conversation_id only; the authoritative SessionID +
		// Model arrive in the immediately-following system/init
		// event, which we already wire through EventAgentReady.
		//
		// Log at info (not debug) so a future protocol revision
		// that swaps or drops the matching system/init becomes
		// visible in default logs — without this, a break would
		// silently corrupt /new (no SessionID refresh → next
		// /resume pins to the dead conversation).
		//
		// The id is omitempty in streamEvent so a CLI revision
		// that drops the field decodes to "". Treat absent and
		// present-empty as the same shape: still log the event,
		// just don't claim the reset succeeded by stamping an
		// empty id — an operator looking at the log should be
		// able to tell "CLI did not report an id" apart from
		// "the reset cleared nothing".
		if logger != nil {
			attrs := []any{
				"agent_name", agentName,
				"workspace", workspace,
			}
			if ev.NewConversationID != "" {
				attrs = append(attrs, "new_conversation_id", ev.NewConversationID)
			} else {
				attrs = append(attrs, "new_conversation_id_absent", true)
			}
			logger.Info("claudecode: conversation_reset (post /clear)", attrs...)
		}

	default:
		if logger != nil {
			logger.Debug("claudecode: unknown event type", "type", ev.Type)
		}
	}
}

// emitNotice posts a notice about the session to the chat. A notice
// is the bridge's own report — a background subagent having started,
// say — and it says nothing about the turn in flight.
func emitNotice(events chan<- agent.AgentEvent, text string) {
	events <- agent.AgentEvent{
		Kind: agent.EventAgentNotice,
		Text: text,
	}
}

// handleToolUse routes a tool_use block. AskUserQuestion is intercepted
// via askHandler. Task tools (F-38) record their pending operation
// on the streamState but DO NOT emit anything here — the matching
// tool_result branch is the only place that emits EventAgentTaskCreate /
// EventAgentTaskUpdate, after confirming the operation succeeded.
// Other tools are emitted as EventAgentToolStart.
func handleToolUse(
	block contentBlock,
	_ *streamState,
	events chan<- agent.AgentEvent,
	askHandler askHandlerFunc,
	logger *slog.Logger,
) {
	if block.Name == "AskUserQuestion" && askHandler != nil {
		askHandler(block, events, logger)
		return
	}

	// F-38: task tools intentionally do nothing here. The pending
	// record (state.pendingTools[block.ID]) was already stored by
	// the assistant/tool_use branch; the result is processed in
	// the user/tool_result branch. Forwarding a generic ToolStart
	// here would double the user-visible noise once the result
	// also fails the parser / protocol drift fallback.
	if isTaskToolName(block.Name) {
		return
	}

	// Default: forward as a normal tool start. The channel can render
	// it as "🔧 Read(/tmp/foo.py)" etc.
	inputStr := string(block.Input)
	if len(inputStr) > 500 {
		inputStr = inputStr[:500] + "…"
	}
	events <- agent.AgentEvent{
		Kind: agent.EventAgentToolStart,
		ToolStart: &agent.AgentToolStartEvent{
			ID:   block.ID,
			Name: block.Name,
			Args: inputStr,
		},
	}
}

// extractModel pulls the model name out of a system/init event. The
// field is not consistently located across Claude Code versions; we
// try the most likely spots and fall back to "".
//
// Order of precedence:
//
//  1. ev.Model — top-level field on system/init and result events.
//  2. ev.Message.Model — nested field on assistant events.
func extractModel(ev streamEvent) string {
	if ev.Model != "" {
		return ev.Model
	}
	if ev.Message != nil && ev.Message.Model != "" {
		return ev.Message.Model
	}
	return ""
}

// stringifyToolResult flattens a tool_result's content payload to a
// single-line string for the rolling-log display. Claude Code emits
// the content as either a JSON string (the common case) or a JSON
// array of content blocks (multi-modal). We accept both shapes and
// return a single-line summary that the renderer truncates to its
// own per-entry budget.
//
// The function is best-effort: malformed payloads return a JSON dump
// rather than an empty string, so the user at least sees that
// *something* came back.
func stringifyToolResult(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	// Case 1: content is a plain JSON string.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	// Case 2: content is an array of content blocks. Flatten
	// each block's text (or a short representation of non-text
	// blocks) with a newline separator.
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err == nil {
		var out strings.Builder
		for i, b := range blocks {
			if i > 0 {
				out.WriteString(" | ")
			}
			switch b.Type {
			case "text":
				out.WriteString(b.Text)
			default:
				out.WriteString("[" + b.Type + "]")
			}
		}
		return out.String()
	}
	// Case 3: neither shape — return a compact JSON dump. The
	// renderer will truncate; the user sees something useful.
	return string(raw)
}

// truncateForLog caps a string for log lines so a runaway line does
// not blow up the log file.
func truncateForLog(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// decodeUsage parses the result.usage payload (and the co-located
// result.modelUsage payload, which carries per-model costUSD +
// contextWindow) into a single *agent.UsageInfo. Returns nil
// when the usage payload is empty / malformed / all-zero — the
// caller should NOT emit a meaningless EventAgentResult-with-Usage in
// that case. The decoder is intentionally permissive: zero /
// unknown counts default to zero rather than erroring out.
//
// Combined decode (vs the previous split decodeUsage + decodeCostUSD)
// means the result handler can't forget to wire CostUSD or
// ContextWindow after decoding; one call site, complete payload.
//
// Claude Code schema:
//
//	usage:      {"input_tokens": N, "output_tokens": N,
//	             "cache_creation_input_tokens": N,
//	             "cache_read_input_tokens": N}
//	modelUsage: {"<model>": {"costUSD": 0.012, "contextWindow": N, ...},
//	             ...}
//
// nil usage → nil result (no usage on the wire this turn). nil
// modelUsage → CostUSD=0, contextWindow=0 (still produces a
// populated UsageInfo when the usage payload has any non-zero
// field; pct omitted because we lack the denominator).
//
// The bridge owns the context-window-pct calculation per
// docs/channel/feishu-rendering.md §A10: it reads
// `modelUsage.<model>.contextWindow` into a bridge-local
// variable, divides the per-turn used tokens by it, and fills
// `UsageInfo.ContextWindowPct`. The window value itself is
// never stored on UsageInfo (F-54 §1.2). The runtime is a
// passive pass-through — it does NOT recompute pct, and it
// does NOT know about Anthropic's model-window conventions.
func decodeUsage(rawUsage, rawModelUsage json.RawMessage) *agent.UsageInfo {
	if len(rawUsage) == 0 {
		return nil
	}
	var u struct {
		InputTokens              int64 `json:"input_tokens"`
		OutputTokens             int64 `json:"output_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	}
	if err := json.Unmarshal(rawUsage, &u); err != nil {
		return nil
	}
	if u.InputTokens == 0 && u.OutputTokens == 0 &&
		u.CacheCreationInputTokens == 0 && u.CacheReadInputTokens == 0 {
		// All zero is indistinguishable from "absent" — don't emit
		// a meaningless EventAgentResult-with-Usage.
		return nil
	}
	out := &agent.UsageInfo{
		InputTokens:              int(u.InputTokens),
		OutputTokens:             int(u.OutputTokens),
		CacheCreationInputTokens: int(u.CacheCreationInputTokens),
		CacheReadInputTokens:     int(u.CacheReadInputTokens),
	}
	// `contextWindow` is a bridge-local value (F-54): parsed from
	// `modelUsage[<model>].contextWindow`, used immediately to
	// compute pct, never stored on UsageInfo. Any parse failure
	// or empty payload leaves CostUSD / contextWindow at 0
	// ("not reported" — footer omits the X% segment).
	//
	// F-CLAUDECODE-MULTIMODEL: when one turn spans multiple models
	// (e.g. main agent on M3[1m] + a Task-subagent on M2.7),
	// `modelUsage` is a per-model map. Picking the last-iterated
	// window via `for _, v := range m { contextWindow = v.X }`
	// silently overwrites with whatever model happens to come
	// last in map order — observed: a 200k model (M2.7) clobbered
	// the 1M main-agent window, producing pct = 4M/200k = 2000%.
	// Fix: pick the **largest** non-zero window across all models
	// in the map (i.e. the biggest bucket this turn could have
	// filled). CostUSD keeps the last-positive-write behaviour —
	// the wire sums cost across the turn, so for single-model
	// turns this preserves the existing semantics and for
	// multi-model turns the cost shows whichever entry happens
	// to come last in map order (a known rough spot, but cost is
	// already only displayed as an estimate).
	contextWindow := 0
	if len(rawModelUsage) > 0 {
		var m map[string]struct {
			CostUSD       float64 `json:"costUSD"`
			ContextWindow int     `json:"contextWindow"`
		}
		if err := json.Unmarshal(rawModelUsage, &m); err == nil {
			for _, v := range m {
				if v.CostUSD > 0 {
					out.CostUSD = v.CostUSD
				}
				if v.ContextWindow > contextWindow {
					contextWindow = v.ContextWindow
				}
			}
		}
	}
	// Doc 1 context-window-pct formula: used / window * 100.
	// Bridge-computed, runtime does NOT recompute (see struct doc).
	// Skipped when either operand is 0 — a zero pct is meaningless
	// and would mislead the footer into rendering "0.0%".
	if contextWindow > 0 {
		used := out.InputTokens + out.OutputTokens +
			out.CacheCreationInputTokens + out.CacheReadInputTokens
		if used > 0 {
			out.ContextWindowPct = float64(used) / float64(contextWindow) * 100
		}
		// F-55: forward the window alongside X% so the footer can
		// render `X% (window)`. Single render-side consumer; the
		// runtime does not recompute / catalog / clamp based on
		// this value — see docs/channel/feishu-rendering.md §A13.
		out.ContextWindow = contextWindow
	}
	return out
}

// strings.HasPrefix shim so we don't import strings just for one call.
// (kept as a small helper to avoid unused import when this file is
// trimmed down in future refactors)
var _ = strings.HasPrefix
