package gtw

// merged_worktree_reaper.go — the daemon-level worker that reclaims
// the local residue of a merged fix.
//
// `/gtw fix` creates a worktree + branch under <repo>.nightme/,
// `/gtw pr` opens the pull request, and `/gtw back` leaves all of it
// on disk on purpose — `/gtw close` is the teardown, and it only runs
// when a human asks for it. A pull request nobody closes by hand
// therefore leaves four things behind: the worktree directory, the
// local branch, the warm AgentSessions pinned to that cwd, and the
// workspace's PR cache entry.
//
// This worker finds the worktrees nightme itself created, decides
// their branch landed in the default branch, and — only when every
// safety gate passes — removes those four. It never touches the
// tracker: issue and pull request labels are the queue's and the
// human's state.
//
// The worker reports to the chat that owns the worktree and to nobody
// else. Every other outcome — a clean reap, a branch that is not
// merged, a worktree that is still in use, an unreachable platform —
// is silent.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/chatstore"
	"github.com/cnlangzi/nightme/internal/messages"
	"github.com/cnlangzi/nightme/internal/pathutil"
	"github.com/cnlangzi/nightme/internal/registry"
)

const (
	// mergedReaperFirstDelay is how long the worker waits before
	// its first scan. A daemon restart must not open a scan while
	// the channels are still hydrating their chats.
	mergedReaperFirstDelay = 60 * time.Second

	// mergedReaperInterval is the cadence after the first scan. A
	// merge is a minute-scale event, and the idle gate already
	// holds a worktree back for a day, so an hourly scan costs the
	// machine almost nothing.
	mergedReaperInterval = time.Hour

	// mergedReaperIdleThreshold is how long a worktree must go
	// without a trace of activity before the worker may reclaim it.
	// A fix that was merged minutes ago and whose worktree the user
	// is still poking at stays until the next day.
	mergedReaperIdleThreshold = 24 * time.Hour

	// mergedReaperFetchTimeout bounds one `git fetch origin
	// <default>`. It is deliberately far below timeouts.CLI: the
	// worker runs unattended, and a hung remote must not hold a
	// scan open for five minutes.
	mergedReaperFetchTimeout = 60 * time.Second

	// mergedReaperCandidateTimeout bounds the decision and teardown
	// of one worktree. The worker holds the run locks of the chats
	// living in the repository while it works, so an unattended
	// platform call must not park a user's /gtw command behind the
	// five-minute CLI budget.
	mergedReaperCandidateTimeout = 90 * time.Second
)

// The five faults the worker tells the owning chat about. The
// constants are the category: the dedup key and the log use them,
// and the notice states the scene in its own words instead.
//
// Everything else is a state, not an event, and stays in the log: a
// clean reap, a branch that is not merged, a worktree that is still
// in use, a platform that cannot be reached.
const (
	reasonDirty              = "Worktree has uncommitted changes"
	reasonLocalCommits       = "Local branch has commits the merge proof never covered"
	reasonRemoveFailed       = "Worktree could not be removed"
	reasonBranchDeleteFailed = "Local branch could not be deleted"
	reasonEvictFailed        = "Agent sessions in the worktree could not be stopped"
)

// The sentence a notice opens a fault's block with. The three
// reasonLocalCommits paths each have their own: the reader has to
// know how far the teardown got before it stopped.
const (
	summaryDirty              = "The worktree has uncommitted changes."
	summaryRemoveFailed       = "The worktree could not be removed."
	summaryBranchDeleteFailed = "The local branch could not be deleted."
	summaryEvictFailed        = "The agent sessions in the worktree could not be stopped."
	summaryPlatformHead       = "The pull request merged, but the local branch is not at the commit it merged."
	summaryTipMoved           = "The branch took a new commit after the merge was proven, so nothing was removed."
	summaryBranchLeftInPlace  = "The worktree was removed, but the branch took a new commit after the merge was proven, so the branch was left in place."
)

// reaperNoticeHeader is the only fixed line of a notice. A notice
// exists only when a cleanup did not finish; the line names the
// worker, and the blocks under it say what stopped.
const reaperNoticeHeader = "🧹 NightMe Worktree Cleanup"

// reaperNoticeDetailLines is how many lines of a command's output
// the notice keeps. Git puts the reason on the last lines.
const reaperNoticeDetailLines = 5

// ReaperDeps are the daemon-wide resources the merged-worktree
// reaper reads beyond the gtw package's own dependencies.
type ReaperDeps struct {
	// Mgrs hands the worker the daemon's per-channel chatsession
	// managers — the chats whose workspaces name the repositories
	// worth scanning, and whose agent sessions say which chat owns
	// a worktree. It is read on demand, so a channel that starts
	// later is picked up without restarting the worker.
	Mgrs func() []*chatsession.Manager

	// ChatStore maps a ChatSession id onto the chat id. The
	// persisted agent-session rows carry the ChatSession id, not
	// the chat id.
	ChatStore *chatstore.Store

	// ASFile is the persisted agent-session registry: the rows of
	// the sessions that outlived the daemon that created them.
	ASFile *registry.AgentSessionFile
}

// reaperFault is one cleanup the worker could not finish. reason is
// the category the dedup key and the log use. summary is the one
// sentence the notice opens the fault's block with. detail is the
// evidence under it: the command output from the scene, or the two
// tips when the scene has no command output.
type reaperFault struct {
	owner    string
	worktree string
	branch   string
	reason   string
	summary  string
	detail   string
}

// reaperBlock is what stands between a merged branch and its
// teardown: the category, the sentence and the evidence of a fault
// the merge proof itself raised.
type reaperBlock struct {
	reason  string
	summary string
	detail  string
}

type mergedWorktreeReaper struct {
	mgr    *Manager
	deps   HandlerDeps
	daemon ReaperDeps
	logger *slog.Logger

	firstDelay time.Duration
	interval   time.Duration

	// scanFn is the scan entry the loop calls. Production runs
	// scan; tests point it at a counter to observe the cadence
	// without touching git.
	scanFn func(context.Context)

	mu       sync.Mutex
	notified map[string]struct{}
	owners   map[string]string
	pending  []pendingTeardown
	faults   []reaperFault

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
	cancel   context.CancelFunc
}

// pendingTeardown is a teardown that got past the worktree removal
// and stopped at the branch delete. The worktree — and with it the
// yml that made it a candidate — is gone, so no later scan
// rediscovers it; the worker remembers it instead.
//
// tip is the commit the merge proof was taken against: a retry
// deletes the branch only while it still points there, so commits
// that landed after the proof are never removed.
type pendingTeardown struct {
	primary  string
	worktree string
	branch   string
	tip      string
	owner    string
}

func newMergedWorktreeReaper(
	mgr *Manager,
	deps HandlerDeps,
	daemon ReaperDeps,
	logger *slog.Logger,
) *mergedWorktreeReaper {
	if logger == nil {
		logger = slog.Default()
	}
	r := &mergedWorktreeReaper{
		mgr:        mgr,
		deps:       deps,
		daemon:     daemon,
		logger:     logger,
		firstDelay: mergedReaperFirstDelay,
		interval:   mergedReaperInterval,
		notified:   make(map[string]struct{}),
		owners:     make(map[string]string),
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

// stop halts the loop and waits for its goroutine. It cancels the
// scan context first: a scan already in flight is holding git / CLI
// subprocesses, and a daemon that is shutting down must not wait out
// their timeouts. Idempotent.
func (r *mergedWorktreeReaper) stop() {
	r.stopOnce.Do(func() {
		close(r.stopCh)
		if r.cancel != nil {
			r.cancel()
		}
	})
	<-r.doneCh
}

type reaperCandidate struct {
	entry WorktreeEntry
	snap  Context
}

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
	r.pruneForgotten(r.livePaths(repos))
	// The persisted rows do not change under the worker's feet, so
	// the map is built once per scan, not once per candidate.
	chatIDs := r.chatIDBySessionID()
	for _, repo := range repos {
		r.processRepo(ctx, repo, sessions, chatIDs)
	}
	r.flushFaults(ctx)
}

// livePaths collects the worktrees the worker still has business
// with: the candidates it found, plus the teardowns it is still
// finishing.
func (r *mergedWorktreeReaper) livePaths(repos []reaperRepo) map[string]struct{} {
	live := map[string]struct{}{}
	for _, repo := range repos {
		for _, cand := range repo.candidates {
			live[pathutil.Clean(cand.entry.Path)] = struct{}{}
		}
	}
	r.mu.Lock()
	for _, p := range r.pending {
		live[pathutil.Clean(p.worktree)] = struct{}{}
	}
	r.mu.Unlock()
	return live
}

// pruneForgotten drops the state of worktrees that are no longer
// candidates. A worktree the user closed by hand leaves its report
// behind, and the next fix at the same path — the slugs are
// deterministic, so the path repeats — would never be reported.
func (r *mergedWorktreeReaper) pruneForgotten(live map[string]struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.notified {
		path, _, _ := strings.Cut(k, "\x00")
		if _, ok := live[path]; !ok {
			delete(r.notified, k)
		}
	}
	for path := range r.owners {
		if _, ok := live[path]; !ok {
			delete(r.owners, path)
		}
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
	if r.daemon.Mgrs == nil {
		return nil
	}
	var out []*chatsession.Manager
	for _, m := range r.daemon.Mgrs() {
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
//
// The yml is a claim, not a fact: its branch has to be the branch the
// listing says the worktree holds, its repository root has to be the
// repository that owns the worktree, and the worktree it names has to
// be the directory the listing reports. A worktree the user checked
// another branch out in is not the fix the yml describes, and
// deleting it on the yml branch's merge proof would take an unrelated
// checkout with it.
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
		if err != nil || snap.Branch == "" || snap.Worktree == "" || snap.RepoRoot == "" {
			continue
		}
		if snap.Branch != e.Branch || !sameWorktreePath(snap.RepoRoot, primary) {
			continue
		}
		if !sameWorktreePath(snap.Worktree, e.Path) {
			continue
		}
		out = append(out, reaperCandidate{entry: e, snap: snap})
	}
	return out
}

// processRepo handles one repository.
//
// The order is deliberate. The run lock comes first: a /gtw command
// running in one of the chats owns the worktree for now, and the
// worker must neither race it nor block on it. The local gates come
// next — they are cheap reads, and a worktree they skip needs no
// fetch and no platform call. The fetch comes last, once per
// repository, and only for the repositories that still hold a
// candidate worth proving.
func (r *mergedWorktreeReaper) processRepo(
	ctx context.Context,
	repo reaperRepo,
	sessions []*chatsession.ChatSession,
	chatIDs map[string]string,
) {
	unlock, ok := r.lockChats(repo, sessions)
	if !ok {
		return
	}
	defer unlock()

	type survivor struct {
		cand  reaperCandidate
		owner string
	}
	var survivors []survivor
	for _, cand := range repo.candidates {
		worktree := cand.entry.Path

		// The gates read git, and the run locks of the chats in
		// this repository are held while they do: a /gtw command
		// running there blocks on a lock the worker holds. The
		// per-candidate budget keeps a wedged filesystem from
		// parking the user's command for the CLI timeout, once
		// per candidate.
		cctx, cancel := context.WithTimeout(ctx, mergedReaperCandidateTimeout)
		idle := r.idleFor(cctx, cand)
		cancel()
		if !idle {
			continue
		}
		if r.chatInside(worktree, sessions) {
			continue
		}
		owner := r.ownerOf(cand, chatIDs)
		if owner == "" {
			r.logger.Info("gtw: merged-worktree reaper skipped a worktree — no chat owns it",
				"repo", repo.primary, "worktree", worktree, "branch", cand.snap.Branch)
			continue
		}
		survivors = append(survivors, survivor{cand: cand, owner: owner})
	}
	if len(survivors) == 0 {
		return
	}

	def, err := DefaultBranch(ctx, repo.primary, nonInteractiveGit{r.deps.Git})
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

	for _, item := range survivors {
		cctx, cancel := context.WithTimeout(ctx, mergedReaperCandidateTimeout)
		r.processCandidate(cctx, repo, item.cand, item.owner, def, sessions)
		cancel()
	}
}

// nonInteractiveGit runs every call of the wrapped runner with git's
// credential prompt disabled. A background scan has no terminal to
// answer a prompt on, so an unauthenticated remote has to fail
// instead of parking the scan.
type nonInteractiveGit struct{ GitRunner }

func (n nonInteractiveGit) Run(ctx context.Context, dir string, args ...string) (string, string, error) {
	if ni, ok := n.GitRunner.(nonInteractiveGitRunner); ok {
		return ni.RunNonInteractive(ctx, dir, args...)
	}
	return n.GitRunner.Run(ctx, dir, args...)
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

// idleFor reports whether the worktree has been quiet for long
// enough to be reclaimed.
//
// Three signals, the newest of which wins: the mtime of the
// worktree root, the mtime of the worktree's git directory (which
// moves when the index changes), and the timestamp of the branch's
// last commit. A signal that cannot be read counts as activity —
// "cannot tell" must never read as "safe to delete", and neither
// must a timestamp from the future.
func (r *mergedWorktreeReaper) idleFor(ctx context.Context, cand reaperCandidate) bool {
	latest, ok := r.lastActivity(ctx, cand)
	if !ok {
		return false
	}
	now := time.Now()
	if r.deps.Now != nil {
		now = r.deps.Now()
	}
	if latest.After(now) {
		return false
	}
	return now.Sub(latest) >= mergedReaperIdleThreshold
}

// lastActivity returns the newest of the worktree's activity
// signals. The second result is false when a signal could not be
// read at all.
func (r *mergedWorktreeReaper) lastActivity(ctx context.Context, cand reaperCandidate) (time.Time, bool) {
	var latest time.Time
	have := false
	note := func(t time.Time) {
		if t.IsZero() {
			return
		}
		if !have || t.After(latest) {
			latest = t
			have = true
		}
	}

	info, err := os.Stat(cand.entry.Path)
	if err != nil {
		return time.Time{}, false
	}
	note(info.ModTime())

	out, _, err := r.deps.Git.Run(ctx, cand.entry.Path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return time.Time{}, false
	}
	gitdir := strings.TrimSpace(out)
	if gitdir == "" {
		return time.Time{}, false
	}
	gitInfo, err := os.Stat(gitdir)
	if err != nil {
		return time.Time{}, false
	}
	note(gitInfo.ModTime())

	logOut, _, err := r.deps.Git.Run(ctx, cand.snap.RepoRoot, "log", "-1", "--format=%ct", cand.snap.Branch)
	if err != nil {
		return time.Time{}, false
	}
	secs, err := strconv.ParseInt(strings.TrimSpace(logOut), 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	note(time.Unix(secs, 0))

	return latest, true
}

// chatInside reports whether any chat's workspace sits inside the
// worktree. Such a worktree is in use — pulling it out from under
// the chat would take the user's workspace away.
func (r *mergedWorktreeReaper) chatInside(worktree string, sessions []*chatsession.ChatSession) bool {
	for _, cs := range sessions {
		if cs == nil || cs.SelectedCwd() == "" {
			continue
		}
		if isUnderPath(cs.SelectedCwd(), worktree) {
			return true
		}
	}
	return false
}

// ownerOf resolves the chat that owns a worktree: the chat that
// created the fix. It is the only chat the worker reports to.
//
// Three sources, in order:
//
//  1. the yml's chatId — the fix's own record of who created it.
//  2. the owner a previous scan inferred. The inference reads the
//     agent sessions rooted in the worktree, and the teardown evicts
//     exactly those sessions — so without the memory the second scan
//     of a worktree whose removal failed would find no owner and
//     never retry.
//  3. the agent sessions rooted in the worktree: the chat whose
//     session ran there most recently. This is how a worktree
//     created before the yml carried a chat id is still claimed.
//
// A worktree nobody can be attributed to is not the worker's to tear
// down: the report has nowhere to go, and a teardown nobody owns is
// a teardown nobody can audit.
func (r *mergedWorktreeReaper) ownerOf(cand reaperCandidate, chatIDs map[string]string) string {
	if cand.snap.ChatID != "" {
		return cand.snap.ChatID
	}
	key := pathutil.Clean(cand.entry.Path)
	r.mu.Lock()
	owner, cached := r.owners[key]
	r.mu.Unlock()
	if cached {
		return owner
	}
	owner = r.inferOwner(cand.entry.Path, chatIDs)
	if owner == "" {
		return ""
	}
	r.mu.Lock()
	r.owners[key] = owner
	r.mu.Unlock()
	return owner
}

// inferOwner attributes a worktree to the chat whose agent session
// ran in it most recently.
func (r *mergedWorktreeReaper) inferOwner(worktree string, chatIDs map[string]string) string {
	type candidate struct {
		chatID string
		at     time.Time
	}
	var cands []candidate

	for _, m := range r.managers() {
		for _, cs := range m.List() {
			ass := cs.AgentSessionsForCwd(worktree)
			if len(ass) == 0 {
				continue
			}
			var latest time.Time
			for _, as := range ass {
				if at := as.LastRunAt(); at.After(latest) {
					latest = at
				}
			}
			cands = append(cands, candidate{chatID: cs.ChatID, at: latest})
		}
	}

	if r.daemon.ASFile != nil {
		for _, e := range r.daemon.ASFile.List() {
			if e == nil || !pathutil.Equal(e.Cwd, worktree) {
				continue
			}
			chatID := chatIDs[e.ChatSessionID]
			if chatID == "" {
				continue
			}
			cands = append(cands, candidate{chatID: chatID, at: e.LastRunAt})
		}
	}

	if len(cands) == 0 {
		return ""
	}
	best := cands[0]
	tied := false
	for _, c := range cands[1:] {
		switch {
		case c.at.After(best.at):
			best = c
			tied = false
		case c.at.Equal(best.at) && c.chatID != best.chatID:
			tied = true
		}
	}
	if tied {
		return ""
	}
	return best.chatID
}

// chatIDBySessionID maps a ChatSession id onto the chat id. The
// persisted agent-session rows carry the ChatSession id; the chat
// id is what the channels and the run locks speak.
func (r *mergedWorktreeReaper) chatIDBySessionID() map[string]string {
	out := map[string]string{}
	if r.daemon.ChatStore == nil {
		return out
	}
	for _, e := range r.daemon.ChatStore.List() {
		if e == nil || e.ID == "" {
			continue
		}
		out[e.ID] = e.ChatID
	}
	return out
}

// processCandidate decides one worktree and acts on the decision.
func (r *mergedWorktreeReaper) processCandidate(
	ctx context.Context,
	repo reaperRepo,
	cand reaperCandidate,
	owner string,
	def string,
	sessions []*chatsession.ChatSession,
) {
	worktree := cand.entry.Path
	branch := cand.snap.Branch

	merged, blocked, tip := r.mergedIntoDefault(ctx, cand, def)
	if blocked.reason != "" {
		r.addFault(reaperFault{
			owner: owner, worktree: worktree, branch: branch,
			reason: blocked.reason, summary: blocked.summary, detail: blocked.detail,
		})
		return
	}
	if !merged {
		return
	}

	// The worktree must be clean. Uncommitted work is the user's.
	out, stderr, err := r.deps.Git.Run(ctx, worktree, "--no-optional-locks", "status", "--porcelain")
	if err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not read the worktree status",
			"worktree", worktree, "err", err, "stderr", strings.TrimSpace(stderr))
		return
	}
	if strings.TrimSpace(out) != "" {
		r.addFault(reaperFault{
			owner: owner, worktree: worktree, branch: branch,
			reason:  reasonDirty,
			summary: summaryDirty,
			detail:  sceneText(out),
		})
		return
	}

	// The proof was read moments ago and the gates passed since; both
	// facts can go stale while this scan is still running — the
	// branch can take a new commit, and a chat can /cwd into the
	// worktree without holding a /gtw run lock. Re-reading them here
	// is what keeps the teardown from deleting a branch that moved on
	// or a workspace a chat just entered.
	now, err := r.branchTip(ctx, cand.snap.RepoRoot, branch)
	if err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not re-read the local branch tip",
			"branch", branch, "repo", cand.snap.RepoRoot, "err", err)
		return
	}
	if now != tip {
		r.addFault(reaperFault{
			owner: owner, worktree: worktree, branch: branch,
			reason:  reasonLocalCommits,
			summary: summaryTipMoved,
			detail:  provenTipDetail(now, tip),
		})
		return
	}
	if r.chatInside(worktree, sessions) {
		return
	}

	r.reap(ctx, repo, cand, owner, tip, sessions)
}

// mergedIntoDefault reports whether the candidate's branch landed in
// the default branch, and — when the merge is confirmed but the
// local branch cannot be proven to hold nothing extra — the block
// that stops the teardown, naming the two tips. The third result is
// the commit the proof was taken against; the teardown deletes the
// branch only while it still points there.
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
func (r *mergedWorktreeReaper) mergedIntoDefault(ctx context.Context, cand reaperCandidate, def string) (bool, reaperBlock, string) {
	repoRoot := cand.snap.RepoRoot
	branch := cand.snap.Branch

	if pr := r.platformPR(ctx, cand.snap); pr != nil {
		if pr.State == "merged" && pr.Base == def && pr.HeadSHA != "" {
			tip, err := r.branchTip(ctx, repoRoot, branch)
			if err != nil {
				r.logger.Warn("gtw: merged-worktree reaper could not read the local branch tip",
					"branch", branch, "repo", repoRoot, "err", err)
				return false, reaperBlock{}, ""
			}
			if tip == pr.HeadSHA {
				return true, reaperBlock{}, tip
			}
			return false, reaperBlock{
				reason:  reasonLocalCommits,
				summary: summaryPlatformHead,
				detail:  platformHeadDetail(tip, pr.HeadSHA),
			}, ""
		}
	}

	tip, err := r.branchTip(ctx, repoRoot, branch)
	if err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not read the local branch tip",
			"branch", branch, "repo", repoRoot, "err", err)
		return false, reaperBlock{}, ""
	}
	ancestor, err := r.isAncestorOfDefault(ctx, repoRoot, branch, def)
	if err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not run the ancestry proof",
			"branch", branch, "repo", repoRoot, "default", def, "err", err)
		return false, reaperBlock{}, ""
	}
	if ancestor {
		return true, reaperBlock{}, tip
	}
	return false, reaperBlock{}, ""
}

func (r *mergedWorktreeReaper) branchTip(ctx context.Context, dir, branch string) (string, error) {
	out, stderr, err := r.deps.Git.Run(ctx, dir, "rev-parse", branch)
	if err != nil {
		return "", fmt.Errorf("git rev-parse %s in %s: %w: %s", branch, dir, err, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(out), nil
}

// isAncestorOfDefault separates the answer git gives — exit 1, "this
// branch is not an ancestor" — from a git that could not answer at
// all (unknown ref, corrupt repository). The first is an ordinary
// "not merged"; the second must not be read as one.
func (r *mergedWorktreeReaper) isAncestorOfDefault(ctx context.Context, dir, branch, def string) (bool, error) {
	_, stderr, err := r.deps.Git.Run(ctx, dir, "merge-base", "--is-ancestor", branch, "origin/"+def)
	if err == nil {
		return true, nil
	}
	var coder interface{ ExitCode() int }
	if errors.As(err, &coder) && coder.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor %s origin/%s in %s: %w: %s",
		branch, def, dir, err, strings.TrimSpace(stderr))
}

// platformPR resolves the pull request of the branch, in any state.
// A nil result means "the platform has nothing to say" — unreachable
// host, missing CLI, no pull request — and the caller falls back to
// the git proof. The failures are logged: a squash merge whose branch
// is no ancestor of the default branch is decided by the platform
// alone, so a silent platform outage would leave that worktree in
// place with no trace of why.
func (r *mergedWorktreeReaper) platformPR(ctx context.Context, snap Context) *messages.PR {
	prov, owner, repo, err := resolveProvider(ctx, snap, r.deps, snap.RepoRoot)
	if err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not resolve the platform",
			"repo", snap.RepoRoot, "branch", snap.Branch, "err", err)
		return nil
	}
	if prov == nil {
		return nil
	}
	pr, err := prov.FindPRForBranch(ctx, owner, repo, snap.Branch)
	if err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not read the pull request",
			"repo", snap.RepoRoot, "branch", snap.Branch, "err", err)
		return nil
	}
	return pr
}

// reap removes the four local resources a merged fix leaves behind,
// in the only order that is safe: the agent sessions go first (an
// agent still running in the worktree would dirty it between the
// clean check and the removal), then the worktree, then the branch
// git refuses to delete while a worktree holds it, then the
// workspace's PR cache entry.
//
// The branch is deleted only while it still points at the commit the
// merge proof was taken against — a branch that took a commit after
// the proof carries work the proof never covered.
//
// A failing step stops the sequence and is retried by the next scan;
// every step is idempotent.
func (r *mergedWorktreeReaper) reap(
	ctx context.Context,
	repo reaperRepo,
	cand reaperCandidate,
	owner string,
	tip string,
	sessions []*chatsession.ChatSession,
) {
	worktree := cand.entry.Path
	branch := cand.snap.Branch

	if failed := r.evictSessions(worktree, sessions); len(failed) > 0 {
		r.logger.Warn("gtw: merged-worktree reaper could not stop every agent session in the worktree",
			"worktree", worktree, "cwds", sessionCloseCwds(failed))
		r.addFault(reaperFault{
			owner: owner, worktree: worktree, branch: branch,
			reason:  reasonEvictFailed,
			summary: summaryEvictFailed,
			detail:  sessionCloseDetail(failed),
		})
		return
	}

	if err := WorktreeRemove(ctx, repo.primary, worktree, false, r.deps.Git); err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not remove the worktree",
			"worktree", worktree, "branch", branch, "err", err)
		r.addFault(reaperFault{
			owner: owner, worktree: worktree, branch: branch,
			reason:  reasonRemoveFailed,
			summary: summaryRemoveFailed,
			detail:  worktreeRemoveDetail(err),
		})
		return
	}

	now, err := r.branchTip(ctx, repo.primary, branch)
	if err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not re-read the branch before deleting it",
			"worktree", worktree, "branch", branch, "err", err)
		r.remember(pendingTeardown{primary: repo.primary, worktree: worktree, branch: branch, tip: tip, owner: owner})
		return
	}
	if now != tip {
		r.logger.Warn("gtw: merged-worktree reaper left a branch that moved past the proven commit",
			"worktree", worktree, "branch", branch, "proven", tip, "tip", now)
		r.addFault(reaperFault{
			owner: owner, worktree: worktree, branch: branch,
			reason:  reasonLocalCommits,
			summary: summaryBranchLeftInPlace,
			detail:  provenTipDetail(now, tip),
		})
		return
	}
	if _, stderr, err := r.deps.Git.Run(ctx, repo.primary, "branch", "-D", branch); err != nil {
		r.logger.Warn("gtw: merged-worktree reaper could not delete the branch",
			"worktree", worktree, "branch", branch, "err", err, "stderr", strings.TrimSpace(stderr))
		r.addFault(reaperFault{
			owner: owner, worktree: worktree, branch: branch,
			reason:  reasonBranchDeleteFailed,
			summary: summaryBranchDeleteFailed,
			detail:  gitFailureDetail(stderr, err),
		})
		r.remember(pendingTeardown{primary: repo.primary, worktree: worktree, branch: branch, tip: tip, owner: owner})
		return
	}
	r.clearPRCache(worktree)
	r.forgetWorktree(worktree)

	r.logger.Info("gtw: merged-worktree reaper reclaimed a merged fix worktree",
		"repo", repo.primary, "worktree", worktree, "branch", branch)
}

// evictSessions tears down every AgentSession pinned inside the
// worktree, not only the ones rooted at its root: an agent spawned
// from `<worktree>/internal` holds a live CLI whose cwd disappears
// with the directory.
//
// It returns the sessions that did not close cleanly. The eviction
// drops the pool entry either way, so the outcome is read from the
// eviction's own report — a session whose bridge refused to close
// may still have a live process in the directory the teardown is
// about to delete.
func (r *mergedWorktreeReaper) evictSessions(worktree string, sessions []*chatsession.ChatSession) []sessionCloseFailure {
	cwds := []string{worktree}
	seen := map[string]struct{}{pathutil.Clean(worktree): {}}
	if pool := r.pool(); pool != nil {
		for _, as := range pool.List() {
			if as == nil || as.Cwd == "" {
				continue
			}
			key := pathutil.Clean(as.Cwd)
			if _, dup := seen[key]; dup || !isUnderPath(as.Cwd, worktree) {
				continue
			}
			seen[key] = struct{}{}
			cwds = append(cwds, as.Cwd)
		}
	}
	var failed []sessionCloseFailure
	for _, cwd := range cwds {
		for _, cs := range sessions {
			if cs == nil {
				continue
			}
			_, results := cs.EvictAgentSessionsInCwd(cwd)
			for _, res := range results {
				if res.Err == nil {
					continue
				}
				r.logger.Warn("gtw: merged-worktree reaper could not stop an agent session",
					"cwd", cwd, "agent", res.Agent, "err", res.Err)
				failed = append(failed, sessionCloseFailure{agent: res.Agent, cwd: cwd, err: res.Err})
			}
		}
	}
	return failed
}

// sessionCloseFailure is one agent session evictSessions could not
// stop. cwd is what the summary log lists; the notice quotes agent
// and err.
type sessionCloseFailure struct {
	agent string
	cwd   string
	err   error
}

func sessionCloseCwds(failed []sessionCloseFailure) []string {
	var cwds []string
	seen := map[string]struct{}{}
	for _, f := range failed {
		if _, ok := seen[f.cwd]; ok {
			continue
		}
		seen[f.cwd] = struct{}{}
		cwds = append(cwds, f.cwd)
	}
	return cwds
}

func sessionCloseDetail(failed []sessionCloseFailure) string {
	var b strings.Builder
	for i, f := range failed {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s: %s", f.agent, f.err)
	}
	return b.String()
}

// clearPRCache drops every workspace entry the registry holds inside
// the worktree. Only existing keys are touched: a workspace that was
// never stamped has nothing to clear, and writing one would leave an
// entry for a directory that no longer exists.
func (r *mergedWorktreeReaper) clearPRCache(worktree string) {
	if r.deps.PRCache == nil {
		return
	}
	for _, cwd := range r.deps.PRCache.Cwds() {
		if isUnderPath(cwd, worktree) {
			r.deps.PRCache.WritePR(cwd, nil, "")
		}
	}
}

func (r *mergedWorktreeReaper) remember(p pendingTeardown) {
	r.mu.Lock()
	r.pending = append(r.pending, p)
	r.mu.Unlock()
}

// retryPending finishes the teardowns an earlier scan could not: the
// worktree is gone, so only the branch delete and the PR cache entry
// are left. A branch that no longer exists is done, not failed; a
// branch that moved past the proven commit is left alone.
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
		tip, err := r.branchTip(ctx, p.primary, p.branch)
		if err != nil {
			r.logger.Warn("gtw: merged-worktree reaper could not read a pending branch tip",
				"repo", p.primary, "branch", p.branch, "err", err)
			return false
		}
		if tip != p.tip {
			r.logger.Info("gtw: merged-worktree reaper dropped a pending teardown — the branch moved past the proven commit",
				"repo", p.primary, "branch", p.branch, "proven", p.tip, "tip", tip)
			return true
		}
		if _, stderr, err := r.deps.Git.Run(ctx, p.primary, "branch", "-D", p.branch); err != nil {
			r.logger.Warn("gtw: merged-worktree reaper could not delete a pending branch",
				"repo", p.primary, "branch", p.branch, "err", err, "stderr", strings.TrimSpace(stderr))
			r.addFault(reaperFault{
				owner: p.owner, worktree: p.worktree, branch: p.branch,
				reason:  reasonBranchDeleteFailed,
				summary: summaryBranchDeleteFailed,
				detail:  gitFailureDetail(stderr, err),
			})
			return false
		}
	}

	r.clearPRCache(p.worktree)
	r.forgetWorktree(p.worktree)
	r.logger.Info("gtw: merged-worktree reaper finished a pending teardown",
		"repo", p.primary, "worktree", p.worktree, "branch", p.branch)
	return true
}

// addFault records one thing the worker could not do. The faults of
// a scan are aggregated at the end of the scan and reported to the
// owning chat, one message per chat. Every fault is logged: a notice
// that was never delivered leaves no other trace of the cleanup that
// stopped.
func (r *mergedWorktreeReaper) addFault(f reaperFault) {
	if f.owner == "" {
		r.logger.Warn("gtw: merged-worktree reaper left a merged worktree in place",
			"worktree", f.worktree, "branch", f.branch, "reason", f.reason)
		return
	}
	r.logger.Warn("gtw: merged-worktree reaper could not finish a cleanup",
		"owner", f.owner, "worktree", f.worktree, "branch", f.branch,
		"reason", f.reason, "detail", f.detail)
	r.mu.Lock()
	r.faults = append(r.faults, f)
	r.mu.Unlock()
}

// flushFaults reports the scan's faults: one message per owning
// chat, listing every fault that chat has not been told about yet.
//
// A fault that was already reported stays quiet while its reason is
// unchanged — the user has the information, and an hourly re-report
// would be noise. The reason changing, or the worktree coming back
// after a successful reap, makes it news again.
func (r *mergedWorktreeReaper) flushFaults(ctx context.Context) {
	r.mu.Lock()
	faults := r.faults
	r.faults = nil
	r.mu.Unlock()
	if len(faults) == 0 {
		return
	}

	byChat := map[string][]reaperFault{}
	var order []string
	r.mu.Lock()
	for _, f := range faults {
		if _, seen := r.notified[faultKey(f)]; seen {
			continue
		}
		if _, ok := byChat[f.owner]; !ok {
			order = append(order, f.owner)
		}
		byChat[f.owner] = append(byChat[f.owner], f)
	}
	r.mu.Unlock()

	for _, owner := range order {
		items := byChat[owner]
		var em messages.Emitter
		if cs := r.chatByID(owner); cs != nil {
			em = cs.Emitter()
		}
		if em == nil {
			r.logger.Warn("gtw: merged-worktree reaper could not reach the chat that owns a worktree",
				"chat", owner, "worktrees", len(items))
			continue
		}
		if _, err := em.Send(ctx, messages.OutboundMessage{
			ChatID:  owner,
			Kind:    messages.OutReply,
			ReplyTo: "",
			Text:    renderReaperNotice(items),
		}); err != nil {
			r.logger.Warn("gtw: merged-worktree reaper could not notify a chat",
				"chat", owner, "err", err)
			continue
		}
		// A notice that never reached a chat is not a notice: the
		// fault stays, so the next scan has to say it again.
		r.mu.Lock()
		for _, f := range items {
			r.notified[faultKey(f)] = struct{}{}
		}
		r.mu.Unlock()
	}
}

// faultKey is the identity of a fault: the worktree it is about and
// why. A different reason is a different fault.
func faultKey(f reaperFault) string {
	return pathutil.Clean(f.worktree) + "\x00" + f.reason
}

// forgetWorktree drops the reported faults of a worktree that was
// reaped, and the owner it was attributed to. The worktree can come
// back — a new fix on the same branch — and its next fault is news
// again.
func (r *mergedWorktreeReaper) forgetWorktree(worktree string) {
	key := pathutil.Clean(worktree)
	r.mu.Lock()
	for k := range r.notified {
		if strings.HasPrefix(k, key+"\x00") {
			delete(r.notified, k)
		}
	}
	delete(r.owners, key)
	r.mu.Unlock()
}

// chatByID finds the chat session of a chat id across the daemon's
// managers.
func (r *mergedWorktreeReaper) chatByID(chatID string) *chatsession.ChatSession {
	for _, m := range r.managers() {
		if cs := m.Get(chatID); cs != nil {
			return cs
		}
	}
	return nil
}

// sceneText is command output carried into a notice. A trailing
// newline only terminates the last line. Whitespace-only output is
// empty so the caller can fall back to the error string.
func sceneText(s string) string {
	text := strings.TrimRight(s, "\n")
	if strings.TrimSpace(text) == "" {
		return ""
	}
	return text
}

// gitFailureDetail is the error text of a failed git command: its
// stderr, or the underlying error when stderr is empty.
func gitFailureDetail(stderr string, err error) string {
	if text := sceneText(stderr); text != "" {
		return text
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

// worktreeRemoveDetail reads the git stderr WorktreeRemove captured.
// The wrapper's own Error string adds a prefix the user did not see
// from git, so the notice quotes Stderr, then the underlying error.
func worktreeRemoveDetail(err error) string {
	var we *WorktreeError
	if errors.As(err, &we) {
		if text := gitFailureDetail(we.Stderr, we.Err); text != "" {
			return text
		}
	}
	return gitFailureDetail("", err)
}

func platformHeadDetail(localTip, prHead string) string {
	return fmt.Sprintf("local branch tip: %s\npull request head: %s", localTip, prHead)
}

func provenTipDetail(now, proven string) string {
	return fmt.Sprintf("branch tip now: %s\nproven against: %s", now, proven)
}

// renderReaperNotice renders one chat's faults as a single message,
// one block per fault: the branch it is about, what happened, and
// the evidence. The evidence is the tail of the scene's output.
func renderReaperNotice(faults []reaperFault) string {
	var b strings.Builder
	b.WriteString(reaperNoticeHeader)
	b.WriteByte('\n')

	for _, f := range faults {
		b.WriteByte('\n')
		b.WriteString("→ ")
		b.WriteString(f.branch)
		b.WriteByte('\n')
		b.WriteString(f.summary)
		b.WriteByte('\n')
		if detail := reaperDetailTail(f.detail, reaperNoticeDetailLines); detail != "" {
			writeReaperDetail(&b, detail)
		}
	}
	return b.String()
}

// A multi-line evidence is indented so it stays distinct from the
// sentence above it.
func writeReaperDetail(b *strings.Builder, detail string) {
	lines := strings.Split(detail, "\n")
	prefix := ""
	if len(lines) > 1 {
		prefix = "  "
	}
	for _, line := range lines {
		b.WriteString(prefix)
		b.WriteString(line)
		b.WriteByte('\n')
	}
}

func reaperDetailTail(text string, n int) string {
	if text == "" || n <= 0 {
		return text
	}
	lines := strings.Split(text, "\n")
	if len(lines) <= n {
		return text
	}
	return strings.Join(lines[len(lines)-n:], "\n")
}

// chatsInRepo returns the chats whose workspace sits in the
// repository — the primary checkout or any of its worktrees. Those
// are the chats whose /gtw commands can race this worker.
//
// One entry per chat id: two managers reporting the same chat must
// not make the worker take that chat's run lock twice (a second
// TryLock on a mutex this scan already holds would read as "busy").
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
