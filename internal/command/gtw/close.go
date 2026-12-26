package gtw

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"

	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/command"
	"github.com/cnlangzi/nightme/internal/messages"
	"github.com/cnlangzi/nightme/internal/pathutil"
	"github.com/cnlangzi/nightme/pkg/outcome"
)

// statPath is the os.Stat function used by RunClose to detect
// unreachable cwd. Exposed as a package-level var so tests can
// swap in a stub that returns non-IsNotExist errors (EACCES,
// EIO, ESTALE, etc.) without chmod'ing the worktree directory —
// a transient stat failure must NOT clear selectedCwd / the AS
// pool, and that's easier to lock in via a stub than by chmod
// races (chmod 000 is silently bypassed for root on Linux, and
// the test would race with later reads anyway). Production uses
// os.Stat directly; tests restore via withStatStub in close_test.go.
var statPath = os.Stat

// maxDirtyFilesReported caps how many uncommitted paths we
// surface in the "worktree is dirty" error reply. 10 is the
// sweet spot the user tested with: enough to identify the
// problem (top of the porcelain output is the most-recent
// changes), short enough that a Feishu reply doesn't get
// truncated by the channel's own message-size limits.
const maxDirtyFilesReported = 10

// RunClose is the entry point for `/gtw close`. Mirrors RunFix
// in shape (ctx, cs, deps, chatID, messageID; returns
// *Result, error) so the factory can wire it through the same
// dispatcher pipeline. The trailing done flag is the `--done`
// switch: mark the work finished on the tracker.
//
// The default close tears the fix down locally only — worktree,
// branch, cwd. The tracker is left exactly as it was: ending the
// local session says nothing about the work being finished, and a
// wrong tracker state is more expensive than no tracker state. The
// `--done` close finalises the issue — every `nightme/*` label but
// the queue marker comes off and `nightme/done` goes on — and takes
// the `nightme/*` labels off the pull request the branch opened.
//
// The two modes differ in what they touch, not in how they tear the
// local session down:
//
//	default   issue labels untouched, PR labels untouched, no platform call
//	--done    issue labels finalised, PR labels finalised
//
// Flow (wip/gtw.md §14.5):
//
//  1. Look for `<cs.SelectedCwd()>/.nightme/gtw.yml` (no walk-up
//     by design — see §14.4 design rationale).
//
//  2. Refuse if missing — there's no active fix in this chat.
//
//     2.5. Finalise the issue's labels (`--done` only).
//
//     The issue side GATES the local cleanup: a platform-API failure
//     (auth expired, network down, repo moved) leaves the worktree +
//     branch + ASes fully intact — the yml is still the recovery
//     source of truth and the user can retry /gtw close once the
//     upstream call works.
//
//     Symmetric compensation: if a SUBSEQUENT local step (3
//     dirty / 4 worktree remove) fails after the labels changed,
//     the issue is put back the way it was, so a retry converges on
//     the same starting state. Without this compensation the
//     platform would say "done" while the local side still has the
//     worktree / branch / yml, and the retry would face that
//     divergence. Step 5 (branch -D) is NOT compensated: the
//     worktree — and with it the yml — is already gone by then, so
//     a retry cannot converge and a restore would only wedge the
//     issue.
//
//     2.7. Look up the pull request the branch opened (`--done`
//     only).
//
//     The number comes from the workspace's PR cache first (the
//     branch's own entry — /gtw pr already wrote it) and from the
//     platform only when the cache has nothing for that branch.
//     What the platform answers is written back to the cache.
//
//     It runs BEFORE the local teardown: the platform maps a branch
//     to its pull request only while the branch exists, and the
//     provider's CLI has to run in a directory that exists — the
//     close runs it in the repository root, which outlives the
//     worktree.
//
//  3. Refuse if the worktree has uncommitted changes (`git
//     status --porcelain` non-empty). Close is intentionally
//     all-or-nothing: commit, stash, or discard before
//     re-running. No --force escape hatch (deliberate — see
//     cmd.go runClose doc).
//
//  4. Run `git worktree remove <path>` from inside the main
//     repo (git refuses to run that command from inside a
//     worktree itself). The yml file goes away with the
//     worktree — no explicit unlink needed.
//
//     4.5. Finalise the pull request's labels, between the worktree
//     removal (4) and the branch deletion (5) (`--done` only).
//     They only WARN: the pull request's labels are bookkeeping
//     that nothing reads, so a failure there must not keep the
//     branch behind. The number comes from step 2.7, so this step
//     only needs the number. Running it after the worktree removal
//     means a close that aborts earlier (step 3 / step 4) leaves the
//     pull request's labels alone, so they need no compensation. A
//     branch without a PR has nothing to finalize and nothing to say.
//
//  5. `git branch -D <branch>` from repoRoot (always force-
//     delete — close is a "tear down the experiment" action
//     and the local branch was created by /gtw fix, never
//     published; the -d (lowercase) safe-delete would refuse
//     on unmerged, which is hostile here).
//
//  6. SetSelectedCwd back to repoRoot so the next agent message
//     spawns in the main repo. v1.5 removed the in-memory slot
//     clear that lived in this slot in older versions (the
//     retired step 7); nothing to do beyond SetSelectedCwd (the
//     yml disappears with the worktree at step 4).
//
//  8. Emit close's own success card.
//
//  9. Run `git pull --rebase origin <default>` on repoRoot and
//     emit the same sync card /gtw sync uses. Sync runs LAST
//     so the user sees the full sequence: close → sync. If sync
//     errors (dirty main, rebase conflict), its own error card
//     surfaces the cause — close's card above is not retracted
//     because the local fix session genuinely ended.
//
// On any error before step 6 (yml missing / dirty / worktree-
// remove / branch-delete fail) we leave the chat's active cwd
// untouched, so the user can retry once they fix the underlying
// problem. Step 9 (sync) runs unconditionally after step 8 — a
// sync error does not undo the local-fix tear-down.
//
// The chat's agent conversation in repoRoot is left alone: the
// fix conversation lived in the worktree's AgentSession, which
// step 2.6 drops together with the worktree. The main repo's own
// AgentSession keeps its context so the next user message
// continues the same thread.
func RunClose(
	ctx context.Context,
	cs *chatsession.ChatSession,
	deps HandlerDeps,
	chatID, messageID string,
	done bool,
) (*Result, error) {
	selectedCwd := cs.SelectedCwd()

	// --- step 0.5: dangling-cwd safety net -------------------------
	// Three failure modes the step 1+2 IsNotExist branch would
	// otherwise misreport as "no active fix to close":
	//
	//   (a) Another chat's /gtw close ran `git worktree remove`
	//       against THIS chat's fix worktree (or some external
	//       `rm -rf` ate the directory). selectedCwd now points
	//       at a path that does not exist; the yml is gone with
	//       the worktree.
	//
	//   (b) The chat just /cwd'd into a directory that someone
	//       else later removed (e.g. another chat's /gtw close
	//       on a sibling /gtw fix). selectedCwd is dangling;
	//       the user never ran /gtw fix here.
	//
	//   (c) selectedCwd is empty — short-circuited separately
	//       just below, with
	//       command.NoActiveCwdReply; never reaches the
	//       dangling-dir cleanup below.
	//
	// Cases (a) and (b) are resolved by closing+dropping the
	// ASes in the cwd, clearing the dangling state, and telling
	// the user to /cwd again. The successful close path
	// (step 2.6 below) does the same AS cleanup so the
	// principle generalises: a /gtw close that tears down a
	// worktree must kill the agent processes pinned to it,
	// otherwise they accumulate as orphans and drag the daemon
	// down.
	if selectedCwd == "" {
		return replyOutcome(ctx, cs.Emitter(), chatID, messageID,
			"❌ "+command.NoActiveCwdReply,
			command.FailedOutcome(http.StatusBadRequest, "the command needs an active workspace")), nil
	}
	// Stat failure handling: split the permanent case from the
	// transient case. IsNotExist means another /gtw close (or an
	// external `git worktree remove`) tore down this chat's
	// fix worktree — the path is gone, recovery is to clear
	// the dangling state and ask the user to /cwd again.
	// Anything else (EACCES, EIO, ESTALE, ENOTDIR, ENOTCONN) is
	// a transient or permission failure on a path that may
	// still be there in a moment — preserve all state, surface
	// the stat error as an IM reply, and let the user retry.
	//
	// F-PATHUTIL-001 §5.2: Normalize selectedCwd before stat so
	// a SelectedCwd stored with forward slashes (the common
	// form coming from `git rev-parse --show-toplevel` on
	// Windows, and what auto-restored ChatSessions may carry)
	// reaches os.Stat in canonical form. Without this, a path
	// like "F:/foo" might stat-fail on a case-sensitive Win32
	// API even though the directory exists.
	normalizedCwd := selectedCwd
	if n, err := pathutil.NormalizeForOS(selectedCwd); err == nil {
		normalizedCwd = n
	}
	if _, statErr := statPath(normalizedCwd); statErr != nil {
		if !os.IsNotExist(statErr) {
			return replyOutcome(ctx, cs.Emitter(), chatID, messageID,
				fmt.Sprintf("❌ cannot reach workspace: %s\n(stat: %v)\n"+
					"hint: this may be transient (e.g. NFS hiccup, briefly-unmounted volume). "+
					"retry /gtw close once the path is reachable again — the in-flight fix and "+
					"agent sessions are left intact.", selectedCwd, statErr),
				command.FailedOutcome(http.StatusInternalServerError, "the workspace could not be reached")), nil
		}
		// Always tear down ASes pinned to the unreachable path —
		// they are orphaned regardless of why the cwd vanished.
		droppedN, _ := cs.EvictAgentSessionsInCwd(selectedCwd)
		cs.ClearSelectedCwd()
		agentsLine := ""
		if n := droppedN; n > 0 {
			agentsLine = fmt.Sprintf("dropped %d orphaned agent session(s); ", n)
		}
		body := fmt.Sprintf(
			"⚠️ directory is unreachable: %s\n"+
				"it was deleted out from under this chat (e.g. by another "+
				"/gtw close running `git worktree remove`, or an external `rm -rf`).\n"+
				"%scleared the dangling cwd.\n"+
				"hint: run /cwd <path> to point this chat at a directory again.",
			selectedCwd, agentsLine)
		return replyOutcome(ctx, cs.Emitter(), chatID, messageID, body,
			outcome.Outcome{
				Success:    false,
				Status:     http.StatusInternalServerError,
				StatusText: "the workspace is gone; the dangling state was cleared",
			}), nil
	}

	// --- step 1+2: locate the snapshot ---------------------------
	c, err := ReadGTWYml(selectedCwd)
	if err != nil {
		if os.IsNotExist(err) {
			return replyOutcome(ctx, cs.Emitter(), chatID, messageID,
				"❌ no active fix to close in this chat\n"+
					"hint: /cwd into the /gtw fix worktree first (its "+
					"`.nightme/gtw.yml` is the close source of truth).",
				command.FailedOutcome(http.StatusNotFound, "there is no active fix to close")), nil
		}
		return replyOutcome(ctx, cs.Emitter(), chatID, messageID,
			fmt.Sprintf("❌ failed to read .nightme/gtw.yml: %v", err),
			command.FailedOutcome(http.StatusInternalServerError, "the gtw state file could not be read")), nil
	}

	if c.Worktree == "" {
		return replyOutcome(ctx, cs.Emitter(), chatID, messageID,
			"❌ .nightme/gtw.yml is malformed: worktree is empty",
			command.FailedOutcome(http.StatusInternalServerError, "the gtw state file is malformed")), nil
	}
	if c.RepoRoot == "" {
		return replyOutcome(ctx, cs.Emitter(), chatID, messageID,
			"❌ .nightme/gtw.yml is malformed: repoRoot is empty",
			command.FailedOutcome(http.StatusInternalServerError, "the gtw state file is malformed")), nil
	}

	// --- step 2.5: the issue's labels -------------------------------
	// The issue's labels GATE every local cleanup step that
	// follows. The local cleanup (worktree remove / branch delete /
	// AS drop) is destructive and one-way; if it ran first and the
	// label call then failed, the issue would keep a stale state
	// label forever with no local evidence pointing back at it. By
	// running the label step first and aborting on failure, the yml
	// remains the recovery source of truth and the user can retry
	// once the platform call works.
	//
	// The pull request's labels are handled later (step 4.5): they
	// are bookkeeping that nothing reads, so they only WARN, and
	// they only come off once the local cleanup has succeeded.
	//
	// Only the `--done` close has tracker state to write, so the
	// default close resolves no platform at all — it works with the
	// tracker unreachable.
	var plat closePlatform
	var labels labelFinalize
	var pr *messages.PR
	var labelWarning, prLookupWarning, prLabelWarning string

	if done {
		plat = resolveClosePlatform(ctx, c, deps)

		l, aborted, w := finalizeIssueLabels(ctx, c, plat, deps, cs, chatID, messageID)
		if aborted {
			// The helper already sent a user-facing error reply. Bail
			// before any local cleanup so the yml-driven state
			// (worktree + branch + ASes) stays fully intact.
			reportOutcome(ctx, command.FailedOutcome(http.StatusServiceUnavailable,
				"the issue labels could not be finalized"))
			return &Result{Consumed: true}, nil
		}
		labels, labelWarning = l, w
	}
	// A failed label-catalog check is a warning, not a failure: the
	// close still runs to its normal result. The warning rides
	// along on every reply the close itself produces — its success
	// card and its failure cards — so the user learns about it
	// wherever the close ends. The sync card that follows is a
	// separate step and does not repeat it.
	//
	// prLookupWarning is filled in by the PR lookup (step 2.7) and
	// prLabelWarning by the PR-side finalization further down
	// (step 4.5); the closure reads them when it runs.
	withWarning := func(body string) string {
		return prependWarning(body, labelWarning, prLookupWarning, prLabelWarning)
	}

	// --- step 2.6: close ASes pinned to the about-to-be-gone worktree ---
	// Every AgentSession whose Cwd == c.Worktree is orphaned the
	// moment `git worktree remove` (step 4) succeeds — its cwd
	// is gone. Without this step, the orphan agent processes
	// accumulate across fixes and drag the daemon down.
	//
	// Runs BEFORE the dirty check (step 3) so a live agent
	// cannot dirty the worktree in the small window between
	// the dirty check and `git worktree remove`; with the
	// agent still alive, that window was a TOCTOU where
	// step 4's worktree remove could fail with "contains
	// modified or untracked files" and the orphan bridge
	// survived every retry.
	//
	// Mirrors the cleanup the step 0.5 safety net performs.
	// The result is fed into the step 8 success card so the
	// user sees an `→ agents: N dropped ...` line when
	// applicable; the no-agents happy path keeps its existing
	// 4-line card body.
	droppedN, _ := cs.EvictAgentSessionsInCwd(c.Worktree)

	// --- step 2.7: the pull request, before the teardown ----------
	// The number of the pull request the branch opened is fetched
	// HERE, while the worktree is still there and the branch still
	// exists.
	//
	// It used to be fetched at step 4.5, after `git worktree
	// remove` had taken the worktree away — the provider's CLI was
	// bound to that worktree, so the spawn failed and the close
	// reported "provider CLI not installed" for a CLI that was
	// installed. Fetching it up front also spares the platform a
	// round-trip: /gtw pr already wrote the number into the
	// workspace's PR cache.
	//
	// Only the `--done` close looks the pull request up: the default
	// close leaves its labels alone, so the number would go unused.
	if done {
		pr, prLookupWarning = lookupClosePR(ctx, c, plat, deps)
	}

	// --- step 3: dirty check --------------------------------------
	// Close is intentionally all-or-nothing — the user must
	// commit / stash / discard before re-running. Neither
	// /gtw close nor /gtw fix exposes a --force; the yml
	// snapshot is the recovery source of truth for close,
	// and stale worktree paths are cleaned manually via
	// `git worktree remove --force <path>`.
	if err := assertWorktreeClean(ctx, c.Worktree, deps); err != nil {
		body := err.Error()
		if labels.changed() {
			// Local state untouched — put the issue's labels back
			// the way they were so a retry converges on the same
			// starting state.
			body += "\n" + restoreIssueLabels(ctx, labels)
		}
		return replyOutcome(ctx, cs.Emitter(), chatID, messageID, withWarning(body),
			command.FailedOutcome(http.StatusConflict, "the worktree has uncommitted changes")), nil
	}

	if restored, err := removeCloseWorktree(ctx, c, deps.Git); err != nil {
		stderr := stderrFromWorktreeErr(err)
		body := fmt.Sprintf("❌ git worktree remove failed: %v", err)
		if stderr != "" {
			body += "\n[git stderr tail]\n" + tailLines(stderr, 10)
		}
		if runtime.GOOS == "windows" {
			for line := range strings.SplitSeq(stderr, "\n") {
				if strings.HasSuffix(strings.TrimSpace(line), ": Filename too long") {
					body += "\nWindows long-path cleanup failed; shorten the remaining long paths."
					break
				}
			}
			if restored {
				body += "\nThe Git worktree and GTW state were restored; the local branch was kept. Resolve the file deletion error and retry `/gtw close`."
			} else {
				body += fmt.Sprintf("\nThe local branch was kept. Check the remaining files at %s and the Git worktree registration manually before retrying.", c.Worktree)
			}
		}
		if labels.changed() {
			body += "\n" + restoreIssueLabels(ctx, labels)
		}
		return replyOutcome(ctx, cs.Emitter(), chatID, messageID, withWarning(body),
			command.FailedOutcome(http.StatusInternalServerError, "the worktree could not be removed")), nil
	}

	// --- step 4.5: the PR's labels ---------------------------------
	// The pull request the branch opened gets its `nightme/*` state
	// labels off, so the tracker shows the work as finished on both
	// sides.
	//
	// It runs here, between the worktree removal and the branch
	// deletion, and it works on the pull request step 2.7 already
	// found — the lookup ran while the branch still existed, the
	// label calls only need the number. It runs after the local
	// cleanup succeeded, so a close that aborts on a dirty worktree
	// (step 3) or a failed removal (step 4) leaves the pull
	// request's labels alone — the issue's labels are restored on
	// those paths, and the PR's need no restoration, because they
	// are only touched once there is nothing left to abort.
	//
	// A failure here only WARNs: the PR's labels are bookkeeping
	// that nothing reads, and the local teardown must not wait for
	// them.
	//
	// Only the `--done` close finalises them: a pull request that is
	// still open is still waiting for review, and taking `nightme/*`
	// off it would say otherwise.
	var prLabels prLabelFinalize
	if done {
		prLabels, prLabelWarning = finalizePRLabels(ctx, plat, pr)
	}

	// --- step 5: delete the local branch --------------------------
	// `-D` (uppercase) is force-delete — refuses to keep the
	// branch even if it's not fully merged. Always force: the
	// branch was created by /gtw fix and the user is asking for
	// a full close, so a "branch not merged" refusal would be
	// hostile. Recovery remains possible via reflog if needed.
	// Mirrors the rollback path in fix.go.
	branchDeleteArgs := closeGitArgs("branch", "-D", c.Branch)
	if _, brStderr, brErr := deps.Git.Run(ctx, c.RepoRoot, branchDeleteArgs...); brErr != nil {
		// The issue's labels are only this close's business in the
		// `--done` mode; in the default mode they were never touched.
		labelsNote := "(the issue's labels were left alone — the worktree is already gone, so there is no fix left to close)"
		if done {
			labelsNote = "(the issue keeps the labels this close set — the worktree is already gone, so there is no fix left to close)"
		}
		body := fmt.Sprintf(
			"❌ git branch -D %s failed: %v\n"+
				"[git stderr tail]\n%s\n"+
				"hint: worktree at %s is already removed; from the main repository, clean up the branch manually with `git %s`\n"+
				"%s",
			c.Branch, brErr, tailLines(brStderr, 10), c.Worktree, strings.Join(branchDeleteArgs, " "), labelsNote,
		)
		// No compensation here. The worktree is gone, and with it the
		// yml — the recovery source of truth. A retry cannot converge
		// on anything, so putting the claim back would only leave the
		// issue claimed with no worktree and no command able to
		// release it. The labels stay as the close set them: the work
		// session is over, and only the branch ref is left.
		return replyOutcome(ctx, cs.Emitter(), chatID, messageID, withWarning(body),
			command.FailedOutcome(http.StatusInternalServerError, "the branch could not be deleted")), nil
	}

	// --- step 6: switch CWD back to repoRoot ----------------------
	if err := cs.SetSelectedCwd(c.RepoRoot); err != nil {
		// The worktree IS removed at this point. Failing to
		// switch CWD is awkward (user is stranded in a path
		// that no longer exists) but we surface the error so
		// they can run `/cwd <repoRoot>` manually.
		slog.Default().Warn("gtw: SetSelectedCwd back to repoRoot failed",
			"repo_root", c.RepoRoot,
			"err", err)
		return replyOutcome(ctx, cs.Emitter(), chatID, messageID,
			withWarning(fmt.Sprintf("⚠️ worktree removed but SetSelectedCwd(%s) failed: %v\n"+
				"run `/cwd %s` manually.", c.RepoRoot, err, c.RepoRoot)),
			outcome.Outcome{
				Success:    false,
				Status:     http.StatusInternalServerError,
				StatusText: "the worktree was removed but the chat stayed in it",
				Data: map[string]string{
					KeyWorktree: c.Worktree,
					KeyRepoRoot: c.RepoRoot,
				},
			}), nil
	}

	// --- step 6.5: clear PR cache for the workspace ----------------
	// The dead branch's PR is gone — write nil so the next
	// stamp on this cwd reflects that immediately. The branch
	// is being deleted, so a MaybeRefresh round-trip would be
	// wasted; clearing directly skips the network.
	if deps.PRCache != nil {
		// prcache is keyed by cwd (per-workspace). Clearing
		// the workspace's PR entry applies to every AS that
		// has ever stamped on this path.
		deps.PRCache.WritePR(c.Worktree, nil, "")
	}

	// --- step 8: close's own success card -------------------------
	// IM-friendly layout that mirrors the fix success card:
	// `✅` headline naming the branch, then one `→` row per
	// side effect (worktree torn down, branch deleted, yml gone
	// with the worktree, cwd switched back). The sync card that
	// follows in step 9 has its own format — close does not
	// preview or summarise it here, to keep card ownership clean.
	body := fmt.Sprintf(
		"✅ closed `%s`\n"+
			"→ worktree: %s (removed)\n"+
			"→ branch: %s (deleted)\n"+
			"→ .nightme/gtw.yml (removed with worktree)\n"+
			"→ cwd → %s",
		c.Branch, c.Worktree, c.Branch, c.RepoRoot,
	)
	// The platform half of the close: what came off the issue and
	// what went on. The row is absent when the close touched no
	// issue (a local fix, or an issue the tracker no longer knows).
	//
	// The default close has no platform half — it says instead that
	// the labels are still on the issue, because the tracker state
	// is now the human's to maintain.
	issueLine := issueLeftAloneLine(c)
	if done {
		issueLine = labels.cardLine()
	}
	if issueLine != "" {
		body += "\n" + issueLine
	}
	// The same for the pull request the branch opened. The row is
	// absent when the branch never had a PR.
	if line := prLabels.cardLine(); line != "" {
		body += "\n" + line
	}
	if n := droppedN; n > 0 {
		// Surface the agent-process cleanup only when it
		// actually fired. The no-agents happy path keeps
		// its existing 4-line card body.
		body += fmt.Sprintf("\n→ agents: %d dropped (orphaned by worktree removal)", n)
	}
	// Send close's own success card. The reply() return is
	// intentionally discarded — returning here would skip step 9's
	// separate sync card. Every other reply path in this file
	// uses `return reply(...), nil` because they're terminal;
	// step 8 is mid-flow by design.
	reply(ctx, cs.Emitter(), chatID, messageID, withWarning(body))

	// --- step 9: sync main (separate card) ----------------------
	// buildSyncReply shares the /gtw sync card formatter and
	// respects deps.SkipRefreshDefaultBranch (test seam). If
	// sync fails the error surfaces its own card with a ❌ prefix
	// (RefreshDefaultBranch's own errors sometimes lack one);
	// the close card above is NOT retracted because the local fix
	// session is genuinely over regardless.
	//
	// Single terminal step: all three sync branches (error /
	// normal / skip) fall through to the same return.
	syncBody, _, syncErr := buildSyncReply(ctx, c.RepoRoot, deps)
	if syncErr != nil {
		reply(ctx, cs.Emitter(), chatID, messageID,
			"❌ sync failed: "+syncErr.Error())
	} else if syncBody != "" {
		reply(ctx, cs.Emitter(), chatID, messageID, syncBody)
	}
	// else: SkipRefreshDefaultBranch set (test-only); no sync
	// card. close's card still stands.

	// The teardown itself succeeded; the sync that follows it is a
	// separate step. A failed sync leaves the work closed but the
	// default branch unrefreshed — half of the command's work
	// happened.
	if syncErr != nil {
		reportOutcome(ctx, outcome.Outcome{
			Success:    false,
			Status:     http.StatusInternalServerError,
			StatusText: "the worktree was closed but the main branch could not be synced",
			Data: map[string]string{
				KeyBranch:   c.Branch,
				KeyWorktree: c.Worktree,
				KeyRepoRoot: c.RepoRoot,
			},
		})
		return &Result{Consumed: true}, nil
	}
	reportOutcome(ctx, outcome.Outcome{
		Success:    true,
		Status:     http.StatusOK,
		StatusText: fmt.Sprintf("closed the fix on branch %s", c.Branch),
		Data: map[string]string{
			KeyBranch:   c.Branch,
			KeyWorktree: c.Worktree,
			KeyRepoRoot: c.RepoRoot,
		},
	})
	return &Result{Consumed: true}, nil
}

// labelFinalize records what the label step did to the issue, so the
// success card can report it and a failed local step can put the
// issue back the way it was.
type labelFinalize struct {
	// removed lists the labels this close took off the issue, by the
	// name the platform reported.
	removed []string

	// added is the label this close put on the issue — LabelDone.
	added string

	// addedPreexisting is true when the issue already carried
	// `added` before the close. The restore must leave such a label
	// alone: it was on the issue before, and the close did not put
	// it there.
	addedPreexisting bool

	// provider / owner / repo / issue identify the issue the labels
	// live on. provider is nil when the label step did not run.
	provider GitProvider
	owner    string
	repo     string
	issue    int
}

// changed reports whether the label step changed the issue at all.
// The compensation runs only then: there is nothing to put back when
// no label moved.
func (l labelFinalize) changed() bool {
	return len(l.removed) > 0 || l.added != ""
}

// cardLine renders the issue row of the close card: one `-<label>`
// entry per label that came off the issue, one `+<label>` entry per
// label that went on. Empty when the close touched no issue.
func (l labelFinalize) cardLine() string {
	if l.provider == nil {
		return ""
	}
	return labelCard{removed: l.removed, added: l.added}.
		row("issue", l.owner, l.repo, l.issue)
}

// issueLeftAloneLine renders the issue row of the close card for the
// default close: the close touched no tracker state, and the card
// says so — the issue still carries its labels, and a stale claim is
// cleared by hand.
//
// The owner/repo and the issue number come from the yml snapshot
// (Context.Repo / Context.Issue), never from the platform: the
// default close makes no remote call.
//
// Empty when the fix is local — a local fix has no issue.
func issueLeftAloneLine(c Context) string {
	if c.Issue <= 0 {
		return ""
	}
	target := fmt.Sprintf("#%d", c.Issue)
	if c.Repo != "" {
		target = c.Repo + target
	}
	return fmt.Sprintf("→ issue: %s (labels left alone — clear them by hand if the claim is stale)", target)
}

// labelCard is the label bookkeeping one row of the close card
// renders.
type labelCard struct {
	// removed lists the labels that came off.
	removed []string

	// added is the label that went on. Empty when nothing went on.
	added string

	// kept lists the labels that could not come off.
	kept []string
}

// row renders the `→ <kind>: owner/repo#N <labels>` line of the close
// card.
//
// One `-<label>` per label that came off, one `+<label>` per label
// that went on, one `!<label>` per label that could not come off.
// "no nightme/* labels" when nothing moved.
func (c labelCard) row(kind, owner, repo string, number int) string {
	parts := make([]string, 0, len(c.removed)+len(c.kept)+1)
	for _, label := range c.removed {
		parts = append(parts, "-"+label)
	}
	if c.added != "" {
		parts = append(parts, "+"+c.added)
	}
	for _, label := range c.kept {
		parts = append(parts, "!"+label)
	}
	if len(parts) == 0 {
		parts = append(parts, "no nightme/* labels")
	}
	return fmt.Sprintf("→ %s: %s/%s#%d %s",
		kind, owner, repo, number, strings.Join(parts, " "))
}

// closePlatform is the git platform the close's platform steps talk
// to: the provider plus the owner/repo it operates on.
//
// A platform carrying an error means "no platform reachable" — the
// tracker half of the close then has nothing to do.
type closePlatform struct {
	prov  GitProvider
	owner string
	repo  string
	err   error
}

// resolveClosePlatform resolves the platform the close works on.
//
// The resolution is shared by the issue-side and the PR-side
// finalization, so the close probes the host at most once.
//
// The provider's CLI runs in the repository root, not in the
// worktree: the close finalizes the pull request AFTER the worktree
// is gone, and a CLI bound to a directory that no longer exists
// cannot start.
func resolveClosePlatform(ctx context.Context, c Context, deps HandlerDeps) closePlatform {
	prov, owner, repo, err := resolveProvider(ctx, c, deps, c.RepoRoot)
	if err != nil {
		return closePlatform{err: err}
	}
	return closePlatform{prov: prov, owner: owner, repo: repo}
}

// finalizeIssueLabels drives the issue half of the close: it
// brings the issue's `nightme/*` labels to the state the close means.
//
// It marks the work done — every `nightme/*` label but the queue
// marker comes off and `nightme/done` goes on.
//
// The removal set comes from the issue's own labels, not from
// AllLabels: a hand-made `nightme/custom` is a nightme label too,
// and the platform reports the name it knows. The queue marker
// `nightme/assigned` is never touched — it belongs to the queue, not
// to the close.
//
// The step GATES the local cleanup: the worktree remove and the
// branch delete are one-way, so a label failure must abort the close
// before them. The yml then stays the recovery source of truth and
// the user retries once the platform call works.
//
// Returns:
//
//   - (labels, false, warning): the labels the step changed (empty
//     when the step did not run) and the warning to ride along on
//     the close's replies.
//   - (labels, true, warning): a user-facing error reply was sent;
//     the close must abort BEFORE any local cleanup.
//
// The helper sends its own error replies (with the ❌ prefix the
// rest of the close uses) so RunClose's main flow stays linear — it
// only inspects the `aborted` flag.
func finalizeIssueLabels(
	ctx context.Context,
	c Context,
	plat closePlatform,
	deps HandlerDeps,
	cs *chatsession.ChatSession,
	chatID, messageID string,
) (labelFinalize, bool, string) {
	// ModeLocal always writes Issue == -1 (types.go), and legacy yml
	// snapshots that predate the Mode field still have a positive
	// issue number per the empty-Mode-treats-as-ModeRemote
	// convention — so `c.Issue > 0` alone is the right gate.
	// c.RepoRoot == "" catches malformed snapshots (already filtered
	// by RunClose, but cheap to repeat here).
	if c.Issue <= 0 || c.RepoRoot == "" {
		return labelFinalize{}, false, ""
	}

	// The platform is resolved once for the whole close (see
	// resolveClosePlatform): the yml-cached c.Repo / c.Provider
	// shortcut when the snapshot carries one, the live remote URL
	// otherwise.
	if plat.err != nil {
		reply(ctx, cs.Emitter(), chatID, messageID,
			"❌ cannot reach GitHub/GitLab to finalize the issue labels: "+plat.err.Error())
		return labelFinalize{}, true, ""
	}
	prov, owner, repo := plat.prov, plat.owner, plat.repo

	// The label catalog is verified before the labels change, so the
	// repository keeps the gtw labels the next fix needs — and
	// `nightme/done` has to exist before it can be attached. A failed
	// check only warns: the attach that follows reports its own
	// failure if the label really is missing.
	var warning string
	if _, err := ensureRepoLabels(ctx, deps, prov, owner, repo); err != nil {
		warning = labelCheckWarning(owner, repo, err)
	}

	issue, err := prov.GetIssue(ctx, owner, repo, c.Issue)
	if err != nil {
		if errors.Is(err, ErrIssueNotFound) {
			// A deleted issue can never be labelled, and a close
			// that refused to run would strand the worktree for
			// good. Warn and carry on with the local cleanup.
			return labelFinalize{}, false, prependWarning(warning, fmt.Sprintf(
				"⚠️ issue #%d not found in %s/%s — no label was changed",
				c.Issue, owner, repo))
		}
		reply(ctx, cs.Emitter(), chatID, messageID, prependWarning(fmt.Sprintf(
			"❌ could not read issue #%d: %v\n"+
				"worktree and branch are left intact — retry /gtw close once "+
				"the platform call succeeds (auth / network / repo moved).",
			c.Issue, err), warning))
		return labelFinalize{}, true, warning
	}

	// The removal set: every nightme label the issue carries but the
	// queue marker. The names are the platform's own, so a label the
	// catalog does not know still comes off.
	toRemove := make([]string, 0, len(issue.Labels))
	donePreexisting := false
	for _, label := range issue.Labels {
		if !isNightmeLabel(label) {
			continue
		}
		if strings.EqualFold(label, LabelAssigned) {
			continue
		}
		if strings.EqualFold(label, LabelDone) {
			donePreexisting = true
			// The close puts `nightme/done` on the issue right after
			// this list is computed; taking it off again would undo
			// that. A stale `nightme/done` stays — which is the state
			// the close wants.
			continue
		}
		toRemove = append(toRemove, label)
	}

	// Add before remove: a failed add leaves the issue with the
	// state labels it had, which is a state the user can read. The
	// reverse order would strip the issue bare and then fail.
	added := ""
	if err := prov.AddIssueLabel(ctx, owner, repo, c.Issue, LabelDone); err != nil {
		reply(ctx, cs.Emitter(), chatID, messageID, prependWarning(fmt.Sprintf(
			"❌ could not add label %q to issue #%d: %v\n"+
				"worktree and branch are left intact — retry /gtw close once "+
				"the platform call succeeds (auth / network / repo moved).",
			LabelDone, c.Issue, err), warning))
		return labelFinalize{}, true, warning
	}
	added = LabelDone

	for _, label := range toRemove {
		if err := prov.RemoveIssueLabel(ctx, owner, repo, c.Issue, label); err != nil {
			// The labels already taken off stay off; a retry reads
			// the issue again and converges on the same end state.
			reply(ctx, cs.Emitter(), chatID, messageID, prependWarning(fmt.Sprintf(
				"❌ could not remove label %q from issue #%d: %v\n"+
					"worktree and branch are left intact — retry /gtw close once "+
					"the platform call succeeds (auth / network / repo moved).",
				label, c.Issue, err), warning))
			return labelFinalize{}, true, warning
		}
	}

	return labelFinalize{
		removed:          toRemove,
		added:            added,
		addedPreexisting: donePreexisting,
		provider:         prov,
		owner:            owner,
		repo:             repo,
		issue:            c.Issue,
	}, false, warning
}

// restoreIssueLabels is the symmetric rollback to finalizeIssueLabels.
// Called when a local cleanup step (dirty check, worktree remove)
// fails AFTER the labels changed — the platform would otherwise say
// "done" while the local side still has the worktree / branch / yml,
// and the retry would face that divergence.
//
// Only the `--done` close has labels to put back: the default close
// changes nothing on the tracker, so there is nothing to restore.
//
// Best-effort: the returned line names whatever could not be put
// back. A restore failure is communicated but does NOT escalate into
// a second top-level error — the user already has the original local
// error to act on.
//
// NOT called for the steps after the worktree remove (branch delete,
// cwd switch, sync): by then the worktree — and with it the yml, the
// recovery source of truth — is gone, so a retry cannot converge and
// a restore would only wedge the issue in a state no command can
// release.
func restoreIssueLabels(ctx context.Context, l labelFinalize) string {
	var failed []string
	for _, label := range l.removed {
		if err := l.provider.AddIssueLabel(ctx, l.owner, l.repo, l.issue, label); err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", label, err))
		}
	}
	if l.added != "" && !l.addedPreexisting {
		if err := l.provider.RemoveIssueLabel(ctx, l.owner, l.repo, l.issue, l.added); err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", l.added, err))
		}
	}
	if len(failed) > 0 {
		return fmt.Sprintf(
			"(could not restore %s on %s/%s#%d — the issue may be in an inconsistent state; "+
				"fix the labels by hand if a retry is needed)",
			strings.Join(failed, ", "), l.owner, l.repo, l.issue)
	}
	return fmt.Sprintf(
		"(issue labels restored on %s/%s#%d — fix the local state above and retry /gtw close)",
		l.owner, l.repo, l.issue)
}

// prLabelFinalize records what the PR-side label step did, so the
// success card can report it.
type prLabelFinalize struct {
	// number is the pull request the step worked on. Zero when the
	// branch never had one.
	number int

	// removed lists the labels the step took off the PR, by the name
	// the platform reported.
	removed []string

	// kept lists the labels the step could not take off the PR. They
	// are still on it.
	kept []string

	// owner / repo identify the repository the PR lives on.
	owner string
	repo  string
}

// cardLine renders the PR row of the close card: one `-<label>`
// entry per label that came off the PR, one `!<label>` entry per
// label that stayed on it. Empty when the close touched no PR.
func (p prLabelFinalize) cardLine() string {
	if p.number == 0 {
		return ""
	}
	return labelCard{removed: p.removed, kept: p.kept}.
		row("pr", p.owner, p.repo, p.number)
}

// lookupClosePR resolves the pull request the branch opened, before
// the local teardown takes the worktree away.
//
// It runs while the worktree is still there for two reasons: the
// platform maps a branch to its pull request only while the branch
// exists, and the provider's CLI has to run in a directory that
// exists.
//
// The workspace's PR cache answers first. /gtw pr already knows the
// number and wrote it there, so asking the platform again is a
// wasted round-trip. The cache only answers for the branch being
// closed: a workspace whose cached PR belongs to another branch must
// not have that PR's labels taken off. Its repository has to agree
// with the close's platform too — the cached number belongs to the
// repository the cache read it from, and the close applies the
// yml's repository to it.
//
// The cached number is taken as it stands. The cache is refreshed by
// the stamp path, and a number the platform has since replaced (the
// branch's PR was closed and a new one opened under another number)
// is the rare case: the close would finalise the old pull request.
//
// A miss falls back to the platform, and what the platform says is
// written back — a close that then aborts (dirty worktree, failed
// removal) leaves the number in the cache, so the retry does not ask
// again.
//
// Returns the pull request (nil when the branch never had one) and
// the warning to ride along on the close's replies. A branch without
// a PR yields neither: the close's subject is the issue.
func lookupClosePR(
	ctx context.Context,
	c Context,
	plat closePlatform,
	deps HandlerDeps,
) (*messages.PR, string) {
	// No platform to ask, or no branch to ask about: the close has
	// no PR to finalize. Silent — the close's subject is the issue.
	if plat.err != nil || c.Branch == "" {
		return nil, ""
	}

	if deps.PRCache != nil {
		// A cached PR without a number names no pull request (the
		// platform's URL did not carry one) — the labels of PR #0
		// are nothing. Such an entry falls through to the platform,
		// which knows the number.
		if pr := deps.PRCache.PRForBranch(c.Worktree, c.Branch); pr != nil &&
			pr.Number > 0 && prRepoMatches(pr, plat.owner, plat.repo) {
			return pr, ""
		}
	}

	pr, err := plat.prov.FindPRForBranch(ctx, plat.owner, plat.repo, c.Branch)
	if err != nil {
		return nil, fmt.Sprintf(
			"⚠️ could not look up the PR of branch %s: %v", c.Branch, err)
	}
	if pr == nil {
		// The branch never had a PR: nothing to finalize, nothing to
		// say.
		return nil, ""
	}

	if deps.PRCache != nil {
		deps.PRCache.WritePR(c.Worktree, pr, c.Branch)
	}
	return pr, ""
}

// prRepoMatches reports whether the pull request's URL names the
// repository the close's platform is bound to.
//
// The cached pull request carries a number and a URL, no repository
// of its own — the close applies the repository it resolved (the
// yml's, or the live remote) to that number. When the origin was
// moved to a fork after the fix, the cached number belongs to the
// fork and the same number in the yml's repository is a different
// pull request. Comparing the URL keeps the close on one
// repository.
//
// The URL is the platform's own — "…/<owner>/<repo>/pull/<n>" on
// GitHub, "…/<owner>/<repo>/-/merge_requests/<n>" on GitLab — so
// the owner and the repository are the path segments right before
// the pull request's own path.
//
// A pull request without a URL carries no evidence either way, and
// matches: the platforms report one, so an entry without one says
// nothing about which repository it came from.
func prRepoMatches(pr *messages.PR, owner, repo string) bool {
	if pr == nil || pr.URL == "" {
		return true
	}
	if owner == "" || repo == "" {
		return true
	}
	return strings.Contains(pr.URL, "/"+owner+"/"+repo+"/")
}

// finalizePRLabels drives the PR half of the close: it takes the
// `nightme/*` state labels off the pull request the branch opened.
//
// The PR's labels are bookkeeping — nothing reads them — so this step
// only warns. A failure must not keep the worktree and the branch
// behind: the local cleanup runs whatever the tracker says. That is
// the deliberate difference to the issue side, whose labels are the
// queue's source of truth and therefore gate the local cleanup.
//
// The removal set comes from the PR's own labels, so a hand-made
// `nightme/custom` is a nightme label too. The queue marker
// `nightme/assigned` is never touched: it belongs to the queue, and
// the queue marker is not put on a PR.
//
// Unlike the issue side, the PR side never adds a label: the PR's
// finished state is the platform's own "merged", so there is nothing
// to put on.
//
// The caller runs it after the worktree removal and before the branch
// deletion: after the local cleanup there is nothing left that could
// abort — so the PR's labels need no compensation. The pull request
// itself is the one the caller found before the teardown; this step
// only takes the labels off it.
//
// Returns what the step did and the warning to ride along on the
// close's replies. A branch without a PR yields neither — the close's
// subject is the issue.
func finalizePRLabels(
	ctx context.Context,
	plat closePlatform,
	pr *messages.PR,
) (prLabelFinalize, string) {
	// No platform to talk to, or no pull request: the close has no PR
	// to finalize. Silent — the close's subject is the issue.
	if plat.prov == nil || pr == nil {
		return prLabelFinalize{}, ""
	}

	labels, err := plat.prov.ListPRLabels(ctx, plat.owner, plat.repo, pr.Number)
	if err != nil {
		return prLabelFinalize{}, fmt.Sprintf(
			"⚠️ could not read the labels of %s/%s#%d: %v",
			plat.owner, plat.repo, pr.Number, err)
	}

	// The removal set: every nightme label the PR carries but the
	// queue marker. The names are the platform's own, so a label the
	// catalog does not know still comes off.
	var removed []string
	var kept []string
	var failed []string
	for _, label := range labels {
		if !isNightmeLabel(label) {
			continue
		}
		if strings.EqualFold(label, LabelAssigned) {
			continue
		}
		if err := plat.prov.RemovePRLabel(ctx, plat.owner, plat.repo, pr.Number, label); err != nil {
			// The labels that came off stay off; the ones that
			// failed are named in the warning and in the card row.
			kept = append(kept, label)
			failed = append(failed, fmt.Sprintf("%s (%v)", label, err))
			continue
		}
		removed = append(removed, label)
	}

	warning := ""
	if len(failed) > 0 {
		warning = fmt.Sprintf(
			"⚠️ could not remove %s from %s/%s#%d — the PR keeps the label",
			strings.Join(failed, ", "), plat.owner, plat.repo, pr.Number)
	}
	return prLabelFinalize{
		number:  pr.Number,
		removed: removed,
		kept:    kept,
		owner:   plat.owner,
		repo:    plat.repo,
	}, warning
}

func closeGitArgs(args ...string) []string {
	if runtime.GOOS == "windows" {
		return append([]string{"-c", "core.longpaths=true"}, args...)
	}
	return args
}

// assertWorktreeClean returns a user-friendly error if `dir` has
// any porcelain-visible changes (modified / added / deleted /
// renamed / copied / unmerged conflicts / untracked). Returns
// nil if the worktree is clean.
//
// Implemented as `git -C <dir> status --porcelain` — same
// porcelain format GitStatusSnapshot uses elsewhere in gtw, so
// the semantics are consistent across the package.
func assertWorktreeClean(ctx context.Context, dir string, deps HandlerDeps) error {
	stdout, stderr, err := deps.Git.Run(ctx, dir,
		closeGitArgs("--no-optional-locks", "status", "--porcelain")...)
	if err != nil {
		return gitErr(fmt.Sprintf("❌ git status in %s failed", dir), err, stderr)
	}
	if stdout == "" {
		return nil
	}

	// Split + filter in one pass. strings.SplitSeq tolerates a
	// trailing \n; we drop empties because git occasionally
	// pads with blank lines (e.g. after a section header in
	// some configs — defensive, even though --porcelain
	// shouldn't produce any).
	lines := make([]string, 0, 4)
	for line := range strings.SplitSeq(stdout, "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}

	preview := lines
	if len(preview) > maxDirtyFilesReported {
		preview = preview[:maxDirtyFilesReported]
	}
	var body strings.Builder
	body.WriteString("❌ worktree has uncommitted changes — commit or stash before closing:\n")
	fmt.Fprintf(&body, "  %s\n", pathutil.Join(dir, "(worktree)"))
	for _, line := range preview {
		fmt.Fprintf(&body, "  %s\n", line)
	}
	if len(lines) > maxDirtyFilesReported {
		fmt.Fprintf(&body, "\n  ... and %d more\n", len(lines)-maxDirtyFilesReported)
	}
	body.WriteString("hint: this command does not support `--force`; clean the worktree first.")
	return errors.New(body.String())
}
