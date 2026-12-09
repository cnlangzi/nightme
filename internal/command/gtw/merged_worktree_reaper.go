package gtw

// merged_worktree_reaper.go — the daemon-level worker that reclaims
// the local residue of a merged fix.
//
// `/gtw fix` creates a worktree + branch under <repo>.nightme/,
// `/gtw pr` opens the pull request, and `/gtw back` leaves all of it
// on disk on purpose — only `/gtw close` tears it down, and only when
// a human runs it. A pull request nobody closes by hand therefore
// leaves four things behind: the worktree directory, the local
// branch, the warm AgentSessions pinned to that cwd, and the
// workspace's PR cache entry.
//
// This worker finds the worktrees nightme itself created, decides
// their branch landed in the default branch, and — only when every
// safety gate passes — removes those four. It never touches the
// tracker: issue and pull request labels are the queue's and the
// human's state.

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/messages"
	"github.com/cnlangzi/nightme/internal/pathutil"
)

const (
	// mergedReaperFirstDelay is how long the worker waits before
	// its first scan. A daemon restart must not open a scan while
	// the channels are still hydrating their chats.
	mergedReaperFirstDelay = 60 * time.Second

	// mergedReaperInterval is the cadence after the first scan. A
	// merge is a minute-scale event and ten minutes of residue is
	// harmless, so the worker stays out of the way.
	mergedReaperInterval = 10 * time.Minute

	// mergedReaperFetchTimeout bounds one `git fetch origin
	// <default>`. It is deliberately far below timeouts.CLI: the
	// worker runs unattended, and a hung remote must not hold a
	// scan open for five minutes.
	mergedReaperFetchTimeout = 60 * time.Second
)

// Blocked reasons the worker reports to the chats. Each names the
// state that stopped a confirmed-merged worktree from being reaped.
const (
	reasonDirty        = "the worktree has uncommitted changes"
	reasonLocalCommits = "the local branch carries commits that are not in the pull request"
	reasonChatInside   = "a chat's workspace is still inside the worktree"
)

// mergedWorktreeReaper is the worker. One instance per daemon.
type mergedWorktreeReaper struct {
	mgr    *Manager
	deps   HandlerDeps
	mgrs   func() []*chatsession.Manager
	logger *slog.Logger

	firstDelay time.Duration
	interval   time.Duration

	// scanFn is the scan entry the loop calls. Production runs
	// scan; tests point it at a counter to observe the cadence
	// without touching git.
	scanFn func(context.Context)

	mu       sync.Mutex
	notified map[string]struct{}
	pending  []pendingTeardown

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

// pendingTeardown is a teardown that got past the worktree removal
// and stopped at the branch delete. The worktree — and with it the
// yml that made it a candidate — is gone, so no later scan
// rediscovers it; the worker remembers it instead.
type pendingTeardown struct {
	primary  string
	worktree string
	branch   string
}

func newMergedWorktreeReaper(
	mgr *Manager,
	deps HandlerDeps,
	mgrs func() []*chatsession.Manager,
	logger *slog.Logger,
) *mergedWorktreeReaper {
	if logger == nil {
		logger = slog.Default()
	}
	r := &mergedWorktreeReaper{
		mgr:        mgr,
		deps:       deps,
		mgrs:       mgrs,
		logger:     logger,
		firstDelay: mergedReaperFirstDelay,
		interval:   mergedReaperInterval,
		notified:   make(map[string]struct{}),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
	}
	r.scanFn = r.scan
	return r
}

// loop runs the first scan after firstDelay and one scan per
// interval after that, until the daemon context is cancelled or
// stop is called.
func (r *mergedWorktreeReaper) loop(ctx context.Context) {
	defer close(r.doneCh)

	first := time.NewTimer(r.firstDelay)
	defer first.Stop()
	select {
	case <-ctx.Done():
		return
	case <-r.stopCh:
		return
	case <-first.C:
	}

	r.scanFn(ctx)

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.stopCh:
			return
		case <-ticker.C:
			r.scanFn(ctx)
		}
	}
}

// stop halts the loop and waits for its goroutine. Idempotent.
func (r *mergedWorktreeReaper) stop() {
	r.stopOnce.Do(func() { close(r.stopCh) })
	<-r.doneCh
}

// reaperCandidate is one nightme-owned worktree the scan found.
type reaperCandidate struct {
	entry WorktreeEntry
	snap  Context
}

// reaperRepo is one repository the scan decided to look at, keyed by
// its primary checkout.
type reaperRepo struct {
	primary    string
	entries    []WorktreeEntry
	candidates []reaperCandidate
}

// scan is one pass over every repository a chat or an AgentSession
// currently points into.
func (r *mergedWorktreeReaper) scan(ctx context.Context) {
	sessions := r.sessions()
	r.retryPending(ctx, sessions)
	repos := r.discover(ctx, r.candidateDirs(sessions))
	for _, repo := range repos {
		r.processRepo(ctx, repo, sessions)
	}
}

// sessions returns every ChatSession the daemon holds, across all
// per-channel managers.
func (r *mergedWorktreeReaper) sessions() []*chatsession.ChatSession {
	var out []*chatsession.ChatSession
	for _, m := range r.managers() {
		out = append(out, m.List()...)
	}
	return out
}

func (r *mergedWorktreeReaper) managers() []*chatsession.Manager {
	if r.mgrs == nil {
		return nil
	}
	var out []*chatsession.Manager
	for _, m := range r.mgrs() {
		if m != nil {
			out = append(out, m)
		}
	}
	return out
}

// pool returns the daemon-wide AgentSessionPool. Every manager
// shares one instance, so the first manager that has one answers.
func (r *mergedWorktreeReaper) pool() *chatsession.AgentSessionPool {
	for _, m := range r.managers() {
		if p := m.AgentSessionPool(); p != nil {
			return p
		}
	}
	return nil
}

// candidateDirs collects the directories a repository can be
// discovered from: every chat's selected workspace plus every
// AgentSession's cwd. A session parked by /cwd keeps its worktree
// alive long after the chat moved on, so the pool is the only place
// that residue is visible.
func (r *mergedWorktreeReaper) candidateDirs(sessions []*chatsession.ChatSession) []string {
	var dirs []string
	seen := make(map[string]struct{})
	add := func(dir string) {
		if dir == "" {
			return
		}
		key := pathutil.Clean(dir)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		dirs = append(dirs, dir)
	}
	for _, cs := range sessions {
		if cs == nil {
			continue
		}
		add(cs.SelectedCwd())
	}
	if pool := r.pool(); pool != nil {
		for _, as := range pool.List() {
			if as == nil {
				continue
			}
			add(as.Cwd)
		}
	}
	return dirs
}

// discover turns the candidate directories into the repositories
// worth processing, each at most once.
//
// The primary checkout is the first record of the worktree listing:
// `git rev-parse --show-toplevel` run inside a linked worktree
// reports that worktree's own root, so it cannot name the repository
// the worktree belongs to.
func (r *mergedWorktreeReaper) discover(ctx context.Context, dirs []string) []reaperRepo {
	var repos []reaperRepo
	for _, dir := range dirs {
		entries, err := ListWorktrees(ctx, dir, r.deps.Git)
		if err != nil || len(entries) == 0 || entries[0].Path == "" {
			continue
		}
		primary := entries[0].Path
		if knownRepo(repos, primary) {
			continue
		}
		candidates := ownedCandidates(primary, entries)
		if len(candidates) == 0 {
			continue
		}
		repos = append(repos, reaperRepo{primary: primary, entries: entries, candidates: candidates})
	}
	return repos
}

func knownRepo(repos []reaperRepo, primary string) bool {
	for _, repo := range repos {
		if sameWorktreePath(repo.primary, primary) {
			return true
		}
	}
	return false
}

// ownedCandidates filters a repository's worktrees down to the ones
// nightme created and may therefore tear down: under the repository's
// nightme layout directory, carrying a readable `.nightme/gtw.yml`,
// and on a branch (a detached HEAD names no branch to verify or
// delete).
func ownedCandidates(primary string, entries []WorktreeEntry) []reaperCandidate {
	var out []reaperCandidate
	for _, e := range entries {
		if e.Path == "" || e.Branch == "" || sameWorktreePath(e.Path, primary) {
			continue
		}
		if !underNightmeLayout(primary, e.Path) {
			continue
		}
		snap, err := ReadGTWYml(e.Path)
		if err != nil || snap.Branch == "" {
			continue
		}
		out = append(out, reaperCandidate{entry: e, snap: snap})
	}
	return out
}

// processRepo handles one repository: it takes the run locks of the
// chats that live in it, refreshes origin's default branch once, and
// then decides every candidate.
func (r *mergedWorktreeReaper) processRepo(ctx context.Context, repo reaperRepo, sessions []*chatsession.ChatSession) {
	unlock, ok := r.lockChats(repo, sessions)
	if !ok {
		return
	}
	defer unlock()

	def, err := DefaultBranch(ctx, repo.primary, r.deps.Git)
	if err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not resolve the default branch",
			"repo", repo.primary, "err", err)
		return
	}
	if err := r.fetchDefault(ctx, repo.primary, def); err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not fetch the default branch",
			"repo", repo.primary, "branch", def, "err", err)
		return
	}

	for _, cand := range repo.candidates {
		r.processCandidate(ctx, repo, cand, def, sessions)
	}
}

// lockChats takes the run locks of every chat whose workspace sits
// in the repository, without waiting: a /gtw command running in one
// of them owns the worktree for now, and the worker must neither
// race it nor block on it.
func (r *mergedWorktreeReaper) lockChats(repo reaperRepo, sessions []*chatsession.ChatSession) (func(), bool) {
	var held []*sync.Mutex
	for _, cs := range chatsInRepo(repo, sessions) {
		mu := r.mgr.runLockFor(cs.ChatID)
		if mu == nil {
			continue
		}
		if !mu.TryLock() {
			for _, m := range held {
				m.Unlock()
			}
			r.logger.Info("gtw: merged-worktree reaper skipped a repository — a /gtw command holds a chat's run lock",
				"repo", repo.primary, "chat", cs.ChatID)
			return func() {}, false
		}
		held = append(held, mu)
	}
	return func() {
		for _, m := range held {
			m.Unlock()
		}
	}, true
}

// fetchDefault refreshes origin's default branch. It never prunes,
// checks out, or pulls: the primary checkout's HEAD and index belong
// to the user, and a background worker must not move them.
func (r *mergedWorktreeReaper) fetchDefault(ctx context.Context, dir, branch string) error {
	ctx, cancel := context.WithTimeout(ctx, mergedReaperFetchTimeout)
	defer cancel()

	args := []string{"fetch", "origin", branch}
	var stderr string
	var err error
	if ni, ok := r.deps.Git.(nonInteractiveGitRunner); ok {
		_, stderr, err = ni.RunNonInteractive(ctx, dir, args...)
	} else {
		_, stderr, err = r.deps.Git.Run(ctx, dir, args...)
	}
	if err != nil {
		return fmt.Errorf("git fetch origin %s in %s: %w: %s", branch, dir, err, strings.TrimSpace(stderr))
	}
	return nil
}

// processCandidate decides one worktree and acts on the decision.
func (r *mergedWorktreeReaper) processCandidate(
	ctx context.Context,
	repo reaperRepo,
	cand reaperCandidate,
	def string,
	sessions []*chatsession.ChatSession,
) {
	worktree := cand.entry.Path
	branch := cand.snap.Branch

	merged, blocked := r.mergedIntoDefault(ctx, cand, def)
	if blocked != "" {
		r.notifyBlocked(ctx, repo, sessions, worktree, branch, blocked)
		return
	}
	if !merged {
		return
	}

	if reason, ok := r.blockedByGate(ctx, worktree, sessions); !ok {
		r.logger.Warn("gtw: merged-worktree reaper could not read the worktree state",
			"worktree", worktree, "branch", branch)
		return
	} else if reason != "" {
		r.notifyBlocked(ctx, repo, sessions, worktree, branch, reason)
		return
	}

	r.reap(ctx, repo, worktree, branch, sessions)
}

// mergedIntoDefault reports whether the candidate's branch landed in
// the default branch, and — when the merge is confirmed but the
// local branch cannot be proven to hold nothing extra — the reason
// that blocks the teardown.
//
// Two independent proofs, either of which is enough:
//
//   - the platform: the pull request is merged, its base IS the
//     default branch, and the local tip is the commit the platform
//     merged. The head comparison is what makes a squash / rebase
//     merge safe to act on — it proves the local branch carries
//     nothing the pull request never saw.
//   - git: the local tip is an ancestor of origin/<default>. That is
//     the only proof available for a branch that never had a pull
//     request (`/gtw fix --name`).
//
// A platform that cannot be reached, a pull request that is open or
// closed, and a base that is not the default branch all fall through
// to the git proof without a word to the chats: none of them says the
// work is merged.
func (r *mergedWorktreeReaper) mergedIntoDefault(ctx context.Context, cand reaperCandidate, def string) (bool, string) {
	repoRoot := cand.snap.RepoRoot
	branch := cand.snap.Branch

	if pr := r.platformPR(ctx, cand.snap); pr != nil {
		if pr.State == "merged" && pr.Base == def && pr.HeadSHA != "" {
			tip, _, err := r.deps.Git.Run(ctx, repoRoot, "rev-parse", branch)
			if err != nil {
				r.logger.Warn("gtw: merged-worktree reaper could not read the local branch tip",
					"branch", branch, "repo", repoRoot, "err", err)
				return false, ""
			}
			if strings.TrimSpace(tip) == pr.HeadSHA {
				return true, ""
			}
			return false, reasonLocalCommits
		}
	}

	if _, _, err := r.deps.Git.Run(ctx, repoRoot,
		"merge-base", "--is-ancestor", branch, "origin/"+def); err == nil {
		return true, ""
	}
	return false, ""
}

// platformPR resolves the pull request of the branch, in any state.
// A nil result means "the platform has nothing to say" — unreachable
// host, missing CLI, no pull request — and the caller falls back to
// the git proof.
func (r *mergedWorktreeReaper) platformPR(ctx context.Context, snap Context) *messages.PR {
	prov, owner, repo, err := resolveProvider(ctx, snap, r.deps, snap.RepoRoot)
	if err != nil || prov == nil {
		return nil
	}
	pr, err := prov.FindPRForBranch(ctx, owner, repo, snap.Branch)
	if err != nil {
		return nil
	}
	return pr
}

// blockedByGate runs the safety gates that must pass before anything
// is removed. ok is false when a gate could not be evaluated at all
// — the caller then leaves the worktree alone without notifying,
// because nothing was proven.
func (r *mergedWorktreeReaper) blockedByGate(ctx context.Context, worktree string, sessions []*chatsession.ChatSession) (string, bool) {
	out, _, err := r.deps.Git.Run(ctx, worktree, "--no-optional-locks", "status", "--porcelain")
	if err != nil {
		return "", false
	}
	if strings.TrimSpace(out) != "" {
		return reasonDirty, true
	}
	for _, cs := range sessions {
		if cs == nil || cs.SelectedCwd() == "" {
			continue
		}
		if isUnderPath(cs.SelectedCwd(), worktree) {
			return reasonChatInside, true
		}
	}
	return "", true
}

// reap removes the four local resources a merged fix leaves behind,
// in the only order that is safe: the agent sessions go first (an
// agent still running in the worktree would dirty it between the
// clean check and the removal), then the worktree, then the branch
// git refuses to delete while a worktree holds it, then the
// workspace's PR cache entry.
//
// A failing step stops the sequence and is retried by the next scan;
// every step is idempotent.
func (r *mergedWorktreeReaper) reap(
	ctx context.Context,
	repo reaperRepo,
	worktree, branch string,
	sessions []*chatsession.ChatSession,
) {
	for _, cs := range sessions {
		if cs == nil {
			continue
		}
		cs.EvictAgentSessionsInCwd(worktree)
	}

	if err := WorktreeRemove(ctx, repo.primary, worktree, false, r.deps.Git); err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not remove the worktree",
			"worktree", worktree, "branch", branch, "err", err)
		return
	}
	if _, stderr, err := r.deps.Git.Run(ctx, repo.primary, "branch", "-D", branch); err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not delete the branch",
			"worktree", worktree, "branch", branch, "err", err, "stderr", strings.TrimSpace(stderr))
		r.remember(pendingTeardown{primary: repo.primary, worktree: worktree, branch: branch})
		return
	}
	r.clearPRCache(worktree)

	r.logger.Info("gtw: merged-worktree reaper reclaimed a merged fix worktree",
		"repo", repo.primary, "worktree", worktree, "branch", branch)
}

func (r *mergedWorktreeReaper) clearPRCache(worktree string) {
	if r.deps.PRCache != nil {
		r.deps.PRCache.WritePR(worktree, nil, "")
	}
}

func (r *mergedWorktreeReaper) remember(p pendingTeardown) {
	r.mu.Lock()
	r.pending = append(r.pending, p)
	r.mu.Unlock()
}

// retryPending finishes the teardowns an earlier scan could not: the
// worktree is gone, so only the branch delete and the PR cache entry
// are left. A branch that no longer exists is done, not failed.
func (r *mergedWorktreeReaper) retryPending(ctx context.Context, sessions []*chatsession.ChatSession) {
	r.mu.Lock()
	pending := r.pending
	r.pending = nil
	r.mu.Unlock()

	for _, p := range pending {
		if !r.retryOne(ctx, p, sessions) {
			r.remember(p)
		}
	}
}

func (r *mergedWorktreeReaper) retryOne(ctx context.Context, p pendingTeardown, sessions []*chatsession.ChatSession) bool {
	entries, err := ListWorktrees(ctx, p.primary, r.deps.Git)
	if err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not list the worktrees of a pending teardown",
			"repo", p.primary, "branch", p.branch, "err", err)
		return false
	}
	unlock, ok := r.lockChats(reaperRepo{primary: p.primary, entries: entries}, sessions)
	if !ok {
		return false
	}
	defer unlock()

	exists, err := BranchExists(ctx, p.primary, p.branch, r.deps.Git)
	if err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not read a pending branch",
			"repo", p.primary, "branch", p.branch, "err", err)
		return false
	}
	if exists {
		if _, stderr, err := r.deps.Git.Run(ctx, p.primary, "branch", "-D", p.branch); err != nil {
			r.logger.Warn("gtw: merged-worktree reaper could not delete a pending branch",
				"repo", p.primary, "branch", p.branch, "err", err, "stderr", strings.TrimSpace(stderr))
			return false
		}
	}

	r.clearPRCache(p.worktree)
	r.logger.Info("gtw: merged-worktree reaper finished a pending teardown",
		"repo", p.primary, "worktree", p.worktree, "branch", p.branch)
	return true
}

// notifyBlocked tells the chats that live in the repository why a
// merged worktree was left in place. The same (worktree, reason)
// pair is reported once per process: the blocker is a state the user
// has to resolve, not an event.
func (r *mergedWorktreeReaper) notifyBlocked(
	ctx context.Context,
	repo reaperRepo,
	sessions []*chatsession.ChatSession,
	worktree, branch, reason string,
) {
	targets := chatsInRepo(repo, sessions)
	if len(targets) == 0 {
		r.logger.Warn("gtw: merged-worktree reaper left a merged worktree in place",
			"worktree", worktree, "branch", branch, "reason", reason)
		return
	}

	key := pathutil.Clean(worktree) + "\x00" + reason
	r.mu.Lock()
	if _, done := r.notified[key]; done {
		r.mu.Unlock()
		return
	}
	r.notified[key] = struct{}{}
	r.mu.Unlock()

	text := fmt.Sprintf(
		"⚠️ merged branch `%s` was left in place\n"+
			"→ worktree: %s\n"+
			"→ reason: %s\n"+
			"↳ clean it up yourself with `/gtw close`, or commit / clear the worktree first",
		branch, worktree, reason)

	for _, cs := range targets {
		em := cs.Emitter()
		if em == nil {
			continue
		}
		if _, err := em.Send(ctx, messages.OutboundMessage{
			ChatID:  cs.ChatID,
			Kind:    messages.OutReply,
			ReplyTo: "",
			Text:    text,
		}); err != nil {
			r.logger.Warn("gtw: merged-worktree reaper could not notify a chat",
				"chat", cs.ChatID, "worktree", worktree, "err", err)
		}
	}
}

// chatsInRepo returns the chats whose workspace sits in the
// repository — the primary checkout or any of its worktrees. Those
// are the chats whose /gtw commands can race this worker, and the
// chats that hear about a blocked teardown.
//
// One entry per chat id: two managers reporting the same chat must
// not make the worker take that chat's run lock twice (a second
// TryLock on a mutex this scan already holds would read as "busy")
// or notify it twice.
func chatsInRepo(repo reaperRepo, sessions []*chatsession.ChatSession) []*chatsession.ChatSession {
	var out []*chatsession.ChatSession
	seen := make(map[string]struct{})
	for _, cs := range sessions {
		if cs == nil {
			continue
		}
		cwd := cs.SelectedCwd()
		if cwd == "" {
			continue
		}
		for _, e := range repo.entries {
			if isUnderPath(cwd, e.Path) {
				if _, dup := seen[cs.ChatID]; dup {
					break
				}
				seen[cs.ChatID] = struct{}{}
				out = append(out, cs)
				break
			}
		}
	}
	return out
}
