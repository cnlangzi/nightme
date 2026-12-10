package messages

import (
	"encoding/json"
	"fmt"
	"strings"
)

// QuestionBatchPrefix marks a SendPermission payload that carries
// a full AskUserQuestion answer batch (one pick per question id).
// Feishu wizard cards emit this only after the last step; a plain
// option label (no prefix) remains the one-shot / single-question
// path.
const QuestionBatchPrefix = "nm-q:"

// QuestionCustomPrefix marks a stored pick slot that came from
// "Type your answer" rather than an option button. Stripped when
// encoding a QuestionBatchPrefix payload.
const QuestionCustomPrefix = "nm-c:"

// QuestionMultiPrefix marks a stored pick slot that holds a
// multi-select answer: several picked options plus optional free
// text. The payload after the prefix is a JSON object.
const QuestionMultiPrefix = "nm-m:"

// QuestionPick is one answered item in a QuestionBatchPrefix payload.
// Skip: empty Selected, empty Custom.
// Option: Selected holds the clicked label.
// Custom ("Type your answer"): Custom is the typed text and
// Selected is empty — host rejects custom combined with selected
// on non-multi questions.
type QuestionPick struct {
	ID       string   `json:"id"`
	Selected []string `json:"selected"`
	Custom   string   `json:"custom,omitempty"`
}

// QuestionMulti is the payload of a multi-select pick slot: the
// picked options in click order plus the optional free text.
type QuestionMulti struct {
	Selected []string `json:"selected"`
	Custom   string   `json:"custom,omitempty"`
}

// EncodeQuestionPicks serialises picks as QuestionBatchPrefix+JSON.
func EncodeQuestionPicks(picks []QuestionPick) string {
	b, err := json.Marshal(picks)
	if err != nil {
		return ""
	}
	return QuestionBatchPrefix + string(b)
}

// DecodeQuestionPicks returns the batch when s is a QuestionBatchPrefix
// payload. A plain option label returns (nil, nil). Prefix plus
// invalid JSON is an error — it must not be treated as custom text.
func DecodeQuestionPicks(s string) ([]QuestionPick, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, QuestionBatchPrefix) {
		return nil, nil
	}
	raw := strings.TrimPrefix(s, QuestionBatchPrefix)
	var picks []QuestionPick
	if err := json.Unmarshal([]byte(raw), &picks); err != nil {
		return nil, fmt.Errorf("messages: decode %s payload: %w", QuestionBatchPrefix, err)
	}
	if picks == nil {
		picks = []QuestionPick{}
	}
	return picks, nil
}

// StoreQuestionCustom encodes a typed answer into a pick slot.
func StoreQuestionCustom(custom string) string {
	return QuestionCustomPrefix + custom
}

// StoreQuestionMulti encodes a multi-select answer into a pick slot.
func StoreQuestionMulti(selected []string, custom string) string {
	b, err := json.Marshal(QuestionMulti{Selected: selected, Custom: custom})
	if err != nil {
		return ""
	}
	return QuestionMultiPrefix + string(b)
}

// ParseStoredQuestionMulti decodes a multi-select pick slot. The
// second return is false when the slot is not a multi slot.
func ParseStoredQuestionMulti(stored string) (QuestionMulti, bool) {
	if !strings.HasPrefix(stored, QuestionMultiPrefix) {
		return QuestionMulti{}, false
	}
	var m QuestionMulti
	raw := strings.TrimPrefix(stored, QuestionMultiPrefix)
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return QuestionMulti{}, false
	}
	m.Selected = dedupeStrings(m.Selected)
	return m, true
}

// QuestionMultiAt returns the multi-select answer of the pick slot at
// the given step. The second return is false when the slot is not a
// multi slot.
func QuestionMultiAt(picks []string, step int) (QuestionMulti, bool) {
	if step < 0 || step >= len(picks) {
		return QuestionMulti{}, false
	}
	return ParseStoredQuestionMulti(picks[step])
}

// ToggleQuestionSelection adds option to selected, or removes it when
// it is already there. Click order is preserved.
func ToggleQuestionSelection(selected []string, option string) []string {
	out := make([]string, 0, len(selected)+1)
	found := false
	for _, s := range selected {
		if s == option {
			found = true
			continue
		}
		out = append(out, s)
	}
	if !found {
		out = append(out, option)
	}
	return out
}

// dedupeStrings drops repeated entries, keeping the first occurrence.
func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// ParseStoredQuestionPick maps one stored pick slot onto a QuestionPick.
// Empty stored is skip; QuestionCustomPrefix is custom text;
// QuestionMultiPrefix is a multi-select answer; anything else is a
// selected option label.
func ParseStoredQuestionPick(id, stored string) QuestionPick {
	p := QuestionPick{ID: id, Selected: []string{}}
	switch {
	case strings.HasPrefix(stored, QuestionCustomPrefix):
		p.Custom = strings.TrimPrefix(stored, QuestionCustomPrefix)
	case strings.HasPrefix(stored, QuestionMultiPrefix):
		if m, ok := ParseStoredQuestionMulti(stored); ok {
			p.Selected = m.Selected
			p.Custom = m.Custom
		}
	case stored != "":
		p.Selected = []string{stored}
	}
	return p
}

// NarrowQuestionPicks drops the extra picks of questions that accept a
// single option. It reports whether anything was narrowed.
func NarrowQuestionPicks(questions []ChoiceQuestion, picks []QuestionPick) bool {
	multi := make(map[string]bool, len(questions))
	for _, q := range questions {
		multi[q.ID] = q.Multi
	}
	narrowed := false
	for i := range picks {
		if multi[picks[i].ID] {
			continue
		}
		if len(picks[i].Selected) > 1 {
			picks[i].Selected = picks[i].Selected[:1]
			narrowed = true
		}
	}
	return narrowed
}
