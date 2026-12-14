// elicitation.go — MiniMax Code's questionnaire channel.
//
// mcode's ask_user_question produces a questionnaire: one or more
// steps, each with options, an optional free-text companion and a
// required flag. The agent picks the channel by the capability the
// client announced in initialize:
//
//   - no elicitation capability → every step degrades into one
//     session/request_permission, and a questionnaire with a
//     multi-select step or a step without options is abandoned;
//   - the capability declared → mcode sends ONE elicitation/create
//     request whose requestedSchema describes every step, and waits
//     for the answer.
//
// This file implements the second channel: the schema becomes one
// question card, and the user's answer becomes the elicitation
// result. The wire shapes are mcode's own conventions — the
// "<stepId>__other" companion property and the meaning of the
// required list are mcode's, not the protocol's — so the mapping
// lives here rather than in the generic acp bridge.
package mcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/acp"
	"github.com/cnlangzi/nightme/internal/messages"
)

const (
	// elicitationCreateMethod is the method mcode sends a
	// questionnaire with.
	elicitationCreateMethod = "elicitation/create"
	// elicitationCompleteMethod is the notification mcode sends when
	// the questionnaire ends. It carries no id and needs no answer.
	elicitationCompleteMethod = "elicitation/complete"
	// elicitationFormMode is the only elicitation mode this bridge
	// answers. A request in another mode is answered with a JSON-RPC
	// error, which sends mcode back to the permission channel.
	elicitationFormMode = "form"
	// otherFieldSuffix is the suffix mcode gives the free-text
	// companion of a step that allows an "Other" answer. The
	// companion is named after its step ("<stepId>__other"), with a
	// "_" appended while that name is taken by another step.
	otherFieldSuffix = "__other"
)

// NewMethodHandler returns the acp.MethodHandler that answers
// mcode's elicitation requests. The handler claims
// elicitation/create and elicitation/complete; every other method
// falls through to the generic acp bridge.
func NewMethodHandler(view *acp.SessionView) acp.MethodHandler {
	return newElicitationHandler(view).handle
}

// elicitationHandler answers mcode's elicitation requests.
type elicitationHandler struct {
	view *acp.SessionView
}

func newElicitationHandler(view *acp.SessionView) *elicitationHandler {
	return &elicitationHandler{view: view}
}

// handle dispatches one inbound method. True means the method was
// claimed — the generic bridge then answers nothing itself.
func (h *elicitationHandler) handle(method string, params json.RawMessage, respond func(id json.RawMessage, result any, err error) bool) bool {
	switch method {
	case elicitationCreateMethod:
		return h.handleCreate(params, respond)
	case elicitationCompleteMethod:
		// The questionnaire ended on the agent's side. It is a
		// notification and carries no id, so the answer is a no-op;
		// answering anyway keeps an agent that sends it as a request
		// from waiting for a reply that never comes.
		cLog("elicitation complete")
		if respond != nil {
			respond(nil, map[string]any{}, nil)
		}
		return true
	default:
		return false
	}
}

// handleCreate turns one elicitation request into a question card.
//
// A request this bridge cannot render is answered with a JSON-RPC
// error rather than a decline: an error makes mcode fall back to the
// permission channel, which is what it did before the client
// announced the capability. A decline would end the turn instead.
func (h *elicitationHandler) handleCreate(params json.RawMessage, respond func(id json.RawMessage, result any, err error) bool) bool {
	var p struct {
		Mode            string          `json:"mode"`
		Message         string          `json:"message"`
		RequestedSchema json.RawMessage `json:"requestedSchema"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		cLog("elicitation decode error", "err", err)
		respondElicitationError(respond, fmt.Errorf("mcode: decode elicitation request: %w", err))
		return true
	}
	if p.Mode != elicitationFormMode {
		err := fmt.Errorf("mcode: unsupported elicitation mode %q", p.Mode)
		cLog("elicitation unsupported mode", "mode", p.Mode)
		respondElicitationError(respond, err)
		return true
	}
	steps, err := parseElicitationSteps(p.RequestedSchema)
	if err != nil {
		cLog("elicitation schema error", "err", err)
		respondElicitationError(respond, err)
		return true
	}
	if h.view == nil || h.view.AskUser == nil {
		respondElicitationError(respond, errors.New("mcode: no question card available"))
		return true
	}
	questions := make([]agent.AgentPermissionQuestion, 0, len(steps))
	for _, step := range steps {
		questions = append(questions, agent.AgentPermissionQuestion{
			ID:       step.ID,
			Question: step.Title,
			Options:  step.labels(),
			Multi:    step.Multi,
			Required: step.Required,
		})
	}
	var options []string
	if len(questions) > 0 {
		options = questions[0].Options
	}
	cLog("elicitation", "steps", len(steps), "message", p.Message)
	raised := h.view.AskUser(&agent.AgentPermissionRequest{
		Tool:      "AskUserQuestion",
		Action:    p.Message,
		Options:   options,
		Questions: questions,
		Kind:      agent.PermissionKindQuestion,
		// A questionnaire nobody answered is declined: mcode reads
		// the decline as the user's refusal and ends the round
		// instead of waiting for an answer that never comes.
		Decline: func() (any, error) {
			return map[string]any{"action": "decline"}, nil
		},
	}, func(answer string) (any, error) {
		return encodeElicitationAnswer(steps, answer)
	})
	if !raised {
		// The card could not be raised — there is no in-flight
		// request to answer. The error is the best the bridge can
		// say; a notification carries no id and gets no frame.
		respondElicitationError(respond, errors.New("mcode: the elicitation request has no in-flight id"))
	}
	return true
}

// respondElicitationError answers an elicitation request with a
// JSON-RPC error, which sends mcode back to the permission channel.
func respondElicitationError(respond func(id json.RawMessage, result any, err error) bool, err error) {
	if respond == nil {
		return
	}
	respond(nil, nil, err)
}

// elicitationStep is one step of a questionnaire, as the
// requestedSchema describes it.
type elicitationStep struct {
	// ID is the schema property name — the key the answer uses.
	ID string
	// Title is the question text.
	Title string
	// Options are the choices the step offers.
	Options []elicitationOption
	// Multi marks a step that takes more than one option.
	Multi bool
	// Required marks a step the agent insists on.
	Required bool
	// OtherID is the property name of the free-text companion, empty
	// when the step has none.
	OtherID string
}

// elicitationOption is one choice of a step: the const the answer
// carries and the title the user reads.
type elicitationOption struct {
	// ID is the option's const — the value the answer carries.
	ID string
	// Label is the option's title — the text the user reads.
	Label string
}

// labels returns the option labels — the text the card shows.
func (s elicitationStep) labels() []string {
	if len(s.Options) == 0 {
		return nil
	}
	out := make([]string, 0, len(s.Options))
	for _, o := range s.Options {
		out = append(out, o.Label)
	}
	return out
}

// optionID maps a picked value onto the option id the answer
// carries. The card shows the label; the answer carries the id. A
// picked value that already is an option id is accepted as-is.
func (s elicitationStep) optionID(picked string) (string, bool) {
	for _, o := range s.Options {
		if picked == o.ID || picked == o.Label {
			return o.ID, true
		}
	}
	return "", false
}

// schemaProperty is one property of the elicitation schema: a
// single-select step (oneOf), a multi-select step (an array whose
// items carry anyOf) or a free-text step (a bare string).
type schemaProperty struct {
	Type  string         `json:"type"`
	Title string         `json:"title"`
	OneOf []schemaOption `json:"oneOf"`
	Items *struct {
		AnyOf []schemaOption `json:"anyOf"`
	} `json:"items"`
}

// schemaOption is one choice of a step: the const the answer carries
// and the title the user reads.
type schemaOption struct {
	Const string `json:"const"`
	Title string `json:"title"`
}

// options returns the choices the property offers.
func (p schemaProperty) options() []schemaOption {
	if p.Type == "array" && p.Items != nil {
		return p.Items.AnyOf
	}
	return p.OneOf
}

// parseElicitationSteps maps the requested schema onto the steps of
// the questionnaire. The steps keep the order the properties have in
// the schema — that is the order the agent wrote the questions in.
func parseElicitationSteps(raw json.RawMessage) ([]elicitationStep, error) {
	if len(raw) == 0 {
		return nil, errors.New("mcode: elicitation request has no schema")
	}
	var schema struct {
		Properties json.RawMessage `json:"properties"`
		Required   []string        `json:"required"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, fmt.Errorf("mcode: decode elicitation schema: %w", err)
	}
	names, props, err := orderedProperties(schema.Properties)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, errors.New("mcode: elicitation schema has no properties")
	}
	required := make(map[string]bool, len(schema.Required))
	for _, name := range schema.Required {
		required[name] = true
	}
	otherOf, companionOf := otherFieldOwners(names, props)
	steps := make([]elicitationStep, 0, len(names))
	for _, name := range names {
		if otherOf[name] {
			continue
		}
		var prop schemaProperty
		if err := json.Unmarshal(props[name], &prop); err != nil {
			return nil, fmt.Errorf("mcode: decode elicitation property %q: %w", name, err)
		}
		step := elicitationStep{
			ID:       name,
			Title:    prop.Title,
			Multi:    prop.Type == "array",
			Required: required[name],
			OtherID:  companionOf[name],
		}
		for _, o := range prop.options() {
			label := o.Title
			if label == "" {
				label = o.Const
			}
			step.Options = append(step.Options, elicitationOption{ID: o.Const, Label: label})
		}
		steps = append(steps, step)
	}
	return steps, nil
}

// otherFieldOwners finds the free-text companion of every step.
//
// mcode names the companion after its step ("<stepId>__other") and
// appends a "_" while that name is taken by another step, so the
// companion is recognized by its name, never rebuilt.
//
// Three rules tell a companion from a step that merely looks like one:
//
//   - A property that offers choices is a step: mcode's companion is
//     always a bare string.
//   - A property another property is named after is a step: mcode
//     names a companion after a step, never after another companion.
//   - A step whose own id ends in "__other" leaves two properties
//     claiming the same owner ("<id>__other" and "<id>__other_").
//     mcode hands the padded name to the companion, so the most
//     padded name of an owner is the companion and the others are
//     steps.
//
// The first result marks the companion properties; the second maps a
// step onto its companion.
func otherFieldOwners(names []string, props map[string]json.RawMessage) (map[string]bool, map[string]string) {
	base := map[string]string{}
	for _, name := range names {
		if owner, ok := otherFieldOwner(name, props); ok {
			base[name] = owner
		}
	}
	isBase := map[string]bool{}
	for _, owner := range base {
		isBase[owner] = true
	}
	// The candidates of every owner, in the order the schema lists
	// them — the outcome must not depend on Go's map order.
	candidates := map[string][]string{}
	for _, name := range names {
		owner, ok := base[name]
		if !ok || isBase[name] {
			continue
		}
		if hasOptions(props[name]) {
			continue
		}
		candidates[owner] = append(candidates[owner], name)
	}
	companions := map[string]bool{}
	companionOf := map[string]string{}
	for owner, cands := range candidates {
		companion := cands[0]
		for _, name := range cands {
			if companionPadding(name) > companionPadding(companion) {
				companion = name
			}
		}
		companions[companion] = true
		companionOf[owner] = companion
	}
	return companions, companionOf
}

// hasOptions reports whether a property offers choices.
func hasOptions(raw json.RawMessage) bool {
	var prop schemaProperty
	if json.Unmarshal(raw, &prop) != nil {
		return false
	}
	return len(prop.options()) > 0
}

// companionPadding counts the underscores mcode appended to a
// companion name.
func companionPadding(name string) int {
	return len(name) - len(strings.TrimRight(name, "_"))
}

// otherFieldOwner reports the step a property is the free-text
// companion of.
func otherFieldOwner(name string, props map[string]json.RawMessage) (string, bool) {
	trimmed := strings.TrimRight(name, "_")
	owner, ok := strings.CutSuffix(trimmed, otherFieldSuffix)
	if !ok || owner == "" {
		return "", false
	}
	if _, ok := props[owner]; !ok {
		return "", false
	}
	return owner, true
}

// orderedProperties decodes a JSON object into its property names —
// in document order — and their raw values.
func orderedProperties(raw json.RawMessage) ([]string, map[string]json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil, errors.New("mcode: elicitation schema has no properties")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, nil, fmt.Errorf("mcode: decode elicitation properties: %w", err)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, nil, errors.New("mcode: elicitation schema properties is not an object")
	}
	var names []string
	values := make(map[string]json.RawMessage)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, nil, fmt.Errorf("mcode: decode elicitation properties: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, nil, errors.New("mcode: elicitation schema properties has a non-string key")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, nil, fmt.Errorf("mcode: decode elicitation property %q: %w", key, err)
		}
		names = append(names, key)
		values[key] = value
	}
	return names, values, nil
}

// encodeElicitationAnswer turns the chat's answer into the
// elicitation result: the option ids the agent offered, plus the free
// text of the steps that allow one.
func encodeElicitationAnswer(steps []elicitationStep, answer string) (any, error) {
	picks, err := messages.DecodeQuestionPicks(answer)
	if err != nil {
		return nil, err
	}
	content, ok := elicitationContent(steps, picks, answer)
	if !ok {
		// A required step has no answer. mcode's own validation
		// rejects a partial accept and dismisses the whole
		// questionnaire, so decline instead of sending half an
		// answer.
		return map[string]any{"action": "decline"}, nil
	}
	return map[string]any{"action": "accept", "content": content}, nil
}

// elicitationContent builds the answer of a questionnaire.
//
// picks is the batch the chat sent — nil when the answer was a single
// value. It reports false when a required step has no answer.
func elicitationContent(steps []elicitationStep, picks []messages.QuestionPick, answer string) (map[string]any, bool) {
	content := map[string]any{}
	answered := map[string]bool{}
	if picks != nil {
		byID := make(map[string]messages.QuestionPick, len(picks))
		for _, pick := range picks {
			byID[pick.ID] = pick
		}
		for _, step := range steps {
			pick := byID[step.ID]
			ids, text := resolveStepAnswer(step, pick)
			writeStepAnswer(content, step, ids, text)
			if len(ids) > 0 || text != "" {
				answered[step.ID] = true
			}
		}
	} else {
		fillPlainAnswer(steps, strings.TrimSpace(answer), content, answered)
	}
	for _, step := range steps {
		if step.Required && !answered[step.ID] {
			return nil, false
		}
	}
	return content, true
}

// resolveStepAnswer maps one answered step onto the option ids it
// selected and the free text it carries.
func resolveStepAnswer(step elicitationStep, pick messages.QuestionPick) ([]string, string) {
	var ids []string
	for _, picked := range pick.Selected {
		picked = strings.TrimSpace(picked)
		if picked == "" {
			continue
		}
		id, ok := step.optionID(picked)
		if !ok {
			cLog("elicitation: answer names no option", "step", step.ID, "picked", picked)
			continue
		}
		ids = append(ids, id)
	}
	return ids, strings.TrimSpace(pick.Custom)
}

// writeStepAnswer writes one step's answer into the content.
//
// The value of a step is the option id (an array for a multi-select
// step); the free text goes to the companion property when the step
// has one, and into the step itself when the step is a plain
// free-text question.
func writeStepAnswer(content map[string]any, step elicitationStep, ids []string, text string) {
	if len(ids) > 0 {
		if step.Multi {
			content[step.ID] = ids
		} else {
			content[step.ID] = ids[0]
		}
	}
	if text == "" {
		return
	}
	switch {
	case step.OtherID != "":
		content[step.OtherID] = text
	case len(step.Options) == 0:
		content[step.ID] = text
	default:
		// The step has options but no companion to hold the typed
		// text — mcode offers no place for it.
		cLog("elicitation: dropped free text", "step", step.ID)
	}
}

// fillPlainAnswer answers a questionnaire from an answer that is not
// a batch.
//
// The unattended drain has nobody to ask, so it answers with the
// card's first button — the first option of the first step. That
// answer means "every step takes its first option", which is the only
// default the schema offers. Any other value names one option and
// answers the step that offers it.
func fillPlainAnswer(steps []elicitationStep, plain string, content map[string]any, answered map[string]bool) {
	if plain == "" {
		// Nothing was answered — not even a default.
		return
	}
	if len(steps) > 0 && len(steps[0].Options) > 0 {
		first := steps[0].Options[0]
		if plain == first.Label || plain == first.ID {
			fillDefaultAnswer(steps, content, answered)
			return
		}
	}
	for _, step := range steps {
		for _, o := range step.Options {
			if plain != o.Label && plain != o.ID {
				continue
			}
			writeStepAnswer(content, step, []string{o.ID}, "")
			answered[step.ID] = true
			return
		}
	}
	// The value names no option — the drain's fallback answer.
	fillDefaultAnswer(steps, content, answered)
}

// fillDefaultAnswer answers every step with its first option. A step
// without options stays unanswered.
func fillDefaultAnswer(steps []elicitationStep, content map[string]any, answered map[string]bool) {
	for _, step := range steps {
		if len(step.Options) == 0 {
			continue
		}
		writeStepAnswer(content, step, []string{step.Options[0].ID}, "")
		answered[step.ID] = true
	}
}
