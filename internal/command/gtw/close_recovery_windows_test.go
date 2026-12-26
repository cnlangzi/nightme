package gtw

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cnlangzi/nightme/internal/chatsession"
	"golang.org/x/sys/windows"
)

func TestIntegration_CloseWindowsInterruptedRemovalRestoresOnlyNewDeletions(t *testing.T) {
	repoRoot := initRepoIn(t, shortTempDir(t))
	wt := filepath.Join(repoRoot, "wt")
	const branch = "fix/42-test"
	for _, name := range []string{"already-missing.txt", "keep.txt"} {
		if err := os.WriteFile(filepath.Join(repoRoot, name), []byte("tracked\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, repoRoot, "add", "already-missing.txt", "keep.txt")
	mustGit(t, repoRoot, "commit", "-qm", "add recovery files")
	mustGit(t, repoRoot, "worktree", "add", "-b", branch, wt)
	if err := os.WriteFile(filepath.Join(repoRoot, ".git", "info", "exclude"), []byte("/.nightme/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, wt, "update-index", "--assume-unchanged", "already-missing.txt")
	priorMissing := filepath.Join(wt, "already-missing.txt")
	if err := os.Remove(priorMissing); err != nil {
		t.Fatal(err)
	}
	removed, kept := filepath.Join(wt, "README.md"), filepath.Join(wt, "keep.txt")
	original, err := os.ReadFile(removed)
	if err != nil {
		t.Fatal(err)
	}
	keptOriginal, err := os.ReadFile(kept)
	if err != nil {
		t.Fatal(err)
	}

	rig := newCloseRig(t)
	seedFix(t, rig, wt, repoRoot)
	rig.deps.Git = interruptedWorktreeRemove{interrupt: func() {
		if err := os.Remove(removed); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kept, []byte("retained edit"), 0o644); err != nil {
			t.Fatal(err)
		}
	}}
	work := rig.cs.Hold("msg-interrupted")
	ctx := chatsession.WithWork(context.Background(), work)
	_, err = RunClose(ctx, rig.cs, rig.deps, rig.cs.ChatID, "msg-interrupted", false)
	card := rig.rec.lastText()
	work.Release()
	if err != nil {
		t.Fatalf("RunClose: %v", err)
	}
	if outcome := settledOutcomeOfClose(t, rig.rec); outcome == nil || outcome.Success {
		t.Fatalf("close unexpectedly succeeded: %+v\n%s", outcome, card)
	}
	if !strings.Contains(card, "retry `/gtw close`") {
		t.Errorf("reply does not report recovery:\n%s", card)
	}
	if got, err := os.ReadFile(removed); err != nil || !bytes.Equal(got, original) {
		t.Errorf("newly deleted file was not restored: %q, %v", got, err)
	}
	if got, err := os.ReadFile(kept); err != nil || string(got) != "retained edit" {
		t.Errorf("existing file was overwritten: %q, %v", got, err)
	}
	if _, err := os.Stat(priorMissing); !os.IsNotExist(err) {
		t.Errorf("previously missing file was not left alone: %v", err)
	}
	if got := rig.cs.SelectedCwd(); !pathsEqual(got, wt) {
		t.Errorf("SelectedCwd = %q, want %q", got, wt)
	}
	if out, _ := mustGitOut(t, repoRoot, "branch", "--list", branch); strings.TrimSpace(out) == "" {
		t.Fatal("branch was deleted after failed removal")
	}

	if err := os.WriteFile(kept, keptOriginal, 0o644); err != nil {
		t.Fatal(err)
	}
	rig.deps.Git = ExecGitRunner{}
	if _, err := RunClose(context.Background(), rig.cs, rig.deps, rig.cs.ChatID, "msg-retry", false); err != nil {
		t.Fatalf("retry RunClose: %v", err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) || !pathsEqual(rig.cs.SelectedCwd(), repoRoot) {
		t.Fatalf("retry did not complete: worktree stat=%v, cwd=%q\n%s", err, rig.cs.SelectedCwd(), rig.rec.lastText())
	}
	if out, _ := mustGitOut(t, repoRoot, "branch", "--list", branch); out != "" {
		t.Errorf("branch remains after retry:\n%s", out)
	}
}

type interruptedWorktreeRemove struct {
	ExecGitRunner
	interrupt func()
}

func (g interruptedWorktreeRemove) Run(ctx context.Context, dir string, args ...string) (string, string, error) {
	if i := slices.Index(args, "worktree"); i >= 0 && i+1 < len(args) && args[i+1] == "remove" {
		g.interrupt()
		return "", "", context.Canceled
	}
	return g.ExecGitRunner.Run(ctx, dir, args...)
}

func TestIntegration_CloseWindowsLockedFileCanRetry(t *testing.T) {
	repoRoot := initRepoIn(t, shortTempDir(t))
	wt := filepath.Join(repoRoot, "wt")
	const branch = "fix/42-test"
	mustGit(t, repoRoot, "config", "core.longpaths", "false")
	if err := os.WriteFile(filepath.Join(repoRoot, "AAA.txt"), []byte("tracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repoRoot, "add", "AAA.txt")
	mustGit(t, repoRoot, "commit", "-qm", "add tracked sentinel")
	mustGit(t, repoRoot, "worktree", "add", "-b", branch, wt)
	if err := os.WriteFile(filepath.Join(repoRoot, ".git", "info", "exclude"), []byte("/.nightme/\n/deep/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(wt, "deep", strings.Repeat("a", 120), strings.Repeat("b", 120), strings.Repeat("c", 120))
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(deep, "locked.txt")
	if err := os.WriteFile(locked, []byte("held"), 0o644); err != nil {
		t.Fatal(err)
	}
	path, err := windows.UTF16PtrFromString(`\\?\` + locked)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if h != windows.InvalidHandle {
			windows.CloseHandle(h)
		}
	}()

	rig := newCloseRig(t)
	seedFix(t, rig, wt, repoRoot)
	rig.deps.Git = ExecGitRunner{}
	work := rig.cs.Hold("msg-locked")
	ctx := chatsession.WithWork(context.Background(), work)
	_, err = RunClose(ctx, rig.cs, rig.deps, rig.cs.ChatID, "msg-locked", false)
	card := rig.rec.lastText()
	work.Release()
	if err != nil {
		t.Fatalf("RunClose: %v", err)
	}
	if outcome := settledOutcomeOfClose(t, rig.rec); outcome == nil || outcome.Success {
		t.Fatalf("close unexpectedly succeeded: %+v\n%s", outcome, card)
	}
	if !strings.Contains(card, "retry `/gtw close`") {
		t.Errorf("reply does not report recovery:\n%s", card)
	}
	if got := rig.cs.SelectedCwd(); !pathsEqual(got, wt) {
		t.Fatalf("SelectedCwd = %q, want %q", got, wt)
	}
	if state, err := ReadGTWYml(wt); err != nil || state.Branch != branch {
		t.Fatalf("GTW state was not preserved: %+v, %v", state, err)
	}
	if text, err := os.ReadFile(locked); err != nil || string(text) != "held" {
		t.Fatalf("locked file was not preserved: %q, %v", text, err)
	}
	if out, _ := mustGitOut(t, repoRoot, "worktree", "list", "--porcelain"); !strings.Contains(out, "branch refs/heads/"+branch) {
		t.Fatalf("registered worktree and branch missing:\n%s", out)
	}
	if out, _ := mustGitOut(t, wt, "-c", "core.longpaths=true", "status", "--porcelain"); out != "" {
		t.Fatalf("partial removal left tracked changes:\n%s", out)
	}

	if err := windows.CloseHandle(h); err != nil {
		t.Fatal(err)
	}
	h = windows.InvalidHandle
	if _, err := RunClose(context.Background(), rig.cs, rig.deps, rig.cs.ChatID, "msg-retry", false); err != nil {
		t.Fatalf("retry RunClose: %v", err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Errorf("retry did not remove the worktree: %v\n%s", err, rig.rec.lastText())
	}
	if got := rig.cs.SelectedCwd(); !pathsEqual(got, repoRoot) {
		t.Errorf("SelectedCwd after retry = %q, want %q", got, repoRoot)
	}
	if out, _ := mustGitOut(t, repoRoot, "branch", "--list", branch); out != "" {
		t.Errorf("branch remains after retry:\n%s", out)
	}
	if out, _ := mustGitOut(t, repoRoot, "worktree", "list", "--porcelain"); strings.Count(out, "worktree ") != 1 {
		t.Errorf("worktree registration remains after retry:\n%s", out)
	}
}
