package gtw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/agentsession/agentstest"
	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/chatstore"
	"github.com/cnlangzi/nightme/internal/messages"
	"github.com/cnlangzi/nightme/internal/nightmedir"
	"github.com/cnlangzi/nightme/internal/prcache"
	"github.com/cnlangzi/nightme/internal/registry"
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

	calls                []string
	nonInteractive       []string
	deadlineOnFetch      bool
	worktrees            []reaperWorktree
	statusResp           string
	defaultBranch        string
	remoteURL            string
	revParseTip          string
	revParseSeq          []string
	revParseErr          error
	ancestorErr          error
	fetchErr             error
	worktreeRemoveErr    error
	worktreeRemoveStderr string
	branchDeleteErr      error
	branchDeleteStderr   string
	branchExists         bool
	// statusByDir overrides statusResp for one worktree, so two
	// dirty worktrees can fail with different porcelain.
	statusByDir map[string]string

	// gitDir is what `rev-parse --absolute-git-dir` answers: the
	// git directory of the linked worktree.
	gitDir string
	// gitDirErr makes that call fail — the signal the idle gate
	// reads becomes unreadable.
	gitDirErr error
	// commitTime is what `log -1 --format=%ct` answers: the
	// branch's last commit as a unix timestamp.
	commitTime int64
	// logErr makes that call fail.
	logErr error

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

func (g *reaperGit) respond(dir string, args []string) (string, string, error) {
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
		return "", g.worktreeRemoveStderr, g.worktreeRemoveErr
	case len(args) >= 2 && args[0] == "branch" && args[1] == "-D":
		return "", g.branchDeleteStderr, g.branchDeleteErr
	case len(args) >= 1 && args[0] == "show-ref":
		if !g.branchExists {
			return "", "", errors.New("exit status 1")
		}
		return "", "", nil
	case gitSubcommand(args) == "status":
		if s, ok := g.statusByDir[dir]; ok {
			return s, "", nil
		}
		return g.statusResp, "", nil
	case len(args) >= 1 && args[0] == "symbolic-ref":
		return g.defaultBranch + "\n", "", nil
	case len(args) >= 3 && args[0] == "remote" && args[1] == "get-url":
		return g.remoteURL, "", nil
	case len(args) >= 2 && args[0] == "rev-parse" && args[1] == "--absolute-git-dir":
		if g.gitDirErr != nil {
			return "", "fatal: not a git repository", g.gitDirErr
		}
		return g.gitDir + "\n", "", nil
	case len(args) >= 1 && args[0] == "log":
		if g.logErr != nil {
			return "", "fatal: bad revision", g.logErr
		}
		return strconv.FormatInt(g.commitTime, 10) + "\n", "", nil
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
	gitDir   string
	branch   string

	git    *reaperGit
	pool   *chatsession.AgentSessionPool
	mgr    *chatsession.Manager
	cs     *chatsession.ChatSession
	rec    *recordingCh
	prov   *fakeGitProvider
	deps   HandlerDeps
	reaper *mergedWorktreeReaper

	// daemon holds the persisted resources the ownership fallback
	// reads. Tests that exercise it fill them in.
	daemon ReaperDeps
}

const reaperBranch = "42-fix-login"

// reaperChatID is the chat that owns the rig's worktree.
const reaperChatID = "chat-reaper"

// newReaperRig builds a rig whose worktree has been quiet for two
// days, so the idle gate lets it through.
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

	gitDir := filepath.Join(repoRoot, ".git", "worktrees", reaperBranch)
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatalf("mkdir git dir: %v", err)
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
		gitDir:        gitDir,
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
	cs, err := mgr.GetOrCreate(reaperChatID, "test-agent")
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
		gitDir:   gitDir,
		branch:   reaperBranch,
		git:      git,
		pool:     pool,
		mgr:      mgr,
		cs:       cs,
		rec:      rec,
		prov:     prov,
		deps:     deps,
	}
	rig.daemon = ReaperDeps{
		Mgrs: func() []*chatsession.Manager { return []*chatsession.Manager{mgr} },
	}
	rig.reaper = newMergedWorktreeReaper(
		NewManager(),
		deps,
		rig.daemon,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	rig.age(48 * time.Hour)
	return rig
}

// age moves the three activity signals of the worktree into the
// past: the root's mtime, the git directory's mtime and the branch's
// last commit.
func (r *reaperRig) age(d time.Duration) {
	r.t.Helper()
	old := time.Now().Add(-d)
	r.setRootAge(old)
	r.setGitDirAge(old)
	r.git.commitTime = old.Unix()
}

func (r *reaperRig) setRootAge(at time.Time) {
	r.t.Helper()
	if err := os.Chtimes(r.worktree, at, at); err != nil {
		r.t.Fatalf("chtimes %s: %v", r.worktree, err)
	}
}

func (r *reaperRig) setGitDirAge(at time.Time) {
	r.t.Helper()
	if err := os.Chtimes(r.gitDir, at, at); err != nil {
		r.t.Fatalf("chtimes %s: %v", r.gitDir, err)
	}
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
}

// assertSessionAlive checks that the agent session pinned to the
// worktree was not evicted.
func (r *reaperRig) assertSessionAlive() {
	r.t.Helper()
	if as := r.pool.Get(r.cs.ChatID, r.worktree, "test-agent"); as == nil {
		r.t.Errorf("the AgentSession pinned to the worktree was evicted")
	}
}

func (r *reaperRig) notifications() []messages.OutboundMessage {
	r.rec.mu.Lock()
	defer r.rec.mu.Unlock()
	return append([]messages.OutboundMessage(nil), r.rec.sends...)
}

// assertNotice checks the shape every notice the worker sends has:
// one orphan reply whose first line is the header, and a body that
// states the scene without telling the reader what to do about it.
func assertNotice(t *testing.T, m messages.OutboundMessage) {
	t.Helper()
	if m.Kind != messages.OutReply {
		t.Errorf("Kind = %v, want %v", m.Kind, messages.OutReply)
	}
	if m.ReplyTo != "" {
		t.Errorf("ReplyTo = %q, want an orphan reply", m.ReplyTo)
	}
	lines := strings.Split(m.Text, "\n")
	if lines[0] != reaperNoticeHeader {
		t.Errorf("notice first line = %q, want %q\n%s", lines[0], reaperNoticeHeader, m.Text)
	}
	if len(lines) < 2 || lines[1] != "" {
		t.Errorf("the notice has a second header line:\n%s", m.Text)
	}
	for _, banned := range []string{
		"no reply needed",
		"/gtw close",
		"git branch -D",
		"工作树:",
		"原因:",
		"建议:",
		"分支:",
	} {
		if strings.Contains(m.Text, banned) {
			t.Errorf("the notice contains %q:\n%s", banned, m.Text)
		}
	}
}

// TestMergedWorktreeReaper_Cadence pins the schedule: one scan
// after the first delay, then one per interval, and a loop that
// ends on stop (idempotently) or on the daemon context.
func TestMergedWorktreeReaper_Cadence(t *testing.T) {
	if mergedReaperFirstDelay != 60*time.Second {
		t.Errorf("first delay = %v, want 60s", mergedReaperFirstDelay)
	}
	if mergedReaperInterval != time.Hour {
		t.Errorf("interval = %v, want 1h", mergedReaperInterval)
	}

	r := newMergedWorktreeReaper(NewManager(), HandlerDeps{}, ReaperDeps{},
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
	r := newMergedWorktreeReaper(NewManager(), HandlerDeps{}, ReaperDeps{},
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
	r := newMergedWorktreeReaper(NewManager(), HandlerDeps{}, ReaperDeps{},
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

// TestMergedWorktreeReaper_SkipsAYmlThatNamesAnotherWorktree: the
// yml is a claim about one directory. A yml that names a different
// one no longer matches the disk, and the worker does not act on it.
func TestMergedWorktreeReaper_SkipsAYmlThatNamesAnotherWorktree(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	if err := os.Remove(gtwYmlPath(rig.worktree)); err != nil {
		t.Fatalf("remove yml: %v", err)
	}
	if err := WriteGTWYml(rig.worktree, Context{
		Mode: ModeLocal, Issue: -1, Branch: reaperBranch,
		Worktree: filepath.Join(rig.repoRoot, "elsewhere"),
		RepoRoot: rig.repoRoot, State: StateFixing,
	}, func() time.Time { return time.Now() }); err != nil {
		t.Fatalf("write yml: %v", err)
	}

	rig.scan()

	rig.assertUntouched()
	if rig.git.saw("fetch") {
		t.Errorf("a repository whose only candidate was rejected was fetched; calls=%v", rig.git.argv())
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
	// Creating the subdirectory touched the worktree root.
	rig.age(48 * time.Hour)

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
	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	assertNotice(t, sends[0])
	proven := rig.git.revParseTip
	now := "4444444444444444444444444444444444444444"
	for _, want := range []string{
		"→ " + rig.branch,
		"The branch took a new commit after the merge was proven, so nothing was removed.",
		"branch tip now: " + now,
		"proven against: " + proven,
	} {
		if !strings.Contains(sends[0].Text, want) {
			t.Errorf("notification text missing %q:\n%s", want, sends[0].Text)
		}
	}
	if strings.Contains(sends[0].Text, rig.worktree) {
		t.Errorf("the notice names the worktree path:\n%s", sends[0].Text)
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
// saw — nothing may be removed, and the owning chat hears about it.
func TestMergedWorktreeReaper_PlatformHeadMismatch(t *testing.T) {
	rig := newReaperRig(t)
	proven := rig.git.revParseTip
	rig.mergedPR()
	now := "3333333333333333333333333333333333333333"
	rig.git.revParseTip = now

	rig.scan()

	rig.assertUntouched()
	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	assertNotice(t, sends[0])
	for _, want := range []string{
		"→ " + rig.branch,
		"The pull request merged, but the local branch is not at the commit it merged.",
		"local branch tip: " + now,
		"pull request head: " + proven,
	} {
		if !strings.Contains(sends[0].Text, want) {
			t.Errorf("notification text missing %q:\n%s", want, sends[0].Text)
		}
	}
	if strings.Contains(sends[0].Text, rig.worktree) {
		t.Errorf("the notice names the worktree path:\n%s", sends[0].Text)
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
	rig.assertSessionAlive()
	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want exactly 1 across two scans: %+v", len(sends), sends)
	}
	assertNotice(t, sends[0])
	for _, want := range []string{
		"→ " + rig.branch,
		"The worktree has uncommitted changes.",
		"   M foo.go\n",
		"  ?? untracked.txt\n",
	} {
		if !strings.Contains(sends[0].Text, want) {
			t.Errorf("notification text missing %q:\n%s", want, sends[0].Text)
		}
	}
	if strings.Contains(sends[0].Text, rig.worktree) {
		t.Errorf("the notice names the worktree path:\n%s", sends[0].Text)
	}
}

// TestMergedWorktreeReaper_ChatInsideGateIsSilent: a chat still
// working in the worktree blocks the teardown — but that is a state,
// not something the user has to act on. Nothing is removed and
// nobody is told.
func TestMergedWorktreeReaper_ChatInsideGateIsSilent(t *testing.T) {
	for _, sub := range []string{"", "internal"} {
		t.Run("cwd="+sub, func(t *testing.T) {
			rig := newReaperRig(t)
			rig.mergedPR()
			cwd := rig.worktree
			if sub != "" {
				cwd = filepath.Join(rig.worktree, sub)
				if err := os.MkdirAll(cwd, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				rig.age(48 * time.Hour)
			}
			if err := rig.cs.SetSelectedCwd(cwd); err != nil {
				t.Fatalf("SetSelectedCwd: %v", err)
			}

			rig.scan()

			rig.assertUntouched()
			rig.assertSessionAlive()
			if rig.git.saw("fetch") {
				t.Errorf("an occupied worktree was fetched for; calls=%v", rig.git.argv())
			}
			if n := len(rig.notifications()); n != 0 {
				t.Errorf("notified %d times about an occupied worktree", n)
			}
		})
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

// TestMergedWorktreeReaper_NotifiesOnlyTheOwningChat: the report
// goes to the chat that created the fix, not to every chat that
// happens to sit in the repository.
func TestMergedWorktreeReaper_NotifiesOnlyTheOwningChat(t *testing.T) {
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
	if err := inRepo.SetSelectedCwd(rig.repoRoot); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}
	elsewhere, err := other.GetOrCreate("chat-elsewhere", "test-agent")
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := elsewhere.SetSelectedCwd(t.TempDir()); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}

	rig.reaper.daemon.Mgrs = func() []*chatsession.Manager {
		return []*chatsession.Manager{rig.mgr, other}
	}

	rig.scan()

	rig.assertUntouched()
	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("the owning chat got %d notifications, want 1", len(sends))
	}
	if sends[0].ChatID != reaperChatID {
		t.Errorf("notified %q, want the chat that owns the worktree", sends[0].ChatID)
	}
	otherRec.mu.Lock()
	defer otherRec.mu.Unlock()
	if len(otherRec.sends) != 0 {
		t.Fatalf("a chat that does not own the worktree got %d notifications: %+v",
			len(otherRec.sends), otherRec.sends)
	}
}

// TestMergedWorktreeReaper_OwnerComesFromTheYml: the fix's own record
// of who created it decides who hears about it.
func TestMergedWorktreeReaper_OwnerComesFromTheYml(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.statusResp = " M foo.go\n"

	// The pool says one chat, the yml says another. The yml wins.
	if err := os.Remove(gtwYmlPath(rig.worktree)); err != nil {
		t.Fatalf("remove yml: %v", err)
	}
	if err := WriteGTWYml(rig.worktree, Context{
		Mode: ModeLocal, Issue: -1, Branch: reaperBranch,
		Worktree: rig.worktree, RepoRoot: rig.repoRoot, ChatID: "chat-from-yml",
		State: StateFixing,
	}, func() time.Time { return time.Now() }); err != nil {
		t.Fatalf("write yml: %v", err)
	}
	rig.age(48 * time.Hour)

	ownerRec := &recordingCh{}
	owner := chatsession.NewManager().
		WithAgentSessionPool(rig.pool).
		WithEmitter(ownerRec)
	if _, err := owner.GetOrCreate("chat-from-yml", "test-agent"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	rig.reaper.daemon.Mgrs = func() []*chatsession.Manager {
		return []*chatsession.Manager{rig.mgr, owner}
	}

	rig.scan()

	if n := len(rig.notifications()); n != 0 {
		t.Fatalf("the pool's chat got %d notifications, want none", n)
	}
	ownerRec.mu.Lock()
	defer ownerRec.mu.Unlock()
	if len(ownerRec.sends) != 1 {
		t.Fatalf("the yml's chat got %d notifications, want 1: %+v", len(ownerRec.sends), ownerRec.sends)
	}
	if ownerRec.sends[0].ChatID != "chat-from-yml" {
		t.Errorf("notified %q, want the chat the yml names", ownerRec.sends[0].ChatID)
	}
}

// TestMergedWorktreeReaper_OwnerComesFromThePersistedSessions: a
// worktree whose yml predates the chat id is still claimed by the
// chat whose agent session ran there — even when the session only
// survives in the persisted registry.
func TestMergedWorktreeReaper_OwnerComesFromThePersistedSessions(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.statusResp = " M foo.go\n"

	// The live pool no longer knows the session.
	rig.pool.Delete(rig.cs.ChatID, rig.worktree, "test-agent")

	store, err := chatstore.New(filepath.Join(t.TempDir(), "chat_sessions.json"))
	if err != nil {
		t.Fatalf("chatstore.New: %v", err)
	}
	entry, err := store.Bootstrap("chat-from-file", "test-agent")
	if err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	asFile, err := registry.OpenAgentSessionFile(filepath.Join(t.TempDir(), "agent_sessions.json"))
	if err != nil {
		t.Fatalf("OpenAgentSessionFile: %v", err)
	}
	if err := asFile.Upsert(&registry.AgentSessionEntry{
		ID:            "as-file",
		ChatSessionID: entry.ID,
		Agent:         "test-agent",
		Cwd:           rig.worktree,
		LastRunAt:     time.Now(),
	}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	ownerRec := &recordingCh{}
	owner := chatsession.NewManager().
		WithAgentSessionPool(rig.pool).
		WithEmitter(ownerRec)
	if _, err := owner.GetOrCreate("chat-from-file", "test-agent"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	rig.reaper.daemon.ChatStore = store
	rig.reaper.daemon.ASFile = asFile
	rig.reaper.daemon.Mgrs = func() []*chatsession.Manager {
		return []*chatsession.Manager{rig.mgr, owner}
	}

	rig.scan()

	if n := len(rig.notifications()); n != 0 {
		t.Fatalf("a chat that does not own the worktree got %d notifications", n)
	}
	ownerRec.mu.Lock()
	defer ownerRec.mu.Unlock()
	if len(ownerRec.sends) != 1 {
		t.Fatalf("the session's chat got %d notifications, want 1: %+v", len(ownerRec.sends), ownerRec.sends)
	}
	if ownerRec.sends[0].ChatID != "chat-from-file" {
		t.Errorf("notified %q, want the chat the session belonged to", ownerRec.sends[0].ChatID)
	}
}

// TestMergedWorktreeReaper_NoOwnerMeansNoCleanup: a worktree nobody
// can be attributed to is not the worker's to tear down — the report
// would have nowhere to go.
func TestMergedWorktreeReaper_NoOwnerMeansNoCleanup(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.statusResp = " M foo.go\n"

	// Neither the pool nor the yml names a chat.
	rig.pool.Delete(rig.cs.ChatID, rig.worktree, "test-agent")

	rig.scan()

	rig.assertUntouched()
	if n := len(rig.notifications()); n != 0 {
		t.Errorf("notified %d times about a worktree with no owner", n)
	}
}

// TestMergedWorktreeReaper_IdleGate: the newest of the three
// activity signals decides. A worktree that was touched recently
// stays.
func TestMergedWorktreeReaper_IdleGate(t *testing.T) {
	cases := []struct {
		name      string
		rootAge   time.Duration
		gitDirAge time.Duration
		commitAge time.Duration
		wantReap  bool
	}{
		{"all quiet", 25 * time.Hour, 25 * time.Hour, 25 * time.Hour, true},
		{"the root was touched", 2 * time.Hour, 25 * time.Hour, 25 * time.Hour, false},
		{"the git dir was touched", 25 * time.Hour, 2 * time.Hour, 25 * time.Hour, false},
		{"the branch was committed to", 25 * time.Hour, 25 * time.Hour, 2 * time.Hour, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newReaperRig(t)
			rig.mergedPR()
			now := time.Now()
			rig.setRootAge(now.Add(-tc.rootAge))
			rig.setGitDirAge(now.Add(-tc.gitDirAge))
			rig.git.commitTime = now.Add(-tc.commitAge).Unix()

			rig.scan()

			reaped := rig.git.saw("worktree remove")
			if reaped != tc.wantReap {
				t.Errorf("reaped = %v, want %v; calls=%v", reaped, tc.wantReap, rig.git.argv())
			}
			if !tc.wantReap {
				if rig.git.saw("fetch") {
					t.Errorf("an active worktree was fetched for; calls=%v", rig.git.argv())
				}
				if n := len(rig.notifications()); n != 0 {
					t.Errorf("notified %d times about an active worktree", n)
				}
			}
		})
	}
}

// TestMergedWorktreeReaper_IdleGateSignalUnavailable: "cannot tell"
// must never read as "safe to delete".
func TestMergedWorktreeReaper_IdleGateSignalUnavailable(t *testing.T) {
	cases := []struct {
		name   string
		break_ func(rig *reaperRig)
	}{
		{"the git dir cannot be read", func(rig *reaperRig) { rig.git.gitDirErr = errors.New("fatal: not a git repository") }},
		{"the branch has no commit", func(rig *reaperRig) { rig.git.logErr = errors.New("fatal: bad revision") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newReaperRig(t)
			rig.mergedPR()
			tc.break_(rig)

			rig.scan()

			rig.assertUntouched()
			if rig.git.saw("fetch") {
				t.Errorf("an unreadable activity signal was fetched for; calls=%v", rig.git.argv())
			}
			if n := len(rig.notifications()); n != 0 {
				t.Errorf("notified %d times about an unreadable activity signal", n)
			}
		})
	}
}

// TestMergedWorktreeReaper_IdleGateRejectsAFutureTimestamp: a clock
// that runs ahead must not read as "quiet for a day".
func TestMergedWorktreeReaper_IdleGateRejectsAFutureTimestamp(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	future := time.Now().Add(2 * time.Hour)
	rig.setRootAge(future)
	rig.setGitDirAge(future)
	rig.git.commitTime = future.Unix()

	rig.scan()

	rig.assertUntouched()
	if n := len(rig.notifications()); n != 0 {
		t.Errorf("notified %d times about a worktree dated in the future", n)
	}
}

// TestMergedWorktreeReaper_AggregatesTheFaultsOfOneChat: two
// problems in one scan are one message, not two. Each fault keeps
// its own block, so a shared error text is quoted once per branch.
func TestMergedWorktreeReaper_AggregatesTheFaultsOfOneChat(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.statusResp = " M foo.go\n"

	secondBranch := "43-fix-other"
	second := rig.addWorktree(secondBranch, reaperChatID)

	rig.scan()

	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	assertNotice(t, sends[0])
	text := sends[0].Text
	for _, branch := range []string{rig.branch, secondBranch} {
		if strings.Count(text, "→ "+branch) != 1 {
			t.Errorf("the notice does not list %q once:\n%s", branch, sends[0].Text)
		}
		block := "→ " + branch + "\nThe worktree has uncommitted changes.\n M foo.go\n"
		if !strings.Contains(text, block) {
			t.Errorf("the notice has no block for %q:\n%s", branch, text)
		}
	}
	if strings.Contains(text, second) || strings.Contains(text, rig.worktree) {
		t.Errorf("the notice names a worktree path:\n%s", sends[0].Text)
	}
}

// addWorktree adds a second nightme-owned worktree to the repository
// and returns its path.
func (r *reaperRig) addWorktree(branch, chatID string) string {
	r.t.Helper()
	return r.addWorktreeAt(branch, WorktreePath(r.repoRoot, branch), chatID)
}

// addWorktreeAt creates a nightme-owned worktree at path and adds it
// to the repository's listing.
func (r *reaperRig) addWorktreeAt(branch, path, chatID string) string {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Join(path, nightmedir.DirName), 0o755); err != nil {
		r.t.Fatalf("mkdir worktree: %v", err)
	}
	if err := WriteGTWYml(path, Context{
		Mode: ModeLocal, Issue: -1, Branch: branch,
		Worktree: path, RepoRoot: r.repoRoot, ChatID: chatID, State: StateFixing,
	}, func() time.Time { return time.Now() }); err != nil {
		r.t.Fatalf("write yml: %v", err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		r.t.Fatalf("chtimes: %v", err)
	}
	r.git.worktrees = append(r.git.worktrees, reaperWorktree{path: path, branch: branch})
	// The new worktree's branch is merged into main as well, so the
	// worker has a reason to look at it.
	r.prov.SetPRForBranch(branch, &PR{
		Number:  8,
		State:   "merged",
		HeadSHA: r.git.revParseTip,
		Base:    "main",
	})
	return path
}

// TestMergedWorktreeReaper_DedupesTheSameFault: an unresolved fault
// is reported once, even when the error text changes. A worktree
// that comes back dirty after a clean reap is news again.
func TestMergedWorktreeReaper_DedupesTheSameFault(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.statusResp = " M foo.go\n"

	rig.scan()
	rig.git.statusResp = " M other.go\n"
	rig.scan()
	rig.scan()

	if n := len(rig.notifications()); n != 1 {
		t.Fatalf("notifications = %d, want 1 across three scans: %+v", n, rig.notifications())
	}

	// The worktree becomes clean and is reaped; the report is
	// forgotten with it.
	rig.git.statusResp = ""
	rig.scan()
	if !rig.git.saw("worktree remove") {
		t.Fatalf("the clean worktree was not reaped; calls=%v", rig.git.argv())
	}

	// The same worktree is dirty again — a new fault, a new report.
	rig.git.worktrees = append(rig.git.worktrees,
		reaperWorktree{path: rig.worktree, branch: rig.branch})
	rig.pool.Put(rig.cs.ChatID, chatsession.NewAgentSession("as-2", rig.cs.ID, "test-agent", rig.worktree, nil))
	rig.git.statusResp = " M foo.go\n"
	rig.scan()

	if n := len(rig.notifications()); n != 2 {
		t.Fatalf("notifications = %d, want 2 (the fault came back): %+v", n, rig.notifications())
	}
}

// TestMergedWorktreeReaper_SilentOutcomes draws the line between the
// states the worker reports and the states it keeps to itself.
func TestMergedWorktreeReaper_SilentOutcomes(t *testing.T) {
	cases := []struct {
		name         string
		setup        func(rig *reaperRig)
		wantNotified bool
	}{
		{
			name:  "the branch is not merged",
			setup: func(rig *reaperRig) {},
		},
		{
			name: "the pull request is open",
			setup: func(rig *reaperRig) {
				rig.prov.SetPRForBranch(rig.branch, &PR{
					Number: 7, State: "open", HeadSHA: rig.git.revParseTip, Base: "main",
				})
			},
		},
		{
			name: "the pull request merged into another branch",
			setup: func(rig *reaperRig) {
				rig.prov.SetPRForBranch(rig.branch, &PR{
					Number: 7, State: "merged", HeadSHA: rig.git.revParseTip, Base: "release",
				})
			},
		},
		{
			name: "the platform cannot be reached",
			setup: func(rig *reaperRig) {
				rig.unreachablePlatform()
			},
		},
		{
			name: "a chat works in the worktree",
			setup: func(rig *reaperRig) {
				if err := rig.cs.SetSelectedCwd(rig.worktree); err != nil {
					rig.t.Fatalf("SetSelectedCwd: %v", err)
				}
			},
		},
		{
			name: "the fetch fails",
			setup: func(rig *reaperRig) {
				rig.mergedPR()
				rig.git.fetchErr = errors.New("exit status 128")
			},
		},
		{
			name: "the default branch cannot be resolved",
			setup: func(rig *reaperRig) {
				rig.mergedPR()
				rig.git.defaultBranch = ""
			},
		},
		{
			name: "the worktree is still active",
			setup: func(rig *reaperRig) {
				rig.mergedPR()
				rig.setRootAge(time.Now().Add(-2 * time.Hour))
			},
		},
		{
			name: "an activity signal cannot be read",
			setup: func(rig *reaperRig) {
				rig.mergedPR()
				rig.git.gitDirErr = errors.New("fatal: not a git repository")
			},
		},
		{
			name: "the branch carries commits the pull request never saw",
			setup: func(rig *reaperRig) {
				rig.mergedPR()
				rig.git.revParseTip = "3333333333333333333333333333333333333333"
			},
			wantNotified: true,
		},
		{
			name: "the worktree is dirty",
			setup: func(rig *reaperRig) {
				rig.mergedPR()
				rig.git.statusResp = " M foo.go\n"
			},
			wantNotified: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newReaperRig(t)
			tc.setup(rig)

			rig.scan()

			sends := rig.notifications()
			if tc.wantNotified {
				if len(sends) != 1 {
					t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
				}
				assertNotice(t, sends[0])
				return
			}
			if len(sends) != 0 {
				t.Errorf("notified %d times about a state that needs no report: %+v", len(sends), sends)
			}
		})
	}
}

// TestMergedWorktreeReaper_NotifiesEveryOwningChat: two worktrees
// with two owners are two messages — one per owner.
func TestMergedWorktreeReaper_NotifiesEveryOwningChat(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.statusResp = " M foo.go\n"

	otherRec := &recordingCh{}
	other := chatsession.NewManager().
		WithAgentSessionPool(rig.pool).
		WithEmitter(otherRec)
	if _, err := other.GetOrCreate("chat-other", "test-agent"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	rig.addWorktree("43-fix-other", "chat-other")
	rig.reaper.daemon.Mgrs = func() []*chatsession.Manager {
		return []*chatsession.Manager{rig.mgr, other}
	}

	rig.scan()

	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("the first owner got %d notifications, want 1: %+v", len(sends), sends)
	}
	if sends[0].ChatID != reaperChatID {
		t.Errorf("notified %q, want %q", sends[0].ChatID, reaperChatID)
	}
	otherRec.mu.Lock()
	defer otherRec.mu.Unlock()
	if len(otherRec.sends) != 1 {
		t.Fatalf("the second owner got %d notifications, want 1: %+v", len(otherRec.sends), otherRec.sends)
	}
	if otherRec.sends[0].ChatID != "chat-other" {
		t.Errorf("notified %q, want %q", otherRec.sends[0].ChatID, "chat-other")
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
	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	assertNotice(t, sends[0])
	if !strings.Contains(sends[0].Text, "The worktree could not be removed.") {
		t.Errorf("the notification does not say what failed:\n%s", sends[0].Text)
	}
	if !strings.Contains(sends[0].Text, "\nexit status 128\n") {
		t.Errorf("the notification does not quote the empty-stderr fallback:\n%s", sends[0].Text)
	}
	if strings.Contains(sends[0].Text, "\n  exit status 128\n") {
		t.Errorf("a one-line error was indented:\n%s", sends[0].Text)
	}
	if !strings.Contains(sends[0].Text, "→ "+rig.branch) {
		t.Errorf("the notification does not name the branch:\n%s", sends[0].Text)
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
	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	assertNotice(t, sends[0])
	if !strings.Contains(sends[0].Text, "The local branch could not be deleted.") {
		t.Errorf("the notification does not say what failed:\n%s", sends[0].Text)
	}
	if !strings.Contains(sends[0].Text, "\nexit status 1\n") {
		t.Errorf("the notification does not quote the empty-stderr fallback:\n%s", sends[0].Text)
	}
	if !strings.Contains(sends[0].Text, "→ "+rig.branch) {
		t.Errorf("the notification does not name the branch:\n%s", sends[0].Text)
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

// TestMergedWorktreeReaper_NoFetchWhenEveryCandidateIsSkipped: the
// local gates come first, so a repository whose worktrees are all
// busy is never even fetched for.
func TestMergedWorktreeReaper_NoFetchWhenEveryCandidateIsSkipped(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	// The chat is inside the worktree: the occupancy gate skips it.
	if err := rig.cs.SetSelectedCwd(rig.worktree); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}

	rig.scan()

	if rig.git.saw("fetch") {
		t.Errorf("a repository with no surviving candidate was fetched; calls=%v", rig.git.argv())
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
		// The idle gate reads the worktree's git directory before
		// the fetch; the merge proof must not run after it.
		if strings.Contains(c, "merge-base") || strings.Contains(c, "rev-parse "+rig.branch) {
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

// stubbornDriver is a bridge that refuses to close.
type stubbornDriver struct{ err error }

func (d stubbornDriver) SendBlocks(context.Context, []agent.ContentBlock) error { return nil }
func (d stubbornDriver) SendPermission(string) error                            { return nil }
func (d stubbornDriver) Reset(context.Context) error                            { return nil }
func (d stubbornDriver) Close() error                                           { return d.err }
func (d stubbornDriver) Stop(context.Context) error                             { return agent.ErrNotSupported }
func (d stubbornDriver) Keepalive(context.Context, func(context.Context) error) error {
	return nil
}
func (d stubbornDriver) Ping(context.Context) error { return nil }

// TestMergedWorktreeReaper_ReportsAFailedEviction: an agent that
// did not stop may still be running in the directory the teardown
// is about to delete, so the worktree stays and the owning chat
// hears about it.
func TestMergedWorktreeReaper_ReportsAFailedEviction(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()

	// Replace the parked session with a live one whose bridge
	// refuses to close.
	rig.pool.Delete(rig.cs.ChatID, rig.worktree, "test-agent")
	as := chatsession.NewAgentSession("as-stubborn", rig.cs.ID, "test-agent", rig.worktree, nil)
	agentstest.SetHandle(as, agent.NewAgent(
		agent.NewInfo("fake", agent.ModePTY, "fake", nil, nil),
		os.Getpid(),
		make(chan agent.AgentEvent, 4),
		stubbornDriver{err: errors.New("the bridge refused to close")},
	))
	agentstest.SetStatus(as, chatsession.StatusRunning)
	rig.pool.Put(rig.cs.ChatID, as)

	rig.scan()

	if rig.git.saw("worktree remove") {
		t.Errorf("the worktree was removed although an agent was still in it; calls=%v", rig.git.argv())
	}
	if rig.git.saw("branch -D") {
		t.Errorf("the branch was deleted although an agent was still in the worktree; calls=%v", rig.git.argv())
	}
	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	assertNotice(t, sends[0])
	if !strings.Contains(sends[0].Text, "The agent sessions in the worktree could not be stopped.") {
		t.Errorf("the notification does not say what failed:\n%s", sends[0].Text)
	}
	if !strings.Contains(sends[0].Text, "test-agent: the bridge refused to close") {
		t.Errorf("the notification does not quote the agent and its close error:\n%s", sends[0].Text)
	}
}

// TestMergedWorktreeReaper_ReportsAFaultThatCameBack: the user
// closed the worktree by hand, so the stale report is dropped — a
// new fix at the same path (the slugs are deterministic) is news.
func TestMergedWorktreeReaper_ReportsAFaultThatCameBack(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.statusResp = " M foo.go\n"

	rig.scan()
	if n := len(rig.notifications()); n != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", n, rig.notifications())
	}

	// The user closes the worktree by hand.
	rig.git.worktrees = []reaperWorktree{{path: rig.repoRoot, branch: "main"}}
	if err := os.RemoveAll(rig.worktree); err != nil {
		t.Fatalf("remove worktree: %v", err)
	}
	rig.scan()
	if n := len(rig.notifications()); n != 1 {
		t.Fatalf("notifications = %d, want the stale one to stay the only one: %+v", n, rig.notifications())
	}

	// A new fix at the same path is dirty again.
	rig.addWorktreeAt(rig.branch, rig.worktree, "")
	rig.git.statusResp = " M foo.go\n"
	rig.scan()

	if n := len(rig.notifications()); n != 2 {
		t.Fatalf("notifications = %d, want 2 (the fault came back): %+v", n, rig.notifications())
	}
}

// TestMergedWorktreeReaper_BranchLeftBehindStatesTheTips: the
// worktree is already gone, so the notice states the two tips
// instead of quoting a git error.
func TestMergedWorktreeReaper_BranchLeftBehindStatesTheTips(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	proven := rig.git.revParseTip
	now := "4444444444444444444444444444444444444444"
	// The proof sees the merged commit; the re-read after the
	// worktree was removed sees a newer one.
	rig.git.revParseSeq = []string{
		proven,
		proven,
		now,
	}

	rig.scan()

	if !rig.git.saw("worktree remove") {
		t.Fatalf("the worktree was not removed; calls=%v", rig.git.argv())
	}
	if rig.git.saw("branch -D") {
		t.Errorf("the branch was deleted although it moved past the proof; calls=%v", rig.git.argv())
	}
	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	assertNotice(t, sends[0])
	for _, want := range []string{
		"→ " + rig.branch,
		"The worktree was removed, but the branch took a new commit after the merge was proven, so the branch was left in place.",
		"branch tip now: " + now,
		"proven against: " + proven,
	} {
		if !strings.Contains(sends[0].Text, want) {
			t.Errorf("the notice is missing %q:\n%s", want, sends[0].Text)
		}
	}
}

func TestMergedWorktreeReaper_WorktreeRemoveReportsStderr(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	const stderr = "fatal: '/home/小明/repo' contains modified or untracked files, use --force to delete it\n"
	rig.git.worktreeRemoveStderr = stderr
	rig.git.worktreeRemoveErr = errors.New("exit status 128")

	rig.scan()

	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	assertNotice(t, sends[0])
	if !strings.Contains(sends[0].Text, strings.TrimRight(stderr, "\n")) {
		t.Errorf("the notice does not quote git stderr:\n%s", sends[0].Text)
	}
	if strings.Contains(sends[0].Text, "exit status 128") || strings.Contains(sends[0].Text, "gtw: git worktree") {
		t.Errorf("the notice rewrote the git error:\n%s", sends[0].Text)
	}
}

func TestMergedWorktreeReaper_BranchDeleteReportsStderr(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	const stderr = "error: the branch '42-fix-login' is not fully merged\n"
	rig.git.branchDeleteStderr = stderr
	rig.git.branchDeleteErr = errors.New("exit status 1")

	rig.scan()

	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	assertNotice(t, sends[0])
	if !strings.Contains(sends[0].Text, strings.TrimRight(stderr, "\n")) {
		t.Errorf("the notice does not quote git stderr:\n%s", sends[0].Text)
	}
	if strings.Contains(sends[0].Text, "exit status 1") {
		t.Errorf("the notice fell back to the error string although stderr was set:\n%s", sends[0].Text)
	}
}

func TestMergedWorktreeReaper_TruncatesALongGitError(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	var lines []string
	for i := 1; i <= 8; i++ {
		lines = append(lines, fmt.Sprintf("git-line-%d", i))
	}
	rig.git.worktreeRemoveStderr = strings.Join(lines, "\n") + "\n"
	rig.git.worktreeRemoveErr = errors.New("exit status 128")

	rig.scan()

	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	assertNotice(t, sends[0])
	if !strings.Contains(sends[0].Text, "The worktree could not be removed.") {
		t.Errorf("truncating the evidence dropped the summary:\n%s", sends[0].Text)
	}
	for _, keep := range []string{"  git-line-4\n", "  git-line-5\n", "  git-line-6\n", "  git-line-7\n", "  git-line-8\n"} {
		if !strings.Contains(sends[0].Text, keep) {
			t.Errorf("the notice dropped %q:\n%s", keep, sends[0].Text)
		}
	}
	for _, drop := range []string{"git-line-1", "git-line-2", "git-line-3"} {
		if strings.Contains(sends[0].Text, drop) {
			t.Errorf("the notice kept %q:\n%s", drop, sends[0].Text)
		}
	}
}

func TestMergedWorktreeReaper_SeparatesDifferentErrors(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	secondBranch := "43-fix-other"
	second := rig.addWorktree(secondBranch, reaperChatID)
	rig.git.statusByDir = map[string]string{
		rig.worktree: " M foo.go\n",
		second:       "?? bar.txt\n",
	}

	rig.scan()

	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	assertNotice(t, sends[0])
	text := sends[0].Text
	foo := strings.Index(text, " M foo.go")
	bar := strings.Index(text, "?? bar.txt")
	brA := strings.Index(text, "→ "+rig.branch)
	brB := strings.Index(text, "→ "+secondBranch)
	if foo < 0 || bar < 0 || brA < 0 || brB < 0 {
		t.Fatalf("notice is missing an error or a branch:\n%s", text)
	}
	if !(brA < foo && foo < brB && brB < bar) {
		t.Errorf("a branch is not followed by its own error:\n%s", text)
	}
}

func TestMergedWorktreeReaper_ReportsEveryFailedSession(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.pool.Delete(rig.cs.ChatID, rig.worktree, "test-agent")
	putStubborn := func(id, name string, err error) {
		t.Helper()
		as := chatsession.NewAgentSession(id, rig.cs.ID, name, rig.worktree, nil)
		agentstest.SetHandle(as, agent.NewAgent(
			agent.NewInfo("fake", agent.ModePTY, "fake", nil, nil),
			os.Getpid(),
			make(chan agent.AgentEvent, 4),
			stubbornDriver{err: err},
		))
		agentstest.SetStatus(as, chatsession.StatusRunning)
		rig.pool.Put(rig.cs.ChatID, as)
	}
	putStubborn("as-claude", "claude", errors.New("the bridge refused to close"))
	putStubborn("as-codex", "codex", errors.New("close timed out"))

	rig.scan()

	sends := rig.notifications()
	if len(sends) != 1 {
		t.Fatalf("notifications = %d, want 1: %+v", len(sends), sends)
	}
	assertNotice(t, sends[0])
	for _, want := range []string{
		"claude: the bridge refused to close",
		"codex: close timed out",
		"→ " + rig.branch,
	} {
		if !strings.Contains(sends[0].Text, want) {
			t.Errorf("notification text missing %q:\n%s", want, sends[0].Text)
		}
	}
	if strings.Count(sends[0].Text, "→ ") != 1 {
		t.Errorf("two sessions of one worktree became two entries:\n%s", sends[0].Text)
	}
}

func TestRenderReaperNotice_OneBlockPerFault(t *testing.T) {
	var lines []string
	for i := 1; i <= 8; i++ {
		lines = append(lines, fmt.Sprintf("l%d", i))
	}
	text := renderReaperNotice([]reaperFault{
		{branch: "branch-a", summary: summaryRemoveFailed, detail: strings.Join(lines, "\n"), reason: reasonRemoveFailed},
		{branch: "branch-b", summary: summaryRemoveFailed, detail: strings.Join(lines, "\n"), reason: reasonRemoveFailed},
		{branch: "branch-c", summary: summaryTipMoved, detail: provenTipDetail("abc", "def"), reason: reasonLocalCommits},
	})
	want := strings.Join([]string{
		reaperNoticeHeader,
		"",
		"→ branch-a",
		"The worktree could not be removed.",
		"  l4",
		"  l5",
		"  l6",
		"  l7",
		"  l8",
		"",
		"→ branch-b",
		"The worktree could not be removed.",
		"  l4",
		"  l5",
		"  l6",
		"  l7",
		"  l8",
		"",
		"→ branch-c",
		"The branch took a new commit after the merge was proven, so nothing was removed.",
		"  branch tip now: abc",
		"  proven against: def",
		"",
	}, "\n")
	if text != want {
		t.Errorf("notice =\n%s\nwant =\n%s", text, want)
	}
}

func TestRenderReaperNotice_OmitsEmptyEvidence(t *testing.T) {
	text := renderReaperNotice([]reaperFault{
		{branch: "branch-a", summary: summaryEvictFailed, reason: reasonEvictFailed},
	})
	want := strings.Join([]string{
		reaperNoticeHeader,
		"",
		"→ branch-a",
		"The agent sessions in the worktree could not be stopped.",
		"",
	}, "\n")
	if text != want {
		t.Errorf("notice =\n%s\nwant =\n%s", text, want)
	}
}

// TestMergedWorktreeReaper_LogsEveryFault: a notice can be lost —
// the chat may be down, the daemon may stop before the flush — so
// every fault leaves its own structured line in the log.
func TestMergedWorktreeReaper_LogsEveryFault(t *testing.T) {
	rig := newReaperRig(t)
	rig.mergedPR()
	rig.git.statusResp = " M foo.go\n"

	var buf bytes.Buffer
	rig.reaper.logger = slog.New(slog.NewJSONHandler(&buf, nil))

	rig.scan()
	rig.reaper.addFault(reaperFault{worktree: rig.worktree, branch: rig.branch, reason: reasonRemoveFailed})

	warned := map[string]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %v\n%s", err, line)
		}
		if rec["level"] == "WARN" {
			warned[fmt.Sprint(rec["msg"])] = rec
		}
	}

	owned, ok := warned["gtw: merged-worktree reaper could not finish a cleanup"]
	if !ok {
		t.Fatalf("the owned fault was not logged at Warn:\n%s", buf.String())
	}
	for field, want := range map[string]string{
		"owner":    reaperChatID,
		"worktree": rig.worktree,
		"branch":   rig.branch,
		"reason":   reasonDirty,
		"detail":   " M foo.go",
	} {
		if got := owned[field]; got != want {
			t.Errorf("log field %q = %v, want %q", field, got, want)
		}
	}

	unowned, ok := warned["gtw: merged-worktree reaper left a merged worktree in place"]
	if !ok {
		t.Fatalf("the unowned fault was not logged at Warn:\n%s", buf.String())
	}
	if unowned["branch"] != rig.branch || unowned["reason"] != reasonRemoveFailed {
		t.Errorf("the unowned log lost the fault's fields: %v", unowned)
	}
}
