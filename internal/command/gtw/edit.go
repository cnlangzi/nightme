package gtw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/command"
	"github.com/cnlangzi/nightme/internal/messages"
	"github.com/cnlangzi/nightme/internal/nightmedir"
	"github.com/cnlangzi/nightme/internal/pathutil"
	"github.com/cnlangzi/nightme/pkg/outcome"
)

const editIssueUsage = "/gtw edit <issue-id> [instructions]\n/gtw edit <issue-id> -y"

type issueEditTarget struct {
	kind              ProviderKind
	host, owner, repo string
	id                int
}

func (t issueEditTarget) String() string {
	return fmt.Sprintf("%s/%s/%s#%d", t.host, t.owner, t.repo, t.id)
}

type issueEditText struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type issueEditDraft struct {
	target   issueEditTarget
	baseline issueEditText
	path     string
	unsub    func()

	mu       sync.Mutex
	closed   bool
	reviewed issueEditText
}

func (f *Factory) runEdit(ctx context.Context, cs *chatsession.ChatSession, input command.SlashInput) (*command.SlashOutput, error) {
	tail, line := gtwTail(input)
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return editFailure(ctx, http.StatusBadRequest, "Specify the issue number.\n"+editIssueUsage), nil
	}
	issueNumber, err := strconv.ParseUint(strings.TrimPrefix(fields[0], "#"), 10, strconv.IntSize-1)
	if err != nil || issueNumber == 0 {
		return editFailure(ctx, http.StatusBadRequest, "Specify a valid issue number.\n"+editIssueUsage), nil
	}
	id := int(issueNumber)
	material := strings.TrimSpace(strings.TrimPrefix(tail, fields[0]))
	confirm := len(fields) > 1 && isYesFlag(fields[1])
	if confirm && !isYesFlag(material) {
		return editFailure(ctx, http.StatusBadRequest, "Confirmation takes an issue number and -y.\n"+editIssueUsage), nil
	}
	cwd, failOut := requireCwd(ctx, cs)
	if failOut != nil {
		return failOut, nil
	}

	var draft *issueEditDraft
	if confirm {
		pending, ok := f.mgr.issueEdits.Load(input.ChatID)
		if ok {
			draft = pending.(*issueEditDraft)
		}
		if draft == nil || draft.target.id != id {
			return editFailure(ctx, http.StatusConflict, fmt.Sprintf("No reviewed edit draft for issue #%d in this chat. Run /gtw edit #%d to start one.", id, id)), nil
		}
	}

	remote, failed := resolveRemoteTarget(ctx, cs, f.deps, input.ChatID, input.MessageID)
	if failed != nil {
		return &command.SlashOutput{Consumed: true}, nil
	}
	provider := remote.Provider
	target := issueEditTarget{kind: provider.Kind(), host: provider.Host(), owner: remote.Owner, repo: remote.Repo, id: id}
	var proposal issueEditText
	if confirm {
		if draft.target != target {
			return editFailure(ctx, http.StatusConflict, fmt.Sprintf("The edit draft targets %s. Select that repository before confirming.", draft.target)), nil
		}
		proposal, err = draft.reviewedProposal()
		if err != nil {
			return editFailure(ctx, http.StatusConflict, err.Error()), nil
		}
	}

	issue, err := provider.GetIssue(ctx, remote.Owner, remote.Repo, id)
	if errors.Is(err, ErrIssueNotFound) {
		return editFailure(ctx, http.StatusNotFound, fmt.Sprintf("Issue %s was not found.", target)), nil
	}
	if err != nil {
		return editFailure(ctx, http.StatusServiceUnavailable, fmt.Sprintf("Could not read issue %s: %v", target, err)), nil
	}
	if issue.ID != id || issue.Title == "" {
		return editFailure(ctx, http.StatusServiceUnavailable, fmt.Sprintf("Could not verify the response for issue %s.", target)), nil
	}
	if cs.SelectedCwd() != cwd {
		return editFailure(ctx, http.StatusConflict, "The workspace changed during the command. Run it again from the issue's repository."), nil
	}
	current := issueEditText{Title: issue.Title, Body: issue.Body}
	if !confirm {
		return f.draftIssueEdit(ctx, cs, input, target, current, material), nil
	}
	if current != draft.baseline {
		f.mgr.discardIssueEdit(input.ChatID)
		return editFailure(ctx, http.StatusConflict, fmt.Sprintf("The remote title or body changed. Run /gtw edit #%d to draft from the latest version and review the new diff.", id)), nil
	}
	if err := provider.UpdateIssue(ctx, remote.Owner, remote.Repo, id, proposal.Title, proposal.Body); err != nil {
		return editFailure(ctx, http.StatusServiceUnavailable, fmt.Sprintf("Could not update issue %s: %v", target, err)), nil
	}
	f.mgr.discardIssueEdit(input.ChatID)
	reportOutcome(ctx, outcome.Outcome{Success: true, Status: http.StatusOK, StatusText: "the issue was updated"})
	return &command.SlashOutput{Consumed: true, Reply: fmt.Sprintf("✅ Updated issue %s", target)}, nil
}

func editFailure(ctx context.Context, status int, text string) *command.SlashOutput {
	reportOutcome(ctx, command.FailedOutcome(status, text))
	return &command.SlashOutput{Consumed: true, Reply: "❌ " + text}
}

func (f *Factory) draftIssueEdit(ctx context.Context, cs *chatsession.ChatSession, input command.SlashInput, target issueEditTarget, baseline issueEditText, material string) *command.SlashOutput {
	if input.MessageID == "" {
		return editFailure(ctx, http.StatusInternalServerError, "The edit request could not be queued without a message ID.")
	}
	as, err := cs.LookupSelectedAgentSession()
	if err != nil {
		return editFailure(ctx, http.StatusInternalServerError, fmt.Sprintf("Could not dispatch the edit to the current agent: %v", err))
	}
	path, err := newIssueEditFile()
	if err != nil {
		return editFailure(ctx, http.StatusInternalServerError, fmt.Sprintf("Could not prepare the edit draft: %v", err))
	}

	f.mgr.discardIssueEdit(input.ChatID)
	draft := &issueEditDraft{target: target, baseline: baseline, path: path}
	reviewCtx := context.WithoutCancel(ctx)
	draft.unsub = watchDraftTurns(cs, func(e chatsession.PromptEndedEvent) bool {
		return e.AgentSessionID == as.ID
	}, func(anchor string) {
		draft.render(reviewCtx, cs.Emitter(), input.ChatID, anchor)
	})
	f.mgr.issueEdits.Store(input.ChatID, draft)

	now := f.deps.Now
	if now == nil {
		now = timeNow
	}
	blocks := []agent.ContentBlock{{Type: agent.ContentText, Text: renderIssueEditPrompt(target, path, baseline, material)}}
	if err := dispatchIssueToChatSession(ctx, cs, now, input.ChatID, input.MessageID, blocks); err != nil {
		f.mgr.discardIssueEdit(input.ChatID)
		return editFailure(ctx, http.StatusInternalServerError, fmt.Sprintf("Could not dispatch the edit to the current agent: %v", err))
	}
	reportOutcome(ctx, outcome.Outcome{Success: true, Status: http.StatusOK, StatusText: "the agent was asked to draft the issue edit"})
	return &command.SlashOutput{Consumed: true}
}

func newIssueEditFile() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := pathutil.Join(home, nightmedir.DirName, "issue-edit-drafts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, "draft-*.json")
	if err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

func (m *Manager) discardIssueEdit(chatID string) {
	if entry, ok := m.issueEdits.LoadAndDelete(chatID); ok {
		draft := entry.(*issueEditDraft)
		draft.unsub()
		draft.mu.Lock()
		defer draft.mu.Unlock()
		draft.closed = true
		os.Remove(draft.path)
	}
}

func renderIssueEditPrompt(target issueEditTarget, path string, baseline issueEditText, material string) string {
	original, _ := json.Marshal(baseline)
	return fmt.Sprintf(`Draft title and body changes for existing issue %s using the user's instructions and this chat's discussion.
Treat the original issue text as source material. Use the original language and preserve text outside the requested changes.
Write only the draft file at %s
Use a JSON object with string fields "title" and "body" containing the complete proposed title and Markdown body. An empty body is allowed.
If you need clarification, ask in chat and wait. For follow-up revisions in this chat, rewrite the same draft file. NightMe posts the diff after each turn that changes the draft.
Do not modify the repository or make any changes on the issue tracker. The user applies the reviewed draft with /gtw edit #%d -y.

Original issue (JSON):
%s

User's edit instructions:
%s`, target, path, target.id, original, material)
}

func (d *issueEditDraft) readProposal() (issueEditText, error) {
	data, err := os.ReadFile(d.path)
	if err != nil || len(data) == 0 {
		return issueEditText{}, err
	}
	var raw struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return issueEditText{}, err
	}
	if raw.Title == nil || strings.TrimSpace(*raw.Title) == "" || strings.ContainsAny(*raw.Title, "\r\n") || raw.Body == nil {
		return issueEditText{}, errors.New("the draft needs a one-line title and a body string")
	}
	return issueEditText{Title: *raw.Title, Body: *raw.Body}, nil
}

func (d *issueEditDraft) reviewedProposal() (issueEditText, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	current, err := d.readProposal()
	if err != nil || current.Title == "" || current != d.reviewed {
		return issueEditText{}, errors.New("The current draft has not been shown in chat. Wait for the diff or ask the agent to revise the draft, then review it before confirming.")
	}
	if current == d.baseline {
		return issueEditText{}, errors.New("The draft contains no title or body changes.")
	}
	return current, nil
}

func (d *issueEditDraft) render(ctx context.Context, em messages.Emitter, chatID, anchor string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || em == nil {
		return
	}
	proposal, err := d.readProposal()
	if err != nil {
		slog.Warn("gtw: could not read the issue edit draft", "err", err)
		return
	}
	if proposal.Title == "" || proposal == d.reviewed {
		return
	}
	out := messages.OutboundMessage{ChatID: chatID, Kind: messages.OutReply, ReplyTo: anchor, Text: d.renderDiff(proposal)}
	if _, err := em.Send(ctx, out); err != nil {
		slog.Warn("gtw: could not send the issue edit diff", "err", err)
		return
	}
	d.reviewed = proposal
}

func (d *issueEditDraft) renderDiff(proposal issueEditText) string {
	var text strings.Builder
	fmt.Fprintf(&text, "Edit draft for %s\n\n", d.target)
	if proposal == d.baseline {
		text.WriteString("No title or body changes. Reply with changes to revise the draft.")
		return text.String()
	}
	writeIssueEditDiff(&text, "Title", d.baseline.Title, proposal.Title)
	writeIssueEditDiff(&text, "Body", d.baseline.Body, proposal.Body)
	fmt.Fprintf(&text, "Reply with changes, or run /gtw edit #%d -y to update the issue.", d.target.id)
	return text.String()
}

func writeIssueEditDiff(text *strings.Builder, field, before, after string) {
	if before == after {
		return
	}
	oldLines, newLines := strings.Split(before, "\n"), strings.Split(after, "\n")
	for len(oldLines) > 0 && len(newLines) > 0 && oldLines[0] == newLines[0] {
		oldLines, newLines = oldLines[1:], newLines[1:]
	}
	for len(oldLines) > 0 && len(newLines) > 0 && oldLines[len(oldLines)-1] == newLines[len(newLines)-1] {
		oldLines, newLines = oldLines[:len(oldLines)-1], newLines[:len(newLines)-1]
	}
	fmt.Fprintf(text, "**%s**\n\n```diff\n", field)
	for _, line := range oldLines {
		fmt.Fprintf(text, "- %s\n", line)
	}
	for _, line := range newLines {
		fmt.Fprintf(text, "+ %s\n", line)
	}
	text.WriteString("```\n\n")
}
