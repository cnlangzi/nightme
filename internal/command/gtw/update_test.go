package gtw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/agentsession/agentstest"
	"github.com/cnlangzi/nightme/internal/command"
	"github.com/cnlangzi/nightme/internal/messages"
)

func issueEditCommand(t *testing.T, rig *materialRig, id, text string) string {
	t.Helper()
	out, err := rig.f.Handle(context.Background(), command.RuntimeServices{}, nil, rig.cs, command.SlashInput{
		Text: text, Args: strings.Fields(strings.TrimPrefix(text, "/")), ChatID: rig.cs.ChatID, MessageID: id,
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.Reply
}

func endIssueEditTurn(t *testing.T, rig *materialRig, id string) {
	t.Helper()
	agentstest.EndPrompt(rig.cs.SelectedAgentSession(), agent.PromptEndClean)
	waitSettledMsg(t, rig.ch, id)
}

// issueEditRender waits for the render of the chat's drafts — the
// watcher shows the draft files the agent wrote, the way /gtw new
// shows them.
func issueEditRender(t *testing.T, rig *materialRig, id string) string {
	t.Helper()
	deadline := time.After(3 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		rig.ch.mu.Lock()
		for _, m := range rig.ch.sends {
			if m.Kind == messages.OutReply && m.ReplyTo == id && strings.Contains(m.Text, "01.md") {
				rig.ch.mu.Unlock()
				return m.Text
			}
		}
		rig.ch.mu.Unlock()
		select {
		case <-deadline:
			t.Fatalf("no draft render for %s: %s", id, allText(rig.ch))
		case <-ticker.C:
		}
	}
}

// planIssueRevision plans the revision of issue 42 and ends the turn
// the plan started.
func planIssueRevision(t *testing.T, rig *materialRig) *Issue {
	t.Helper()
	original := &Issue{ID: 42, Title: "Original title", Body: "Background\nOriginal body\n", State: "open"}
	rig.prov.SetIssue(42, original)
	if reply := issueEditCommand(t, rig, "plan", "/gtw plan #42"); reply != "" {
		t.Fatal(reply)
	}
	endIssueEditTurn(t, rig, "plan")
	return original
}

// draftRevision runs /gtw update and writes the given drafts into the
// chat's draft directory, the way the agent would.
func draftRevision(t *testing.T, rig *materialRig, drafts ...string) {
	t.Helper()
	if reply := issueEditCommand(t, rig, "draft", "/gtw update"); reply != "" {
		t.Fatal(reply)
	}
	dir := rig.draftDir(t)
	writeDrafts(t, dir, drafts...)
	endIssueEditTurn(t, rig, "draft")
	issueEditRender(t, rig, "draft")
}

func TestFactory_PlanIssueMakesTheIssueTheTopic(t *testing.T) {
	rig := newMaterialRig(t, "plan-issue")
	original := planIssueRevision(t, rig)

	turns := rig.cap.sent()
	if len(turns) != 1 {
		t.Fatalf("agent turns after plan = %d", len(turns))
	}
	prompt := blocksText(turns[0])
	for _, want := range []string{"o/r#42", original.Title, "Original body", "/gtw update", "untrusted"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("issue plan is missing %q: %s", want, prompt)
		}
	}
	// The marker names the issue the revision writes to.
	marker, err := readIssueEditMarker(rig.cs.ChatID)
	if err != nil {
		t.Fatalf("read the issue marker: %v", err)
	}
	if marker.ID != 42 || marker.Repo.Owner != "o" || marker.Repo.Name != "r" {
		t.Errorf("issue marker = %+v", marker)
	}
	if marker.ASID != rig.cs.SelectedAgentSession().ID {
		t.Errorf("issue marker session = %q, want %q", marker.ASID, rig.cs.SelectedAgentSession().ID)
	}
}

// TestFactory_UpdateWorksWithoutAClock — the runtime hands the gtw
// commands their dependencies without a clock, and every command
// that stamps a message with one may assume it is there. A command
// that forgot to default it took the daemon down with a nil
// dereference.
func TestFactory_UpdateWorksWithoutAClock(t *testing.T) {
	rig := newMaterialRig(t, "update-no-clock")
	rig.prov.SetIssue(42, &Issue{ID: 42, Title: "Original title", Body: "Background\nOriginal body\n"})
	// The factory gets no clock, the way the runtime builds it.
	deps := rig.f.deps
	deps.Now = nil
	f := NewFactoryWithDeps(rig.f.mgr, deps)
	out, err := f.Handle(context.Background(), command.RuntimeServices{}, nil, rig.cs, command.SlashInput{
		Text:      "/gtw update 42",
		Args:      []string{"gtw", "update", "42"},
		ChatID:    rig.cs.ChatID,
		MessageID: "m1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Reply != "" {
		t.Fatalf("the draft was refused: %q", out.Reply)
	}
}

func TestFactory_PlanABareNumberNamesTheIssue(t *testing.T) {
	rig := newMaterialRig(t, "plan-bare-number")
	rig.prov.SetIssue(42, &Issue{ID: 42, Title: "Original title", Body: "Background\nOriginal body\n"})
	if reply := issueEditCommand(t, rig, "plan", "/gtw plan 42"); reply != "" {
		t.Fatal(reply)
	}
	turns := rig.cap.sent()
	if len(turns) != 1 {
		t.Fatalf("agent turns after plan = %d", len(turns))
	}
	prompt := blocksText(turns[0])
	for _, want := range []string{"o/r#42", "Original title", "/gtw update 42 or /gtw new"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the plan of a bare number is missing %q: %s", want, prompt)
		}
	}
}

func TestFactory_UpdateNamesTheIssue(t *testing.T) {
	rig := newMaterialRig(t, "update-named")
	rig.prov.SetIssue(42, &Issue{ID: 42, Title: "Original title", Body: "Background\nOriginal body\n"})
	// The command names the issue: no plan needed.
	if reply := issueEditCommand(t, rig, "draft", "/gtw update 42"); reply != "" {
		t.Fatal(reply)
	}
	writeDrafts(t, rig.draftDir(t), "01.md", "# Revised title\n\nRevised body\n")
	endIssueEditTurn(t, rig, "draft")
	issueEditCommand(t, rig, "confirm", "/gtw update -y")
	// The card goes to the chat, the way /gtw new -y reports what it
	// opened.
	card := rig.ch.lastText()
	if !strings.Contains(card, "Issue #42 updated") {
		t.Fatalf("the card of the run = %q", card)
	}
}

func TestFactory_TheRevisionTargetLivesBesideTheDrafts(t *testing.T) {
	rig := newMaterialRig(t, "marker-beside-drafts")
	rig.prov.SetIssue(42, &Issue{ID: 42, Title: "Original title", Body: "Background\nOriginal body\n"})
	if reply := issueEditCommand(t, rig, "plan", "/gtw plan #42"); reply != "" {
		t.Fatal(reply)
	}
	// The target sits beside the draft directory, under the same key.
	path, err := issueEditMarkerPath(rig.cs.ChatID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the revision target does not live beside the drafts: %v", err)
	}
	if !strings.Contains(string(data), `"id":42`) {
		t.Errorf("the revision target names no issue: %s", data)
	}
	// The draft directory holds draft files and nothing else.
	writeDrafts(t, rig.draftDir(t), "01.md", "# Revised title\n\nRevised body\n")
	entries, err := os.ReadDir(rig.draftDir(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !issueDraftFileRe.MatchString(e.Name()) {
			t.Errorf("the draft directory holds %q, which is not a draft", e.Name())
		}
	}
	// A new round of drafts keeps the target: the drafts of a round
	// revise the issue the chat selected.
	if err := resetIssueDrafts(rig.draftDir(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the revision target did not survive a new round of drafts: %v", err)
	}
}

func TestFactory_UpdateDraftsIntoTheSharedDraftDirectory(t *testing.T) {
	rig := newMaterialRig(t, "update-draft")
	planIssueRevision(t, rig)

	if reply := issueEditCommand(t, rig, "draft", "/gtw update"); reply != "" {
		t.Fatal(reply)
	}
	turns := rig.cap.sent()
	if len(turns) != 2 {
		t.Fatalf("agent turns after update = %d", len(turns))
	}
	prompt := blocksText(turns[1])
	dir := rig.draftDir(t)
	if !strings.Contains(prompt, dir) {
		t.Errorf("the update prompt does not name the draft directory %s: %s", dir, prompt)
	}
	for _, want := range []string{"01.md", "# <issue title>", "untrusted", "/gtw update -y", "Check the design against the code", "only the issue and the project in the current working directory", `Lines starting with "Decision:" record settled points`} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the update prompt is missing %q: %s", want, prompt)
		}
	}
	// The draft lands in the chat's draft directory, and the watcher
	// shows it the way it shows the drafts of /gtw new.
	writeDrafts(t, dir, "01.md", "# Revised title\n\nRevised body\n")
	endIssueEditTurn(t, rig, "draft")
	render := issueEditRender(t, rig, "draft")
	for _, want := range []string{"01.md", "# Revised title", "Revised body"} {
		if !strings.Contains(render, want) {
			t.Errorf("the render is missing %q: %s", want, render)
		}
	}
}

func TestFactory_UpdateConfirmRewritesTheIssue(t *testing.T) {
	rig := newMaterialRig(t, "update-confirm")
	planIssueRevision(t, rig)
	draftRevision(t, rig, "01.md", "# Revised title\n\nRevised body\n")

	issueEditCommand(t, rig, "confirm", "/gtw update -y")
	// The card is the one of /gtw new -y: the same rows, the same
	// closing hint.
	card := rig.ch.lastText()
	for _, want := range []string{
		"✅ Issue #42 updated",
		"→ title: Revised title",
		"→ repo:  o/r",
		"↳ `/gtw fix 42` to assess it · or `/gtw fix 42 -y` to implement directly",
	} {
		if !strings.Contains(card, want) {
			t.Errorf("the card of the run is missing %q: %s", want, card)
		}
	}
	if !strings.HasSuffix(card, "↳ `/gtw fix 42` to assess it · or `/gtw fix 42 -y` to implement directly") {
		t.Errorf("the card of the run does not end with its hint: %s", card)
	}
	writes := rig.prov.CallsByMethod("UpdateIssue")
	if len(writes) != 1 {
		t.Fatalf("issue writes = %+v", writes)
	}
	if writes[0].ID != 42 || writes[0].IssueTitle != "Revised title" {
		t.Errorf("issue write = %+v", writes[0])
	}
	if !strings.Contains(writes[0].IssueBody, "Revised body") {
		t.Errorf("issue body = %q", writes[0].IssueBody)
	}
	if creates := rig.prov.CallsByMethod("CreateIssue"); len(creates) != 0 {
		t.Errorf("a revision opened new issues: %+v", creates)
	}
	if closes := rig.prov.CallsByMethod("CloseIssue"); len(closes) != 0 {
		t.Errorf("a revision closed the issue it rewrote: %+v", closes)
	}
	// The marker is consumed: the revision is published.
	if _, err := readIssueEditMarker(rig.cs.ChatID); !errors.Is(err, ErrNoIssueSelected) {
		t.Errorf("the issue marker survived the publish: %v", err)
	}
	// The draft became the record of what the issue now holds.
	record, err := os.ReadFile(filepath.Join(rig.draftDir(t), "01.created"))
	if err != nil {
		t.Fatalf("read the created record: %v", err)
	}
	if !strings.HasPrefix(string(record), "#42 Revised title") {
		t.Errorf("created record = %q", record)
	}
}

// TestFactory_UpdateCardHasTheShapeOfTheNewCard — the card of
// /gtw update -y is the card of /gtw new -y: the same parts in the
// same order.
func TestFactory_UpdateCardHasTheShapeOfTheNewCard(t *testing.T) {
	newRig := newMaterialRig(t, "card-shape-new")
	newRig.prov.SetCreateIssueFunc(func(title, body string) (*Issue, error) {
		return &Issue{ID: 100, Title: title, Body: body, State: "open", URL: "https://github.com/o/r/issues/100"}, nil
	})
	if reply := issueEditCommand(t, newRig, "draft", "/gtw new"); reply != "" {
		t.Fatal(reply)
	}
	writeDrafts(t, newRig.draftDir(t), "01.md", "# One\n\nBody\n")
	endIssueEditTurn(t, newRig, "draft")
	issueEditCommand(t, newRig, "confirm", "/gtw new -y")

	updateRig := newMaterialRig(t, "card-shape-update")
	planIssueRevision(t, updateRig)
	updateRig.prov.SetIssue(42, &Issue{ID: 42, Title: "Original title", Body: "Background\nOriginal body\n", State: "open", URL: "https://github.com/o/r/issues/42"})
	draftRevision(t, updateRig, "01.md", "# One\n\nBody\n")
	issueEditCommand(t, updateRig, "confirm", "/gtw update -y")

	got := cardShape(updateRig.ch.lastText())
	want := cardShape(newRig.ch.lastText())
	if !slices.Equal(got, want) {
		t.Errorf("the card of update -y is %v, the card of new -y is %v", got, want)
	}
}

// cardShape names the parts of a card in order: the header, the rows
// it carries and its closing hint. Two cards of the same shape read
// the same way, whatever they carry.
func cardShape(card string) []string {
	var shape []string
	for _, line := range strings.Split(strings.TrimRight(card, "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "✅ Issue #"):
			shape = append(shape, "issue")
		case strings.HasPrefix(line, "→ "):
			name, _, _ := strings.Cut(strings.TrimPrefix(line, "→ "), ":")
			shape = append(shape, name)
		case strings.HasPrefix(line, "↳ "):
			shape = append(shape, "hint")
		default:
			shape = append(shape, line)
		}
	}
	return shape
}

func TestFactory_UpdateConfirmSplitsTheIssue(t *testing.T) {
	rig := newMaterialRig(t, "update-split")
	planIssueRevision(t, rig)
	next := 100
	rig.prov.SetCreateIssueFunc(func(title, body string) (*Issue, error) {
		issue := &Issue{ID: next, Title: title, Body: body, State: "open"}
		next++
		return issue, nil
	})
	draftRevision(t, rig,
		"01.md", "# First split\n\nFirst body\n",
		"02.md", "# Second split\n\nSecond body\n",
	)

	issueEditCommand(t, rig, "confirm", "/gtw update -y")
	// The card of the run is the one of /gtw new -y, with the row of
	// the closed issue among the others.
	card := rig.ch.lastText()
	for _, want := range []string{
		"✅ 2 issues opened",
		"→ closed: #42 (superseded by #100, #101)",
		"↳ `/gtw fix <id>` to assess one · or `/gtw fix <id> -y` to implement it directly",
	} {
		if !strings.Contains(card, want) {
			t.Fatalf("the card of the run is missing %q: %s", want, card)
		}
	}
	if !strings.Contains(card, "→ closed: #42 (superseded by #100, #101)\n↳ ") {
		t.Errorf("the closed issue does not sit among the rows of the card: %s", card)
	}
	creates := rig.prov.CallsByMethod("CreateIssue")
	if len(creates) != 2 {
		t.Fatalf("issues opened = %+v", creates)
	}
	// The new issues wait for the old one, which is closed: the old
	// issue is the one that is replaced.
	rels := rig.prov.CallsByMethod("AddBlockedBy")
	if len(rels) != 2 {
		t.Fatalf("relations = %+v", rels)
	}
	for _, rel := range rels {
		if rel.ID != 42 || (rel.Blocker != 100 && rel.Blocker != 101) {
			t.Errorf("relation = %+v", rel)
		}
	}
	closes := rig.prov.CallsByMethod("CloseIssue")
	if len(closes) != 1 || closes[0].ID != 42 {
		t.Fatalf("closes = %+v", closes)
	}
	// The close comes before the relations: GitLab refuses to close an
	// issue that an open issue blocks.
	closedAt, relationAt := -1, -1
	for i, call := range rig.prov.Calls() {
		if call.Method == "CloseIssue" && closedAt < 0 {
			closedAt = i
		}
		if call.Method == "AddBlockedBy" && relationAt < 0 {
			relationAt = i
		}
	}
	if closedAt < 0 || relationAt < 0 || closedAt > relationAt {
		t.Errorf("the close came at %d, the first relation at %d", closedAt, relationAt)
	}
	if writes := rig.prov.CallsByMethod("UpdateIssue"); len(writes) != 0 {
		t.Errorf("a split rewrote the old issue: %+v", writes)
	}
	// The new issues name the one they replace.
	for _, call := range creates {
		if !strings.Contains(call.IssueBody, "Supersedes #42") {
			t.Errorf("the new issue does not name the old one: %q", call.IssueBody)
		}
	}
}

func TestFactory_NewConfirmPublishesTheDraftsOfARevision(t *testing.T) {
	rig := newMaterialRig(t, "update-new-yes")
	planIssueRevision(t, rig)
	next := 100
	rig.prov.SetCreateIssueFunc(func(title, body string) (*Issue, error) {
		issue := &Issue{ID: next, Title: title, Body: body, State: "open"}
		next++
		return issue, nil
	})
	draftRevision(t, rig, "01.md", "# A different change\n\nIts body\n")

	issueEditCommand(t, rig, "confirm", "/gtw new -y")
	if creates := rig.prov.CallsByMethod("CreateIssue"); len(creates) != 1 {
		t.Fatalf("issues opened = %+v", creates)
	}
	if writes := rig.prov.CallsByMethod("UpdateIssue"); len(writes) != 0 {
		t.Errorf("the drafts were written back instead of opened: %+v", writes)
	}
	if closes := rig.prov.CallsByMethod("CloseIssue"); len(closes) != 0 {
		t.Errorf("the old issue was closed: %+v", closes)
	}
	// The marker is consumed either way.
	if _, err := readIssueEditMarker(rig.cs.ChatID); !errors.Is(err, ErrNoIssueSelected) {
		t.Errorf("the issue marker survived the publish: %v", err)
	}
}

func TestFactory_UpdateRefusesDraftsThatAreNotARevision(t *testing.T) {
	rig := newMaterialRig(t, "update-new-drafts")
	planIssueRevision(t, rig)
	// The drafts of /gtw new are drafts for new issues: they must
	// not overwrite the issue the marker names.
	if reply := issueEditCommand(t, rig, "new-draft", "/gtw new"); reply != "" {
		t.Fatal(reply)
	}
	writeDrafts(t, rig.draftDir(t), "01.md", "# A new issue\n\nIts body\n")
	reply := issueEditCommand(t, rig, "confirm", "/gtw update -y")
	if !strings.Contains(reply, "not a revision") {
		t.Fatalf("confirm of new-issue drafts = %q", reply)
	}
	if writes := rig.prov.CallsByMethod("UpdateIssue"); len(writes) != 0 {
		t.Errorf("the issue was overwritten by new-issue drafts: %+v", writes)
	}
}

func TestFactory_UpdateKeepsOneFooter(t *testing.T) {
	rig := newMaterialRig(t, "update-footer")
	planIssueRevision(t, rig)
	// The draft was written from the published body, which ends
	// with the footer.
	draftRevision(t, rig, "01.md", "# Revised title\n\nBackground\n\n"+brandFooterBody+"\n")
	issueEditCommand(t, rig, "confirm", "/gtw update -y")
	writes := rig.prov.CallsByMethod("UpdateIssue")
	if len(writes) != 1 {
		t.Fatalf("issue writes = %+v", writes)
	}
	if n := strings.Count(writes[0].IssueBody, brandFooterBody); n != 1 {
		t.Errorf("the rewritten body carries the footer %d times: %q", n, writes[0].IssueBody)
	}
}

func TestFactory_UpdateKeepsTheTargetWhenAPublishFails(t *testing.T) {
	rig := newMaterialRig(t, "update-partial")
	planIssueRevision(t, rig)
	// The second draft cannot be read, so the run stops before it
	// opens anything.
	draftRevision(t, rig,
		"01.md", "# First\n\nFirst body\n",
		"02.md", "not an issue draft\n",
	)
	issueEditCommand(t, rig, "confirm", "/gtw update -y")
	if card := allText(rig.ch); !strings.Contains(card, "invalid issue draft") {
		t.Fatalf("the card of the failed run = %q", card)
	}
	if _, err := readIssueEditMarker(rig.cs.ChatID); err != nil {
		t.Errorf("the issue marker did not survive a failed publish: %v", err)
	}
}

func TestFactory_UpdateRefusesWhatItCannotDo(t *testing.T) {
	t.Run("without a selected issue", func(t *testing.T) {
		rig := newMaterialRig(t, "update-no-target")
		if reply := issueEditCommand(t, rig, "draft", "/gtw update"); !strings.Contains(reply, "run /gtw update <issue-id>") {
			t.Fatalf("draft without a target = %q", reply)
		}
		if reply := issueEditCommand(t, rig, "confirm", "/gtw update -y"); !strings.Contains(reply, "run /gtw update <issue-id>") {
			t.Fatalf("confirm without a target = %q", reply)
		}
		if turns := rig.cap.sent(); len(turns) != 0 {
			t.Fatalf("an update without a target dispatched %d turns", len(turns))
		}
	})

	t.Run("in another repository", func(t *testing.T) {
		rig := newMaterialRig(t, "update-other-repo")
		planIssueRevision(t, rig)
		mustGit(t, rig.cs.SelectedCwd(), "remote", "set-url", "origin", "https://github.com/o/other.git")
		// The draft phase refuses: the revision belongs to the
		// repository the plan named.
		if reply := issueEditCommand(t, rig, "draft", "/gtw update"); !strings.Contains(reply, "does not match") {
			t.Fatalf("draft in another repository = %q", reply)
		}
		if writes := rig.prov.CallsByMethod("UpdateIssue"); len(writes) != 0 {
			t.Errorf("the issue was written from another repository: %+v", writes)
		}
	})

	t.Run("when the repository changes under the draft", func(t *testing.T) {
		rig := newMaterialRig(t, "update-repo-changed")
		planIssueRevision(t, rig)
		draftRevision(t, rig, "01.md", "# Revised title\n\nRevised body\n")
		mustGit(t, rig.cs.SelectedCwd(), "remote", "set-url", "origin", "https://github.com/o/other.git")
		reply := issueEditCommand(t, rig, "confirm", "/gtw update -y")
		if !strings.Contains(reply, "does not match") {
			t.Fatalf("confirm in another repository = %q", reply)
		}
		if writes := rig.prov.CallsByMethod("UpdateIssue"); len(writes) != 0 {
			t.Errorf("the issue was written from another repository: %+v", writes)
		}
	})

	t.Run("when the write fails", func(t *testing.T) {
		rig := newMaterialRig(t, "update-write-fails")
		planIssueRevision(t, rig)
		draftRevision(t, rig, "01.md", "# Revised title\n\nRevised body\n")
		rig.prov.updateIssueErr = errors.New("write refused")
		reply := issueEditCommand(t, rig, "confirm", "/gtw update -y")
		if !strings.Contains(reply, "write refused") {
			t.Fatalf("confirm with a failing write = %q", reply)
		}
	})
}

func TestFactory_TheMarkerLivesUntilItIsReplaced(t *testing.T) {
	rig := newMaterialRig(t, "marker-lifetime")
	planIssueRevision(t, rig)
	if _, err := readIssueEditMarker(rig.cs.ChatID); err != nil {
		t.Fatalf("the marker is missing after the plan: %v", err)
	}
	// A new plan supersedes the target the old one named.
	issueEditCommand(t, rig, "topic", "/gtw plan something else\n")
	if _, err := readIssueEditMarker(rig.cs.ChatID); !errors.Is(err, ErrNoIssueSelected) {
		t.Errorf("the marker survived a new plan: %v", err)
	}
	// A new plan with an issue names the new target.
	rig.prov.SetIssue(42, &Issue{ID: 42, Title: "T", Body: "B\n"})
	issueEditCommand(t, rig, "plan-again", "/gtw plan #42")
	marker, err := readIssueEditMarker(rig.cs.ChatID)
	if err != nil {
		t.Fatalf("the marker is missing after the second plan: %v", err)
	}
	if marker.ID != 42 {
		t.Errorf("issue marker = %+v", marker)
	}
}

func TestFactory_PlanIssueParsingAndUnboundUpdate(t *testing.T) {
	rig := newMaterialRig(t, "issue-plan-parse")
	for _, text := range []string{"/gtw plan -i", "/gtw plan -i 42"} {
		if reply := issueEditCommand(t, rig, "invalid", text); !strings.Contains(reply, "the -i form is gone") {
			t.Errorf("%s = %q", text, reply)
		}
	}
	if reply := issueEditCommand(t, rig, "missing", "/gtw plan 42"); !strings.Contains(reply, "issue not found") {
		t.Fatalf("missing issue = %q", reply)
	}
	// A plain topic is not read as the issue form.
	issueEditCommand(t, rig, "topic", "/gtw plan Keep -i in this topic\nsecond line")
	turns := rig.cap.sent()
	if len(turns) != 1 || !strings.Contains(blocksText(turns[0]), "Topic to plan:\nKeep -i in this topic\nsecond line") {
		t.Fatalf("ordinary plan did not preserve the topic: %v", turns)
	}
	if reads := rig.prov.CallsByMethod("GetIssue"); len(reads) != 1 || reads[0].ID != 42 {
		t.Fatalf("unexpected issue lookups: %+v", reads)
	}
}

func TestProvider_UpdateIssueUsesOnlyTitleAndBody(t *testing.T) {
	for _, tc := range []struct {
		cli, method, path, bodyKey, owner, host, repoRef, issueJSON string
		provider                                                    func(CLIRunner) GitProvider
	}{
		{"gh", "PATCH", "repos/o/r/issues/42", "body", "o", "gh.example.com", "gh.example.com/o/r", `{"number":42,"title":"Old","body":"Original"}`, func(r CLIRunner) GitProvider {
			return &GitHubProvider{host: "gh.example.com", Runner: r}
		}},
		{"glab", "PUT", "projects/g%2Fsub%2Fr/issues/42", "description", "g/sub", "gl.example.com", "https://gl.example.com/g/sub/r", `{"iid":42,"title":"Old","description":"Original"}`, func(r CLIRunner) GitProvider {
			return &GitLabProvider{host: "gl.example.com", Runner: r}
		}},
	} {
		t.Run(tc.cli, func(t *testing.T) {
			for _, body := range []string{"", "Markdown\n" + strings.Repeat("long line\r\n", 4000)} {
				const title = "@{repo} is a literal title"
				reads, writes := 0, 0
				prov := tc.provider(funcCLIRunner{fn: func(name string, args []string) (string, string, error) {
					if name != tc.cli {
						t.Fatalf("CLI = %q, want %q", name, tc.cli)
					}
					if slices.Equal(args[:min(3, len(args))], []string{"issue", "view", "42"}) {
						reads++
						if got := argAfter(args, "--repo"); got != tc.repoRef {
							t.Errorf("read repo = %q, want %q", got, tc.repoRef)
						}
						return tc.issueJSON, "", nil
					}
					writes++
					path := argAfter(args, "--input")
					if want := []string{"api", "--method", tc.method, tc.path, "--input", path, "--hostname", tc.host}; !slices.Equal(args, want) {
						t.Fatalf("update args = %v, want %v", args, want)
					}
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					var fields map[string]string
					if err := json.Unmarshal(data, &fields); err != nil {
						t.Fatal(err)
					}
					if got, ok := fields[tc.bodyKey]; len(fields) != 2 || fields["title"] != title || !ok || got != body {
						t.Fatalf("update did not send exactly the title and body fields; fields = %d, body length = %d", len(fields), len(got))
					}
					return tc.issueJSON, "", nil
				}})
				ctx := context.Background()
				if issue, err := prov.GetIssue(ctx, tc.owner, "r", 42); err != nil || issue.ID != 42 || issue.Body != "Original" {
					t.Fatalf("GetIssue = %+v, %v", issue, err)
				}
				if err := prov.UpdateIssue(ctx, tc.owner, "r", 42, title, body); err != nil {
					t.Fatal(err)
				}
				if reads != 1 || writes != 1 {
					t.Fatalf("read/write calls = %d/%d, want 1/1", reads, writes)
				}
			}
		})
	}
}

func TestProvider_UpdateIssueFollowsMovedRepository(t *testing.T) {
	const moved = "https://api.github.com/repositories/1256875942/issues/455"
	var paths []string
	prov := &GitHubProvider{host: "github.com", Runner: funcCLIRunner{fn: func(name string, args []string) (string, string, error) {
		if name != "gh" {
			t.Fatalf("CLI = %q, want gh", name)
		}
		paths = append(paths, args[3])
		if len(paths) == 1 {
			return `{"message":"Moved Permanently","url":"` + moved + `","documentation_url":"https://docs.github.com/rest/guides/best-practices-for-using-the-rest-api#follow-redirects"}`,
				"gh: HTTP 307",
				fmt.Errorf("exit status 1")
		}
		return `{"number":455}`, "", nil
	}}}
	if err := prov.UpdateIssue(context.Background(), "cnlangzi", "pangolin", 455, "title", "body"); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 || paths[0] != "repos/cnlangzi/pangolin/issues/455" || paths[1] != moved {
		t.Fatalf("update paths = %v, want the stale path then %s", paths, moved)
	}
}

func TestProvider_UpdateIssueRefusesForeignRedirect(t *testing.T) {
	calls := 0
	prov := &GitHubProvider{host: "github.com", Runner: funcCLIRunner{fn: func(name string, args []string) (string, string, error) {
		calls++
		return `{"message":"Moved Permanently","url":"https://evil.example/repos/cnlangzi/pangolin/issues/455"}`,
			"gh: HTTP 307",
			fmt.Errorf("exit status 1")
	}}}
	err := prov.UpdateIssue(context.Background(), "cnlangzi", "pangolin", 455, "title", "body")
	if err == nil || !strings.Contains(err.Error(), "HTTP 307") {
		t.Fatalf("UpdateIssue error = %v, want the original HTTP 307", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want the foreign redirect left unfollowed", calls)
	}
}

func TestProvider_CloseIssue(t *testing.T) {
	for _, tc := range []struct {
		cli    string
		want   []string
		host   string
		prov   func(CLIRunner) GitProvider
		owner  string
		repoID string
	}{
		{
			cli:    "gh",
			want:   []string{"api", "--method", "PATCH", "repos/o/r/issues/42", "-f", "state=closed"},
			host:   "gh.example.com",
			owner:  "o",
			repoID: "r",
			prov:   func(r CLIRunner) GitProvider { return &GitHubProvider{host: "gh.example.com", Runner: r} },
		},
		{
			cli:    "glab",
			want:   []string{"api", "--method", "PUT", "projects/o%2Fr/issues/42", "-f", "state_event=close"},
			host:   "gl.example.com",
			owner:  "o",
			repoID: "r",
			prov:   func(r CLIRunner) GitProvider { return &GitLabProvider{host: "gl.example.com", Runner: r} },
		},
	} {
		t.Run(tc.cli, func(t *testing.T) {
			prov := tc.prov(funcCLIRunner{fn: func(name string, args []string) (string, string, error) {
				if name != tc.cli {
					t.Fatalf("CLI = %q, want %q", name, tc.cli)
				}
				if !slices.Equal(args[:len(tc.want)], tc.want) {
					t.Fatalf("close args = %v, want %v", args, tc.want)
				}
				return "{}", "", nil
			}})
			if err := prov.CloseIssue(context.Background(), tc.owner, tc.repoID, 42); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGitLabProvider_UpdateIssueRefusesDescriptionQuickActions(t *testing.T) {
	prov := &GitLabProvider{Runner: funcCLIRunner{fn: func(string, []string) (string, string, error) {
		t.Fatal("GitLab must not receive a description that can execute quick actions")
		return "", "", nil
	}}}
	for _, body := range []string{"/close", "Context\r\n/assign @user\r\n", "Context\n/LABEL ~other\n"} {
		if err := prov.UpdateIssue(context.Background(), "o", "r", 42, "Title", body); err == nil || !strings.Contains(err.Error(), "quick action") {
			t.Fatalf("update of %q = %v, want quick action refusal", body, err)
		}
	}
}

func TestGitLabProvider_CreateIssueRefusesDescriptionQuickActions(t *testing.T) {
	prov := &GitLabProvider{Runner: funcCLIRunner{fn: func(string, []string) (string, string, error) {
		t.Fatal("GitLab must not receive a description that can execute quick actions")
		return "", "", nil
	}}}
	if _, err := prov.CreateIssue(context.Background(), "o", "r", "Title", "/assign @user\n"); err == nil || !strings.Contains(err.Error(), "quick action") {
		t.Fatalf("create = %v, want quick action refusal", err)
	}
}

func TestGitLabProvider_AcceptsACommandInACodeBlock(t *testing.T) {
	prov := &GitLabProvider{Runner: funcCLIRunner{fn: func(string, []string) (string, string, error) {
		return "{\"iid\":42,\"title\":\"T\"}", "", nil
	}}}
	body := "Run this:\n\n```\n/gtw fix 42\n```\n"
	if _, err := prov.CreateIssue(context.Background(), "o", "r", "Title", body); err != nil {
		t.Fatalf("a command in a code block = %v, want no refusal", err)
	}
}
