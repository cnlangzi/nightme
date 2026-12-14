// Tests for the questionnaire channel.
//
// MiniMax Code sends a questionnaire as one elicitation/create request
// whose requestedSchema describes every step. The tests below pin the
// mapping of that schema onto the question card, the encoding of the
// user's answer back into the elicitation result, and the fallbacks
// that keep a request this bridge cannot answer harmless.

package mcode

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/acp"
	"github.com/cnlangzi/nightme/internal/messages"
)

// questionnaireRequest is the elicitation request of a questionnaire
// with four steps: a required single-select step, a step with a
// free-text companion, a multi-select step and a free-text step.
//
// The wire shape is mcode's own: the properties keep the order the
// agent wrote the steps in, the companion of a step is named after it,
// and the required list holds the steps the agent insists on.
const questionnaireRequest = `{
  "mode": "form",
  "sessionId": "mvs_1",
  "message": "MiniMax Code needs your input",
  "requestedSchema": {
    "type": "object",
    "properties": {
      "target": {
        "type": "string",
        "title": "Which target?",
        "oneOf": [
          {"const": "linux", "title": "Linux"},
          {"const": "macos", "title": "macOS"}
        ]
      },
      "env": {
        "type": "string",
        "title": "Which environment?",
        "oneOf": [
          {"const": "dev", "title": "Development"},
          {"const": "prod", "title": "Production"}
        ]
      },
      "env__other": {
        "type": "string",
        "title": "Which environment? — Other",
        "description": "Type another environment"
      },
      "regions": {
        "type": "array",
        "title": "Which regions?",
        "items": {"anyOf": [
          {"const": "eu", "title": "Europe"},
          {"const": "us", "title": "United States"}
        ]}
      },
      "notes": {
        "type": "string",
        "title": "Anything else?"
      }
    },
    "required": ["target"]
  }
}`

// elicitationRun is what one elicitation request produced.
type elicitationRun struct {
	// request is the card the request became — nil when the request
	// was answered with an error instead.
	request *agent.AgentPermissionRequest
	// result is the answer the card encoded.
	result map[string]any
	// encodeErr is the error the card's encoder reported.
	encodeErr error
	// respondErr is the error the request was answered with.
	respondErr error
	// responded reports whether the request was answered at all.
	responded bool
}

// runElicitation feeds one request to the handler and answers the
// card with the given answer.
func runElicitation(t *testing.T, params, answer string) elicitationRun {
	t.Helper()
	return runElicitationWithID(t, params, answer, "9")
}

// runElicitationWithID feeds one request that carries the given
// JSON-RPC id. An empty id models a notification: the bridge's
// respond callback falls back to the request's id and writes nothing
// when there is none.
func runElicitationWithID(t *testing.T, params, answer, requestID string) elicitationRun {
	t.Helper()
	var run elicitationRun
	view := &acp.SessionView{
		AskUser: func(req *agent.AgentPermissionRequest, encode func(string) (any, error)) bool {
			run.request = req
			encoded, err := encode(answer)
			run.encodeErr = err
			result, ok := encoded.(map[string]any)
			if ok {
				run.result = result
			}
			return true
		},
	}
	handled := NewMethodHandler(view)(elicitationCreateMethod, json.RawMessage(params),
		func(id json.RawMessage, result any, err error) bool {
			if len(id) == 0 {
				id = json.RawMessage(requestID)
			}
			if len(id) == 0 {
				return true
			}
			run.responded = true
			run.respondErr = err
			return true
		})
	if !handled {
		t.Fatal("handler did not claim the elicitation request")
	}
	return run
}

// answerBatch encodes a batch of answers the way the chat channels
// do.
func answerBatch(t *testing.T, picks ...messages.QuestionPick) string {
	t.Helper()
	batch := messages.EncodeQuestionPicks(picks)
	if batch == "" {
		t.Fatal("EncodeQuestionPicks returned an empty payload")
	}
	return batch
}

// TestElicitation_MapsSchemaToQuestions pins the mapping of the
// requested schema onto the question card: one question per step, in
// the order the properties have in the schema, with the companion
// property folded into the step it belongs to.
func TestElicitation_MapsSchemaToQuestions(t *testing.T) {
	run := runElicitation(t, questionnaireRequest, answerBatch(t,
		messages.QuestionPick{ID: "target", Selected: []string{"Linux"}},
	))
	if run.responded {
		t.Fatal("the request was answered with an error instead of a card")
	}
	if run.request == nil {
		t.Fatal("no question card was raised")
	}
	if run.request.Tool != "AskUserQuestion" {
		t.Errorf("card tool = %q, want AskUserQuestion", run.request.Tool)
	}
	if run.request.Kind != agent.PermissionKindQuestion {
		t.Errorf("card kind = %q, want %q", run.request.Kind, agent.PermissionKindQuestion)
	}
	if run.request.Action != "MiniMax Code needs your input" {
		t.Errorf("card action = %q, want the request's message", run.request.Action)
	}
	want := []agent.AgentPermissionQuestion{
		{ID: "target", Question: "Which target?", Options: []string{"Linux", "macOS"}, Required: true},
		{ID: "env", Question: "Which environment?", Options: []string{"Development", "Production"}},
		{ID: "regions", Question: "Which regions?", Options: []string{"Europe", "United States"}, Multi: true},
		{ID: "notes", Question: "Anything else?"},
	}
	if !reflect.DeepEqual(run.request.Questions, want) {
		t.Errorf("card questions = %+v, want %+v", run.request.Questions, want)
	}
	if !reflect.DeepEqual(run.request.Options, []string{"Linux", "macOS"}) {
		t.Errorf("card options = %v, want the first question's labels", run.request.Options)
	}
}

// TestElicitation_AnswerCarriesOptionIDs pins that the answer carries
// the option ids the agent offered, not the labels the user read.
func TestElicitation_AnswerCarriesOptionIDs(t *testing.T) {
	run := runElicitation(t, questionnaireRequest, answerBatch(t,
		messages.QuestionPick{ID: "target", Selected: []string{"Linux"}},
	))
	if run.encodeErr != nil {
		t.Fatalf("encode: %v", run.encodeErr)
	}
	content, ok := run.result["content"].(map[string]any)
	if !ok {
		t.Fatalf("result = %v, want a content object", run.result)
	}
	if got := content["target"]; got != "linux" {
		t.Errorf("content[target] = %v, want linux", got)
	}
	for _, label := range []string{"Linux", "macOS", "Development", "Production", "Europe"} {
		if strings.Contains(mustJSON(t, content), label) {
			t.Errorf("content = %v, want no option label in it", content)
		}
	}
}

// TestElicitation_AnswerCarriesMultiAndFreeText pins that a
// multi-select step and a free-text answer both reach the agent: the
// multi step as an array of option ids, the free text in the
// companion property of its step.
func TestElicitation_AnswerCarriesMultiAndFreeText(t *testing.T) {
	run := runElicitation(t, questionnaireRequest, answerBatch(t,
		messages.QuestionPick{ID: "target", Selected: []string{"Linux"}},
		messages.QuestionPick{ID: "env", Custom: "staging"},
		messages.QuestionPick{ID: "regions", Selected: []string{"Europe", "United States"}},
	))
	if run.encodeErr != nil {
		t.Fatalf("encode: %v", run.encodeErr)
	}
	content, ok := run.result["content"].(map[string]any)
	if !ok {
		t.Fatalf("result = %v, want a content object", run.result)
	}
	if got := content["env__other"]; got != "staging" {
		t.Errorf("content[env__other] = %v, want staging", got)
	}
	regions, ok := content["regions"].([]string)
	if !ok {
		t.Fatalf("content[regions] = %v, want an array of option ids", content["regions"])
	}
	if !reflect.DeepEqual(regions, []string{"eu", "us"}) {
		t.Errorf("content[regions] = %v, want [eu us]", regions)
	}
}

// TestElicitation_SkippedStepHasNoKey pins that a step the user left
// alone is absent from the answer.
func TestElicitation_SkippedStepHasNoKey(t *testing.T) {
	run := runElicitation(t, questionnaireRequest, answerBatch(t,
		messages.QuestionPick{ID: "target", Selected: []string{"macOS"}},
		messages.QuestionPick{ID: "notes"},
	))
	if run.encodeErr != nil {
		t.Fatalf("encode: %v", run.encodeErr)
	}
	content, ok := run.result["content"].(map[string]any)
	if !ok {
		t.Fatalf("result = %v, want a content object", run.result)
	}
	for _, key := range []string{"env", "env__other", "regions", "notes"} {
		if _, ok := content[key]; ok {
			t.Errorf("content[%s] = %v, want the key to be absent", key, content[key])
		}
	}
}

// TestElicitation_RequiredStepWithoutAnswerDeclines pins that a
// questionnaire with an unanswered required step is declined rather
// than accepted with a hole in it: mcode rejects a partial answer and
// dismisses the whole questionnaire.
func TestElicitation_RequiredStepWithoutAnswerDeclines(t *testing.T) {
	run := runElicitation(t, questionnaireRequest, answerBatch(t,
		messages.QuestionPick{ID: "env", Selected: []string{"Development"}},
	))
	if run.encodeErr != nil {
		t.Fatalf("encode: %v", run.encodeErr)
	}
	if run.result["action"] != "decline" {
		t.Errorf("result = %v, want a decline", run.result)
	}
	if _, ok := run.result["content"]; ok {
		t.Errorf("result = %v, want no content on a decline", run.result)
	}
}

// TestElicitation_DeclineEncoder pins the answer a questionnaire
// nobody answered gets: mcode reads the decline as the user's
// refusal and ends the round instead of waiting for an answer that
// never comes.
func TestElicitation_DeclineEncoder(t *testing.T) {
	run := runElicitation(t, questionnaireRequest, "")
	if run.request == nil {
		t.Fatal("no question card was raised")
	}
	if run.request.Decline == nil {
		t.Fatal("the questionnaire carries no decline encoder")
	}
	result, err := run.request.Decline()
	if err != nil {
		t.Fatalf("decline: %v", err)
	}
	declined, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("decline = %v, want an object", result)
	}
	if declined["action"] != "decline" {
		t.Errorf("decline = %v, want a decline", declined)
	}
	if _, ok := declined["content"]; ok {
		t.Errorf("decline = %v, want no content", declined)
	}
}

// TestElicitation_PlainAnswerNamesAnOption pins that a plain answer
// that names an option answers the step that offers it: the chat
// sends the label of the clicked button, and the label belongs to
// one option.
func TestElicitation_PlainAnswerNamesAnOption(t *testing.T) {
	run := runElicitation(t, questionnaireRequest, "macOS")
	if run.encodeErr != nil {
		t.Fatalf("encode: %v", run.encodeErr)
	}
	content, ok := run.result["content"].(map[string]any)
	if !ok {
		t.Fatalf("result = %v, want a content object", run.result)
	}
	if got := content["target"]; got != "macos" {
		t.Errorf("content[target] = %v, want macos", got)
	}
}

// TestElicitation_ContentValuesAreStringsOrArrays pins the shape of
// the answer: the agent reads strings and arrays of strings, nothing
// else.
func TestElicitation_ContentValuesAreStringsOrArrays(t *testing.T) {
	run := runElicitation(t, questionnaireRequest, answerBatch(t,
		messages.QuestionPick{ID: "target", Selected: []string{"Linux"}},
		messages.QuestionPick{ID: "env", Custom: "staging"},
		messages.QuestionPick{ID: "regions", Selected: []string{"Europe"}},
		messages.QuestionPick{ID: "notes", Custom: "ship it"},
	))
	if run.encodeErr != nil {
		t.Fatalf("encode: %v", run.encodeErr)
	}
	content, ok := run.result["content"].(map[string]any)
	if !ok {
		t.Fatalf("result = %v, want a content object", run.result)
	}
	for key, value := range content {
		switch value.(type) {
		case string, []string:
		default:
			t.Errorf("content[%s] = %T, want a string or an array of strings", key, value)
		}
	}
}

// TestElicitation_UnattendedAnswerTakesFirstOptionOfEveryStep pins
// the answer of a turn nobody is there to answer: every step takes
// its first option.
func TestElicitation_UnattendedAnswerTakesFirstOptionOfEveryStep(t *testing.T) {
	run := runElicitation(t, questionnaireRequest, "Linux")
	if run.encodeErr != nil {
		t.Fatalf("encode: %v", run.encodeErr)
	}
	content, ok := run.result["content"].(map[string]any)
	if !ok {
		t.Fatalf("result = %v, want a content object", run.result)
	}
	if got := content["target"]; got != "linux" {
		t.Errorf("content[target] = %v, want linux", got)
	}
	if got := content["env"]; got != "dev" {
		t.Errorf("content[env] = %v, want dev", got)
	}
	regions, ok := content["regions"].([]string)
	if !ok || !reflect.DeepEqual(regions, []string{"eu"}) {
		t.Errorf("content[regions] = %v, want [eu]", content["regions"])
	}
}

// TestElicitation_UnattendedAnswerDeclinesWhenARequiredStepHasNoOption
// pins the other half of the unattended answer: a required step
// without options cannot be answered, so the questionnaire is
// declined instead of accepted with a hole in it.
func TestElicitation_UnattendedAnswerDeclinesWhenARequiredStepHasNoOption(t *testing.T) {
	request := `{"mode":"form","message":"m","requestedSchema":{"type":"object","properties":{
	  "notes":{"type":"string","title":"Anything else?"}},"required":["notes"]}}`
	run := runElicitation(t, request, "Allow once")
	if run.encodeErr != nil {
		t.Fatalf("encode: %v", run.encodeErr)
	}
	if run.result["action"] != "decline" {
		t.Errorf("result = %v, want a decline", run.result)
	}
}

// TestElicitation_UnsupportedModeAnswersWithError pins that a request
// this bridge cannot answer is answered with a JSON-RPC error: the
// error is what sends mcode back to the permission channel.
func TestElicitation_UnsupportedModeAnswersWithError(t *testing.T) {
	request := `{"mode":"url","sessionId":"mvs_1","url":"https://example.com"}`
	run := runElicitation(t, request, "")
	if !run.responded {
		t.Fatal("the request was not answered")
	}
	if run.respondErr == nil {
		t.Error("the request was answered with a result, want a JSON-RPC error")
	}
	if run.request != nil {
		t.Error("an unsupported mode raised a question card")
	}
}

// TestElicitation_UnparsableParamsAnswerWithError pins the same
// fallback for a request the bridge cannot read.
func TestElicitation_UnparsableParamsAnswerWithError(t *testing.T) {
	run := runElicitation(t, `{"mode":`, "")
	if !run.responded {
		t.Fatal("the request was not answered")
	}
	if run.respondErr == nil {
		t.Error("the request was answered with a result, want a JSON-RPC error")
	}
}

// TestElicitation_EmptySchemaAnswersWithError pins that a schema with
// no properties is an error rather than an empty card.
func TestElicitation_EmptySchemaAnswersWithError(t *testing.T) {
	request := `{"mode":"form","message":"m","requestedSchema":{"type":"object","properties":{}}}`
	run := runElicitation(t, request, "")
	if !run.responded {
		t.Fatal("the request was not answered")
	}
	if run.respondErr == nil {
		t.Error("the request was answered with a result, want a JSON-RPC error")
	}
	if run.request != nil {
		t.Error("an empty schema raised a question card")
	}
}

// TestElicitation_NoCardAvailableAnswersWithError pins that a
// request that cannot become a card is answered with an error: the
// error is what sends mcode back to the permission channel.
func TestElicitation_NoCardAvailableAnswersWithError(t *testing.T) {
	var run elicitationRun
	handled := NewMethodHandler(&acp.SessionView{})(elicitationCreateMethod, json.RawMessage(questionnaireRequest),
		func(id json.RawMessage, result any, err error) bool {
			run.responded = true
			run.respondErr = err
			return true
		})
	if !handled {
		t.Fatal("handler did not claim the elicitation request")
	}
	if !run.responded {
		t.Fatal("the request was not answered")
	}
	if run.respondErr == nil {
		t.Error("the request was answered with a result, want a JSON-RPC error")
	}
}

// TestElicitation_CompleteIsNotAnswered pins that the notification
// that ends a questionnaire is not answered: it carries no id, so
// the bridge writes no frame for it.
func TestElicitation_CompleteIsNotAnswered(t *testing.T) {
	view := &acp.SessionView{
		AskUser: func(req *agent.AgentPermissionRequest, encode func(string) (any, error)) bool {
			t.Error("the completion notification raised a question card")
			return true
		},
	}
	answered := false
	handled := NewMethodHandler(view)(elicitationCompleteMethod, json.RawMessage(`{"elicitationId":"e1"}`),
		func(id json.RawMessage, result any, err error) bool {
			// The bridge falls back to the request's id, which a
			// notification does not have.
			if len(id) > 0 {
				answered = true
			}
			return true
		})
	if !handled {
		t.Error("the completion notification was not claimed")
	}
	if answered {
		t.Error("the completion notification was answered")
	}
}

// TestElicitation_CompleteAsRequestIsAnswered pins that an agent
// that sends the completion as a request gets an answer: a claimed
// request without a reply leaves the agent waiting.
func TestElicitation_CompleteAsRequestIsAnswered(t *testing.T) {
	view := &acp.SessionView{
		AskUser: func(req *agent.AgentPermissionRequest, encode func(string) (any, error)) bool {
			t.Error("the completion notification raised a question card")
			return true
		},
	}
	answered := false
	handled := NewMethodHandler(view)(elicitationCompleteMethod, json.RawMessage(`{"elicitationId":"e1"}`),
		func(id json.RawMessage, result any, err error) bool {
			if len(id) == 0 {
				id = json.RawMessage("11")
			}
			answered = true
			return true
		})
	if !handled {
		t.Error("the completion notification was not claimed")
	}
	if !answered {
		t.Error("the completion request was not answered")
	}
}

// TestElicitation_OtherMethodIsNotClaimed pins that the handler leaves
// the methods it does not know to the generic acp bridge.
func TestElicitation_OtherMethodIsNotClaimed(t *testing.T) {
	view := &acp.SessionView{}
	if NewMethodHandler(view)("session/update", json.RawMessage(`{}`), nil) {
		t.Error("the handler claimed a method that is not its own")
	}
}

// TestElicitation_CompanionNameCollision pins that the companion of a
// step is recognized by the name the schema carries, not by one the
// bridge rebuilds: mcode appends a "_" when the name it wants is
// taken by another step.
//
// The schema is the shape mcode emits for two steps whose ids
// collide: "env" and "env__other", both allowing a free-text answer.
// The companion of "env" is "env__other_" and the companion of
// "env__other" is "env__other__other".
func TestElicitation_CompanionNameCollision(t *testing.T) {
	request := `{"mode":"form","message":"m","requestedSchema":{"type":"object","properties":{
	  "env":{"type":"string","title":"Which environment?","oneOf":[{"const":"dev","title":"Development"}]},
	  "env__other_":{"type":"string","title":"Which environment? — Other"},
	  "env__other":{"type":"string","title":"Which other environment?","oneOf":[{"const":"stage","title":"Staging"}]},
	  "env__other__other":{"type":"string","title":"Which other environment? — Other"}}}}`
	run := runElicitation(t, request, answerBatch(t,
		messages.QuestionPick{ID: "env", Custom: "staging"},
		messages.QuestionPick{ID: "env__other", Custom: "canary"},
	))
	if run.encodeErr != nil {
		t.Fatalf("encode: %v", run.encodeErr)
	}
	content, ok := run.result["content"].(map[string]any)
	if !ok {
		t.Fatalf("result = %v, want a content object", run.result)
	}
	if got := content["env__other_"]; got != "staging" {
		t.Errorf("content[env__other_] = %v, want staging", got)
	}
	if got := content["env__other__other"]; got != "canary" {
		t.Errorf("content[env__other__other] = %v, want canary", got)
	}
	want := []string{"env", "env__other"}
	if len(run.request.Questions) != len(want) {
		t.Fatalf("card questions = %+v, want %v", run.request.Questions, want)
	}
	for i, id := range want {
		if run.request.Questions[i].ID != id {
			t.Errorf("card question %d = %q, want %q", i, run.request.Questions[i].ID, id)
		}
	}
}

// TestElicitation_CompanionResolutionIsStable pins that the same
// schema always yields the same companion: the outcome must not
// depend on Go's map order.
func TestElicitation_CompanionResolutionIsStable(t *testing.T) {
	request := `{"mode":"form","message":"m","requestedSchema":{"type":"object","properties":{
	  "env":{"type":"string","title":"Which environment?","oneOf":[{"const":"dev","title":"Development"}]},
	  "env__other":{"type":"string","title":"Which environment? — Other"},
	  "env__other_":{"type":"string","title":"Which environment? — Other"}}}}`
	var first map[string]any
	for range 200 {
		run := runElicitation(t, request, answerBatch(t,
			messages.QuestionPick{ID: "env", Custom: "staging"},
		))
		if run.encodeErr != nil {
			t.Fatalf("encode: %v", run.encodeErr)
		}
		content, ok := run.result["content"].(map[string]any)
		if !ok {
			t.Fatalf("result = %v, want a content object", run.result)
		}
		if first == nil {
			first = content
			continue
		}
		if !reflect.DeepEqual(first, content) {
			t.Fatalf("content = %v, want the same answer every time (%v)", content, first)
		}
	}
}

// TestElicitation_StepNamedLikeACompanion pins that a step whose own
// id ends in "__other" is a question of its own: the name a property
// carries says nothing about what it is.
func TestElicitation_StepNamedLikeACompanion(t *testing.T) {
	request := `{"mode":"form","message":"m","requestedSchema":{"type":"object","properties":{
	  "env":{"type":"string","title":"Which environment?","oneOf":[{"const":"dev","title":"Development"}]},
	  "env__other":{"type":"string","title":"Which other environment?","oneOf":[{"const":"stage","title":"Staging"}]},
	  "env__other_":{"type":"string","title":"Which environment? — Other"}}}}`
	run := runElicitation(t, request, answerBatch(t,
		messages.QuestionPick{ID: "env__other", Selected: []string{"Staging"}},
	))
	if run.encodeErr != nil {
		t.Fatalf("encode: %v", run.encodeErr)
	}
	want := []string{"env", "env__other"}
	if len(run.request.Questions) != len(want) {
		t.Fatalf("card questions = %+v, want %v", run.request.Questions, want)
	}
	for i, id := range want {
		if run.request.Questions[i].ID != id {
			t.Errorf("card question %d = %q, want %q", i, run.request.Questions[i].ID, id)
		}
	}
	content, ok := run.result["content"].(map[string]any)
	if !ok {
		t.Fatalf("result = %v, want a content object", run.result)
	}
	if got := content["env__other"]; got != "stage" {
		t.Errorf("content[env__other] = %v, want stage", got)
	}
}

// TestElicitation_FreeTextStepNamedLikeACompanion pins that a step
// whose own id ends in "__other" and that takes no choices is a
// question too: only the name mcode padded is the companion.
func TestElicitation_FreeTextStepNamedLikeACompanion(t *testing.T) {
	request := `{"mode":"form","message":"m","requestedSchema":{"type":"object","properties":{
	  "env":{"type":"string","title":"Which environment?","oneOf":[{"const":"dev","title":"Development"}]},
	  "env__other_":{"type":"string","title":"Which environment? — Other"},
	  "env__other":{"type":"string","title":"Which other environment?"}}}}`
	run := runElicitation(t, request, answerBatch(t,
		messages.QuestionPick{ID: "env__other", Custom: "canary"},
	))
	if run.encodeErr != nil {
		t.Fatalf("encode: %v", run.encodeErr)
	}
	want := []string{"env", "env__other"}
	if len(run.request.Questions) != len(want) {
		t.Fatalf("card questions = %+v, want %v", run.request.Questions, want)
	}
	for i, id := range want {
		if run.request.Questions[i].ID != id {
			t.Errorf("card question %d = %q, want %q", i, run.request.Questions[i].ID, id)
		}
	}
	content, ok := run.result["content"].(map[string]any)
	if !ok {
		t.Fatalf("result = %v, want a content object", run.result)
	}
	if got := content["env__other"]; got != "canary" {
		t.Errorf("content[env__other] = %v, want canary", got)
	}
}

// mustJSON renders a value as JSON for a failure message.
func mustJSON(t *testing.T, value any) string {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}
