package gtw

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/agentsession/agentstest"
	"github.com/cnlangzi/nightme/internal/chatsession"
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

func issueEditPreview(t *testing.T, rig *materialRig, id string) string {
	t.Helper()
	deadline := time.After(3 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		rig.ch.mu.Lock()
		for _, m := range rig.ch.sends {
			if m.Kind == messages.OutReply && m.ReplyTo == id && strings.HasPrefix(m.Text, "**Issue edit draft:") {
				rig.ch.mu.Unlock()
				return m.Text
			}
		}
		rig.ch.mu.Unlock()
		select {
		case <-deadline:
			t.Fatalf("no issue edit preview for %s: %s", id, allText(rig.ch))
		case <-ticker.C:
		}
	}
}

func writeIssueEdit(t *testing.T, path, summary, title, body string) {
	t.Helper()
	data, err := json.Marshal(map[string]string{"summary": summary, "title": title, "body": body})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func startIssueEditReview(t *testing.T, rig *materialRig) (*Issue, string) {
	t.Helper()
	original := &Issue{ID: 42, Title: "Original title", Body: "Background\nOriginal body\n", State: "closed", Labels: []string{"kept"}}
	rig.prov.SetIssue(42, original)
	if reply := issueEditCommand(t, rig, "plan", "/gtw plan -i #42"); reply != "" {
		t.Fatal(reply)
	}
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
	calls := rig.prov.Calls()
	if len(calls) != 1 || calls[0].Method != "GetIssue" || calls[0].ID != 42 {
		t.Fatalf("plan provider calls = %+v", calls)
	}
	endIssueEditTurn(t, rig, "plan")
	if reply := issueEditCommand(t, rig, "draft", "/gtw update"); reply != "" {
		t.Fatal(reply)
	}
	turns = rig.cap.sent()
	if len(turns) != 2 {
		t.Fatalf("agent turns after update = %d", len(turns))
	}
	_, suffix, ok := strings.Cut(blocksText(turns[1]), "Write one JSON object to ")
	quoted, _, found := strings.Cut(suffix, " with string fields")
	path, err := strconv.Unquote(quoted)
	if !ok || !found || err != nil {
		t.Fatalf("could not locate the draft file in the agent prompt: %s", blocksText(turns[1]))
	}
	return original, path
}

func assertNoIssueWrite(t *testing.T, rig *materialRig) {
	t.Helper()
	for _, call := range rig.prov.Calls() {
		if call.Method != "GetIssue" {
			t.Errorf("unexpected provider call: %+v", call)
		}
	}
}

func TestFactory_IssueEditReviewsRevisionsAndSubmitsOnlyThePreview(t *testing.T) {
	rig := newMaterialRig(t, "issue-edit-review")
	original, path := startIssueEditReview(t, rig)
	writeIssueEdit(t, path, "Retitle and clarify", "Changed title", "Background\nDraft body\n")
	if reply := issueEditCommand(t, rig, "early", "/gtw update -y"); !strings.Contains(reply, "no reviewed") {
		t.Fatalf("confirm before preview: %q", reply)
	}
	assertNoIssueWrite(t, rig)
	endIssueEditTurn(t, rig, "draft")
	first := issueEditPreview(t, rig, "draft")
	for _, want := range []string{"Retitle and clarify", "-Original title", "+Changed title", "-Original body", "+Draft body"} {
		if !strings.Contains(first, want) {
			t.Errorf("first preview is missing %q: %s", want, first)
		}
	}

	if err := rig.cs.QueueUserMessage(chatsession.Message{
		ID: "revise", ChatID: rig.cs.ChatID, Kind: chatsession.MessageKindQueue, ReceivedAt: time.Now(),
		Blocks: []agent.ContentBlock{{Type: agent.ContentText, Text: "Keep the original title and clarify the body instead."}},
	}); err != nil {
		t.Fatal(err)
	}
	const revisedBody = "Background\nRevised body without a final newline"
	writeIssueEdit(t, path, "Clarify the body", original.Title, revisedBody)
	endIssueEditTurn(t, rig, "revise")
	second := issueEditPreview(t, rig, "revise")
	for _, want := range []string{"Clarify the body", "**Title:** unchanged", "+Revised body without a final newline", "No newline at end of field"} {
		if !strings.Contains(second, want) {
			t.Errorf("revised preview is missing %q: %s", want, second)
		}
	}
	if strings.Contains(second, "Changed title") || strings.Contains(second, "Draft body") {
		t.Fatalf("revised preview includes superseded content: %s", second)
	}

	issueEditCommand(t, rig, "new-yes", "/gtw new -y")
	for _, call := range rig.prov.CallsByMethod("CreateIssue") {
		t.Errorf("new -y consumed an edit draft: %+v", call)
	}
	assertNoIssueWrite(t, rig)
	writeIssueEdit(t, path, "Unreviewed change", "Unreviewed title", "Unreviewed body")
	turns := len(rig.cap.sent())
	if reply := issueEditCommand(t, rig, "confirm", "/gtw update -y"); !strings.Contains(reply, "✅ Updated github.com/o/r#42") {
		t.Fatalf("confirm reply = %q", reply)
	}
	calls := rig.prov.Calls()
	if len(calls) != 3 || calls[1].Method != "GetIssue" || calls[1].ID != 42 || calls[2] != (fakeProviderCall{
		Method: "UpdateIssue", Owner: "o", Repo: "r", ID: 42, IssueTitle: original.Title, IssueBody: revisedBody,
	}) {
		t.Fatalf("calls after confirmation = %+v", calls)
	}
	if got := len(rig.cap.sent()); got != turns {
		t.Fatalf("confirmation prompted the agent: turns = %d, want %d", got, turns)
	}
	if reply := issueEditCommand(t, rig, "repeat", "/gtw update -y"); !strings.Contains(reply, "no reviewed") {
		t.Fatalf("second confirmation = %q", reply)
	}
}

func TestFactory_IssueEditRefusesUnsafeConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		mutate     func(*testing.T, *materialRig, Issue)
		reads      int
		writes     int
	}{
		{"different repository", "does not match", func(t *testing.T, r *materialRig, _ Issue) {
			mustGit(t, r.cs.SelectedCwd(), "remote", "set-url", "origin", "https://github.com/o/other.git")
		}, 1, 0},
		{"different host", "does not match", func(t *testing.T, r *materialRig, _ Issue) {
			mustGit(t, r.cs.SelectedCwd(), "remote", "set-url", "origin", "https://gh.example.com/o/r.git")
			r.f.deps.Detect = fakeDetect(newFakeGitProvider(ProviderGitHub, "gh.example.com"))
		}, 1, 0},
		{"remote title only", "discuss and review the latest version", func(_ *testing.T, r *materialRig, issue Issue) {
			issue.Title = "Concurrent title"
			r.prov.SetIssue(42, &issue)
		}, 2, 0},
		{"remote body only", "discuss and review the latest version", func(_ *testing.T, r *materialRig, issue Issue) {
			issue.Body = "Concurrent body"
			r.prov.SetIssue(42, &issue)
		}, 2, 0},
		{"re-read failure", "tracker unavailable", func(_ *testing.T, r *materialRig, _ Issue) {
			r.prov.SetGetIssueErr(42, errors.New("tracker unavailable"))
		}, 2, 0},
		{"write failure", "write refused", func(_ *testing.T, r *materialRig, _ Issue) {
			r.prov.updateIssueErr = errors.New("write refused")
		}, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newMaterialRig(t, "issue-edit-refusal")
			original, path := startIssueEditReview(t, rig)
			writeIssueEdit(t, path, "Clarify", original.Title, "Reviewed body")
			endIssueEditTurn(t, rig, "draft")
			issueEditPreview(t, rig, "draft")
			tc.mutate(t, rig, *original)
			reply := issueEditCommand(t, rig, "confirm", "/gtw update -y")
			if !strings.HasPrefix(reply, "❌ ") || !strings.Contains(reply, tc.want) {
				t.Fatalf("confirm = %q, want refusal containing %q", reply, tc.want)
			}
			if reads := len(rig.prov.CallsByMethod("GetIssue")); reads != tc.reads {
				t.Errorf("remote reads = %d, want %d", reads, tc.reads)
			}
			if writes := len(rig.prov.CallsByMethod("UpdateIssue")); writes != tc.writes {
				t.Errorf("remote update attempts = %d, want %d", writes, tc.writes)
			}
			if creates := rig.prov.CallsByMethod("CreateIssue"); len(creates) != 0 {
				t.Errorf("unexpected creates: %+v", creates)
			}
		})
	}
}

func TestFactory_IssuePlanParsingAndUnboundUpdate(t *testing.T) {
	rig := newMaterialRig(t, "issue-plan-parse")
	for _, text := range []string{"/gtw plan -i", "/gtw plan -i 0", "/gtw plan -i nope", "/gtw plan -i 18446744073709551658", "/gtw plan -i 42 extra", "/gtw plan -i\n42"} {
		if reply := issueEditCommand(t, rig, "invalid", text); !strings.Contains(reply, "expected a positive issue number") {
			t.Errorf("%s = %q", text, reply)
		}
	}
	if reply := issueEditCommand(t, rig, "missing", "/gtw plan -i 42"); !strings.Contains(reply, "issue not found") {
		t.Fatalf("missing issue = %q", reply)
	}
	creationDir := rig.draftDir(t)
	writeDrafts(t, creationDir, "01.md", "# A creation draft\n\nNot an edit.\n")
	if reply := issueEditCommand(t, rig, "confirm", "/gtw update -y"); !strings.Contains(reply, "no reviewed") {
		t.Fatalf("confirm with only creation drafts = %q", reply)
	}
	if reply := issueEditCommand(t, rig, "no-target", "/gtw update"); !strings.Contains(reply, "select an issue first") {
		t.Fatalf("draft without a target = %q", reply)
	}
	if turns := rig.cap.sent(); len(turns) != 0 {
		t.Fatalf("an invalid plan or update dispatched %d turns", len(turns))
	}
	issueEditCommand(t, rig, "topic", "/gtw plan Keep -i in this topic\nsecond line")
	turns := rig.cap.sent()
	if len(turns) != 1 || !strings.Contains(blocksText(turns[0]), "Topic to plan:\nKeep -i in this topic\nsecond line") {
		t.Fatalf("ordinary plan did not preserve the topic: %v", turns)
	}
	if reads := rig.prov.CallsByMethod("GetIssue"); len(reads) != 1 || reads[0].ID != 42 {
		t.Fatalf("unexpected issue lookups: %+v", reads)
	}
	assertNoIssueWrite(t, rig)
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
