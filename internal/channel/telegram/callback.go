package telegram

import (
	"context"
	"errors"
	"strconv"
	"strings"

	commandServices "github.com/cnlangzi/nightme/internal/command/services"
	"github.com/cnlangzi/nightme/internal/messages"
)

// handleCallbackQuery is the entry point for every telegram
// inline_keyboard click. Telegram only allows ONE callback_data
// string per button (<= 64 bytes), so we encode:
//   - "c:<shortRequestID>:<optionIndex>" - option click
//   - "t:<shortRequestID>:<optionIndex>" - multi-select option toggle
//   - "s:<shortRequestID>"               - multi-select submit
//   - "i:<shortRequestID>"               - "Type your answer" click
//
// Telegram also delivers CallbackQuery.Message which carries the
// MessageID of the prompt; we use it to recover the choice state
// when the short request id maps to multiple candidates.
//
// Permission / Question clicks are dispatched as
// InboundMessage.Action so the existing permission /
// AskUserQuestion machinery picks them up unchanged. Decision
// clicks (gtw) are dispatched as InboundMessage.Reaction so the
// gtw ReactionRouter picks them up unchanged. This mirrors the
// Feishu adapter's split.
func (a *Adapter) handleCallbackQuery(ctx context.Context, callback *CallbackQuery) {
	if callback == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil && a.logger != nil {
			a.logger.Error("telegram: handleCallbackQuery panicked", "panic", r)
		}
	}()
	data := strings.TrimSpace(callback.Data)
	if data == "" {
		a.answerCallback(ctx, callback.ID, "", false)
		return
	}
	// The kind comes first; the rest is the kind's own payload. The
	// run card's action may hold a colon of its own, so it is not
	// split further.
	kind, rest, ok := strings.Cut(data, ":")
	if !ok {
		a.answerCallback(ctx, callback.ID, "Unsupported action", true)
		return
	}
	switch kind {
	case "c":
		shortRequestID, optionIndex, found := strings.Cut(rest, ":")
		if !found {
			a.answerCallback(ctx, callback.ID, "Unsupported action", true)
			return
		}
		a.handleChoiceClick(ctx, callback, shortRequestID, optionIndex)
	case "t":
		shortRequestID, optionIndex, found := strings.Cut(rest, ":")
		if !found {
			a.answerCallback(ctx, callback.ID, "Unsupported action", true)
			return
		}
		a.handleChoiceToggle(ctx, callback, shortRequestID, optionIndex)
	case "s":
		a.handleChoiceSubmit(ctx, callback, rest)
	case "i":
		a.handleInputClick(ctx, callback, rest)
	default:
		a.answerCallback(ctx, callback.ID, "Unsupported action", true)
	}
}

// handleChoiceClick processes an inline_keyboard option click.
func (a *Adapter) handleChoiceClick(ctx context.Context, callback *CallbackQuery, shortRequestID, optionIndexStr string) {
	requestID := a.resolveRequestID(shortRequestID, callback)
	state, ok := a.state.choiceByRequestID(requestID)
	if !ok {
		a.answerCallback(ctx, callback.ID, "This prompt has expired", true)
		return
	}
	if state.Settled {
		a.answerCallback(ctx, callback.ID, "Already settled", true)
		return
	}
	optionIndex, err := strconv.Atoi(optionIndexStr)
	if err != nil {
		a.answerCallback(ctx, callback.ID, "Invalid option", true)
		return
	}
	if optionIndex < 0 {
		a.answerCallback(ctx, callback.ID, "Invalid option", true)
		return
	}
	options := state.Choice.Options
	questionStep := -1
	if len(state.Choice.Questions) > 0 {
		if state.Step >= len(state.Choice.Questions) {
			a.answerCallback(ctx, callback.ID, "Prompt is complete", true)
			return
		}
		questionStep = state.Step
		options = state.Choice.Questions[state.Step].Options
	}
	if optionIndex >= len(options) {
		a.answerCallback(ctx, callback.ID, "Invalid option", true)
		return
	}
	option := options[optionIndex]
	switch state.Choice.Kind {
	case messages.ChoiceKindPermission:
		a.handlePermissionClick(ctx, callback, state, option)
	case messages.ChoiceKindQuestion:
		if questionStep < 0 {
			// A question with a flat list of options has no wizard to
			// walk: the click is the answer.
			a.handlePermissionClick(ctx, callback, state, option)
			return
		}
		a.handleQuestionClick(ctx, callback, state, option, questionStep)
	case messages.ChoiceKindDecision:
		a.handleDecisionClick(ctx, callback, state, option)
	default:
		a.answerCallback(ctx, callback.ID, "Unsupported choice", true)
	}
}

// handlePermissionClick is the simple one-shot path.
func (a *Adapter) handlePermissionClick(ctx context.Context, callback *CallbackQuery, state *ChoiceState, option messages.ChoiceOption) {
	a.markSettled(state, option.ID)
	a.answerCallback(ctx, callback.ID, "Recorded", false)
	a.publishAction(state.ChatID, state.RequestID, option.ID, callback)
}

// handleQuestionClick advances the AskUserQuestion wizard one step.
func (a *Adapter) handleQuestionClick(ctx context.Context, callback *CallbackQuery, state *ChoiceState, option messages.ChoiceOption, questionStep int) {
	if questionStep < 0 || questionStep >= len(state.Choice.Questions) {
		a.answerCallback(ctx, callback.ID, "Invalid question", true)
		return
	}
	if state.Choice.Questions[questionStep].Multi {
		// A multi-select question never advances on an option click.
		a.toggleMultiPick(ctx, state, option)
		a.answerCallback(ctx, callback.ID, "Recorded", false)
		return
	}
	for len(state.Picks) <= questionStep {
		state.Picks = append(state.Picks, "")
	}
	state.Picks[questionStep] = option.ID
	if questionStep+1 < len(state.Choice.Questions) {
		state.Step = questionStep + 1
		if err := a.state.putChoice(state); err != nil && a.logger != nil {
			a.logger.Warn("telegram: put choice state failed", "request_id", state.RequestID, "err", err)
		}
		text := renderChoice(state)
		keyboard := a.choiceKeyboard(state)
		if err := a.editTelegramMessage(ctx, rawChatIDFromSession(state.ChatID), state.MessageID, text, keyboard); err != nil && a.logger != nil {
			a.logger.Warn("telegram: edit choice failed", "request_id", state.RequestID, "err", err)
		}
		a.answerCallback(ctx, callback.ID, "Recorded", false)
		return
	}
	batch := buildQuestionBatch(state.Choice.Questions, state.Picks)
	if batch != "" {
		a.markSettled(state, batch)
		a.answerCallback(ctx, callback.ID, "Recorded", false)
		a.publishAction(state.ChatID, state.RequestID, batch, callback)
		return
	}
	a.markSettled(state, "")
	a.answerCallback(ctx, callback.ID, "All questions skipped", false)
	a.publishAction(state.ChatID, state.RequestID, "", callback)
}

// handleChoiceToggle flips one option of a multi-select question. The
// click never advances the wizard and never produces an inbound
// answer — the keyboard is redrawn so the user can keep picking.
func (a *Adapter) handleChoiceToggle(ctx context.Context, callback *CallbackQuery, shortRequestID, optionIndexStr string) {
	state, option, ok := a.resolveMultiOption(ctx, callback, shortRequestID, optionIndexStr)
	if !ok {
		return
	}
	a.toggleMultiPick(ctx, state, option)
	a.answerCallback(ctx, callback.ID, "Recorded", false)
}

// toggleMultiPick flips one option of the current multi-select
// question and repaints the keyboard.
func (a *Adapter) toggleMultiPick(ctx context.Context, state *ChoiceState, option messages.ChoiceOption) {
	ensurePickSlot(state)
	selected := messages.ToggleQuestionSelection(multiSelection(state), option.ID)
	state.Picks[state.Step] = messages.StoreQuestionMulti(selected, multiCustom(state))
	if err := a.state.putChoice(state); err != nil && a.logger != nil {
		a.logger.Warn("telegram: put choice state failed", "request_id", state.RequestID, "err", err)
	}
	a.redrawChoice(ctx, state)
}

// handleChoiceSubmit commits the picks of a multi-select question and
// advances the wizard. The last question produces the nm-q: batch.
func (a *Adapter) handleChoiceSubmit(ctx context.Context, callback *CallbackQuery, shortRequestID string) {
	requestID := a.resolveRequestID(shortRequestID, callback)
	state, ok := a.state.choiceByRequestID(requestID)
	if !ok {
		a.answerCallback(ctx, callback.ID, "This prompt has expired", true)
		return
	}
	if state.Settled {
		a.answerCallback(ctx, callback.ID, "Already settled", true)
		return
	}
	if len(state.Choice.Questions) == 0 || state.Step >= len(state.Choice.Questions) {
		a.answerCallback(ctx, callback.ID, "Prompt is complete", true)
		return
	}
	question := state.Choice.Questions[state.Step]
	if !question.Multi {
		// A stale Submit from the previous step must not answer the
		// current one.
		a.answerCallback(ctx, callback.ID, "Unsupported action", true)
		return
	}
	ensurePickSlot(state)
	selected := multiSelection(state)
	custom := multiCustom(state)
	if len(selected) == 0 && custom == "" {
		if question.Required {
			a.answerCallback(ctx, callback.ID, "Select at least one option", true)
			return
		}
		state.Picks[state.Step] = ""
	} else {
		state.Picks[state.Step] = messages.StoreQuestionMulti(selected, custom)
	}
	if state.Step+1 < len(state.Choice.Questions) {
		state.Step++
		if err := a.state.putChoice(state); err != nil && a.logger != nil {
			a.logger.Warn("telegram: put choice state failed", "request_id", state.RequestID, "err", err)
		}
		a.redrawChoice(ctx, state)
		a.answerCallback(ctx, callback.ID, "Recorded", false)
		return
	}
	batch, narrowed := buildQuestionPicks(state.Choice.Questions, state.Picks)
	if batch != "" {
		a.markSettled(state, batch)
		a.answerCallback(ctx, callback.ID, batchToast(narrowed), false)
		a.publishAction(state.ChatID, state.RequestID, batch, callback)
		return
	}
	a.markSettled(state, "")
	a.answerCallback(ctx, callback.ID, "All questions skipped", false)
	a.publishAction(state.ChatID, state.RequestID, "", callback)
}

// resolveMultiOption looks up the state and the clicked option of a
// multi-select question. It answers the callback itself when the
// click does not belong to a multi-select question.
func (a *Adapter) resolveMultiOption(ctx context.Context, callback *CallbackQuery, shortRequestID, optionIndexStr string) (*ChoiceState, messages.ChoiceOption, bool) {
	requestID := a.resolveRequestID(shortRequestID, callback)
	state, ok := a.state.choiceByRequestID(requestID)
	if !ok {
		a.answerCallback(ctx, callback.ID, "This prompt has expired", true)
		return nil, messages.ChoiceOption{}, false
	}
	if state.Settled {
		a.answerCallback(ctx, callback.ID, "Already settled", true)
		return nil, messages.ChoiceOption{}, false
	}
	if len(state.Choice.Questions) == 0 || state.Step >= len(state.Choice.Questions) {
		a.answerCallback(ctx, callback.ID, "Prompt is complete", true)
		return nil, messages.ChoiceOption{}, false
	}
	question := state.Choice.Questions[state.Step]
	if !question.Multi {
		a.answerCallback(ctx, callback.ID, "Unsupported action", true)
		return nil, messages.ChoiceOption{}, false
	}
	optionIndex, err := strconv.Atoi(optionIndexStr)
	if err != nil || optionIndex < 0 || optionIndex >= len(question.Options) {
		a.answerCallback(ctx, callback.ID, "Invalid option", true)
		return nil, messages.ChoiceOption{}, false
	}
	return state, question.Options[optionIndex], true
}

// redrawChoice repaints the prompt card with the current keyboard.
func (a *Adapter) redrawChoice(ctx context.Context, state *ChoiceState) {
	text := renderChoice(state)
	keyboard := a.choiceKeyboard(state)
	if err := a.editTelegramMessage(ctx, rawChatIDFromSession(state.ChatID), state.MessageID, text, keyboard); err != nil && a.logger != nil {
		a.logger.Warn("telegram: edit choice failed", "request_id", state.RequestID, "err", err)
	}
}

// ensurePickSlot grows the pick slots so the current step has one.
func ensurePickSlot(state *ChoiceState) {
	if state == nil {
		return
	}
	for len(state.Picks) <= state.Step {
		state.Picks = append(state.Picks, "")
	}
}

// currentMulti is the multi-select answer of the current step.
func currentMulti(state *ChoiceState) messages.QuestionMulti {
	if state == nil {
		return messages.QuestionMulti{}
	}
	m, _ := messages.QuestionMultiAt(state.Picks, state.Step)
	return m
}

// multiSelection is the set of options picked so far on the current
// multi-select step.
func multiSelection(state *ChoiceState) []string {
	return currentMulti(state).Selected
}

// multiCustom is the free text typed on the current multi-select step.
func multiCustom(state *ChoiceState) string {
	return currentMulti(state).Custom
}

// batchToast is the click feedback of the final answer.
func batchToast(narrowed bool) string {
	if narrowed {
		return "Recorded (kept the first option)"
	}
	return "Recorded"
}

// handleDecisionClick turns a button click into a gtw reaction event.
func (a *Adapter) handleDecisionClick(ctx context.Context, callback *CallbackQuery, state *ChoiceState, option messages.ChoiceOption) {
	emoji := option.Emoji
	if emoji == "" {
		emoji = option.Label
	}
	if emoji == "" {
		emoji = option.ID
	}
	a.markSettled(state, option.ID)
	a.answerCallback(ctx, callback.ID, "Recorded", false)
	reaction := &commandServices.ReactionEvent{
		TargetMsgID: messageIDString(callback.Message),
		RequestID:   state.RequestID,
		Emoji:       emoji,
		UserID:      strconv.FormatInt(callback.From.ID, 10),
		ChatID:      state.ChatID,
	}
	select {
	case a.incoming <- messages.InboundMessage{
		ChatID:     state.ChatID,
		Reaction:   reaction,
		MessageID:  messageIDString(callback.Message),
		HasMention: true,
	}:
	case <-a.ctxDone():
	}
}

// handleInputClick triggers the "Type your answer" prompt.
func (a *Adapter) handleInputClick(ctx context.Context, callback *CallbackQuery, shortRequestID string) {
	requestID := a.resolveRequestID(shortRequestID, callback)
	state, ok := a.state.choiceByRequestID(requestID)
	if !ok {
		a.answerCallback(ctx, callback.ID, "This prompt has expired", true)
		return
	}
	if state.Settled {
		a.answerCallback(ctx, callback.ID, "Already settled", true)
		return
	}
	promptText := "Type your answer"
	if len(state.Choice.Questions) > 0 && state.Step < len(state.Choice.Questions) {
		promptText = "Q: " + state.Choice.Questions[state.Step].Question
	}
	replyMarkup := map[string]any{
		"force_reply":             true,
		"input_field_placeholder": "Type your answer...",
		"selective":               true,
	}
	result, err := a.sendRichFromHTML(ctx, rawChatIDFromSession(state.ChatID), state.TopicID, 0, escapeInline(promptText), replyMarkup)
	if err != nil {
		a.answerCallback(ctx, callback.ID, "Failed to open input", true)
		if a.logger != nil {
			a.logger.Warn("telegram: force reply send failed", "request_id", requestID, "err", err)
		}
		return
	}
	step := -1
	questionID := ""
	if len(state.Choice.Questions) > 0 && state.Step < len(state.Choice.Questions) {
		step = state.Step
		questionID = state.Choice.Questions[state.Step].ID
	}
	state.Input = &InputState{
		PromptMessageID: result.MessageID,
		QuestionID:      questionID,
		Step:            step,
		Kind:            choiceKindName(state.Choice.Kind),
		OwnerID:         callback.From.ID,
	}
	if err := a.state.putChoice(state); err != nil && a.logger != nil {
		a.logger.Warn("telegram: put choice state failed", "request_id", state.RequestID, "err", err)
	}
	a.answerCallback(ctx, callback.ID, "Type your answer", false)
}

// handleForceReply consumes the user's typed answer.
func (a *Adapter) handleForceReply(ctx context.Context, message *Message) bool {
	if message == nil || message.ReplyToMessage == nil {
		return false
	}
	if message.From == nil {
		return false
	}
	chatID := strconv.FormatInt(message.Chat.ID, 10)
	replyToID := message.ReplyToMessage.MessageID
	state, ok := a.state.pendingInput(chatID, message.From.ID, replyToID)
	if !ok {
		return false
	}
	if state.Settled {
		return false
	}
	text := strings.TrimSpace(message.Text)
	if text == "" {
		text = strings.TrimSpace(message.Caption)
	}
	switch state.Choice.Kind {
	case messages.ChoiceKindPermission:
		a.markSettled(state, text)
		a.publishAction(state.ChatID, state.RequestID, text, nil)
	case messages.ChoiceKindQuestion:
		if state.Input == nil || state.Input.Step < 0 {
			return false
		}
		for len(state.Picks) <= state.Input.Step {
			state.Picks = append(state.Picks, "")
		}
		if state.Input.Step < len(state.Choice.Questions) && state.Choice.Questions[state.Input.Step].Multi {
			// A multi-select question keeps the options picked so far
			// and adds the typed text on top of them.
			m, ok := messages.QuestionMultiAt(state.Picks, state.Input.Step)
			if !ok {
				m = messages.QuestionMulti{Selected: []string{}}
			}
			m.Custom = text
			state.Picks[state.Input.Step] = messages.StoreQuestionMulti(m.Selected, m.Custom)
		} else {
			state.Picks[state.Input.Step] = messages.StoreQuestionCustom(text)
		}
		if state.Input.Step+1 < len(state.Choice.Questions) {
			state.Step = state.Input.Step + 1
			state.Input = nil
			if err := a.state.putChoice(state); err != nil && a.logger != nil {
				a.logger.Warn("telegram: put choice state failed", "request_id", state.RequestID, "err", err)
			}
			text := renderChoice(state)
			keyboard := a.choiceKeyboard(state)
			if err := a.editTelegramMessage(ctx, rawChatIDFromSession(state.ChatID), state.MessageID, text, keyboard); err != nil && a.logger != nil {
				a.logger.Warn("telegram: edit choice failed", "request_id", state.RequestID, "err", err)
			}
		} else {
			batch := buildQuestionBatch(state.Choice.Questions, state.Picks)
			a.markSettled(state, batch)
			a.publishAction(state.ChatID, state.RequestID, batch, nil)
		}
	case messages.ChoiceKindDecision:
		a.markSettled(state, text)
		reaction := &commandServices.ReactionEvent{
			TargetMsgID: strconv.Itoa(state.MessageID),
			RequestID:   state.RequestID,
			Emoji:       text,
			UserID:      strconv.FormatInt(message.From.ID, 10),
			ChatID:      state.ChatID,
		}
		select {
		case a.incoming <- messages.InboundMessage{
			ChatID:     state.ChatID,
			Reaction:   reaction,
			MessageID:  strconv.Itoa(state.MessageID),
			HasMention: true,
		}:
		case <-a.ctxDone():
		}
	default:
		return false
	}
	a.logger.Debug("telegram: force_reply matched",
		"chat_id", chatID,
		"reply_to_message_id", replyToID,
		"request_id", state.RequestID,
		"choice_kind", choiceKindName(state.Choice.Kind),
	)
	return true
}

// resolveRequestID maps a short request id back to the long id.
func (a *Adapter) resolveRequestID(shortRequestID string, callback *CallbackQuery) string {
	if callback != nil && callback.Message != nil {
		if state, ok := a.state.choiceByMessageID(callback.Message.MessageID); ok && state != nil {
			return state.RequestID
		}
	}
	if state, ok := a.state.choiceByShortID(shortRequestID); ok && state != nil {
		return state.RequestID
	}
	return shortRequestID
}

// publishAction pushes an InboundMessage.Action onto incoming.
func (a *Adapter) publishAction(chatID, requestID, option string, callback *CallbackQuery) {
	var raw any = callback
	var targetMsgID string
	if callback != nil {
		targetMsgID = messageIDString(callback.Message)
	}
	select {
	case a.incoming <- messages.InboundMessage{
		ChatID:     chatID,
		MessageID:  targetMsgID,
		HasMention: true,
		Action: &messages.ActionPayload{
			RequestID: requestID,
			Option:    option,
			Raw:       raw,
		},
	}:
	case <-a.ctxDone():
	}
}

// markSettled updates the local ChoiceState copy.
func (a *Adapter) markSettled(state *ChoiceState, selectedID string) {
	state.Settled = true
	if selectedID != "" {
		state.SelectedID = selectedID
	}
	state.Input = nil
	_ = a.state.putChoice(state)
}

// answerCallback is the user-facing toast on the click.
func (a *Adapter) answerCallback(ctx context.Context, callbackID, text string, alert bool) {
	if callbackID == "" {
		return
	}
	params := map[string]any{
		"callback_query_id": callbackID,
	}
	if text != "" {
		params["text"] = text
		params["show_alert"] = alert
	}
	if err := a.api.call(ctx, "answerCallbackQuery", params, nil); err != nil && a.logger != nil {
		a.logger.Debug("telegram: answer callback failed", "callback_id", callbackID, "err", err)
	}
}

// buildQuestionBatch assembles the final AskUserQuestion payload.
func buildQuestionBatch(questions []messages.ChoiceQuestion, picks []string) string {
	batch, _ := buildQuestionPicks(questions, picks)
	return batch
}

// buildQuestionPicks assembles the final AskUserQuestion payload and
// reports whether a single-choice question had to be narrowed to its
// first pick.
func buildQuestionPicks(questions []messages.ChoiceQuestion, picks []string) (string, bool) {
	if len(questions) == 0 {
		return "", false
	}
	if len(picks) < len(questions) {
		diff := len(questions) - len(picks)
		for index := 0; index < diff; index++ {
			picks = append(picks, "")
		}
	}
	out := make([]messages.QuestionPick, 0, len(questions))
	for index, question := range questions {
		if question.ID == "" {
			continue
		}
		out = append(out, messages.ParseStoredQuestionPick(question.ID, picks[index]))
	}
	if len(out) == 0 {
		return "", false
	}
	narrowed := messages.NarrowQuestionPicks(questions, out)
	return messages.EncodeQuestionPicks(out), narrowed
}

// messageIDString is the channel-native MessageID formatter.
func messageIDString(message *Message) string {
	if message == nil {
		return ""
	}
	return strconv.Itoa(message.MessageID)
}

// choiceKindName renders a ChoiceKind for the InputState audit trail.
func choiceKindName(kind messages.ChoiceKind) string {
	switch kind {
	case messages.ChoiceKindPermission:
		return "permission"
	case messages.ChoiceKindQuestion:
		return "question"
	case messages.ChoiceKindDecision:
		return "decision"
	}
	return ""
}

// errTelegramCallback is a sentinel kept for stable test identifiers.
var errTelegramCallback = errors.New("telegram: callback handler error")
