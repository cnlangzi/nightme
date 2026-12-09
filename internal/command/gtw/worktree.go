package gtw

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cnlangzi/nightme/internal/pathutil"
)

// GitRunner abstracts the git CLI. The default implementation uses
// os/exec. Tests can inject a fake to assert on argv without spawning
// a process.
type GitRunner interface {
	Run(ctx context.Context, dir string, args ...string) (stdout, stderr string, err error)
}

// nonInteractiveGitRunner is the optional capability a GitRunner
// can implement to run one command with git's credential prompt
// disabled. A background caller has no terminal to answer a prompt
// on, so an unauthenticated remote must fail fast instead of
// parking the caller until its deadline.
//
// A GitRunner that does not implement it (every test fake) keeps
// working: the caller falls back to Run.
type nonInteractiveGitRunner interface {
	RunNonInteractive(ctx context.Context, dir string, args ...string) (stdout, stderr string, err error)
}

// ExecGitRunner is the production GitRunner: it shells out to the
// `git` binary on PATH. dir may be empty (run in the caller's cwd);
// otherwise it is the working directory of the spawned process.
type ExecGitRunner struct{}

// Run implements GitRunner by delegating to runCmd (see exec.go) —
// the exec / Dir / capture plumbing lives in one place, so this
// path can never drift from the CLI runner's. dir may be empty
// (run in the caller's cwd); otherwise it is the working
// directory of the spawned process.
//
// A failure that git attributes to an existing index lock is
// recovered here: the lock is removed when it is demonstrably stale
// and the command is retried once. See gitlock.go.
func (ExecGitRunner) Run(ctx context.Context, dir string, args ...string) (string, string, error) {
	if len(args) == 0 {
		return "", "", errors.New("gtw: git: empty argv")
	}
	stdout, stderr, err := runCmd(ctx, dir, "git", args...)
	if err == nil {
		return stdout, stderr, nil
	}
	lockPath, ok := parseGitLockConflict(stderr)
	if !ok {
		return stdout, stderr, err
	}
	return recoverGitLockConflict(ctx, dir, args, stdout, stderr, err, lockPath, runGitCmd)
}

// RunNonInteractive implements nonInteractiveGitRunner: the same
// argv, dir and capture contract as Run, with
// `GIT_TERMINAL_PROMPT=0` appended to the child's environment so a
// remote that wants credentials fails instead of prompting a
// terminal the caller does not have. The index-lock recovery of Run
// is not applied: the caller fetches, which writes no index.
func (ExecGitRunner) RunNonInteractive(ctx context.Context, dir string, args ...string) (string, string, error) {
	if len(args) == 0 {
		return "", "", errors.New("gtw: git: empty argv")
	}
	return runCmdEnv(ctx, dir, []string{"GIT_TERMINAL_PROMPT=0"}, "git", args...)
}

var _ nonInteractiveGitRunner = ExecGitRunner{}

// runGitCmd re-runs a git invocation. It is the retry hook of the
// lock-conflict recovery.
func runGitCmd(ctx context.Context, dir string, args ...string) (string, string, error) {
	return runCmd(ctx, dir, "git", args...)
}

// ErrNotInGitRepo is returned by RepoRoot when cwd (or the
// `dir` argument) is not inside a git working tree. The caller
// surfaces this to the user as "send this from inside a git repo".
var ErrNotInGitRepo = errors.New("gtw: not in a git repository")

// RepoRoot returns the absolute path of the current repository's
// working tree root, given any path inside it. Equivalent to
// `git rev-parse --show-toplevel` but does not depend on the caller's
// cwd (uses `dir` as the starting point).
func RepoRoot(ctx context.Context, dir string, git GitRunner) (string, error) {
	out, _, err := git.Run(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNotInGitRepo, err)
	}
	// `git rev-parse --show-toplevel` always prints exactly one
	// line; the GitRunner strips trailing newlines, but the test
	// fake may not. Trim defensively.
	out = strings.TrimSpace(out)
	if out == "" {
		return "", ErrNotInGitRepo
	}
	return out, nil
}

// RemoteOriginURL returns the URL of the "origin" remote, or "" if
// no origin is configured. Consumed by gtw.runFixRemote to drive
// Provider detection (URL hint + optional API probe for self-hosted
// GitHub Enterprise / GitLab). Local mode (runFixLocal) does not
// call this — local worktrees have no remote issue.
//
// The provider abstraction lives in internal/command/gtw/provider.go.
func RemoteOriginURL(ctx context.Context, dir string, git GitRunner) (string, error) {
	out, _, err := git.Run(ctx, dir, "remote", "get-url", "origin")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// BranchExists reports whether `branch` is present in the local
// repository (refs/heads/<branch>). Used by the §5.3.1 decision
// card to detect collisions.
//
// The "miss" case is signalled by `git show-ref --verify --quiet`
// exiting non-zero with a short stderr ("!" with no further
// output). Any other non-zero exit is treated as a real error
// (e.g. repo corruption) and bubbled up. We use a duck-typed
// ExitCode() check on the runner's error to keep tests free of
// *exec.ExitError's unexported fields.
func BranchExists(ctx context.Context, dir, branch string, git GitRunner) (bool, error) {
	stdout, stderr, err := git.Run(ctx, dir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err == nil {
		_ = stdout
		return true, nil
	}
	// "Quiet" mode never prints. The non-quiet variant below
	// would, but we use a simpler heuristic: a real error has
	// non-empty stderr; a miss has empty stderr.
	if stderr != "" {
		return false, err
	}
	return false, nil
}

// RemoteBranchExists reports whether branch exists on the
// origin remote. Equivalent to
// git ls-remote --heads origin <branch> -- empty stdout means
// the branch is not on origin; any non-empty line (one per ref)
// means it is.
//
// F-237: git status --porcelain --branch trusts local config
// (branch.<name>.{remote,merge}) and the cached
// refs/remotes/origin/<branch> SHA. A branch that was pushed
// then deleted server-side -- or pulled into a sibling worktree
// from a stale clone -- leaves a cached tracking ref whose
// ## branch...origin/branch porcelain header makes
// CollectReadiness believe the branch is on origin when it
// actually is not. RemoteBranchExists is the probe that catches
// that lie (see CollectReadinessForDispatch / verifyUpstreamOnOrigin).
//
// Returns (false, nil) on:
//   - empty git ls-remote output (branch truly absent on origin)
//   - exit-zero with no refs (no upstream branch matching <branch>)
//
// Returns (false, err) only when git itself failed (no origin
// remote, network down, etc.). Callers should treat this as
// "cannot verify" rather than "definitely absent" -- see the
// graceful-fallback logic in verifyUpstreamOnOrigin.
//
// The output of git ls-remote --heads origin <branch> is
// <sha>	refs/heads/<branch> per matching ref; we do not
// parse the SHA, only check for non-empty output. The CLI
// strips trailing newlines so a single matching ref produces
// a single non-empty line.
// lsRemoteKnownErrors maps a known git ls-remote stderr fragment
// to a friendly hint string. Each fragment is the literal
// substring we match on; the hint is appended after the trimmed
// stderr so the original message is still visible.
//
// "could not read Username" — git's auth-prompt failure on an
// HTTPS remote without cached credentials.
// "unable to access" — DNS / network failure to origin.
// "does not appear to be a git repository" — origin URL points
// somewhere that isn't a git server.
//
// Unmatched stderr falls through to the generic wrap path —
// dispatchPR surfaces the raw stderr verbatim, NEVER
// reinterpreted as one of the known fragments. The user's
// product principle: known errors get friendly hints; unknown
// errors get the truth.
var lsRemoteKnownErrors = []struct {
	fragment string
	hint     string
}{
	{"could not read Username", "hint: configure git credentials (e.g. `gh auth login` or `git config credential.helper`)"},
	{"unable to access", "hint: check network connectivity and the origin remote URL (`git remote -v`)"},
	{"does not appear to be a git repository", "hint: verify `git remote -v` — origin should point at the same host as the PR target"},
}

// RemoteBranchExists reports whether `branch` is present on the
// origin remote's refs/heads namespace via
// `git ls-remote --heads origin <branch>`. The CLI strips trailing
// newlines so a single matching ref produces a single non-empty
// line.
//
// Error contract:
//   - known stderr fragments (auth / network / not-a-repo) →
//     wrapped error includes the original stderr PLUS a friendly
//     hint pointing at the next step;
//   - unknown stderr → wrapped verbatim, NO hint attached;
//   - empty stderr → wrapped from the underlying exec error.
//
// Used by /gtw pr's first readiness gate ("origin/<branch>
// ref exists"). The PR dispatcher surfaces the error directly;
// we deliberately do NOT silently fall back to "no upstream"
// on transient errors — that would mislead the user into
// running /gtw push when the real problem is the network.
func RemoteBranchExists(ctx context.Context, dir, branch string, git GitRunner) (bool, error) {
	out, stderr, err := git.Run(ctx, dir, "ls-remote", "--heads", "origin", branch)
	if err != nil {
		trimmed := strings.TrimSpace(stderr)
		for _, k := range lsRemoteKnownErrors {
			if strings.Contains(trimmed, k.fragment) {
				return false, fmt.Errorf("git ls-remote --heads origin %s: %s\n%s",
					branch, trimmed, k.hint)
			}
		}
		// Unknown stderr — preserve verbatim, no hint. The user
		// can read the original git message and decide.
		if trimmed != "" {
			return false, fmt.Errorf("git ls-remote --heads origin %s: %s", branch, trimmed)
		}
		return false, fmt.Errorf("git ls-remote --heads origin %s: %w", branch, err)
	}
	return strings.TrimSpace(out) != "", nil
}

// CurrentBranch returns the active branch name, or "" if the repo
// is in detached HEAD state. Used by rebuildGTWContext to figure
// out whether the current cwd is part of an active /gtw fix.
func CurrentBranch(ctx context.Context, dir string, git GitRunner) (string, error) {
	out, stderr, err := git.Run(ctx, dir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		// Detached HEAD / missing ref → empty stdout → treat as
		// "no current branch" rather than a hard error.
		if stderr == "" {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// DefaultBranch discovers the repository's default branch name
// (e.g. "main", "master", "develop"). Two-tier fallback:
//
//  1. `git symbolic-ref --short refs/remotes/origin/HEAD` —
//     set by GitHub / GitLab / most remotes on first clone;
//     fastest path, no network.
//  2. `git ls-remote --symref origin HEAD` — asks the remote
//     directly. Catches skinny / fresh clones that haven't
//     pulled origin/HEAD into the local cache yet.
//
// Returns the bare branch name (no `origin/` prefix). Errors
// when both strategies yield nothing; the message is tailored
// to the actual failure mode (no origin vs. unreachable remote)
// so the remediation hint applies.
//
// We deliberately do NOT guess "main" / "master" by name: a
// silent default would pick the wrong branch on repos whose
// upstream is `develop`, `trunk`, etc.
func DefaultBranch(ctx context.Context, dir string, git GitRunner) (string, error) {
	if branch, ok := defaultBranchFromOriginHead(ctx, dir, git); ok {
		return branch, nil
	}
	branch, stderr, ok := defaultBranchFromRemoteSymref(ctx, dir, git)
	if ok {
		return branch, nil
	}
	switch {
	case strings.Contains(stderr, "no origin remote"):
		// Pre-check already explained the failure: origin was
		// never configured. Suggest the right fix (not the
		// generic "set-head" hint, which can't help here).
		return "", fmt.Errorf(
			"could not determine default branch: no origin remote " +
				"configured (run `git remote add origin <url>` then " +
				"`git fetch origin`)",
		)
	case stderr != "":
		// ls-remote failed for a reason other than "no origin"
		// (auth, network, DNS, …). Fold the real stderr into
		// the message so the user knows what actually went
		// wrong before retrying.
		return "", fmt.Errorf(
			"could not determine default branch: refs/remotes/origin/HEAD "+
				"is not set and `git ls-remote --symref origin HEAD` failed "+
				"(%s); run `git remote set-head origin --auto` or "+
				"`git fetch origin` to populate it",
			stderr,
		)
	default:
		return "", fmt.Errorf(
			"could not determine default branch: refs/remotes/origin/HEAD " +
				"is not set and `git ls-remote --symref origin HEAD` did not " +
				"return a symref (run `git remote set-head origin --auto` " +
				"or `git fetch origin` to populate it)",
		)
	}
}

// defaultBranchFromOriginHead reads the locally cached
// refs/remotes/origin/HEAD. Returns (branch, true) on success;
// ("", false) when the ref is missing, malformed, or the
// underlying git call fails (caller tries the next strategy).
func defaultBranchFromOriginHead(ctx context.Context, dir string, git GitRunner) (string, bool) {
	out, _, err := git.Run(ctx, dir,
		"symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		return "", false
	}
	ref := strings.TrimSpace(out)
	branch := strings.TrimPrefix(ref, "origin/")
	if branch == "" || branch == ref {
		return "", false
	}
	return branch, true
}

// defaultBranchFromRemoteSymref asks the remote directly via
// `git ls-remote --symref origin HEAD`. Output line shape on
// remotes that advertise the symref:
//
//	ref: refs/heads/<branch>\tHEAD
//	<sha>\tHEAD
//
// We want the first line — it's the symref pointing at the
// remote's default. Older / non-standard remotes that don't
// advertise HEAD return only the SHA line; we treat that as
// "no result" so the caller can surface a clean error.
//
// Returns (branch, stderr, ok):
//   - (branch, "", true) on hit;
//   - ("", "no origin remote", false) when origin isn't even
//     configured (caught by the cheap pre-check, no network);
//   - ("", <real stderr>, false) when the call failed for
//     auth / network / DNS reasons — caller folds the stderr
//     into the user-facing error.
//
// The ls-remote call is bounded by a short context deadline
// so a hung credential prompt (private remote, no
// credential helper, daemon has no TTY) fails fast instead
// of parking /gtw sync on the runCmd CLI timeout.
func defaultBranchFromRemoteSymref(ctx context.Context, dir string, git GitRunner) (string, string, bool) {
	if _, _, err := git.Run(ctx, dir, "remote", "get-url", "origin"); err != nil {
		return "", "no origin remote", false
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, stderr, err := git.Run(ctx, dir,
		"ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return "", stderr, false
	}
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(line, "ref: refs/heads/")
		if !ok {
			continue
		}
		branch, _, _ := strings.Cut(rest, "\t")
		// TrimSpace guards against CRLF line endings: runCmd
		// strips trailing `\n` but not `\r`, so a Windows-side
		// `ls-remote` could leave `\r` between the branch and
		// the `\t` separator.
		branch = strings.TrimSpace(branch)
		if branch != "" {
			return branch, "", true
		}
	}
	return "", "", false
}

// RefreshDefaultBranch brings repoRoot (which MUST be the
// primary checkout, not a linked worktree) up to date with
// the upstream default branch. Called by /gtw fix as a
// pre-worktree refresh and by /gtw sync as a user-invoked
// command. The sequence:
//
//  1. Discover the default branch (errors if no origin).
//  2. Verify repoRoot is the primary checkout (not a linked
//     worktree). `git checkout <default>` from a linked
//     worktree fails because the default branch is checked
//     out elsewhere; worse, git can silently switch the
//     worktree itself off the user's feature branch.
//  3. Refuse while a rebase is unfinished — clearing the index
//     lock alone does not make the repository usable.
//  4. Refuse if the primary checkout has uncommitted changes —
//     silently stashing / discarding would be hostile.
//  5. `git checkout <default>`.
//  6. `git pull --rebase origin <default>`.
//
// Returns (newHead, pullOut, err):
//   - newHead: the post-pull HEAD SHA, for callers that want
//     to label a success card ("based on origin/main@<sha>")
//     and verify the refresh moved the branch.
//   - pullOut: the raw `git pull --rebase` stdout ("Already
//     up to date.", "Updating X..Y\nFast-forward\n…", etc.).
//     /gtw sync passes this through to the user; /gtw fix
//     discards it in favour of its own success card layout.
func RefreshDefaultBranch(ctx context.Context, repoRoot string, deps HandlerDeps) (string, string, error) {
	branch, err := DefaultBranch(ctx, repoRoot, deps.Git)
	if err != nil {
		return "", "", err
	}

	// Step 2: enforce primary-checkout precondition. `git
	// rev-parse --git-dir` returns the per-worktree .git
	// location; `--git-common-dir` returns the shared .git
	// directory. They match only in the primary checkout.
	// Resolving both relative to repoRoot lets us compare
	// paths the same way regardless of how git printed them.
	gitDirRaw, _, err := deps.Git.Run(ctx, repoRoot, "rev-parse", "--git-dir")
	if err != nil {
		return "", "", fmt.Errorf("git rev-parse --git-dir in %s: %w", repoRoot, err)
	}
	commonDirRaw, _, err := deps.Git.Run(ctx, repoRoot, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", "", fmt.Errorf("git rev-parse --git-common-dir in %s: %w", repoRoot, err)
	}
	gitDir := pathutil.Clean(pathutil.Join(repoRoot, strings.TrimSpace(gitDirRaw)))
	commonDir := pathutil.Clean(pathutil.Join(repoRoot, strings.TrimSpace(commonDirRaw)))
	if gitDir != commonDir {
		return "", "", fmt.Errorf(
			"❌ %s is a linked worktree; default-branch refresh must run from the primary checkout. /cwd into the main repo first",
			repoRoot)
	}

	// Step 3: refuse while a rebase is unfinished. A killed
	// `git pull --rebase` leaves the rebase state behind, and the
	// next rebase refuses to run until the user clears it. The
	// repository is left untouched — aborting the rebase would
	// discard the user's in-flight commits, and that decision is
	// theirs.
	if rebase := unfinishedRebase(gitDir); rebase != "" {
		msg := fmt.Sprintf(
			"❌ %s is in the middle of a rebase (%s) — run `git rebase --abort` to clear it before refreshing",
			repoRoot, rebase)
		// `git rebase --abort` fails while the index lock is there,
		// and it leaves HEAD detached when it does — so name the
		// lock and the order of operations.
		if lock := indexLockPath(gitDir); lock != "" {
			msg += fmt.Sprintf(
				"\nremove the stale git index lock first: rm '%s' (`git rebase --abort` fails while it is there)",
				lock)
		}
		return "", "", errors.New(msg)
	}

	// Step 4: refuse on dirty main.
	statusOut, stderr, err := deps.Git.Run(ctx, repoRoot,
		"--no-optional-locks", "status", "--porcelain")
	if err != nil {
		return "", "", gitErr(fmt.Sprintf("git status %s", repoRoot), err, stderr)
	}
	if statusOut != "" {
		return "", "", fmt.Errorf(
			"❌ main repo %s has uncommitted changes — commit or stash first:\n%s",
			repoRoot, statusOut)
	}

	// Step 5: checkout.
	if _, stderr, err := deps.Git.Run(ctx, repoRoot, "checkout", branch); err != nil {
		return "", "", gitErr(fmt.Sprintf("git checkout %s in %s", branch, repoRoot), err, stderr)
	}

	// Step 6: pull --rebase. We pass explicit `<remote>
	// <branch>` so the command works on local branches that
	// have no upstream-tracking config. We use `--rebase` rather
	// than the default merge-style pull, OR `--ff-only`, for a
	// concrete UX reason:
	//
	//   - `--ff-only` rejects when the user's local main has
	//     un-pushed commits — every experiment the user did
	//     since their last pull blocks /gtw fix until they
	//     manually merge upstream. UX-hostile.
	//   - `--rebase` (default-style merge) creates a merge
	//     commit on the user's main — surprising for a tool
	//     they thought was just "create a worktree".
	//   - `--rebase` is the modern recommended default for
	//     upstream-tracking branches (per git docs and most
	//     major project READMEs). It replays the user's local
	//     commits on top of upstream, exactly matching the
	//     "I want my work to look like I started from the
	//     latest upstream" intent that drives /gtw fix.
	//
	// Mid-rebase conflicts leave the repo in a half-rebased
	// state; we surface the conflict (and the abort command)
	// verbatim so the user can `git rebase --abort` and retry
	// after resolving manually.
	pullOut, stderr, err := deps.Git.Run(ctx, repoRoot,
		"pull", "--rebase", "origin", branch)
	if err != nil {
		return "", pullOut, gitErr(fmt.Sprintf(
			"git pull --rebase origin %s in %s "+
				"(rebase conflict? resolve manually, then `git rebase --abort` to clean up before retrying)",
			branch, repoRoot), err, stderr)
	}

	// Report the new HEAD.
	headOut, _, err := deps.Git.Run(ctx, repoRoot, "rev-parse", "HEAD")
	if err != nil {
		return "", pullOut, fmt.Errorf("git rev-parse HEAD in %s: %w", repoRoot, err)
	}
	return strings.TrimSpace(headOut), pullOut, nil
}

// WorktreeEntry is one record of `git worktree list --porcelain`.
type WorktreeEntry struct {
	Path   string // absolute path of the worktree
	Branch string // branch name; empty for a detached HEAD or a bare repo
}

// ListWorktrees runs `git worktree list --porcelain` in dir and
// returns one entry per worktree, in git's order. The primary
// checkout is included — callers that must not select it filter it
// out themselves.
func ListWorktrees(ctx context.Context, dir string, git GitRunner) ([]WorktreeEntry, error) {
	out, _, err := git.Run(ctx, dir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	return parseWorktreePorcelain(out), nil
}

// parseWorktreePorcelain turns a porcelain listing into one entry
// per worktree. Porcelain is line-oriented: a "worktree <path>"
// line opens a record and the field lines that follow belong to
// it. "branch refs/heads/<name>" carries the branch; "detached" and
// "bare" records have none. "HEAD <sha>", "locked" and "prunable"
// are ignored.
func parseWorktreePorcelain(out string) []WorktreeEntry {
	var entries []WorktreeEntry
	var cur *WorktreeEntry
	for raw := range strings.SplitSeq(out, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "worktree "):
			if cur != nil {
				entries = append(entries, *cur)
			}
			cur = &WorktreeEntry{Path: strings.TrimPrefix(line, "worktree ")}
		case cur == nil:
			// A field line before the first record — nothing to
			// attach it to.
		case strings.HasPrefix(line, "branch refs/heads/"):
			cur.Branch = strings.TrimPrefix(line, "branch refs/heads/")
		}
	}
	if cur != nil {
		entries = append(entries, *cur)
	}
	return entries
}

// WorktreeListPath returns the absolute path of the worktree that
// currently holds `branch`, or "" if `branch` is not checked out
// in any worktree. Used by the §5.3.1 "join existing worktree"
// branch of the decision card.
func WorktreeListPath(ctx context.Context, dir, branch string, git GitRunner) (string, error) {
	entries, err := ListWorktrees(ctx, dir, git)
	if err != nil {
		return "", err
	}
	if branch == "" {
		return "", nil
	}
	for _, e := range entries {
		if e.Branch == branch {
			return e.Path, nil
		}
	}
	return "", nil
}

// sameWorktreePath reports whether two worktree paths name the same
// directory. The comparison is symlink-aware: on macOS
// `git rev-parse --show-toplevel` and `git worktree list
// --porcelain` can print the same directory as /var/... and
// /private/var/..., and on Windows the separator and the drive
// letter's case differ. pathutil.Equal absorbs the "./" / "//" /
// trailing-separator quirks; EvalSymlinks resolves the rest.
func sameWorktreePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if pathutil.Equal(a, b) {
		return true
	}
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		return false
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		return false
	}
	return pathutil.Equal(ra, rb)
}

// WorktreeAdd creates a fresh worktree at `path` based on `base`
// (any commit-ish: branch, tag, HEAD, etc.). Equivalent to
//
//	git worktree add -b <newBranch> <path> <base>
//
// when `newBranch` is non-empty, or
//
//	git worktree add <path> <base>
//
// when newBranch is empty (used by the §5.3.1 "join existing"
// branch of the decision card, where the branch already exists).
// F-PATHUTIL-001 §5.2: the worktree path is Normalized for git
// before being added to argv. On Windows, a yml-derived
// `c.Worktree` of "F:/foo" (forward slashes from git's
// rev-parse output) would otherwise reach `git worktree add` as
// "F:/foo" and trigger the same ERROR_INVALID_PARAMETER class of
// errors that WorktreeRemove used to hit.
//
// An empty path is a hard error here (not silently forwarded to
// git): it indicates an upstream caller passed a malformed value,
// and the user-visible git error would be opaque. Wrap the
// NormalizeForGit error in the WorktreeError shape so the
// /gtw fix/close path produces a clear error reply instead
// of "fatal: ".
func WorktreeAdd(ctx context.Context, dir, newBranch, path, base string, git GitRunner) error {
	args := []string{"worktree", "add"}
	if newBranch != "" {
		args = append(args, "-b", newBranch)
	}
	np, err := pathutil.NormalizeForGit(path)
	if err != nil {
		return &WorktreeError{
			Op:  "worktree_add",
			Err: fmt.Errorf("normalize worktree path %q: %w", path, err),
		}
	}
	path = np
	args = append(args, path)
	if base != "" {
		args = append(args, base)
	}
	_, stderr, err := git.Run(ctx, dir, args...)
	if err != nil {
		return &WorktreeError{
			Op:     "worktree_add",
			Stderr: stderr,
			Err:    err,
		}
	}
	return nil
}

// WorktreeRemove runs `git worktree remove [<--force>] <path>` from
// inside `dir` (which MUST be the main repo root — git refuses to
// run `worktree remove` from inside a worktree itself, returning
// "fatal: cannot remove the current working directory"). Used by
// /gtw close (F-XX §14.5) to tear down the worktree that /gtw fix
// created.
//
// force=true maps to `git worktree remove --force <path>`, which
// skips the "worktree contains modified or untracked files" safety
// net. /gtw close passes its parsed --force flag straight through
// (RunClose's step 4); this skips the worktree dirty check (step 3)
// too, so the user can opt into destroying uncommitted edits in one
// flag.
//
// F-PATHUTIL-001 §5.2 (regression for the gtw-close "Invalid
// argument" bug on Windows): the worktree path is Normalized for
// git before being added to argv. Without this, a yml whose
// `Worktree` is "F:/foo" (forward slashes from git's
// `rev-parse --show-toplevel` output) is passed verbatim to git,
// which forwards it to RemoveDirectoryW as-is and fails with
// ERROR_INVALID_PARAMETER. NormalizeForGit forces backslash
// form on Windows.
//
// Empty-path is a hard error: same rationale as WorktreeAdd —
// the yml field is mandatory (ReadGTWYml validates Worktree !=
// "") so reaching here with "" is an upstream bug, and we'd
// rather say so than forward `git worktree remove ""` and get
// a cryptic "fatal: " from git.
//
// On failure the returned *WorktreeError carries the git stderr
// tail so the caller can render a useful "why did it fail" reply.
func WorktreeRemove(ctx context.Context, dir, path string, force bool, git GitRunner) error {
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	np, err := pathutil.NormalizeForGit(path)
	if err != nil {
		return &WorktreeError{
			Op:  "worktree_remove",
			Err: fmt.Errorf("normalize worktree path %q: %w", path, err),
		}
	}
	path = np
	args = append(args, path)
	_, stderr, err := git.Run(ctx, dir, args...)
	if err != nil {
		return &WorktreeError{
			Op:     "worktree_remove",
			Stderr: stderr,
			Err:    err,
		}
	}
	return nil
}

// WorktreeError wraps a failed `git worktree add` so callers can
// render the last few lines of stderr to the user (F-45 §5.3.3
// decision card). The Op field distinguishes kinds for future use.
type WorktreeError struct {
	Op     string
	Stderr string
	Err    error
}

func (e *WorktreeError) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("gtw: git worktree %s: %v: %s", e.Op, e.Err, e.Stderr)
	}
	return fmt.Sprintf("gtw: git worktree %s: %v", e.Op, e.Err)
}

func (e *WorktreeError) Unwrap() error { return e.Err }

// maxPathComponentBytes is the filesystem limit on a single path
// component (NAME_MAX on ext4 / APFS). The branch name is one
// component of the worktree path, of .git/worktrees/<branch>/ and
// of the loose ref file, so it has to fit.
const maxPathComponentBytes = 255

// PreflightWorktreeCreate runs five cheap checks before
// `git worktree add`, so the user sees a clean error instead of
// `git`'s internal "fatal: ..." strings. Returns nil when all
// checks pass.
//
// F-XX: new for the gtw mode-split refactor.
//
// Checks (in order):
//
//  1. The branch name fits a single path component
//     (maxPathComponentBytes). Two tiers, on purpose: the
//     derivation caps what it produces at maxBranchBytes (128),
//     and this check allows up to the 255 bytes a filesystem
//     component holds. It fires for a branch this package did not
//     derive — the name becomes a path component right here, and
//     one that does not fit fails deep inside git with an opaque
//     "file name too long".
//  2. If `branch` is already attached to the target worktree
//     path (a re-entry after daemon recovery, or a same-path
//     repeat), return nil. The worktree directory exists
//     intentionally in this case; the caller treats it as
//     "already set up" rather than "create a new one".
//  3. Branch not already attached to a DIFFERENT worktree via
//     `git worktree list --porcelain` (catches `fatal: <branch>
//     is already checked out at <other>`).
//  4. Target path not already present on the filesystem
//     (catches `fatal: <path> already exists`).
//  5. Parent directory of the worktree path exists and is
//     writable by us (catches `fatal: cannot create directory
//     at <path>: Permission denied`).
//
// Pre-fix this code path deferred all checks to `WorktreeAdd`,
// relying on its opaque `*WorktreeError` for surface. Users had
// to read 10 lines of stderr to figure out which case they'd
// hit; preflight surfaces a one-line friendly error.
//
// The same-path short-circuit (check 2) means the caller MUST
// already have decided the branch is the right one — i.e. the
// caller has done BranchExists(...) and seen true. The runFix*
// callers honour that ordering; new callers should not skip
// the BranchExists check before invoking preflight.
func PreflightWorktreeCreate(ctx context.Context, repoRoot, branch, worktreePath string, git GitRunner) error {
	if n := len(branch); n > maxPathComponentBytes {
		return fmt.Errorf(
			"❌ branch name is %d bytes — a path component holds at most %d bytes",
			n, maxPathComponentBytes,
		)
	}
	attachedPath, err := WorktreeListPath(ctx, repoRoot, branch, git)
	if err != nil {
		return fmt.Errorf("git worktree list: %w", err)
	}
	// Resolve symlinks on both sides so macOS (/var vs /private/var)
	// doesn't make same-path compare fail. EvalSymlinks is a
	// no-op on Linux for non-symlinked paths.
	canonicalAttached := attachedPath
	canonicalTarget := worktreePath
	if a, err := filepath.EvalSymlinks(attachedPath); err == nil {
		canonicalAttached = a
	}
	if t, err := filepath.EvalSymlinks(worktreePath); err == nil {
		canonicalTarget = t
	}
	if attachedPath != "" && canonicalAttached == canonicalTarget {
		// Branch is attached at exactly the target path —
		// daemon-recovery / repeat-run case. Allow it.
		return nil
	}
	if attachedPath != "" {
		return fmt.Errorf(
			"❌ branch %q already checked out at %q — join that worktree, remove it, or pick a different branch",
			branch, attachedPath,
		)
	}

	if _, err := os.Stat(worktreePath); err == nil {
		return fmt.Errorf(
			"❌ worktree path %q already exists on filesystem — clean up before retrying",
			worktreePath,
		)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat worktree path %q: %w", worktreePath, err)
	}

	parent := pathutil.Dir(worktreePath)
	parentInfo, parentStatErr := os.Stat(parent)
	switch {
	case parentStatErr == nil:
		// Parent exists. Must be a directory (not a symlink to
		// a file, not a file itself).
		if !parentInfo.IsDir() {
			return fmt.Errorf(
				"❌ parent path %q exists but is not a directory",
				parent,
			)
		}
	case os.IsNotExist(parentStatErr):
		// Parent does NOT exist. `git worktree add` will create
		// the necessary parent directories on our behalf, so a
		// missing parent is fine — as long as the GRANDPARENT
		// (the directory that would contain the to-be-created
		// parent) is writable. Probe writability there.
		grandparent := pathutil.Dir(parent)
		probeDir, err := os.MkdirTemp(grandparent, ".gtw-grandparent-probe-*")
		if err != nil {
			return fmt.Errorf(
				"❌ cannot create worktree parent %q (grandparent %q not writable: %w)",
				parent, grandparent, err,
			)
		}
		_ = os.RemoveAll(probeDir)
		return nil
	default:
		return fmt.Errorf("stat parent %q: %w", parent, parentStatErr)
	}

	// Parent exists. Probe writability directly inside it.
	probeDir, err := os.MkdirTemp(parent, ".gtw-probe-*")
	if err != nil {
		return fmt.Errorf(
			"❌ parent directory %q is not writable: %w",
			parent, err,
		)
	}
	_ = os.RemoveAll(probeDir)
	return nil
}
