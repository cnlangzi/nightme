package gtw

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/messages"
	"github.com/cnlangzi/nightme/internal/nightmedir"
	"github.com/cnlangzi/nightme/internal/prcache"
	"github.com/cnlangzi/nightme/internal/timeouts"
)

// reaperWorktree is one record of the fake's worktree listing.
type reaperWorktree struct {
	path   string
	branch string // empty = detached HEAD
}

// reaperGit is the git fake every reaper test drives. It answers the
// handful of subcommands the worker issues and records every call
// (dir + argv) plus whether it went through the non-interactive
// path and under a deadline.
type reaperGit struct {
	mu sync.Mutex

	calls             []string
	nonInteractive    []string
	deadlineOnFetch   bool
	worktrees         []reaperWorktree
	statusResp        string
	defaultBranch     string
	remoteURL         string
	revParseTip       string
	revParseSeq       []string
	revParseErr       error
	ancestorErr       error
	fetchErr          error
	worktreeRemoveErr error
	branchDeleteErr   error
	branchExists      bool

	// onWorktreeRemove runs at the moment `git worktree remove` is
	// issued, so a test can read the world the removal happens in.
	onWorktreeRemove func()
}

func (g *reaperGit) Run(ctx context.Context, dir string, args ...string) (string, string, error) {
	g.mu.Lock()
	g.calls = append(g.calls, dir+" "+strings.Join(args, " "))
	g.mu.Unlock()
	return g.respond(dir, args)
}

func (g *reaperGit) RunNonInteractive(ctx context.Context, dir string, args ...string) (string, string, error) {
	g.mu.Lock()
	g.nonInteractive = append(g.nonInteractive, dir+" "+strings.Join(args, " "))
	if _, ok := ctx.Deadline(); ok {
		g.deadlineOnFetch = true
	}
	g.mu.Unlock()
	return g.respond(dir, args)
}

func (g *reaperGit) respond(_ string, args []string) (string, string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case len(args) >= 2 && args[0] == "worktree" && args[1] == "list":
		var b strings.Builder
		for _, w := range g.worktrees {
			b.WriteString("worktree " + w.path + "\n")
			if w.branch == "" {
				b.WriteString("detached\n")
			} else {
				b.WriteString("branch refs/heads/" + w.branch + "\n")
			}
			b.WriteString("\n")
		}
		return b.String(), "", nil
	case len(args) >= 2 && args[0] == "worktree" && args[1] == "remove":
		if g.onWorktreeRemove != nil {
			g.onWorktreeRemove()
		}
		if g.worktreeRemoveErr == nil && len(args) >= 3 {
			g.dropWorktree(args[len(args)-1])
		}
		return "", "", g.worktreeRemoveErr
	case len(args) >= 2 && args[0] == "branch" && args[1] == "-D":
		return "", "", g.branchDeleteErr
	case len(args) >= 1 && args[0] == "show-ref":
		if !g.branchExists {
			return "", "", errors.New("exit status 1")
		}
		return "", "", nil
	case gitSubcommand(args) == "status":
		return g.statusResp, "", nil
	case len(args) >= 1 && args[0] == "symbolic-ref":
		return g.defaultBranch + "\n", "", nil
	case len(args) >= 3 && args[0] == "remote" && args[1] == "get-url":
		return g.remoteURL, "", nil
	case len(args) >= 2 && args[0] == "rev-parse":
		if g.revParseErr != nil {
			return "", "fatal: bad revision", g.revParseErr
		}
		if len(g.revParseSeq) > 0 {
			tip := g.revParseSeq[0]
			g.revParseSeq = g.revParseSeq[1:]
			return tip, "", nil
		}
		return g.revParseTip, "", nil
	case len(args) >= 1 && args[0] == "merge-base":
		return "", "", g.ancestorErr
	case len(args) >= 1 && args[0] == "fetch":
		return "", "", g.fetchErr
	}
	return "", "", nil
}

// exitError is an error that carries a process exit code, the way
// exec.ExitError does — the shape `merge-base --is-ancestor` answers
// "not an ancestor" with.
type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }
func (e exitError) ExitCode() int { return e.code }

// dropWorktree models what a successful `git worktree remove` does:
// the worktree leaves the listing, so nothing rediscovers it.
func (g *reaperGit) dropWorktree(path string) {
	kept := g.worktrees[:0]
	for _, w := range g.worktrees {
		if filepath.Clean(w.path) == filepath.Clean(path) {
			continue
		}
		kept = append(kept, w)
	}
	g.worktrees = kept
}

func (g *reaperGit) saw(substr string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.calls {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

func (g *reaperGit) argv() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...)
}

func (g *reaperGit) nonInteractiveArgv() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.nonInteractive...)
}

// reaperRig is one repository with one nightme-owned worktree, a
// chat sitting in the primary checkout, and an AgentSession pinned
// to the worktree.
type reaperRig struct {
	t        *testing.T
	repoRoot string
	worktree string
	branch   string

	git    *reaperGit
	pool   *chatsession.AgentSessionPool
	mgr    *chatsession.Manager
	cs     *chatsession.ChatSession
	rec    *recordingCh
	prov   *fakeGitProvider
	deps   HandlerDeps
	reaper *mergedWorktreeReaper
}

const reaperBranch = "42-fix-login"

func newReaperRig(t *testing.T, emitters ...messages.Emitter) *reaperRig {
	t.Helper()

	repoRoot := t.TempDir()
	worktree := WorktreePath(repoRoot, reaperBranch)
	if err := os.MkdirAll(filepath.Join(worktree, nightmedir.DirName), 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	if err := WriteGTWYml(worktree, Context{
		Mode:     ModeLocal,
		Issue:    -1,
		Branch:   reaperBranch,
		Worktree: worktree,
		RepoRoot: repoRoot,
		State:    StateFixing,
	}, func() time.Time { return time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC) }); err != nil {
		t.Fatalf("write yml: %v", err)
	}

	git := &reaperGit{
		worktrees: []reaperWorktree{
			{path: repoRoot, branch: "main"},
			{path: worktree, branch: reaperBranch},
		},
		defaultBranch: "origin/main",
		remoteURL:     "https://github.com/cnlangzi/nightme.git",
		revParseTip:   "2222222222222222222222222222222222222222",
		ancestorErr:   exitError{code: 1},
		branchExists:  true,
	}

	pool := chatsession.NewAgentSessionPool()
	rec := &recordingCh{}
	var em messages.Emitter = rec
	if len(emitters) > 0 && emitters[0] != nil {
		em = emitters[0]
	}
	mgr := chatsession.NewManager().
		WithAgentSessionPool(pool).
		WithEmitter(em)
	cs, err := mgr.GetOrCreate("chat-reaper", "test-agent")
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := cs.SetSelectedCwd(repoRoot); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}
	pool.Put(cs.ChatID, chatsession.NewAgentSession("as-1", cs.ID, "test-agent", worktree, nil))

	prov := newFakeGitProvider(ProviderGitHub, "github.com")
	deps := HandlerDeps{
		Git:     git,
		Detect:  fakeDetect(prov),
		PRCache: &prcache.Registry{},
	}

	rig := &reaperRig{
		t:        t,
		repoRoot: repoRoot,
		worktree: worktree,
		branch:   reaperBranch,
		git:      git,
		pool:     pool,
		mgr:      mgr,
		cs:       cs,
		rec:      rec,
		prov:     prov,
		deps:     deps,
	}
	rig.reaper = newMergedWorktreeReaper(
		NewManager(),
		deps,
		func() []*chatsession.Manager { return []*chatsession.Manager{mgr} },
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	return rig
}

func (r *reaperRig) scan() {
	r.reaper.scan(context.Background())
}

// mergedPR seeds the platform answer the happy path needs: a merged
// pull request into main whose head commit is the local tip.
func (r *reaperRig) mergedPR() {
	r.prov.SetPRForBranch(r.branch, &PR{
		Number:  7,
		URL:     "https://github.com/cnlangzi/nightme/pull/7",
		State:   "merged",
		HeadSHA: r.git.revParseTip,
		Base:    "main",
	})
}

// unreachablePlatform makes the provider resolution fail, the way a
// missing CLI / expired auth / dead network does.
func (r *reaperRig) unreachablePlatform() {
	r.deps.Detect = func(context.Context, string, HTTPProber, string) (GitProvider, error) {
		return nil, errors.New("gh: not authenticated")
	}
	r.reaper.deps = r.deps
}

func (r *reaperRig) assertUntouched() {
	r.t.Helper()
	if r.git.saw("worktree remove") {
		r.t.Errorf("worktree remove ran; calls=%v", r.git.argv())
	}
	if r.git.saw("branch -D") {
		r.t.Errorf("branch -D ran; calls=%v", r.git.argv())
	}
	if as := r.pool.Get(r.cs.ChatID, r.worktree, "test-agent"); as == nil {
		r.t.Errorf("the AgentSession pinned to the worktree was evicted")
	}
}

func (r *reaperRig) notifications() []messages.OutboundMessage {
	r.rec.mu.Lock()
	defer r.rec.mu.Unlock()
	return append([]messages.OutboundMessage(nil), r.rec.sends...)
}

// TestMergedWorktreeReaper_Cadence pins the schedule: one scan
// after the first delay, then one per interval, and a loop that
// ends on stop (idempotently) or on the daemon context.
func TestMergedWorktreeReaper_Cadence(t *testing.T) {
	if mergedReaperFirstDelay != 60*time.Second {
		t.Errorf("first delay = %v, want 60s", mergedReaperFirstDelay)
	}
	if mergedReaperInterval != 10*time.Minute {
		t.Errorf("interval = %v, want 10m", mergedReaperInterval)
	}

	r := newMergedWorktreeReaper(NewManager(), HandlerDeps{}, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.firstDelay = 20 * time.Millisecond
	r.interval = 20 * time.Millisecond

	var mu sync.Mutex
	scans := 0
	r.scanFn = func(context.Context) {
		mu.Lock()
		scans++
		mu.Unlock()
	}

	go r.loop(context.Background())
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := scans
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	got := scans
	mu.Unlock()
	if got < 2 {
		t.Fatalf("scans = %d, want at least 2 (first delay + one interval)", got)
	}

	r.stop()
	r.stop()

	mu.Lock()
	after := scans
	mu.Unlock()
	time.Sleep(60 * time.Millisecond)
	mu.Lock()
	settled := scans
	mu.Unlock()
	if settled != after {
		t.Errorf("the loop kept scanning after stop: %d → %d", after, settled)
	}
}

// TestMergedWorktreeReaper_StopsOnContextCancel: the worker ends
// with the daemon context, and stop() after that still returns.
func TestMergedWorktreeReaper_StopsOnContextCancel(t *testing.T) {
	r := newMergedWorktreeReaper(NewManager(), HandlerDeps{}, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.firstDelay = time.Hour
	r.interval = time.Hour
	r.scanFn = func(context.Context) { t.Error("the scan ran before the first delay") }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.loop(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the loop did not end when the daemon context was cancelled")
	}
	r.stop()
}

// TestMergedWorktreeReaper_StopCancelsAnInFlightScan: a daemon that
// is shutting down must not wait out the timeouts of the git / CLI
// calls a running scan is holding, so stop cancels the scan context
// StartMergedWorktreeReaper derives.
func TestMergedWorktreeReaper_StopCancelsAnInFlightScan(t *testing.T) {
	r := newMergedWorktreeReaper(NewManager(), HandlerDeps{}, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.firstDelay = time.Millisecond
	r.interval = time.Hour

	blocked := make(chan struct{})
	r.scanFn = func(ctx context.Context) {
		close(blocked)
		<-ctx.Done()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.cancel = cancel
	go r.loop(ctx)

	<-blocked
	stopped := make(chan struct{})
	go func() {
		r.stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not return while a scan was in flight")
	}
}

// TestMergedWorktreeReaper_DiscoversFromChatAndPool: the repository
// is found from both the chat's workspace and the AgentSession's
// cwd, and processed once.
func TestMergedWorktreeReaper_DiscoversFromChatAndPool(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()

	rig.scan()

	if !rig.git.saw("worktree remove") {
		t.Fatalf("the nightme-owned worktree was not reaped; calls=%v", rig.git.argv())
	}
	fetches := 0
	for _, c := range rig.git.nonInteractiveArgv() {
		if strings.Contains(c, "fetch origin main") {
			fetches++
		}
	}
	if fetches != 1 {
		t.Errorf("fetch origin main ran %d times, want 1 per repository", fetches)
	}
}

// TestMergedWorktreeReaper_DiscoversFromPoolOnly: a chat that moved
// away leaves the worktree visible only through the AgentSession
// pinned to it.
func TestMergedWorktreeReaper_DiscoversFromPoolOnly(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	if err := rig.cs.SetSelectedCwd(t.TempDir()); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}

	rig.scan()

	if !rig.git.saw("worktree remove") {
		t.Fatalf("the worktree behind the parked AgentSession was not reaped; calls=%v", rig.git.argv())
	}
	if n := len(rig.notifications()); n != 0 {
		t.Errorf("a successful reap notified %d times, want silence", n)
	}
}

// TestMergedWorktreeReaper_IgnoresForeignWorktrees: a hand-made
// worktree, one without a gtw.yml, and a detached one are not
// nightme's to tear down.
func TestMergedWorktreeReaper_IgnoresForeignWorktrees(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()

	manual := filepath.Join(rig.repoRoot, "..", "scratch")
	noYml := WorktreePath(rig.repoRoot, "no-yml")
	if err := os.MkdirAll(noYml, 0o755); err != nil {
		t.Fatalf("mkdir no-yml: %v", err)
	}
	detached := WorktreePath(rig.repoRoot, "detached")
	if err := os.MkdirAll(filepath.Join(detached, nightmedir.DirName), 0o755); err != nil {
		t.Fatalf("mkdir detached: %v", err)
	}
	if err := WriteGTWYml(detached, Context{
		Mode: ModeLocal, Issue: -1, Branch: "detached-branch",
		Worktree: detached, RepoRoot: rig.repoRoot, State: StateFixing,
	}, func() time.Time { return time.Now() }); err != nil {
		t.Fatalf("write detached yml: %v", err)
	}

	// Only the foreign entries are listed: the nightme-owned
	// worktree of the rig is gone, so nothing may be reaped.
	rig.git.worktrees = []reaperWorktree{
		{path: rig.repoRoot, branch: "main"},
		{path: manual, branch: "scratch"},
		{path: noYml, branch: "no-yml"},
		{path: detached},
	}

	rig.scan()

	rig.assertUntouched()
	if rig.git.saw("fetch") {
		t.Errorf("a repository without candidates was fetched; calls=%v", rig.git.argv())
	}
	if n := len(rig.notifications()); n != 0 {
		t.Errorf("notified %d times about worktrees nightme does not own", n)
	}
}

// TestMergedWorktreeReaper_PlatformMerged is the happy path: the
// platform says merged into the default branch, the local tip is the
// commit it merged, every gate passes, and the four resources go in
// order.
func TestMergedWorktreeReaper_PlatformMerged(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.deps.PRCache.WritePR(rig.worktree, &messages.PR{Number: 7}, rig.branch)

	rig.scan()

	calls := rig.git.argv()
	removeAt, branchAt := -1, -1
	for i, c := range calls {
		if strings.Contains(c, "worktree remove") {
			removeAt = i
		}
		if strings.Contains(c, "branch -D") {
			branchAt = i
		}
	}
	if removeAt < 0 || branchAt < 0 {
		t.Fatalf("cleanup did not run; calls=%v", calls)
	}
	if removeAt > branchAt {
		t.Errorf("branch -D ran before worktree remove; calls=%v", calls)
	}
	if !strings.Contains(calls[removeAt], rig.worktree) {
		t.Errorf("worktree remove target = %q, want %q", calls[removeAt], rig.worktree)
	}
	if !strings.Contains(calls[removeAt], rig.repoRoot) {
		t.Errorf("worktree remove did not run from the primary checkout: %q", calls[removeAt])
	}
	if !strings.Contains(calls[branchAt], rig.branch) {
		t.Errorf("branch -D target = %q, want %q", calls[branchAt], rig.branch)
	}
	if as := rig.pool.Get(rig.cs.ChatID, rig.worktree, "test-agent"); as != nil {
		t.Error("the AgentSession pinned to the worktree survived the reap")
	}
	if pr := rig.deps.PRCache.PRForBranch(rig.worktree, rig.branch); pr != nil {
		t.Errorf("the PR cache entry survived the reap: %+v", pr)
	}
	if n := len(rig.notifications()); n != 0 {
		t.Errorf("a successful reap notified %d times, want silence", n)
	}
}

// TestMergedWorktreeReaper_EvictsBeforeRemovingTheWorktree pins the
// order that keeps a live agent from writing into a directory that is
// being deleted: the session is gone by the time git is asked to
// remove the worktree.
func TestMergedWorktreeReaper_EvictsBeforeRemovingTheWorktree(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()

	aliveAtRemove := true
	rig.git.onWorktreeRemove = func() {
		aliveAtRemove = rig.pool.Get(rig.cs.ChatID, rig.worktree, "test-agent") != nil
	}

	rig.scan()

	if aliveAtRemove {
		t.Error("the AgentSession was still pinned to the worktree when git removed it")
	}
}

// TestMergedWorktreeReaper_EvictsSessionsRootedInsideTheWorktree: an
// agent spawned from a subdirectory of the worktree holds a live CLI
// whose cwd disappears with the directory.
func TestMergedWorktreeReaper_EvictsSessionsRootedInsideTheWorktree(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()

	sub := filepath.Join(rig.worktree, "internal")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}
	rig.pool.Put(rig.cs.ChatID, chatsession.NewAgentSession("as-sub", rig.cs.ID, "test-agent", sub, nil))
	rig.deps.PRCache.WritePR(sub, &messages.PR{Number: 7}, rig.branch)

	rig.scan()

	if !rig.git.saw("worktree remove") {
		t.Fatalf("the worktree was not reaped; calls=%v", rig.git.argv())
	}
	if as := rig.pool.Get(rig.cs.ChatID, sub, "test-agent"); as != nil {
		t.Error("the AgentSession rooted inside the worktree survived the reap")
	}
	if pr := rig.deps.PRCache.PRForBranch(sub, rig.branch); pr != nil {
		t.Errorf("the PR cache entry of a workspace inside the worktree survived: %+v", pr)
	}
}

// TestMergedWorktreeReaper_LeavesABranchThatMovedPastTheProof: the
// proof was taken against one commit; a branch that took another
// commit since carries work the proof never covered, so neither the
// worktree nor the branch may go.
func TestMergedWorktreeReaper_LeavesABranchThatMovedPastTheProof(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	// first read (the proof) sees the merged commit, the re-read
	// before the teardown sees a newer one
	rig.git.revParseSeq = []string{
		rig.git.revParseTip,
		"4444444444444444444444444444444444444444",
	}

	rig.scan()

	rig.assertUntouched()
	if n := len(rig.notifications()); n != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", n, rig.notifications())
	}
}

// TestMergedWorktreeReaper_SkipsAWorktreeOnAnotherBranch: the yml is
// a claim; a worktree the user checked a different branch out in is
// not the fix the yml describes.
func TestMergedWorktreeReaper_SkipsAWorktreeOnAnotherBranch(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.worktrees[1].branch = "experiment"

	rig.scan()

	rig.assertUntouched()
	if rig.git.saw("fetch") {
		t.Errorf("a repository whose only candidate was rejected was fetched; calls=%v", rig.git.argv())
	}
}

// TestMergedWorktreeReaper_SkipsAYmlFromAnotherRepository: a yml
// naming a different repository root does not describe this
// repository's worktree.
func TestMergedWorktreeReaper_SkipsAYmlFromAnotherRepository(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	if err := os.Remove(gtwYmlPath(rig.worktree)); err != nil {
		t.Fatalf("remove yml: %v", err)
	}
	if err := WriteGTWYml(rig.worktree, Context{
		Mode: ModeLocal, Issue: -1, Branch: reaperBranch,
		Worktree: rig.worktree, RepoRoot: t.TempDir(), State: StateFixing,
	}, func() time.Time { return time.Now() }); err != nil {
		t.Fatalf("write yml: %v", err)
	}

	rig.scan()

	rig.assertUntouched()
}

// TestMergedWorktreeReaper_RetriesAnUndeliveredNotice: a chat that
// was down when the blocker was found still has to hear about it.
func TestMergedWorktreeReaper_RetriesAnUndeliveredNotice(t *testing.T) {
	failing := &failingEmitter{}
	rig := newReaperRig(t, failing)
	rig.mergedPR()
	rig.git.statusResp = " M foo.go\n"

	rig.scan()
	rig.scan()

	failing.mu.Lock()
	attempts := failing.attempts
	failing.mu.Unlock()
	if attempts < 2 {
		t.Errorf("send attempts = %d, want one per scan while nothing was delivered", attempts)
	}
	rig.assertUntouched()
}

// failingEmitter is a channel that is down: every send fails.
type failingEmitter struct {
	mu       sync.Mutex
	attempts int
}

func (f *failingEmitter) Send(context.Context, messages.OutboundMessage) (string, error) {
	f.mu.Lock()
	f.attempts++
	f.mu.Unlock()
	return "", errors.New("the channel is down")
}

// TestMergedWorktreeReaper_PlatformHeadMismatch: the pull request
// merged, but the local branch carries a commit the platform never
// saw — nothing may be removed, and the chats hear about it once.
func TestMergedWorktreeReaper_PlatformHeadMismatch(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.revParseTip = "3333333333333333333333333333333333333333"

	rig.scan()

	rig.assertUntouched()
	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	if sends[0].Kind != messages.OutReply || sends[0].ReplyTo != "" {
		t.Errorf("notification shape = %+v, want an orphan OutReply", sends[0])
	}
	for _, want := range []string{rig.branch, rig.worktree, "/gtw close"} {
		if !strings.Contains(sends[0].Text, want) {
			t.Errorf("notification text missing %q:\n%s", want, sends[0].Text)
		}
	}
	if !strings.Contains(sends[0].Text, "proven merged") {
		t.Errorf("the notification does not name the reason:\n%s", sends[0].Text)
	}
}

// TestMergedWorktreeReaper_PlatformBaseMismatch: merged into a
// branch that is not the default one is not "merged into the default
// branch" — silent, and nothing is removed.
func TestMergedWorktreeReaper_PlatformBaseMismatch(t *testing.T) {
	rig := newReaperRig(t)
	rig.prov.SetPRForBranch(rig.branch, &PR{
		Number: 7, State: "merged", HeadSHA: rig.git.revParseTip, Base: "release",
	})

	rig.scan()

	rig.assertUntouched()
	if n := len(rig.notifications()); n != 0 {
		t.Errorf("notified %d times about a merge into another branch", n)
	}
}

// TestMergedWorktreeReaper_PlatformOpen: an open pull request says
// nothing about a merge.
func TestMergedWorktreeReaper_PlatformOpen(t *testing.T) {
	rig := newReaperRig(t)
	rig.prov.SetPRForBranch(rig.branch, &PR{
		Number: 7, State: "open", HeadSHA: rig.git.revParseTip, Base: "main",
	})

	rig.scan()

	rig.assertUntouched()
	if n := len(rig.notifications()); n != 0 {
		t.Errorf("notified %d times about an open pull request", n)
	}
}

// TestMergedWorktreeReaper_NoPullRequest: a branch that never had a
// pull request is decided by git alone — the ancestry proof.
func TestMergedWorktreeReaper_NoPullRequest(t *testing.T) {
	rig := newReaperRig(t)
	rig.git.ancestorErr = nil

	rig.scan()

	if !rig.git.saw("worktree remove") || !rig.git.saw("branch -D") {
		t.Fatalf("the ancestry proof did not reap the worktree; calls=%v", rig.git.argv())
	}
	if !rig.git.saw("merge-base --is-ancestor " + rig.branch + " origin/main") {
		t.Errorf("the ancestry proof did not run; calls=%v", rig.git.argv())
	}
}

// TestMergedWorktreeReaper_PlatformUnreachableFallsBackToGit: an
// unreachable platform costs the platform proof, not the local one —
// and never a notification.
func TestMergedWorktreeReaper_PlatformUnreachableFallsBackToGit(t *testing.T) {
	rig := newReaperRig(t)
	rig.unreachablePlatform()
	rig.git.ancestorErr = nil

	rig.scan()

	if !rig.git.saw("worktree remove") {
		t.Fatalf("the worktree was not reaped on the git proof; calls=%v", rig.git.argv())
	}
	if n := len(rig.notifications()); n != 0 {
		t.Errorf("an unreachable platform notified %d times", n)
	}
}

// TestMergedWorktreeReaper_NotMerged: neither proof holds — nothing
// happens and nobody hears about it.
func TestMergedWorktreeReaper_NotMerged(t *testing.T) {
	rig := newReaperRig(t)

	rig.scan()

	rig.assertUntouched()
	if n := len(rig.notifications()); n != 0 {
		t.Errorf("notified %d times about an unmerged branch", n)
	}
}

// TestMergedWorktreeReaper_DirtyWorktreeGate: uncommitted work is
// the user's, so a dirty worktree is left alone and reported once —
// a second scan stays silent.
func TestMergedWorktreeReaper_DirtyWorktreeGate(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.statusResp = " M foo.go\n?? untracked.txt\n"

	rig.scan()
	rig.scan()

	rig.assertUntouched()
	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want exactly 1 across two scans: %+v", len(sends), sends)
	}
	if !strings.Contains(sends[0].Text, "uncommitted") {
		t.Errorf("the notification does not name the reason:\n%s", sends[0].Text)
	}
}

// TestMergedWorktreeReaper_ChatInsideGate: a chat still working in
// the worktree blocks the teardown.
func TestMergedWorktreeReaper_ChatInsideGate(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	if err := rig.cs.SetSelectedCwd(filepath.Join(rig.worktree, "internal")); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}

	rig.scan()

	rig.assertUntouched()
	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	if !strings.Contains(sends[0].Text, rig.worktree) {
		t.Errorf("the notification does not name the worktree:\n%s", sends[0].Text)
	}
}

// TestMergedWorktreeReaper_RunLockBusy: a /gtw command running in a
// chat of this repository owns the worktree for now — the worker
// skips the repository and says nothing.
func TestMergedWorktreeReaper_RunLockBusy(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()

	mu := rig.reaper.mgr.runLockFor(rig.cs.ChatID)
	mu.Lock()
	defer mu.Unlock()

	rig.scan()

	rig.assertUntouched()
	if rig.git.saw("fetch") {
		t.Errorf("a locked repository was fetched; calls=%v", rig.git.argv())
	}
	if n := len(rig.notifications()); n != 0 {
		t.Errorf("notified %d times while a /gtw command held the run lock", n)
	}
}

// TestMergedWorktreeReaper_NotifiesEveryChatInTheRepository: every
// chat whose workspace sits in the repository hears about a blocked
// teardown — across managers — and a chat working somewhere else
// does not.
func TestMergedWorktreeReaper_NotifiesEveryChatInTheRepository(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.statusResp = " M foo.go\n"

	otherRec := &recordingCh{}
	other := chatsession.NewManager().
		WithAgentSessionPool(rig.pool).
		WithEmitter(otherRec)
	inRepo, err := other.GetOrCreate("chat-in-repo", "test-agent")
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := inRepo.SetSelectedCwd(filepath.Join(rig.worktree, "internal")); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}
	elsewhere, err := other.GetOrCreate("chat-elsewhere", "test-agent")
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := elsewhere.SetSelectedCwd(t.TempDir()); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}

	rig.reaper.mgrs = func() []*chatsession.Manager {
		return []*chatsession.Manager{rig.mgr, other}
	}

	rig.scan()

	rig.assertUntouched()
	if n := len(rig.notifications()); n != 1 {
		t.Fatalf("the first manager's chat got %d notifications, want 1", n)
	}
	otherRec.mu.Lock()
	defer otherRec.mu.Unlock()
	if len(otherRec.sends) != 1 {
		t.Fatalf("the second manager got %d notifications, want 1: %+v", len(otherRec.sends), otherRec.sends)
	}
	if otherRec.sends[0].ChatID != "chat-in-repo" {
		t.Errorf("notified %q, want the chat whose workspace is in the repository", otherRec.sends[0].ChatID)
	}
}

// TestMergedWorktreeReaper_WorktreeRemoveFails: a failed removal
// stops the sequence — the branch is still checked out, so deleting
// it would fail too — and the next scan retries.
func TestMergedWorktreeReaper_WorktreeRemoveFails(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.worktreeRemoveErr = errors.New("exit status 128")

	rig.scan()

	if !rig.git.saw("worktree remove") {
		t.Fatalf("worktree remove did not run; calls=%v", rig.git.argv())
	}
	if rig.git.saw("branch -D") {
		t.Errorf("branch -D ran after a failed worktree remove; calls=%v", rig.git.argv())
	}

	rig.git.worktreeRemoveErr = nil
	rig.scan()
	if !rig.git.saw("branch -D") {
		t.Errorf("the retry did not finish the teardown; calls=%v", rig.git.argv())
	}
}

// TestMergedWorktreeReaper_BranchDeleteFails: the worktree is gone,
// the branch delete failed — the sequence stops there and the PR
// cache entry survives with it. The worktree is no longer listed, so
// only the remembered teardown can finish the job on the next scan.
func TestMergedWorktreeReaper_BranchDeleteFails(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.branchDeleteErr = errors.New("exit status 1")
	rig.deps.PRCache.WritePR(rig.worktree, &messages.PR{Number: 7}, rig.branch)

	rig.scan()

	if !rig.git.saw("branch -D") {
		t.Fatalf("branch -D did not run; calls=%v", rig.git.argv())
	}
	if pr := rig.deps.PRCache.PRForBranch(rig.worktree, rig.branch); pr == nil {
		t.Error("the PR cache entry was cleared although the branch delete failed")
	}

	// The worktree left the listing, so no candidate rediscovers
	// it; the retry comes from the remembered teardown.
	rig.git.branchDeleteErr = nil
	removesBefore := countCalls(rig.git.argv(), "worktree remove")
	branchDeletesBefore := countCalls(rig.git.argv(), "branch -D")
	rig.scan()

	if got := countCalls(rig.git.argv(), "worktree remove"); got != removesBefore {
		t.Errorf("the retry removed the worktree again; calls=%v", rig.git.argv())
	}
	if got := countCalls(rig.git.argv(), "branch -D"); got != branchDeletesBefore+1 {
		t.Errorf("the retry did not delete the branch; calls=%v", rig.git.argv())
	}
	if pr := rig.deps.PRCache.PRForBranch(rig.worktree, rig.branch); pr != nil {
		t.Errorf("the retry left the PR cache entry behind: %+v", pr)
	}
}

func countCalls(calls []string, substr string) int {
	n := 0
	for _, c := range calls {
		if strings.Contains(c, substr) {
			n++
		}
	}
	return n
}

// TestMergedWorktreeReaper_FetchConstraints: one non-interactive
// fetch per repository, under the worker's own deadline, and never a
// checkout / pull / prune — the primary checkout belongs to the user.
func TestMergedWorktreeReaper_FetchConstraints(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()

	if mergedReaperFetchTimeout >= timeouts.CLI {
		t.Errorf("fetch timeout = %v, want far below timeouts.CLI (%v)",
			mergedReaperFetchTimeout, timeouts.CLI)
	}

	rig.scan()

	ni := rig.git.nonInteractiveArgv()
	fetches := 0
	for _, c := range ni {
		switch {
		case strings.Contains(c, rig.repoRoot+" fetch origin main"):
			fetches++
		case strings.Contains(c, "symbolic-ref"):
			// the default-branch lookup must not be able to prompt
			// for credentials either
		default:
			t.Errorf("unexpected non-interactive call: %s", c)
		}
	}
	if fetches != 1 {
		t.Fatalf("non-interactive calls = %v, want exactly one `fetch origin main` in the primary checkout", ni)
	}
	if !rig.git.deadlineOnFetch {
		t.Error("the fetch ran without the worker's own deadline")
	}
	for _, c := range rig.git.argv() {
		for _, banned := range []string{"checkout", "pull", "--prune"} {
			if strings.Contains(c, banned) {
				t.Errorf("the scan ran a %q command: %s", banned, c)
			}
		}
	}
}

// TestMergedWorktreeReaper_FetchFailureSkipsRepository: a failed
// fetch leaves the repository untouched for this scan.
func TestMergedWorktreeReaper_FetchFailureSkipsRepository(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.fetchErr = errors.New("exit status 128")

	rig.scan()

	rig.assertUntouched()
	if n := len(rig.notifications()); n != 0 {
		t.Errorf("a failed fetch notified %d times", n)
	}
	for _, c := range rig.git.argv() {
		if strings.Contains(c, "merge-base") || strings.Contains(c, "rev-parse") {
			t.Errorf("the scan kept working after the fetch failed: %s", c)
		}
	}
}

// TestMergedWorktreeReaper_DefaultBranchFailureSkipsRepository: no
// default branch to compare against, nothing to decide.
func TestMergedWorktreeReaper_DefaultBranchFailureSkipsRepository(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.defaultBranch = ""

	rig.scan()

	rig.assertUntouched()
	if rig.git.saw("fetch") {
		t.Errorf("the scan fetched without a default branch; calls=%v", rig.git.argv())
	}
}

// TestMergedWorktreeReaper_LeavesTrackerAlone: labels are the
// queue's and the human's state — the worker never touches them.
func TestMergedWorktreeReaper_LeavesTrackerAlone(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()

	rig.scan()

	for _, c := range rig.prov.Calls() {
		switch c.Method {
		case "AddIssueLabel", "RemoveIssueLabel", "AddPRLabel", "RemovePRLabel", "ListPRLabels":
			t.Errorf("the scan called %s — the tracker must stay untouched", c.Method)
		}
	}
}
