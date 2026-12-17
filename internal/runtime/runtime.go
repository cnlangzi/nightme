// runtime.go — Runner struct + the multi-channel wiring
// orchestrator (v1.3+).
//
// `Runner.Run` is the daemon entrypoint that the cmd/nightme CLI
// shell calls after filling Deps. It runs the 4-phase wire:
//
//  1. shared resources — cfg / csFile / asFile / agents /
//     prCache / gtwDeps (read-only once per daemon)
//  2. shared wiring    — reactionRouter / commander /
//     shellDispatcher / inbound.Router. Each takes the per-channel
//     mgr and the ChatSession per dispatch call; none of them
//     holds a reference to a single mgr. The ChatSender resolves a
//     chat to the mgr that owns it (the per-channel mgr is the
//     "owner" of each chatID because it's the one that bound the
//     channel's Emitter).
//  3. gateway + ready  — gateway.Start + deps.OnReady, both
//     before any channel has started, so readiness never waits
//     on an IM round trip
//  4. channels (per channel) — ch.Start under a bounded budget +
//     chatsession.Manager + messages.Emitter +
//     WireRuntimeCallbacksAndRestore; stash mgr in
//     runtime.allMgrs; AttachPumps
//
// Per-chat restore is lazy (Manager.GetOrCreate on first inbound),
// so the daemon reaches ready without a synchronous chat_sessions
// scan. The per-channel Manager's GetOrCreate reads csFile and
// hydrates the entry on first hit.
//
// The CLI shell owns cobra plumbing, signal handling, and the
// logger installation. Runner.Run takes the logger explicitly
// so it doesn't depend on cobra's context-with-logger trick.
//
// v1.3+ invariants enforced here:
//   - runtime.allMgrs lists every per-channel chatsession.Manager.
//   - runtime.findChatSession(chatID) walks allMgrs and returns the
//     owning ChatSession. The chatID → mgr mapping is implicit via
//     the chatID-namespaced-per-channel fact (feishu oc_* vs
//     telegram numeric IDs don't collide in practice); the manager
//     that created the session owns it.
//   - Each mgr has its own per-channel Emitter bound; outbound
//     from that mgr's ChatSessions goes to the right channel.
//   - No shared "default channel" or chatID → channel routing
//     table exists anywhere in the daemon.

package runtime

import (
	"context"
	"errors"
	"fmt"
	"github.com/cnlangzi/nightme/internal/chatstore"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/cnlangzi/nightme/internal/channel"
	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/command"
	"github.com/cnlangzi/nightme/internal/command/gtw"
	mec "github.com/cnlangzi/nightme/internal/command/me"
	commandServices "github.com/cnlangzi/nightme/internal/command/services"
	"github.com/cnlangzi/nightme/internal/registry"

	// Phase 2.3: each command package's init() self-registers
	// via command.RegisterBuilder. The blank imports below
	// ensure those init() functions actually run when the
	// daemon starts — without them, SetDeps would finalize
	// an empty registry.
	_ "github.com/cnlangzi/nightme/internal/command/close"
	_ "github.com/cnlangzi/nightme/internal/command/cwd"
	_ "github.com/cnlangzi/nightme/internal/command/gtw"
	_ "github.com/cnlangzi/nightme/internal/command/handoff"
	_ "github.com/cnlangzi/nightme/internal/command/newcmd"
	_ "github.com/cnlangzi/nightme/internal/command/queue"
	_ "github.com/cnlangzi/nightme/internal/command/resume"
	_ "github.com/cnlangzi/nightme/internal/command/review"
	_ "github.com/cnlangzi/nightme/internal/command/steer"
	_ "github.com/cnlangzi/nightme/internal/command/stop"
	_ "github.com/cnlangzi/nightme/internal/command/think"
	_ "github.com/cnlangzi/nightme/internal/command/tools"
	_ "github.com/cnlangzi/nightme/internal/command/use"
	_ "github.com/cnlangzi/nightme/internal/command/watch"
	_ "github.com/cnlangzi/nightme/internal/command/wf"
	_ "github.com/cnlangzi/nightme/internal/command/wiki"

	"github.com/cnlangzi/nightme/internal/gateway"
	"github.com/cnlangzi/nightme/internal/gateway/inbound"
	"github.com/cnlangzi/nightme/internal/gateway/observe"
	"github.com/cnlangzi/nightme/internal/gateway/outbound"
	"github.com/cnlangzi/nightme/internal/messages"
	"github.com/cnlangzi/nightme/internal/prcache"
	"github.com/cnlangzi/nightme/internal/shell"
	"github.com/cnlangzi/nightme/internal/version"
	// dsh is intentionally NOT imported here: the runtime no
	// longer touches the shared dsh host. The dsh bridge handles
	// lazy-start on first use via host.EnsureSharedHost in
	// internal/bridge/dsh/host/ensure.go. Bringing the host
	// package in here would just re-couple the runtime to dsh
	// lifecycle, which is exactly what the lazy-start refactor
	// removes.
)

// RunOptions bundles the per-run parameters that aren't part of
// Deps (signals, output writer, logger). The CLI shell passes
// these once at startup; tests can pass io.Discard / a discard
// logger / a closed signal channel.
type RunOptions struct {
	Out    io.Writer
	Logger *slog.Logger
	SigCh  <-chan os.Signal
}

// Runner is the per-daemon container: holds Deps + the run-time
// overrides. Constructed by the CLI shell, never reused across
// processes.
type Runner struct {
	Deps Deps
	Out  RunOptions
}

// New builds a Runner from Deps with default RunOptions
// (io.Discard / slog.Default() / nil signals). Use RunWith when
// you need to override those (the CLI shell always does).
func New(deps Deps) *Runner {
	return &Runner{Deps: deps}
}

// RunWith builds a Runner with explicit RunOptions. Nil fields
// in opts are still filled by Runner.Run — no early fill here
// to avoid two passes (Run already calls withDefaults).
func RunWith(deps Deps, opts RunOptions) *Runner {
	return &Runner{Deps: deps, Out: opts}
}

// Run starts the long-running daemon and blocks until ctx is
// cancelled or SigCh fires. Returns the shutdown error (channel
// stop failure, if any).
//
// Pass opts=nil to use the default per-Deps RunOptions (signals
// installed, Out=io.Discard, Logger=slog.Default()).
func (r *Runner) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	deps := r.Deps
	opts := r.Out
	opts = opts.withDefaults()
	deps = deps.fillDefaults()

	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	sigCh := opts.SigCh
	if sigCh == nil {
		owned := make(chan os.Signal, 2)
		signal.Notify(owned, syscall.SIGINT, syscall.SIGTERM)
		defer signal.Stop(owned)
		sigCh = owned
	}
	return runDaemon(ctx, opts.Out, deps, sigCh, opts.Logger)
}

// withDefaults / fillDefaults — local helpers to keep Runner
// construction noise-free.

func (o RunOptions) withDefaults() RunOptions {
	if o.Out == nil {
		o.Out = io.Discard
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

func (d Deps) fillDefaults() Deps {
	def := DefaultDeps()
	if d.LoadConfig == nil {
		d.LoadConfig = def.LoadConfig
	}
	if d.OpenChatSessions == nil {
		d.OpenChatSessions = def.OpenChatSessions
	}
	if d.OpenAgentSessions == nil {
		d.OpenAgentSessions = def.OpenAgentSessions
	}
	if d.BuildAgents == nil {
		d.BuildAgents = def.BuildAgents
	}
	if d.NewChannels == nil {
		d.NewChannels = def.NewChannels
	}
	return d
}

// runDaemon is the daemon core. v1.3+ multi-channel 4-phase
// wire:
//
//  1. shared resources  — cfg / csFile / asFile / agents / prCache / gtwDeps
//  2. shared wiring     — reactionRouter / commander /
//     shellDispatcher / inbound.Router
//     (each takes mgr + cs per dispatch call; the ChatSender
//     resolves a chat to its owning mgr)
//  3. gateway + ready   — gateway.Start, then deps.OnReady. No
//     channel has been touched yet: readiness is a property of
//     local resources, not of IM connectivity
//  4. channels          — for each registered channel with valid
//     credentials: ch.Start under ChannelStartBudget +
//     chatsession.Manager + messages.Emitter + WireCallbacks;
//     stash mgr in runtime.allMgrs; AttachPumps
//
// Per-chat restore is lazy (Manager.GetOrCreate on first inbound),
// so the daemon reaches ready without a synchronous chat_sessions
// scan. See CHANNEL.md §3 for the full flow diagram.
func runDaemon(ctx context.Context, out io.Writer, deps Deps, sigCh <-chan os.Signal, logger *slog.Logger) error {
	cfg, err := deps.LoadConfig()
	if err != nil {
		return fmt.Errorf("run: load config: %w", err)
	}
	if cfg == nil {
		return errors.New("run: load config: returned nil config")
	}

	csFile, err := deps.OpenChatSessions(cfg)
	if err != nil {
		return fmt.Errorf("run: open chat_sessions: %w", err)
	}
	asFile, err := deps.OpenAgentSessions(cfg)
	if err != nil {
		return fmt.Errorf("run: open agent_sessions: %w", err)
	}

	// Startup reconciliation: agent_sessions.json outlives the
	// daemon, so any pre-existing StatusRunning / StatusDetached
	// entry whose PID is no longer live must be flipped to
	// StatusExited before channels boot — otherwise the runtime
	// pump would try to re-attach to a dead PID, and `nightme list`
	// would show ghost rows. We treat a probe failure as fatal:
	// surfacing it is the operator's signal that something on
	// the host is blocking signal delivery (e.g. PID namespace
	// mismatch in a container), and silently ignoring it would
	// re-introduce the very staleness this pass exists to fix.
	if _, err := ReconcileAgentSessions(asFile, PidAlive, logger, out); err != nil {
		return fmt.Errorf("run: reconcile agent_sessions: %w", err)
	}

	// (legacy registry.json cleanup removed — v0.1 file no longer
	// exists in v1.3+)

	agents := deps.BuildAgents(cfg)
	if agents == nil {
		return errors.New("run: agent registry is nil")
	}

	// Startup sweep: the agent child processes a previous, crashed
	// daemon left behind. They have no context to cancel — the
	// daemon that spawned them is gone — so this is the only path
	// that can terminate them. It runs before any channel starts,
	// so it can never touch a process the current daemon owns.
	if _, err := SweepOrphanAgents(asFile, agents, PidAlive, logger); err != nil {
		return fmt.Errorf("run: sweep orphan agent processes: %w", err)
	}

	// dsh is no longer started at boot. The dsh bridge lazy-starts
	// it on first use via host.EnsureSharedHost (see
	// internal/bridge/dsh/host/ensure.go). A user who never picks
	// the dsh agent — or doesn't have dsh installed — pays nothing
	// at startup; the daemon reaches ready without dsh in scope.
	//
	// Per-session re-attachment after a daemon restart is handled
	// by dsh's own session.fork at first use, not by a boot-time
	// RecoverAll pass. See dsh.newDriver → handshakeSession.

	// The process scope: the parent context of every agent child
	// process the daemon spawns. Cancelling it terminates them, so
	// no agent process outlives the daemon.
	//
	// It is deliberately NOT derived from the daemon context: on
	// SIGTERM the daemon context is cancelled by runDaemonChild's
	// deferred cancel(), which runs after the shutdown sequence —
	// far too late to be the kill trigger. The runtime owns the
	// scope and cancels it explicitly, at the right point.
	//
	// newProcScope's cancel marks every chat as shutting down
	// first, so the children's death is attributed to the shutdown
	// instead of reaching the chat as a crash.
	procScope, cancelProcs := newProcScope()
	defer cancelProcs()

	// Shared spawner — every per-channel mgr uses this so the
	// agent registry is the single source of truth for which
	// agents can be spawned.
	spawner := chatsession.NewRegistrySpawner(agents, procScope)

	// v1.3+ multi-channel: scan the registry for every channel
	// with valid credentials. A channel whose builder returns
	// an error (missing creds) is skipped — runtime keeps going
	// with whatever subset of channels did start. A cfg with no
	// channel credentials at all is not a startup failure: the
	// daemon still serves everything else, so it is a warning.
	chs, err := deps.NewChannels(cfg)
	if err != nil {
		logger.Warn("run: new channels failed", "err", err)
		chs = nil
	}
	if countIMChannels(chs) == 0 {
		logger.Warn("no channels configured; the daemon is running without any IM channel — run `nightme login <channel>` first")
	}

	// Build the router wiring (slashCommandDispatcher +
	// messageDispatcher).
	// messageDispatcher is constructed later (after `em` is
	// built) so its error-reply paths — queue full / no
	// workspace / spawn failed — go through the same Emitter as
	// the runtime pump and pick up the StatusBar footer. The
	// old channel_wrap prepended its own Emitter wrap, so the
	// bug class "error replies miss the footer" is now caught at
	// compile time: the dispatcher is typed as messages.Emitter
	// from the start.

	// F-31 + F-think + F-38: install gw.OnMessageState AND the
	// runtime's EventHandler into every ChatSession via the
	// Manager.onCreate hook. Both callbacks MUST be installed
	// together — separating them is a silent-failure landmine
	// because AgentEventBus / MessageStateBus fire only when
	// they have subscribers. The actual wiring + ordering
	// (WithOnCreate BEFORE RestoreFromRegistry) is enforced
	// inside WireRuntimeCallbacksAndRestore — see its doc.
	//
	// Per-AgentSession PR / MR cache. Built before the channels
	// start, because the GitStatusLookup closure that every
	// channel's Emitter carries reads it. See prcache.Registry
	// comment for why this is owned at runtime scope, not on
	// AgentSession itself.
	prCacheReg := &prcache.Registry{}

	gtwDeps := gtw.HandlerDeps{
		Git:           gtw.ExecGitRunner{},
		Prober:        &gtw.ExecHTTPProber{},
		PRCache:       prCacheReg,
		ProviderCache: &gtw.ProviderCache{},
		LabelCache:    &gtw.LabelCache{},
		Now:           time.Now,
	}

	// prResolver is the prcache ↔ gtw bridge: the cache
	// stores (pr, branch, expiresAt) but doesn't know how to
	// git symbolic-ref or `gh pr list`. We compose those
	// here, in the runtime, so prcache stays a leaf package
	// (no `gtw` import). Called by Cache.MaybeRefresh inside
	// the per-stamp trigger; runs in a goroutine on the
	// background-refresh path.
	prResolver := func(ctx context.Context, dir string) (*messages.PR, string, error) {
		branch, err := gtw.CurrentBranch(ctx, dir, gtwDeps.Git)
		if err != nil || branch == "" {
			return nil, branch, err
		}
		pr, err := gtw.CollectPR(ctx, dir, branch, gtwDeps)
		return pr, branch, err
	}

	// GitStatus deps — used by ChatSession.GitStatus on every
	// outbound stamp. The closures capture gtwDeps + prCacheReg;
	// chatsession itself stays decoupled from gtw (which would
	// create an import cycle: gtw → chatsession → outbound).
	gitStatusDeps := chatsession.GitStatusDeps{
		CollectGit: func(ctx context.Context, cwd string) (*messages.GitStatusSnapshot, error) {
			return gtw.CollectReadiness(ctx, cwd, gtw.ExecGitRunner{})
		},
		LookupPR: func(cwd string) *messages.PR {
			// Per-read update attempt: every stamp's PR query
			// pessimistically nudges the cache. MaybeRefresh is
			// sync, no I/O, conditional: it only spawns a
			// goroutine when the 60s TTL has elapsed AND no
			// refresh is currently in flight. The common case
			// (cache fresh, no recent refresh) is one mutex
			// acquire + one time.Now() compare + one unlock.
			// PR() returns the last-known value either way —
			// a fresh refresh is visible on the NEXT read,
			// not this one. /gtw {pr, close} bypass the lazy
			// trigger by writing directly via
			// deps.PRCache.WritePR when they already know the
			// answer (the new PR number, or "branch deleted,
			// clear").
			if prCache := prCacheReg.GetOrCreate(cwd); prCache != nil {
				prCache.MaybeRefresh(cwd, prResolver)
				return prCache.PR()
			}
			return nil
		},
	}

	// Per-channel mgr construction happens in buildStack
	// (Phase 3). The shared singletons below (reactionRouter,
	// commander, shellDispatcher, inbound.Router) do not hold a
	// reference to any single mgr.

	// Phase 2.3: command/* packages self-register via init()
	// — see internal/command/runtime.go. The orchestrator just
	// calls SetDeps once with the manager + primary + gtw
	// extension deps, then fetches the populated registry.

	// Reaction router (services). gtw no longer registers a
	// reaction handler here — the §5.3.3 worktree-fail retry
	// card was retired in v1.5. The router stays around because
	// other packages (channels) may register handlers of their
	// own. Empty router → all reactions fall through, which is
	// the v1.5 correct behaviour for gtw.
	router := commandServices.NewReactionRouter()

	// gtw's Manager is created inside its own builder (see
	// internal/command/gtw) and stays there: the runtime hands gtw
	// its HandlerDeps through the `command.Deps.GTWExt` payload,
	// not a Manager. The /gtw slash-command path uses the Manager
	// for per-chat run-lock serialisation; v1.5 stripped the rest
	// of the surface (no draft registry, no reaction handler).

	// Slash command registry + commander. After SetDeps
	// every command/* package's init() has produced a factory;
	// Default() returns the populated registry.
	//
	// command/* factories do not take a *chatsession.Manager.
	// ChatSession references are supplied passively: slash
	// commands receive cs from the dispatcher parameter.
	// The tracker is the side channel that reports what the daemon
	// said about the messages a program sent. It is created before
	// the channels start: every channel's outbound path taps into
	// it, and the personal agent reads from it.
	tracker := observe.NewTracker()
	op := newOperator(tracker, chs, logger)

	// The personal agent is built here — before the channels start —
	// so the /me command can reach it. It only speaks once a run
	// starts, which is long after the channels are up.
	personal := buildPersonalAgent(cfg, chs, op, logger)

	// The workflows dir is the directory the daemon reads its
	// workflows from. A command that installs a workflow writes it
	// there, so the daemon finds it without a second configuration.
	workflows, err := WorkflowsDir(cfg)
	if err != nil {
		logger.Warn("run: the workflows dir is not known", "err", err)
	}

	command.SetDeps(command.Deps{
		Primary: cfg.Primary,
		// GTWExt carries gtw's HandlerDeps for the /gtw
		// slash-command path. v1.5 retired gtw's reaction path
		// entirely (see internal/command/gtw/manager.go doc)
		// so there's no reaction router wiring for it here.
		GTWExt: gtwDeps,
		// ChatSender posts into any chat on any channel. It
		// resolves the channel at send time, so handing it over
		// before the channels have started is safe.
		ChatSender: NewChatSender(),
		// Me is the personal agent the /me command drives. A daemon
		// without a channel has none.
		Me: mec.NewController(personal),
		// WorkflowsDir is where a command installs a workflow.
		WorkflowsDir: workflows,
	})
	reg := command.Default()
	commander := command.NewCommander(reg)

	// The merged-worktree reaper: it reclaims the worktree, branch,
	// warm agent sessions and PR cache entry a merged fix leaves
	// behind when nobody runs `/gtw close`. It stops before the
	// teardown below, so the shutdown owns the sessions from that
	// point on — the same contract the idle-CLI reaper has.
	stopMergedWorktreeReaper, _ := startMergedWorktreeReaper(ctx, reg, csFile, asFile, logger)
	defer stopMergedWorktreeReaper()

	// shellDispatcher owns the full shell-dispatch flow:
	// prefix detection, framework ⏳→✅ MessageState emission,
	// async exec, result posting.
	shellDispatcher := shell.NewDispatcher()

	// Build the dispatch chain (shared, used by all channels).
	// v1.3+ multi-channel: each pump's mgr closure is the
	// "current" mgr for that channel; the dispatcher takes
	// mgr per call. The Emitter argument is the per-call
	// fallback used by emitCommandReply for command error paths —
	// the real outbound goes through cs.Emitter() inside
	// cmd.Handle. Pass a no-op Emitter; the error path
	// logs the failure and returns a SlashOutput to the
	// dispatch chain.
	ir := inbound.New(
		newNoOpMgr(), // csMgr: not used at the dispatcher level; the dispatch chain takes mgr per call. See inbound.Dispatch.
		commander,
		shellDispatcher,
		router,
		&noOpEmitter{},
		cfg.Primary,
	)
	// The personal agent owns the messages that answer the run's
	// questions: they never reach the agent.
	if personal != nil {
		ir = ir.WithReplyClaimer(personal)
	}

	// ── Phase 3: buildStack per channel ────────────────────────
	stackOpts := buildStackOpts{
		spawner:               spawner,
		csFile:                csFile,
		asFile:                asFile,
		asPool:                chatsession.NewAgentSessionPool(),
		primaryAgent:          cfg.Primary,
		gitStatusDeps:         gitStatusDeps,
		tracker:               tracker,
		logger:                logger,
		pendingRequestTimeout: time.Duration(cfg.Session.PendingRequestTimeoutMin) * time.Minute,
	}

	// The idle-CLI reaper: it reclaims the agent CLIs the daemon
	// keeps alive but no longer needs (a parked session, an agent
	// the user switched away from). It stops before the teardown
	// below, so the shutdown owns the sessions from that point on.
	reaper := chatsession.NewAgentReaper(stackOpts.asPool, logger)
	reaper.Start()
	defer reaper.Stop()

	// ── Phase 4: start gateway ────────────────────────────────
	// The gateway starts before any channel does and with no pumps
	// attached; each channel is attached as it finishes starting.
	// Readiness therefore depends on local resources only — config,
	// stores, agent registry — and no IM network round trip can hold
	// the daemon hostage.
	gwImpl := gateway.New(ir)
	// The tracker learns about the messages the personal agent sent
	// from the inbound side; the personal agent learns about the
	// messages a person sent while a run is going.
	observers := []observe.Observer{tracker}
	if personal != nil {
		observers = append(observers, personal)
	}
	gwImpl = gwImpl.WithObserver(observe.Observers(observers...))
	if err := gwImpl.Start(ctx); err != nil {
		return fmt.Errorf("run: start gateway: %w", err)
	}
	defer func() { _ = gwImpl.Stop(context.Background()) }()

	if deps.OnReady != nil {
		deps.OnReady()
	}

	// ── Phase 5: start channels concurrently, then wire them up ──
	// Start is the network-bound part, so it runs in parallel: the
	// whole phase costs ChannelStartBudget once instead of once per
	// broken channel. Wiring stays in a single ordered pass so the
	// per-channel managers, the health provider and the operator's
	// startup output all come out the same way on every run.
	statuses := startChannels(ctx, chs)

	startedChannels := []channel.Channel{}
	startup := ChannelStartup{Total: len(chs)}
	for i, ch := range chs {
		status := statuses[i]
		if status.Status != ChannelStatusConnected {
			logger.Error("channel start failed",
				"name", status.Name, "status", status.Status, "err", status.Error)
			startup.Results = append(startup.Results, status)
			continue
		}
		ch.SetLogger(logger)
		fmt.Fprintf(out, "Channel %s connected\n", ch.Name())

		pump, err := buildStack(ch, stackOpts, registerMgrInAllMgrs)
		if err != nil {
			logger.Error("channel wiring failed", "name", ch.Name(), "err", err)
			startup.Results = append(startup.Results, ChannelStatus{
				Name:   ch.Name(),
				Status: ChannelStatusSkipped,
				Error:  err.Error(),
			})
			continue
		}
		gwImpl.AttachPumps(pump)
		startedChannels = append(startedChannels, ch)
		startup.Results = append(startup.Results, status)

		if deps.RegisterHealth != nil {
			deps.RegisterHealth(ch)
		}
	}
	if countIMChannels(startedChannels) == 0 && len(chs) > 0 {
		logger.Warn("no IM channel started; the daemon is running without any IM channel",
			"configured", len(chs))
	}
	// The personal agent drives the channels that started: a channel
	// that failed to start has no chat to work in.
	op.setChannels(startedChannels)
	if deps.OnChannelsStarted != nil {
		deps.OnChannelsStarted(startup)
	}

	// ── Phase 5.5: the personal agent ───────────────────────────
	// me works in the chat the run started in: it is the user half
	// of the workflow engine. It starts once the channels are up,
	// so the commands it sends have a chat to land in.
	if personal != nil {
		if err := personal.Start(ctx); err != nil {
			logger.Warn("run: the personal agent did not start", "err", err)
		} else {
			logPersonalAgentStart(logger, personal)
		}
	}

	// ── Phase 6: OS wake-from-sleep watcher ────────────────────
	// F-fix-os-sleep-wakeup: detect OS resume-from-sleep and
	// immediately kick every WakeKicker channel's reconnect
	// path. The 30s F-41 prober (and the SDK's 2-min default)
	// are unaware of host suspension; without this watcher the
	// post-wake reconnect waits up to 30s for the next ticker
	// tick (or longer for the network stack to recover). No-op
	// on platforms without a wake detector.
	startWakeWatcher(ctx, startedChannels, logger)

	// The daemon identifies itself here: pid, build and the data
	// directory it owns. Without them the log cannot tell two
	// daemons on one machine apart — the released build and a local
	// `go run` write to the same lines, and the operator has to
	// infer which one is running from the wording.
	//
	// Warn, not Info: the log level defaults to Warn (see
	// internal/logging), so an Info record reaches nightme.log only
	// for the users who opted into verbose logging. These records
	// are one per daemon lifetime and they are the answer to "which
	// daemon is this and why did it stop" — they have to be there
	// without a configuration change.
	logger.Warn("daemon running",
		"channels", len(startedChannels),
		"configured", len(chs),
		"primary", cfg.Primary,
		"pid", os.Getpid(),
		"version", version.String(),
		"data_dir", cfg.Paths.DataDir)

	// Block on signal or context cancellation.
	//
	// The two branches are recorded separately because their origins
	// differ: a signal came from outside the process, while a context
	// cancellation is normally the control socket's "stop" RPC (the
	// daemoncontrol server records that request on its own). Folding
	// them into one line would throw the attribution away.
	select {
	case <-ctx.Done():
		logger.Warn("daemon stopping", "reason", "context cancelled", "err", ctx.Err())
	case sig, ok := <-sigCh:
		switch {
		case !ok:
			logger.Warn("daemon stopping", "reason", "signal channel closed")
		case sig == nil:
			logger.Warn("daemon stopping", "reason", "nil signal received")
		default:
			fmt.Fprintf(out, "[nightme] received %s\n", sig)
			logger.Warn("daemon stopping", "reason", "signal", "signal", sig.String())
		}
	}

	shutdownStart := time.Now()

	// The personal agent stops before the channels do: a run that is
	// still going needs its chat to settle on.
	stopPersonalAgent(personal, logger)

	// The reaper stops before the teardown: it closes agent CLIs,
	// and the teardown owns the same sessions. Stop() waits for the
	// scan loop but not for a batch that already blew its budget —
	// those closes are idempotent, so a late one is harmless.
	// Stop() is idempotent, so the deferred call above covers the
	// early-return paths.
	reaper.Stop()

	// Same contract for the merged-worktree reaper: it evicts agent
	// sessions, which the teardown below owns from here on.
	stopMergedWorktreeReaper()

	shutdownErr := ShutdownRunMulti(out, startedChannels, csFile, asFile, prCacheReg, logger, cancelProcs)

	// The shutdown is only complete once every channel stopped, every
	// agent child is gone and the state is persisted. The record says
	// so — a daemon that was killed outright never reaches this line,
	// and the last line in the log is then the clue. Warn, for the
	// same reason as the records above.
	duration := time.Since(shutdownStart)
	if shutdownErr != nil {
		logger.Error("daemon stopped", "duration", duration.String(), "err", shutdownErr)
	} else {
		logger.Warn("daemon stopped", "duration", duration.String())
	}

	return shutdownErr
}

// Ensure unused imports stay declared (some are referenced in
// ─────────────────────────────────────────────────────────────────
// v1.3+ multi-channel plumbing
// ─────────────────────────────────────────────────────────────────
//
// allMgrs lists every per-channel chatsession.Manager owned by
// the daemon. Each channel adapter gets its own Manager at
// startup; chatIDs are channel-namespaced so a chat lookup
// naturally resolves to exactly one Manager.
//
// Concurrency: populated during the 3rd wire phase
// (buildStack, single-threaded) and read by:
//   - findChatSession (event-driven, called by the ChatSender)
//   - ShutdownRunMulti (daemon teardown)
//
// We use a sync.RWMutex so reads (lookup) don't block each other.
var (
	allMgrsMu sync.RWMutex
	allMgrs   []*chatsession.Manager
)

// findChatSession returns the ChatSession that owns chatID.
//
// The lookup is in-memory only (mgr.Get): it covers the chats
// hydrated by an inbound message in this daemon's lifetime. A chat
// that never sent a message has no session and is reported as
// unknown.
//
// We walk every per-channel mgr. The first one that returns the
// chat wins. chatID namespacing across channels (feishu oc_* vs
// telegram numeric IDs) is what makes this unambiguous in practice
// — a feishu chatID never collides with a telegram chatID, so the
// iteration always finds exactly one mgr.
//
// The ChatSender (chat_sender.go) is the only production caller.
func findChatSession(chatID string) *chatsession.ChatSession {
	allMgrsMu.RLock()
	mgrs := append([]*chatsession.Manager(nil), allMgrs...)
	allMgrsMu.RUnlock()

	for _, mgr := range mgrs {
		if cs := mgr.Get(chatID); cs != nil {
			return cs
		}
	}
	return nil
}

// allMgrsSnapshot returns a copy of the per-channel manager list.
// A background worker reads it once per scan, so a channel that
// starts later is picked up without restarting the worker.
func allMgrsSnapshot() []*chatsession.Manager {
	allMgrsMu.RLock()
	defer allMgrsMu.RUnlock()
	return append([]*chatsession.Manager(nil), allMgrs...)
}

// startMergedWorktreeReaper starts the gtw merged-worktree worker
// against the factory the command registry built, and returns the
// function that stops it plus whether a worker was started at all.
// The stop function is never nil, so the caller can defer it
// unconditionally; a registry without the gtw factory yields a no-op
// and started == false.
//
// csFile and asFile let the worker attribute a worktree to the chat
// that created it even when the agent session that ran there is
// already gone: the yml records the chat, and the persisted session
// rows are the fallback for the fixes that predate that field.
func startMergedWorktreeReaper(
	ctx context.Context,
	reg *command.Registry,
	csFile *chatstore.Store,
	asFile *registry.AgentSessionFile,
	logger *slog.Logger,
) (func(), bool) {
	factory, ok := reg.FindByName("gtw").(*gtw.Factory)
	if !ok {
		logger.Warn("run: the gtw factory is not registered — the merged-worktree reaper is off")
		return func() {}, false
	}
	deps := gtw.ReaperDeps{
		Mgrs:      allMgrsSnapshot,
		ChatStore: csFile,
		ASFile:    asFile,
	}
	return factory.StartMergedWorktreeReaper(ctx, deps, logger), true
}

// buildStackOpts bundles the per-channel dependencies that
// buildStack needs. spawner / csFile / asFile / primaryAgent
// are shared across channels (per-daemon); the rest are
// per-channel.
type buildStackOpts struct {
	spawner       chatsession.Spawner
	csFile        *chatstore.Store
	asFile        *registry.AgentSessionFile
	asPool        *chatsession.AgentSessionPool // process-wide; shared across Managers
	primaryAgent  string
	gitStatusDeps chatsession.GitStatusDeps
	tracker       *observe.Tracker
	logger        *slog.Logger
	// pendingRequestTimeout is how long a bridge may hold an
	// unanswered request before the chat offers to restart the
	// session.
	pendingRequestTimeout time.Duration
}

// buildStack wires one channel: starts the channel, constructs
// a per-channel chatsession.Manager + messages.Emitter, installs
// the runtime handlers, registers the Manager in runtime.allMgrs,
// and returns a gateway.Pump for the gateway to attach.
//
// registerMgr is called to stash the freshly-built mgr in
// runtime.allMgrs. Passing the callback as a parameter (rather
// than reaching for the package var directly) keeps buildStack
// testable in isolation.
func buildStack(
	ch channel.Channel,
	opts buildStackOpts,
	registerMgr func(*chatsession.Manager),
) (gateway.Pump, error) {
	if ch == nil {
		return gateway.Pump{}, errors.New("runtime: buildStack: nil channel")
	}

	// Per-channel Manager. Declared FIRST so the Emitter's
	// GitStatusLookup closure (created below) can capture mgr
	// by reference — Go doesn't allow forward references in
	// closure bodies even though the variable is in scope.
	mgr := chatsession.NewManager().
		WithSpawner(opts.spawner).
		WithPersistence(opts.csFile, opts.asFile).
		WithAgentSessionPool(opts.asPool).
		WithPrimaryAgent(opts.primaryAgent).
		WithPendingRequestTimeout(opts.pendingRequestTimeout).
		WithGitStatusDeps(opts.gitStatusDeps)

	// Per-channel Emitter: wraps the channel adapter + a
	// per-mgr GitStatusLookup closure. The closure reads from
	// THIS mgr (not allMgrs) so the snapshot reflects the
	// per-channel chat session, not some other channel's.
	em := outbound.New(ch, outbound.Options{
		GitStatusLookup: func(ctx context.Context, chatID string) *messages.GitStatus {
			cs := mgr.Get(chatID)
			if cs == nil {
				return nil
			}
			return cs.GitStatus(ctx)
		},
	})
	// Every send that leaves the daemon through this emitter gets a
	// deadline. The event pump runs inline, so a send that hangs
	// would hold every later event with it — including the question
	// card the agent is blocked on.
	em = newGuardedEmitter(em, opts.logger)
	// The tracker sees what the daemon says about the messages a
	// program sent. The tap forwards the message unchanged first.
	if opts.tracker != nil {
		em = observe.Tap(em, opts.tracker)
	}

	// Bind the per-channel Emitter to this mgr so new
	// ChatSessions inherit it. MUST happen BEFORE
	// WireRuntimeCallbacksAndRestore: that call may trigger
	// onCreate for hydrated chats (v0.x RestoreFromRegistry path),
	// and onCreate sets cs.emitter from m.emitter — which must
	// already be wired.
	mgr.WithEmitter(em)

	// Register the mgr BEFORE WireRuntimeCallbacksAndRestore:
	// the latter calls mgr.WithOnCreate, which fires for both
	// hydrated chats (legacy v0.x RestoreFromRegistry) and
	// new GetOrCreate calls. Registering first means any
	// onCreate can be observed by other goroutines.
	if registerMgr != nil {
		registerMgr(mgr)
	}

	// Install the runtime handlers (EventHandler /
	// MessageStateBus / PromptEndBus). This call must happen
	// BEFORE Start so the channel is in a known state when the
	// first inbound arrives; the per-ChatSession subscriptions
	// are wired via Manager.WithOnCreate, and onCreate fires
	// both for hydrated chats and for new GetOrCreate calls.
	if err := WireRuntimeCallbacksAndRestore(
		mgr, em, opts.logger,
		opts.gitStatusDeps,
		ch,
	); err != nil {
		return gateway.Pump{}, fmt.Errorf("run: wire channel %s: %w", ch.Name(), err)
	}

	return gateway.Pump{Channel: ch, Manager: mgr}, nil
}

// ─────────────────────────────────────────────────────────────────
// Legacy stubs (kept here to avoid breaking unrelated tooling
// before handler.go / dispatcher.go land; replaced in the
// per-channel wiring pass).
// ─────────────────────────────────────────────────────────────────
var (
	_ = io.Discard
)

// registerMgrInAllMgrs stashes m into the package-level allMgrs
// slice. It is passed as the registerMgr callback to
// buildStack so buildStack doesn't reach for the package var
// directly (improves testability).
func registerMgrInAllMgrs(m *chatsession.Manager) {
	allMgrsMu.Lock()
	allMgrs = append(allMgrs, m)
	allMgrsMu.Unlock()
}

// unregisterMgrFromAllMgrs removes m (used by tests to
// clean up after a buildStack). Production never calls this.
func unregisterMgrFromAllMgrs(m *chatsession.Manager) {
	allMgrsMu.Lock()
	defer allMgrsMu.Unlock()
	out := allMgrs[:0]
	for _, x := range allMgrs {
		if x != m {
			out = append(out, x)
		}
	}
	allMgrs = out
}

// noOpMgr satisfies the csMgr argument of inbound.New without
// exposing any single per-channel Manager. v1.3+ multi-channel:
// the dispatcher takes mgr per call via the per-pump pump
// closure; the constructor-level csMgr field is only used for
// legacy tryMessageDispatch paths and the inbound.Router's
// own emitCommandReply path (which itself routes through cs.Emitter).
// Since the production code path always passes a real mgr via
// Dispatch(ctx, mgr, msg), this stub is never actually invoked
// against real data — it's only there to satisfy the inbound.New
// signature.
func newNoOpMgr() *chatsession.Manager {
	// Build a real (uninitialized) chatsession.Manager. It's
	// only used for inbound.New's signature; the per-call dispatch
	// path supplies the real mgr. We don't wire persistence,
	// spawner, or emitter — the stub's methods are never invoked
	// in production (per-call dispatch replaces them).
	return chatsession.NewManager()
}

// noOpEmitter satisfies messages.Emitter for the
// dispatch-chain fallback path. The real outbound goes through
// cs.Emitter() inside cmd.Handle; this stub only matters if
// the dispatcher wants to send a reply without a per-channel
// cs, which doesn't happen in v1.3+ (every Dispatch has a real
// cs from GetOrCreate).
type noOpEmitter struct{}

func (noOpEmitter) Send(_ context.Context, _ messages.OutboundMessage) (string, error) {
	return "", nil
}
func (noOpEmitter) Patch(_ context.Context, _ messages.OutboundMessage) error { return nil }
