package gtw

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/messages"
	"github.com/cnlangzi/nightme/pkg/outcome"
)

// ctxSettledOutcome returns the outcome the command reported for
// the held message, or nil when the message never settled.
func ctxSettledOutcome(t *testing.T, ch *recordingCh) *outcome.Outcome {
	t.Helper()
	ch.mu.Lock()
	defer ch.mu.Unlock()
	for _, m := range slices.Backward(ch.sends) {
		if m.Kind == messages.OutMessageSettled {
			return m.Outcome
		}
	}
	return nil
}

// replyText returns the text of the last reply the command sent —
// the last non-settled message.
func replyText(t *testing.T, ch *recordingCh) string {
	t.Helper()
	ch.mu.Lock()
	defer ch.mu.Unlock()
	for _, m := range slices.Backward(ch.sends) {
		if m.Kind != messages.OutMessageSettled {
			return m.Text
		}
	}
	return ""
}

// loadCtx drives loadDispatchContext the way the dispatchers do —
// with a held message, so the reported outcome settles.
func loadCtx(
	t *testing.T,
	cs *chatsession.ChatSession,
	deps HandlerDeps,
) (Context, *Result, *recordingCh) {
	t.Helper()
	ch := captureCh(t, cs)
	c, res := runLoadCtx(t, cs, deps)
	return c, res, ch
}

// runLoadCtx runs loadDispatchContext against a session whose
// emitter is already wired.
func runLoadCtx(
	t *testing.T,
	cs *chatsession.ChatSession,
	deps HandlerDeps,
) (Context, *Result) {
	t.Helper()
	work := cs.Hold("msg")
	ctx := chatsession.WithWork(context.Background(), work)
	c, res := loadDispatchContext(ctx, cs, deps, "chat", "msg")
	work.Release()
	return c, res
}

// TestLoadDispatchContext_YmlBranchTooLong covers the length gate
// on the yml-present path: a branch name gtw cannot build git
// arguments from is refused before any git call goes out.
func TestLoadDispatchContext_YmlBranchTooLong(t *testing.T) {
	git := newPushGit()
	withCwd(t, t.TempDir())
	branch := strings.Repeat("b", 201)
	writeYml(t, mustPwd(t), Context{
		Worktree: mustPwd(t),
		Branch:   branch,
		RepoRoot: mustPwd(t),
	})

	cs := newPushChatSession(t)
	_, res, ch := loadCtx(t, cs, HandlerDeps{Git: git})
	if res == nil {
		t.Fatalf("expected early-return Result, got nil")
	}
	text := replyText(t, ch)
	if !strings.Contains(text, "❌ branch name is 201 bytes — over the 200-byte limit") {
		t.Errorf("reply missing the length complaint:\n%s", text)
	}
	if !strings.Contains(text, "↳ rename it: git branch -m <shorter-name>") {
		t.Errorf("reply missing the rename hint:\n%s", text)
	}
	// The yml is the source of truth here, so renaming the branch
	// alone leaves it naming the old one — the hint has to say so.
	if !strings.Contains(text, "↳ .nightme/gtw.yml still names the old branch") {
		t.Errorf("reply missing the yml hint:\n%s", text)
	}
	got := ctxSettledOutcome(t, ch)
	if got == nil {
		t.Fatal("the command reported no outcome")
	}
	if got.Status != http.StatusBadRequest {
		t.Errorf("outcome status = %d, want %d", got.Status, http.StatusBadRequest)
	}
	if got.StatusText != "the branch name is too long to work with" {
		t.Errorf("outcome status text = %q", got.StatusText)
	}
	if len(git.calls) != 0 {
		t.Errorf("git calls = %d, want 0 (the gate fires before any git call): %+v",
			len(git.calls), git.calls)
	}
}

// TestLoadDispatchContext_YmlBranchTooLong_RenameIsNotEnough
// covers the dead end the remedy used to lead to: the yml names the
// branch, so renaming the branch leaves the yml pointing at the old
// name and the next run refuses with the same message. The refusal
// must name the yml as the thing to fix.
func TestLoadDispatchContext_YmlBranchTooLong_RenameIsNotEnough(t *testing.T) {
	git := newPushGit()
	withCwd(t, t.TempDir())
	branch := strings.Repeat("b", 201)
	writeYml(t, mustPwd(t), Context{
		Worktree: mustPwd(t),
		Branch:   branch,
		RepoRoot: mustPwd(t),
	})

	cs := newPushChatSession(t)
	_, res, ch := loadCtx(t, cs, HandlerDeps{Git: git})
	if res == nil {
		t.Fatalf("expected early-return Result, got nil")
	}
	first := replyText(t, ch)

	// The user follows the remedy: the branch is renamed, the yml is
	// not touched. The gate must still refuse — and the reply must
	// point at the yml, not send the user around the same loop.
	writeYml(t, mustPwd(t), Context{
		Worktree: mustPwd(t),
		Branch:   branch,
		RepoRoot: mustPwd(t),
	})
	_, res2 := runLoadCtx(t, cs, HandlerDeps{Git: git})
	if res2 == nil {
		t.Fatalf("expected early-return Result, got nil")
	}
	second := replyText(t, ch)
	if !strings.Contains(second, "↳ .nightme/gtw.yml still names the old branch") {
		t.Errorf("second refusal does not point at the yml:\n%s", second)
	}
	if !strings.Contains(first, "↳ .nightme/gtw.yml still names the old branch") {
		t.Errorf("first refusal does not point at the yml:\n%s", first)
	}
}

// TestLoadDispatchContext_HeadBranchTooLong covers the length gate
// on the yml-absent path: the branch comes from
// `git rev-parse --abbrev-ref HEAD`, and an over-long name is
// refused before any other git call goes out.
func TestLoadDispatchContext_HeadBranchTooLong(t *testing.T) {
	git := newPushGit()
	withCwd(t, t.TempDir())
	branch := strings.Repeat("b", 201)
	git.onArgs([]string{"rev-parse", "--show-toplevel"}, mustPwd(t), "", nil)
	git.onArgs([]string{"rev-parse", "--abbrev-ref", "HEAD"}, branch+"\n", "", nil)

	cs := newPushChatSession(t)
	_, res, ch := loadCtx(t, cs, HandlerDeps{Git: git})
	if res == nil {
		t.Fatalf("expected early-return Result, got nil")
	}
	text := replyText(t, ch)
	if !strings.Contains(text, "❌ branch name is 201 bytes — over the 200-byte limit") {
		t.Errorf("reply missing the length complaint:\n%s", text)
	}
	if !strings.Contains(text, "↳ rename it: git branch -m <shorter-name>") {
		t.Errorf("reply missing the rename hint:\n%s", text)
	}
	// No yml here — the rename alone unblocks the run, so the yml
	// hint would be noise.
	if strings.Contains(text, ".nightme/gtw.yml") {
		t.Errorf("reply mentions the yml on the yml-absent path:\n%s", text)
	}
	got := ctxSettledOutcome(t, ch)
	if got == nil {
		t.Fatal("the command reported no outcome")
	}
	if got.Status != http.StatusBadRequest {
		t.Errorf("outcome status = %d, want %d", got.Status, http.StatusBadRequest)
	}
	// Only the two calls that discovered the branch — nothing else.
	if len(git.calls) != 2 {
		t.Errorf("git calls = %d, want 2 (the two rev-parse calls): %+v",
			len(git.calls), git.calls)
	}
}

// TestLoadDispatchContext_BranchAtLimit covers the boundary: a
// branch of exactly maxUsableBranchBytes still works.
func TestLoadDispatchContext_BranchAtLimit(t *testing.T) {
	git := newPushGit()
	withCwd(t, t.TempDir())
	branch := strings.Repeat("b", maxUsableBranchBytes)
	writeYml(t, mustPwd(t), Context{
		Worktree: mustPwd(t),
		Branch:   branch,
		RepoRoot: mustPwd(t),
	})

	cs := newPushChatSession(t)
	c, res, _ := loadCtx(t, cs, HandlerDeps{Git: git})
	if res != nil {
		t.Fatalf("expected a Context, got Result %+v", res)
	}
	if c.Branch != branch {
		t.Errorf("Branch = %q, want %q", c.Branch, branch)
	}
}

// TestLoadDispatchContext_OldLongBranchStillUsable covers the
// branches an older nightme derived: they are longer than what
// gtw derives now, but they still work — the gate must not lock
// them out, and the push verify must succeed on them.
func TestLoadDispatchContext_OldLongBranchStillUsable(t *testing.T) {
	git := newPushGit()
	withCwd(t, t.TempDir())
	branch := "21-fix-tunnel-yamux-fallback-drops-unclaimed-inbound-streams-" +
		"relay-bidirectional-stalls-on-full-duplex-tunnel-over-websocket-now"
	if len(branch) != 128 {
		t.Fatalf("test branch is %d bytes, want 128", len(branch))
	}
	writeYml(t, mustPwd(t), Context{
		Worktree: mustPwd(t),
		Branch:   branch,
		RepoRoot: mustPwd(t),
	})
	git.on("rev-list", "0", "", nil)

	cs := newPushChatSession(t)
	c, res, _ := loadCtx(t, cs, HandlerDeps{Git: git})
	if res != nil {
		t.Fatalf("expected a Context, got Result %+v", res)
	}
	if c.Branch != branch {
		t.Errorf("Branch = %q, want %q", c.Branch, branch)
	}
	n, err := countUnpushed(context.Background(), c.Worktree, c.Branch, HandlerDeps{Git: git})
	if err != nil {
		t.Fatalf("countUnpushed on a 128-byte branch: %v", err)
	}
	if n != 0 {
		t.Errorf("unpushed = %d, want 0", n)
	}
}
