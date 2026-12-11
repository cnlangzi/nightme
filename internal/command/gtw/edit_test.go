package gtw

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/chatsession"
)

func TestFactory_EditIssueReview(t *testing.T) {
	for _, tc := range []struct {
		name, cli, host, owner, repo, repoRef, endpoint, method, bodyField, response, body, revisedDiff string
	}{
		{
			name: "GitHub", cli: "gh", host: "github.com", owner: "o", repo: "r", repoRef: "github.com/o/r",
			endpoint: "repos/o/r/issues/42", method: "PATCH", bodyField: "body",
			response:    `{"number":42,"title":"Original title","body":"Original body\n","state":"CLOSED"}`,
			body:        "  Revised body\n\n```sh\necho hello\n```\n",
			revisedDiff: "+   Revised body\n",
		},
		{
			name: "GitLab", cli: "glab", host: "gitlab.example.org", owner: "g/sub", repo: "r",
			repoRef: "https://gitlab.example.org/g/sub/r", endpoint: "projects/g%2Fsub%2Fr/issues/42", method: "PUT", bodyField: "description",
			response:    `{"iid":42,"title":"Original title","description":"Original body\n","state":"closed"}`,
			revisedDiff: "- Original body\n```",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newMaterialRig(t, "review-edit")
			mustGit(t, rig.cs.SelectedCwd(), "remote", "set-url", "origin", "https://"+tc.host+"/"+tc.owner+"/"+tc.repo+".git")
			var calls []string
			var gotBody string
			cli := funcCLIRunner{fn: func(name string, args []string) (string, string, error) {
				if name != tc.cli || len(args) < 3 {
					t.Fatalf("unexpected CLI call: %s %q", name, args)
				}
				if slices.Equal(args[:3], []string{"issue", "view", "42"}) {
					calls = append(calls, "read")
					if got := argAfter(args, "--repo"); got != tc.repoRef {
						t.Errorf("read --repo = %q, want %q", got, tc.repoRef)
					}
					return tc.response, "", nil
				}
				calls = append(calls, "update")
				fileArg := argAfter(args, "-F")
				file, ok := strings.CutPrefix(fileArg, tc.bodyField+"=@")
				if !ok {
					t.Fatalf("unexpected body flag: %q", fileArg)
				}
				want := []string{"api", "--method", tc.method, tc.endpoint, "-f", "title=Proposed title", "-F", fileArg, "--hostname", tc.host}
				if !slices.Equal(args, want) {
					t.Fatalf("update args = %q, want %q", args, want)
				}
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				gotBody = string(data)
				return "", "", nil
			}}
			var provider GitProvider = &GitHubProvider{host: tc.host, Runner: cli}
			if tc.cli == "glab" {
				provider = &GitLabProvider{host: tc.host, Runner: cli}
			}
			rig.f.deps.Detect = fakeDetect(provider)

			path := startIssueEdit(t, rig, "/gtw edit #42 Clarify behavior\nKeep the examples")
			turns := rig.cap.sent()
			prompt := turns[0][0].Text
			for _, want := range []string{"Original title", `Original body\n`, "Clarify behavior\nKeep the examples"} {
				if !strings.Contains(prompt, want) {
					t.Errorf("draft prompt missing %q", want)
				}
			}
			writeIssueEdit(t, path, "Proposed title", "First proposal\n")
			requireEditReply(t, rig, "/gtw edit #42 -y", "has not been shown in chat")
			as := rig.cs.SelectedAgentSession()
			as.EndPrompt(agent.PromptEndClean)
			waitEditDiff(t, rig.ch, "msg-1", "- Original title\n+ Proposed title", "- Original body\n+ First proposal")

			if err := rig.cs.QueueUserMessage(chatsession.Message{
				ID: "revision", ChatID: rig.cs.ChatID, Kind: chatsession.MessageKindQueue,
				Blocks: []agent.ContentBlock{{Type: agent.ContentText, Text: "Revise the body"}},
			}); err != nil {
				t.Fatal(err)
			}
			writeIssueEdit(t, path, "Proposed title", tc.body)
			requireEditReply(t, rig, "/gtw edit #42 -y", "has not been shown in chat")
			as.EndPrompt(agent.PromptEndClean)
			waitEditDiff(t, rig.ch, "revision", "- Original body", tc.revisedDiff)
			rig.send(t, "/gtw new -y")
			if !slices.Equal(calls, []string{"read"}) {
				t.Fatalf("calls before confirmation = %v, want only the baseline read", calls)
			}

			requireEditReply(t, rig, "/gtw edit 42 -y", "✅ Updated issue "+tc.host+"/"+tc.owner+"/"+tc.repo+"#42")
			requireEditReply(t, rig, "/gtw edit 42 -y", "No reviewed edit draft")
			if !slices.Equal(calls, []string{"read", "read", "update"}) || gotBody != tc.body {
				t.Errorf("calls = %v, saved body = %q, want baseline read, reread, update with %q", calls, gotBody, tc.body)
			}
		})
	}
}

func TestFactory_EditIssueTargetGuards(t *testing.T) {
	rig := newMaterialRig(t, "edit-target")
	requireEditReply(t, rig, "/gtw", "/gtw edit <issue-id> [instructions]\n/gtw edit <issue-id> -y")
	requireEditReply(t, rig, "/gtw edit -y", "Specify a valid issue number")
	requireEditReply(t, rig, "/gtw edit 42 -y", "No reviewed edit draft")
	if got := rig.prov.Calls(); len(got) != 0 {
		t.Fatalf("calls before drafting = %v", got)
	}
	baseline := &Issue{ID: 42, Title: "Original", Body: "Original body"}
	rig.prov.SetIssue(42, baseline)
	prepareReviewedIssueEdit(t, rig)
	requireEditReply(t, rig, "/gtw edit #43 -y", "No reviewed edit draft for issue #43")
	requireEditReply(t, rig, "/gtw edit #42 -y extra", "Confirmation takes an issue number and -y")

	otherRepo := initTempRepo(t)
	mustGit(t, otherRepo, "remote", "add", "origin", "https://github.com/o/other.git")
	if err := rig.cs.SetSelectedCwd(otherRepo); err != nil {
		t.Fatal(err)
	}
	requireEditReply(t, rig, "/gtw edit #42 -y", "The edit draft targets github.com/o/r#42")
	mustGit(t, otherRepo, "remote", "set-url", "origin", "https://github.example.org/o/r.git")
	otherHost := newFakeGitProvider(ProviderGitHub, "github.example.org")
	rig.f.deps.Detect = fakeDetect(otherHost)
	requireEditReply(t, rig, "/gtw edit #42 -y", "The edit draft targets github.com/o/r#42")
	if got := otherHost.Calls(); len(got) != 0 {
		t.Errorf("mismatched host got provider calls: %v", got)
	}
	if got := rig.prov.Calls(); len(got) != 1 || got[0].Method != "GetIssue" {
		t.Errorf("target mismatch called the provider: %v", got)
	}
}

func TestFactory_EditIssueRemoteChanges(t *testing.T) {
	for _, changed := range []Issue{
		{ID: 42, Title: "Remote title", Body: "Original body"},
		{ID: 42, Title: "Original", Body: "Remote body"},
	} {
		t.Run(changed.Title+"/"+changed.Body, func(t *testing.T) {
			rig := newMaterialRig(t, "edit-conflict")
			rig.prov.SetIssue(42, &Issue{ID: 42, Title: "Original", Body: "Original body"})
			prepareReviewedIssueEdit(t, rig)
			rig.prov.SetIssue(42, &changed)
			requireEditReply(t, rig, "/gtw edit #42 -y", "Run /gtw edit #42 to draft from the latest version and review the new diff")
			if got := rig.prov.CallsByMethod("UpdateIssue"); len(got) != 0 {
				t.Fatalf("confirmation overwrote a remote change: %v", got)
			}
			requireEditReply(t, rig, "/gtw edit #42 -y", "No reviewed edit draft")
		})
	}
}

func TestFactory_EditIssueReadAndUpdateFailures(t *testing.T) {
	rig := newMaterialRig(t, "edit-failure")
	remoteErr := errors.New("tracker unavailable")
	rig.prov.SetGetIssueErr(42, remoteErr)
	requireEditReply(t, rig, "/gtw edit 42", "Could not read issue")
	if len(rig.cap.sent()) != 0 {
		t.Fatal("a failed baseline read dispatched an agent")
	}

	baseline := &Issue{ID: 42, Title: "Original", Body: "Original body"}
	rig.prov.SetIssue(42, baseline)
	prepareReviewedIssueEdit(t, rig)
	rig.prov.SetGetIssueErr(42, remoteErr)
	requireEditReply(t, rig, "/gtw edit 42 -y", "Could not read issue")
	if got := rig.prov.CallsByMethod("UpdateIssue"); len(got) != 0 {
		t.Fatalf("confirmation attempted an update despite the failed reread: %v", got)
	}

	rig.prov.SetIssue(42, baseline)
	rig.prov.updateIssueErr = remoteErr
	requireEditReply(t, rig, "/gtw edit 42 -y", "Could not update issue")
	rig.prov.updateIssueErr = nil
	requireEditReply(t, rig, "/gtw edit 42 -y", "✅ Updated issue github.com/o/r#42")
}

func TestGitLabProvider_UpdateIssueRefusesQuickActions(t *testing.T) {
	cli := &stubCLIRunner{}
	prov := &GitLabProvider{Runner: cli, host: "gitlab.com"}
	err := prov.UpdateIssue(t.Context(), "o", "r", 42, "Title", "Keep issue metadata\r\n/close\r\n/assign @someone")
	if err == nil || !strings.Contains(err.Error(), "possible GitLab quick action") || cli.callNum != 0 {
		t.Errorf("UpdateIssue error = %v, CLI calls = %d", err, cli.callNum)
	}
}

func startIssueEdit(t *testing.T, rig *materialRig, request string) string {
	t.Helper()
	t.Cleanup(func() { rig.f.mgr.discardIssueEdit(rig.cs.ChatID) })
	if reply := rig.send(t, request).Reply; reply != "" {
		t.Fatalf("draft request refused: %s", reply)
	}
	turns := rig.cap.sent()
	if len(turns) != 1 || len(turns[0]) != 1 {
		t.Fatalf("expected one drafting turn, got %v", turns)
	}
	_, pathLine, ok := strings.Cut(turns[0][0].Text, "Write only the draft file at ")
	path, _, _ := strings.Cut(pathLine, "\n")
	if !ok || path == "" {
		t.Fatal("the agent was not given a draft path")
	}
	return path
}

func prepareReviewedIssueEdit(t *testing.T, rig *materialRig) {
	t.Helper()
	path := startIssueEdit(t, rig, "/gtw edit 42")
	writeIssueEdit(t, path, "Proposed", "Proposed body")
	rig.cs.SelectedAgentSession().EndPrompt(agent.PromptEndClean)
	waitEditDiff(t, rig.ch, "msg-1", "+ Proposed body")
}

func writeIssueEdit(t *testing.T, path, title, body string) {
	t.Helper()
	data, err := json.Marshal(map[string]string{"title": title, "body": body})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitEditDiff(t *testing.T, ch *recordingCh, anchor string, want ...string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ch.mu.Lock()
		for _, msg := range ch.sends {
			if msg.ReplyTo == anchor && strings.HasPrefix(msg.Text, "Edit draft for ") {
				ch.mu.Unlock()
				for _, text := range want {
					if !strings.Contains(msg.Text, text) {
						t.Errorf("diff missing %q in %q", text, msg.Text)
					}
				}
				return
			}
		}
		ch.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no diff posted for %s", anchor)
}

func requireEditReply(t *testing.T, rig *materialRig, cmd, want string) {
	t.Helper()
	if got := rig.send(t, cmd).Reply; !strings.Contains(got, want) {
		t.Fatalf("%s replied %q, want %q", cmd, got, want)
	}
}
