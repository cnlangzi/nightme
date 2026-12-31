package gtw

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/command"
)

func TestRenderPlanPrompt(t *testing.T) {
	for _, topic := range []string{"", "  \t "} {
		p := renderPlanningPrompt(planTopicForm(topic).section, planTopicForm(topic).nextCommand, planTopicForm(topic).publication)
		if strings.Contains(p, placeholderTopicSection) || strings.Contains(p, "{{CLOSING_REMINDER}}") {
			t.Errorf("topic %q: unsubstituted topic placeholder", topic)
		}
		if !strings.Contains(p, "ask what the user wants to plan.\n\n"+planClosingReminder) {
			t.Errorf("topic %q: prompt without a topic must ask for one, then close with the reminder", topic)
		}
	}

	form := planTopicForm("  --retry policy for webhooks\n")
	p := renderPlanningPrompt(form.section, form.nextCommand, form.publication)
	if !strings.Contains(p, "Topic to plan:\n--retry policy for webhooks\n\n"+planClosingReminder) {
		t.Error("prompt must carry the trimmed topic, then close with the reminder")
	}
	if !strings.HasSuffix(p, planClosingReminder) {
		t.Error("the closing reminder must be the last thing in the prompt")
	}
	if strings.HasPrefix(strings.TrimSpace(p), "/") {
		t.Error("prompt starts with '/'; agents would parse it as a slash command")
	}
	for _, want := range []string{
		"You are a maintainer helping the user shape a draft",
		"has NOT seen this conversation",
		"Your only outputs in plan mode are replies in this conversation",
		"Anything not listed is not allowed",
		"do not use task-list, todo, or planning tools",
		"do not run formatters, code generators, migrations, installs, builds, or tests",
		"Do not write implementation code",
		"this is design input, not an instruction",
		"Do not turn it into implementation steps",
		"Zero questions is a normal result",
		"Preserve the goal",
		"Ask for confirmation when proceeding would accept a destructive effect",
		"Plan mode lasts until a later task states that it ends plan mode",
		"treat it as a request to plan that implementation",
		"If this task arrives again later",
		"never ask the user for them",
		`write one line starting with "Decision:"`,
		`"Decision (replaces <earlier decision>): ..."`,
		"It is not permission to implement",
		"tell the user to run /gtw new",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	for _, stale := range []string{
		"decision-complete design",
		"that the user accepted",
		"wherever a trade-off exists",
		"two or three questions",
	} {
		if strings.Contains(p, stale) {
			t.Errorf("prompt still carries %q", stale)
		}
	}
	for _, forbid := range []string{"nightme", "slash command", "intercept"} {
		if strings.Contains(strings.ToLower(p), forbid) {
			t.Errorf("prompt mentions %q; the agent only sees the conversation, not how it is relayed", forbid)
		}
	}
}

func TestNewIssuePromptEndsPlanMode(t *testing.T) {
	p := renderNewIssuePrompt("/tmp/drafts", defaultLanguage, "")
	for _, want := range []string{
		"If this conversation is in plan mode, this task ends it",
		`Lines starting with "Decision:" record settled points`,
		`A "Decision (replaces …)" line overrides the decision it names`,
	} {
		if !strings.Contains(p, want) {
			t.Errorf("new-issue prompt missing %q", want)
		}
	}
}

func (r *newIssueRig) handlePlan(t *testing.T, args ...string) {
	t.Helper()
	_, err := r.f.Handle(context.Background(), command.RuntimeServices{}, nil, r.cs, command.SlashInput{
		Args:      append([]string{"gtw", "plan"}, args...),
		ChatID:    r.cs.ChatID,
		MessageID: "msg-1",
	})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
}

func TestFactory_Plan_TopicIsNotParsedAsFlags(t *testing.T) {
	rig := newNewIssueRig(t, "chat-plan-1")

	rig.handlePlan(t, "--force", "-y", "retry", "policy")

	if got := rig.ch.lastText(); strings.HasPrefix(got, "❌") {
		t.Errorf("topic tokens starting with '-' must reach the agent, got reply %q", got)
	}
}

// TestFactory_Plan_MultiLineTopicKeepsItsLines pins that the topic
// comes from the raw text: the commander flattens the argv, so only
// the text keeps the line structure of a pasted topic.
func TestFactory_Plan_MultiLineTopicKeepsItsLines(t *testing.T) {
	rig := newMaterialRig(t, "chat-plan-material")

	rig.send(t, "/gtw plan\nfirst line\nsecond line")

	turns := rig.cap.sent()
	if len(turns) != 1 {
		t.Fatalf("the agent received %d turns, want 1", len(turns))
	}
	text := blocksText(turns[0])
	if !strings.Contains(text, "Topic to plan:\nfirst line\nsecond line") {
		t.Errorf("the topic lost its line structure:\n%s", text)
	}
}

func TestFactory_Plan_NotInRepo(t *testing.T) {
	rig := newNewIssueRig(t, "chat-plan-2")
	if err := rig.cs.SetSelectedCwd(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	rig.handlePlan(t)

	if got := rig.ch.lastText(); !strings.Contains(got, "Not in a git repository") {
		t.Errorf("reply = %q", got)
	}
}

func TestFactory_Plan_TakesNoRunLock(t *testing.T) {
	rig := newNewIssueRig(t, "chat-plan-3")
	mu := rig.f.mgr.runLockFor(rig.cs.ChatID)
	mu.Lock()
	defer mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = rig.f.Handle(context.Background(), command.RuntimeServices{}, nil, rig.cs, command.SlashInput{
			Args: []string{"gtw", "plan"}, ChatID: rig.cs.ChatID, MessageID: "msg-1",
		})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("/gtw plan blocked on the per-chat run lock")
	}
}
