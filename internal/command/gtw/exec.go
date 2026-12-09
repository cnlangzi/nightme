package gtw

import (
	"bytes"
	"context"
	"errors"
	"github.com/cnlangzi/nightme/internal/proc"
	"os"
	"strings"

	"github.com/cnlangzi/nightme/internal/timeouts"
)

// runCmd is the canonical exec.CommandContext wrapper used by every
// CLI runner in this package (git, gh, glab, hook scripts). It
// exists so the CWD / capture / context contract lives in exactly
// one place — every runner below delegates to it, and any future
// runner (e.g. `tea`, `gh ext`, custom wrappers) should too.
//
// Contract:
//
//   - If dir is non-empty, cmd.Dir is set explicitly. This is the
//     safety property: callers MUST pass a known-valid working
//     directory (a worktree path, a repo root, …) so the spawned
//     process does not inherit a daemon CWD that may have been
//     stale'd since startup (moved/deleted worktree, NFS gone away,
//     …). The previous ExecCLIRunner omitted cmd.Dir entirely,
//     which manifested as `gh pr create` failing with `git: fatal:
//     Unable to read current working directory` whenever the
//     daemon's CWD no longer existed. Centralising the wrap makes
//     it impossible to forget again.
//
//   - If dir is empty, cmd.Dir is left unset and the child inherits
//     the parent CWD. This matches the historical behavior of the
//     CLI runner and hooks so callers that don't yet know their
//     workspace (rare; usually only during early discovery) keep
//     working.
//
//   - stdout / stderr are captured to buffers; trailing newlines
//     are stripped (strings.TrimRight(s, "\n"), i.e. all of them,
//     not just one). Every runner in this package has historically
//     returned output without a trailing newline, and downstream
//     string-matching logic (branch-name comparisons, remote-URL
//     parsing, …) relies on that contract — preserving it here
//     keeps callers from re-Trimming per call site.
//
//   - The provided ctx is honored for cancellation and timeout.
//     As a safety net, when the caller did NOT set a deadline
//     (e.g. passed context.Background from a code path that
//     forgot to wrap), runCmd applies timeouts.CLI so a hung
//     network call can't park the dispatcher forever. When the
//     caller DID set a deadline, it is used directly — the
//     caller's deadline always wins.
func runCmd(ctx context.Context, dir, name string, args ...string) (stdout, stderr string, err error) {
	return runCmdEnv(ctx, dir, nil, name, args...)
}

// runCmdEnv is runCmd with extra environment entries appended to
// the child's environment. The entries are appended after the
// platform's MSYS handling, so a caller that must keep git
// non-interactive (`GIT_TERMINAL_PROMPT=0`) can do so without
// changing the contract every other runner in this package relies
// on. A nil / empty extra slice is exactly runCmd.
func runCmdEnv(ctx context.Context, dir string, extraEnv []string, name string, args ...string) (stdout, stderr string, err error) {
	if name == "" {
		return "", "", errors.New("gtw: cli: empty command name")
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeouts.CLI)
		defer cancel()
	}
	cmd := proc.New(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	// MSYS env handling: applied only on Windows via the
	// applyMSYSEnvNoPathConv helper in exec_windows.go. On
	// Unix/macOS the helper is a no-op (we just inherit
	// os.Environ()), so cmd.Env stays platform-agnostic.
	cmd.Env = append(applyMSYSEnvNoPathConv(os.Environ()), extraEnv...)
	// fix-git-lock-file 2026-08-29: proc.New already wires
	// SIGTERM → grace → SIGKILL via cmd.Cancel (see
	// internal/proc.NewWith), so a cancelled `git`
	// (typical 3s-timeout path) drops .git/index.lock cleanly
	// instead of leaving a stale lock the next LLM Bash tool
	// would collide with. No per-call wiring needed here.
	var so, se bytes.Buffer
	cmd.Stdout = &so
	cmd.Stderr = &se
	if err := cmd.Run(); err != nil {
		return strings.TrimRight(so.String(), "\n"),
			strings.TrimRight(se.String(), "\n"), err
	}
	return strings.TrimRight(so.String(), "\n"),
		strings.TrimRight(se.String(), "\n"), nil
}
