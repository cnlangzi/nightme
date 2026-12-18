package gtw

// Integration tests for the push-verify path against the real
// `git` binary. They pair a throwaway repo (initRepoIn /
// addLocalRemote from close_integration_test.go) with the real
// ExecGitRunner, so the argv gtw builds is the argv git parses.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// longBranchName is the branch an older nightme derived from a
// long issue title: 128 bytes, one byte under the cap it used.
//
// It is the name from the incident — the push itself succeeded and
// the verify step that followed died with "failed to stat '…': File
// name too long".
const longBranchName = "21-fix-tunnel-yamux-fallback-drops-unclaimed-inbound-streams-" +
	"relay-bidirectional-stalls-on-full-duplex-tunnel-over-websocket-now"

// commitIn makes a commit in dir and returns nothing — the helper
// the tests use to move the branch tip.
func commitIn(t *testing.T, dir, file, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", file, err)
	}
	mustGit(t, dir, "add", file)
	mustGit(t, dir, "commit", "-q", "-m", "commit "+file)
}

// TestIntegration_CountUnpushed_LongBranchName covers the incident:
// the unpushed count is spelled `branch --not branch@{u}`, so no
// argv element carries the branch name twice. The range form
// (`branch@{u}..branch`) needs 2 × 128 + 6 = 262 bytes in ONE
// element, which overruns NAME_MAX — git then falls back to
// lstat'ing the element as a path and dies with "failed to stat
// '…': File name too long".
func TestIntegration_CountUnpushed_LongBranchName(t *testing.T) {
	repoRoot := initRepoIn(t, shortTempDir(t))
	addLocalRemote(t, repoRoot)

	if len(longBranchName) != 128 {
		t.Fatalf("test branch is %d bytes, want 128", len(longBranchName))
	}
	mustGit(t, repoRoot, "checkout", "-q", "-b", longBranchName)
	commitIn(t, repoRoot, "one.txt", "one\n")
	mustGit(t, repoRoot, "push", "-q", "-u", "origin", longBranchName)

	// One commit on top of the upstream — the count must be 1.
	commitIn(t, repoRoot, "two.txt", "two\n")

	deps := HandlerDeps{Git: ExecGitRunner{}}
	n, err := countUnpushed(context.Background(), repoRoot, longBranchName, deps)
	if err != nil {
		t.Fatalf("countUnpushed on a 128-byte branch: %v", err)
	}
	if n != 1 {
		t.Errorf("unpushed = %d, want 1", n)
	}
	commits, err := listUnpushedCommits(context.Background(), repoRoot, longBranchName, deps)
	if err != nil {
		t.Fatalf("listUnpushedCommits on a 128-byte branch: %v", err)
	}
	if len(commits) != 1 {
		t.Errorf("unpushed commits = %d, want 1: %v", len(commits), commits)
	}
}

// TestIntegration_RevListNotMatchesRangeSyntax pins the
// equivalence the split argv relies on: `branch --not branch@{u}`
// and `branch@{u}..branch` count the same commits.
func TestIntegration_RevListNotMatchesRangeSyntax(t *testing.T) {
	repoRoot := initRepoIn(t, shortTempDir(t))
	addLocalRemote(t, repoRoot)

	mustGit(t, repoRoot, "checkout", "-q", "-b", "feature")
	commitIn(t, repoRoot, "one.txt", "one\n")
	mustGit(t, repoRoot, "push", "-q", "-u", "origin", "feature")
	// The upstream lags one commit behind.
	commitIn(t, repoRoot, "two.txt", "two\n")

	notForm, _, err := (ExecGitRunner{}).Run(context.Background(), repoRoot,
		"rev-list", "--count", "feature", "--not", "feature@{u}")
	if err != nil {
		t.Fatalf("rev-list --not: %v", err)
	}
	rangeForm, _, err := (ExecGitRunner{}).Run(context.Background(), repoRoot,
		"rev-list", "--count", "feature@{u}..feature")
	if err != nil {
		t.Fatalf("rev-list range: %v", err)
	}
	if strings.TrimSpace(notForm) != strings.TrimSpace(rangeForm) {
		t.Errorf("--not form = %q, range form = %q; they must count the same commits",
			strings.TrimSpace(notForm), strings.TrimSpace(rangeForm))
	}
	if strings.TrimSpace(notForm) != "1" {
		t.Errorf("unpushed = %q, want 1", strings.TrimSpace(notForm))
	}
}
