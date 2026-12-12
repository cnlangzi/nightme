package claudecode

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/cnlangzi/nightme/internal/agent"
)

// askHandlerFunc is the callback invoked when pumpStream detects an
// AskUserQuestion tool_use. Implementations translate the raw
// contentBlock into an EventAgentPermission that the channel can render.
//
// nil means "do not handle AskUserQuestion" — the tool_use falls
// through to the default tool_use path (EventAgentToolStart) and the
// channel will not see a permission prompt. This is a graceful
// degradation for environments where AskUserQuestion is not
// surfaced (e.g. certain non-Anthropic model providers).
type askHandlerFunc func(block contentBlock, events chan<- agent.AgentEvent, logger *slog.Logger)

// armPendingAskFn is the bridge between pumpStream (which only sees
// package-level functions) and driver.armPendingAsk (which lives on
// the *driver instance). pumpStream holds one of these and invokes
// it synchronously when the text-fallback path fires.
//
// Extracting the type here means pumpStream's parameter, the
// newDriver wiring, and the test helpers share one declaration
// instead of repeating the inline return shape at four sites. A
// future refactor that adds a parameter changes one line.
//
// To bind live.armPendingAsk to this type at the call site, use an
// explicit conversion:
//
//	var f armPendingAskFn = live.armPendingAsk
//
// (A bare method value would infer a func type and not satisfy the
// named alias.)
type armPendingAskFn func(blockID string, questions []Question, textFallback bool) (armedEvents chan<- agent.AgentEvent, done <-chan struct{})

// Question is the structured AskUserQuestion payload. We model only
// the fields nightme needs to render a Feishu card and reconstruct
// the user's answer in the right wire format.
//
// Schema source: chenhg5/cc-connect internal/agent/claudecode/
// claudecode_test.go and Piebald-AI/claude-code-system-prompts
// tool-description-askuserquestion.md (ccVersion 2.1.154).
type Question struct {
	Question    string   `json:"question"`
	Header      string   `json:"header"`
	MultiSelect bool     `json:"multiSelect"`
	Options     []Option `json:"options"`
}

// Option is one selectable choice. Label is what the user sees and what
// gets written back as the answer (or one of the labels, for
// multiSelect). Description is shown alongside.
type Option struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

// askQuestions parses an AskUserQuestion tool_use input into the
// questions that get a card.
//
// A question with no text or fewer than two options is skipped: per
// Claude Code guidance (system-reminder-askuserquestion-minimum-
// options-validation.md) those are rejected, and rendering them would
// produce a broken prompt.
//
// The list is what the bridge counts on: a request is answered once
// every question that got a card has an answer, so a skipped
// question must not hold the request open.
func askQuestions(raw json.RawMessage, logger *slog.Logger) []Question {
	var input struct {
		Questions []Question `json:"questions"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		if logger != nil {
			logger.Warn("claudecode: AskUserQuestion input parse failed",
				"err", err,
				"raw", string(raw))
		}
		return nil
	}
	if len(input.Questions) == 0 {
		if logger != nil {
			logger.Warn("claudecode: AskUserQuestion has empty questions")
		}
		return nil
	}

	out := make([]Question, 0, len(input.Questions))
	for _, q := range input.Questions {
		if q.Question == "" {
			continue
		}
		if len(q.Options) < 2 {
			if logger != nil {
				logger.Warn("claudecode: AskUserQuestion with <2 options, skipped",
					"question", q.Question,
					"options", len(q.Options))
			}
			continue
		}
		out = append(out, q)
	}
	return out
}

// askOptions are the button labels of one question. We always
// include a synthetic "Other" option so the user can type a custom
// answer; Claude Code does this automatically in the CLI but the
// stream-json wire format doesn't expose it (cc-connect's parse
// confirms: see session.go).
func askOptions(q Question) []string {
	opts := make([]string, 0, len(q.Options)+1)
	for _, o := range q.Options {
		// Strip any "(Recommended)" suffix from the label; the
		// channel renders the first option as the recommended
		// one via UI convention rather than textual marker.
		label := strings.TrimSuffix(o.Label, " (Recommended)")
		label = strings.TrimSuffix(label, "(Recommended)")
		opts = append(opts, label)
	}
	// Always append "Other" — Claude Code's CLI surfaces a free-
	// text input alongside the options; we mirror that.
	return append(opts, "Other")
}

// emitAskCards emits one EventAgentPermission per question.
//
// We always include a synthetic "Other" option so the user can type
// a custom answer; Claude Code does this automatically in the CLI but
// the stream-json wire format doesn't expose it (cc-connect's parse
// confirms: see session.go).
//
// The user's choice is fed back via driver.SendPermissionFor, which
// answers the card by the key the bridge stamped on it.
func emitAskCards(questions []Question, events chan<- agent.AgentEvent) {
	for _, q := range questions {
		events <- agent.AgentEvent{
			Kind: agent.EventAgentPermission,
			Permission: &agent.AgentPermissionRequest{
				Tool:    "AskUserQuestion",
				Action:  formatQuestionAction(q),
				Options: askOptions(q),
				// ResponseCh is buffered(1) — the bridge reads exactly
				// one response and proceeds. The session provides the
				// actual channel (set by the armPendingAsk interceptor).
				ResponseCh: make(chan string, 1),
			},
		}
	}
}

// emitAskFromText is the text-fallback emit path used when
// AskUserQuestion was detected in plain assistant text (per
// detectAskInText). The struct shape matches the tool_use path so
// downstream consumers don't need a separate branch.
//
// The caller MUST arm the response channel by feeding the returned
// EventAgentPermission through driver.armPendingAsk(...,
// textFallback=true)'s interceptor (see claudecode.go::armPendingAsk
// and the (b) path in stream.go:detectAskInText). This function does
// NOT allocate its own ResponseCh — pre-fix, the orphan channel
// caused SendPermission to fail silently with "no pending
// AskUserQuestion" for every user click on the text-fallback card.
//
// Claude Code will treat the eventual reply (written via
// driver.writeUserText) as the next user turn, which is the
// closest approximation we can produce without the AskUserQuestion
// tool surface available.
func emitAskFromText(q Question, events chan<- agent.AgentEvent, logger *slog.Logger) {
	opts := make([]string, 0, len(q.Options)+1)
	for _, o := range q.Options {
		opts = append(opts, o.Label)
	}
	opts = append(opts, "Other")

	events <- agent.AgentEvent{
		Kind: agent.EventAgentPermission,
		Permission: &agent.AgentPermissionRequest{
			Tool:    "AskUserQuestion",
			Action:  formatQuestionAction(q),
			Options: opts,
			// ResponseCh is injected by the caller's
			// armPendingAsk interceptor — see claudecode.go::armPendingAsk.
		},
	}
	if logger != nil {
		logger.Info("claudecode: text-fallback AskUserQuestion emitted",
			"header", q.Header,
			"options", len(q.Options))
	}
}

// formatQuestionAction renders a single question as a human-readable
// header for the permission card.
func formatQuestionAction(q Question) string {
	header := q.Header
	if header == "" {
		header = "Question"
	}
	multi := ""
	if q.MultiSelect {
		multi = " (multi-select)"
	}
	return fmt.Sprintf("[%s%s] %s", header, multi, q.Question)
}

// encodeUserAnswer constructs the JSON payload to write to Claude
// Code's stdin in response to one or more AskUserQuestion prompts.
//
// Per Anthropic API convention and cc-connect's session.go, the
// answer is a user-role message whose content is a tool_result block
// referencing the tool_use_id. The content field can be a string
// (single-select) or an array of strings (multi-select); we always
// emit the array form for multi-select questions because CHANGELOG
// entries for 2.1.x fixed a bug that previously discarded array
// answers.
//
// If qids is empty, returns an empty payload (no answers to send).
func encodeUserAnswer(toolUseID string, selected []string, multi bool) ([]byte, error) {
	if len(selected) == 0 {
		return []byte{}, nil
	}

	var content any
	if multi && len(selected) > 1 {
		content = selected // array form
	} else {
		// Single-select or single-pick multi: join with comma for
		// backwards compatibility with older Claude Code versions.
		content = strings.Join(selected, ",")
	}

	payload := map[string]any{
		"type": "user",
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{
				{
					"type":        "tool_result",
					"tool_use_id": toolUseID,
					"content":     content,
				},
			},
		},
	}
	return json.Marshal(payload)
}

// encodeQuestionBatch constructs the JSON payload for a
// multi-question AskUserQuestion: one tool_result content block for
// the tool_use, carrying one entry per question in question order.
//
// A single-question request keeps the shape encodeUserAnswer
// produces. A multi-question request has no established shape —
// Anthropic's AskUserQuestion answers one question per tool_result
// and a tool_use can only be answered once — so the answers are
// collected into one array, one element per question.
//
// If answers is empty, returns an empty payload (no answers to send).
func encodeQuestionBatch(toolUseID string, answers []string) ([]byte, error) {
	if len(answers) == 0 {
		return []byte{}, nil
	}

	payload := map[string]any{
		"type": "user",
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{
				{
					"type":        "tool_result",
					"tool_use_id": toolUseID,
					"content":     answers,
				},
			},
		},
	}
	return json.Marshal(payload)
}

// detectAskInText is a TEXT-FALLBACK path for environments where
// AskUserQuestion is not exposed as a tool_use block (e.g. third-party
// model providers that strip Claude Code-specific tools from the
// system prompt). It scans EventAgentText payloads for the markdown-table
// pattern Claude Code emits when the tool is unavailable.
//
// Detection heuristic (deliberately conservative — false positives
// would render a useless permission card):
//
//  1. The text must contain an explicit ask prompt (numbered list
//     with "pick one" / "please pick" / "select one" / etc.).
//  2. The text must contain a markdown table OR a numbered list
//     with at least 2 options.
//  3. The question line (the line just before the options block)
//     ends with '?'.
//
// Returns nil if any of the checks fail. We accept "Other" option
// always (added by the channel layer in the calling code).
func detectAskInText(text string) *Question {
	if text == "" {
		return nil
	}

	// Normalize whitespace for matching; preserve original for output.
	normalized := strings.TrimSpace(text)
	if normalized == "" {
		return nil
	}

	// 1. Must contain an explicit ask prompt.
	lower := strings.ToLower(normalized)
	askKeywords := []string{
		"please pick one",
		"pick one",
		"please select one",
		"select one",
		"please choose one",
		"choose one",
		"which would you like",
		"please select",
	}
	hasAskKeyword := false
	for _, kw := range askKeywords {
		if strings.Contains(lower, kw) {
			hasAskKeyword = true
			break
		}
	}
	if !hasAskKeyword {
		return nil
	}

	// 2. Extract options. Two patterns supported:
	//
	//    Pattern A — markdown table:
	//      | Option | Description |
	//      |---------|-------------|
	//      | **PostgreSQL** | Production |
	//      | **SQLite**      | Dev        |
	//
	//    Pattern B — numbered list:
	//      1. PostgreSQL - Production
	//      2. SQLite - Dev
	options := extractOptionsFromMarkdown(normalized)
	if len(options) < 2 {
		options = extractOptionsFromNumberedList(normalized)
	}
	if len(options) < 2 {
		return nil
	}

	// 3. Question line: take the line ending with '?' that precedes
	//    the first option. Fall back to a generic header if not found.
	question := extractQuestionBeforeOptions(normalized, options[0].Label)
	if question == "" {
		// Last-resort: any line ending with '?' in the first half.
		question = firstQuestionLine(normalized)
	}
	if question == "" {
		return nil
	}

	// Question must end with '?'.
	if !strings.HasSuffix(strings.TrimSpace(question), "?") {
		return nil
	}

	return &Question{
		Question:    strings.TrimSpace(question),
		Header:      headerFromQuestion(question),
		MultiSelect: false, // table fallback cannot determine; default false
		Options:     options,
	}
}

// extractOptionsFromMarkdown parses a 2-column markdown table whose
// first column starts with '**'. Returns up to 8 options (max
// expected from Claude Code's UI).
func extractOptionsFromMarkdown(text string) []Option {
	var out []Option
	lines := strings.Split(text, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := splitMarkdownRow(line)
		if len(cells) < 2 {
			continue
		}
		label := cleanMarkdownCell(cells[0])
		if label == "" {
			continue
		}
		// Skip header & separator rows.
		if strings.HasPrefix(strings.TrimSpace(cells[0]), "-") ||
			strings.EqualFold(strings.TrimSpace(cells[0]), "option") {
			continue
		}
		desc := cleanMarkdownCell(cells[1])
		out = append(out, Option{Label: label, Description: desc})
		if len(out) >= 8 {
			break
		}
	}
	return out
}

// extractOptionsFromNumberedList parses lines like "1. PostgreSQL -
// Production". Returns up to 8 options.
func extractOptionsFromNumberedList(text string) []Option {
	var out []Option
	lines := strings.Split(text, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		// Match "N. label" or "N) label".
		var labelPart string
		for _, sep := range []string{". ", ") "} {
			if idx := strings.Index(line, sep); idx > 0 {
				digits := strings.TrimSpace(line[:idx])
				if isAllDigits(digits) {
					labelPart = line[idx+len(sep):]
					break
				}
			}
		}
		if labelPart == "" {
			continue
		}
		// Split on " - " or " — " for description.
		label := labelPart
		desc := ""
		for _, sep := range []string{" - ", " — ", " – "} {
			if idx := strings.Index(labelPart, sep); idx > 0 {
				label = strings.TrimSpace(labelPart[:idx])
				desc = strings.TrimSpace(labelPart[idx+len(sep):])
				break
			}
		}
		if label == "" {
			continue
		}
		out = append(out, Option{Label: label, Description: desc})
		if len(out) >= 8 {
			break
		}
	}
	return out
}

// extractQuestionBeforeOptions finds the first sentence ending with
// '?' that appears before `firstOptionLabel` in the text.
func extractQuestionBeforeOptions(text, firstOptionLabel string) string {
	idx := strings.Index(text, firstOptionLabel)
	if idx < 0 {
		return ""
	}
	prefix := text[:idx]
	// Walk backwards from the end of prefix to find '?'.
	end := len(prefix)
	for end > 0 {
		q := strings.LastIndex(prefix[:end], "?")
		if q < 0 {
			break
		}
		// Get the line containing '?'.
		lineStart := strings.LastIndexAny(prefix[:q], "\n.!?")
		var line string
		if lineStart < 0 {
			line = prefix[:q+1]
		} else {
			line = prefix[lineStart+1 : q+1]
		}
		line = strings.TrimSpace(line)
		// Strip markdown emphasis (**bold**, *italic*, etc.).
		line = stripMarkdownEmphasis(line)
		if line == "" {
			// Try earlier '?' on the same line.
			end = q
			continue
		}
		return line
	}
	return ""
}

// firstQuestionLine returns the first non-empty line ending with '?'.
func firstQuestionLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasSuffix(line, "?") && len(line) > 3 {
			return stripMarkdownEmphasis(line)
		}
	}
	return ""
}

// headerFromQuestion picks a short header from the question text.
// Strips common prefix words like "Which", "What", "Please select".
func headerFromQuestion(q string) string {
	q = strings.TrimSpace(q)
	q = strings.TrimSuffix(q, "?")
	for _, prefix := range []string{
		"Which ", "What ", "Please select ", "Please choose ", "Select ", "Choose ",
	} {
		q = strings.TrimPrefix(q, prefix)
	}
	// Take first 4 words or 30 chars, whichever is shorter.
	words := strings.Fields(q)
	if len(words) > 4 {
		words = words[:4]
	}
	header := strings.Join(words, " ")
	if len(header) > 30 {
		header = header[:30]
	}
	if header == "" {
		header = "Question"
	}
	return header
}

// --- markdown helpers ---

// splitMarkdownRow splits a single markdown table row by '|' into
// cells, dropping the leading and trailing empty cells produced by
// the pipes at row start/end.
func splitMarkdownRow(row string) []string {
	row = strings.TrimSpace(row)
	row = strings.TrimPrefix(row, "|")
	row = strings.TrimSuffix(row, "|")
	return strings.Split(row, "|")
}

// cleanMarkdownCell trims whitespace and strips leading/trailing
// pipe characters and bold markers (**text** -> text).
func cleanMarkdownCell(cell string) string {
	cell = strings.TrimSpace(cell)
	cell = strings.TrimPrefix(cell, "|")
	cell = strings.TrimSuffix(cell, "|")
	cell = strings.TrimSpace(cell)
	cell = stripMarkdownEmphasis(cell)
	return cell
}

// stripMarkdownEmphasis removes **bold**, *italic*, and `code`
// wrappers.
func stripMarkdownEmphasis(s string) string {
	for _, pair := range [][2]string{{"**", "**"}, {"*", "*"}, {"`", "`"}} {
		open, close := pair[0], pair[1]
		if strings.HasPrefix(s, open) && strings.HasSuffix(s, close) && len(s) >= 2*len(open) {
			s = s[len(open) : len(s)-len(close)]
		}
	}
	return s
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
