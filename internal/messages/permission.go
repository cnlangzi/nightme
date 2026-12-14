// permission.go — the card a permission request becomes.
//
// A permission request is the agent's question; a Choice is the card
// the user answers it with. The mapping lives here so every place
// that shows a request to the user renders the same card: the runtime
// translates the bridge's event into one, and the chat layer rebuilds
// one from the bridge's pending queue when the original never
// arrived.
package messages

import (
	"fmt"

	"github.com/cnlangzi/nightme/internal/agent"
)

// ChoiceFromPermission maps one permission request onto the card the
// user answers it with.
//
// asID names the AgentSession that holds the request; chatID names
// the conversation. A request the bridge answers by key carries that
// key into the card id, so a click comes back to the request it was
// raised for. A request without a key gets a card id that claims no
// request.
//
// The returned card is a projection of the request: the same request
// always yields the same card apart from the card id, which carries a
// per-card nonce so two cards of the same request do not overwrite
// each other in a channel's in-flight map.
func ChoiceFromPermission(chatID, asID string, req *agent.AgentPermissionRequest) *Choice {
	if req == nil {
		return nil
	}
	isQuestion := req.Kind == agent.PermissionKindQuestion || len(req.Questions) > 0
	title := "Waiting for approval"
	kind := ChoiceKindPermission
	if isQuestion {
		title = "Action Needed"
		kind = ChoiceKindQuestion
	}
	card := &Choice{
		RequestID: permissionRequestID(chatID, asID, req),
		Kind:      kind,
		Title:     title,
		Body:      permissionBody(req),
		Options:   permissionChoiceOptions(req),
	}
	if n := len(req.Questions); n > 0 {
		card.Title = "Action Needed"
		card.Kind = ChoiceKindQuestion
		card.Questions = make([]ChoiceQuestion, n)
		for i, q := range req.Questions {
			card.Questions[i] = ChoiceQuestion{
				ID:       q.ID,
				Header:   q.Header,
				Question: q.Question,
				Options:  ChoiceOptionsFromLabels(q.Options),
				Multi:    q.Multi,
				Required: q.Required,
			}
		}
		card.Options = append([]ChoiceOption(nil), card.Questions[0].Options...)
	}
	return card
}

// permissionBody is the card's text line: the tool, plus the action
// when the agent described one. A request without an action (ACP's
// questionnaire-over-permission path) has nothing to add, so the
// separator would dangle.
func permissionBody(req *agent.AgentPermissionRequest) string {
	if req.Action == "" {
		return req.Tool
	}
	return req.Tool + ": " + req.Action
}

// permissionRequestID is the correlation token the card carries
// back on click. A bridge that keys its pending requests supplies
// the key, and the token scopes it to the AgentSession that holds
// the request plus this one card; a bridge without a key, or a
// caller that cannot name the session, gets a token that is unique
// to this card and claims no request.
func permissionRequestID(chatID, asID string, req *agent.AgentPermissionRequest) string {
	if id := agent.KeyedChoiceRequestID(asID, req.RequestID); id != "" {
		return id
	}
	return fmt.Sprintf("perm:%s:%s", chatID, agent.CardNonce())
}

// permissionChoiceOptions maps a permission request onto card
// buttons: the label is what the agent calls the option, the id is
// what it wants back. A bridge that offers one string per option
// leaves OptionIDs empty and the answer is the label itself.
func permissionChoiceOptions(req *agent.AgentPermissionRequest) []ChoiceOption {
	if len(req.Options) == 0 {
		return nil
	}
	ids := req.OptionIDs
	if len(ids) != len(req.Options) {
		ids = nil
	}
	out := make([]ChoiceOption, len(req.Options))
	for i, label := range req.Options {
		id := label
		if ids != nil && ids[i] != "" {
			id = ids[i]
		}
		out[i] = ChoiceOption{ID: id, Label: label}
	}
	return out
}
