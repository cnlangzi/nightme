// starter.go — the spawn recipe for the cursor ACP bridge.
//
// Cursor CLI natively supports ACP via `cursor-agent acp`.
// This package wraps the generic acp bridge, similar to opencode.
//
// Two spawn paths:
//
//   - Start (long-lived chat session) → `cursor-agent` +
//     DefaultACPArgs under PTY (parent full-access flags then
//     `acp`). Reuses the generic ACP bridge for protocol handling.
//     No sessionUpdate translator needed (unlike opencode) —
//     Cursor's sessionUpdate events are handled by the generic
//     acp bridge's fallback path.
//
//   - RunOnce (one-shot: /gtw commit, /gtw pr) → runs over the
//     same ACP transport. The prompt travels over the protocol
//     pipe, so it is not bounded by the platform's argv limit.
//
// The two paths share the same Starter; only RunOnce differs from
// Start: it opens a fresh session and closes it again when the
// turn ends.
package cursor

import (
	"context"
	"errors"
	"fmt"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/acp"
)

// Starter is the cursor spawn recipe. Held in agent.Builtins as
// a singleton per agent name.
//
// Mode is ModeACP: the chat-session runtime needs to know the
// bridge speaks Agent Client Protocol so it can apply the
// right per-mode behavior (timeout settings, event queue
// routing, /stop propagation).
type Starter struct {
	name           string
	command        string
	defaultCommand string
	args           []string
}

// NewStarter constructs the cursor spawn recipe. Entry point
// used at registration time (cmd/nightme/agents.go calls it
// from init()).
//
// args are the protocol flags. The bridge passes them as-is to
// the cursor binary; the canonical value is DefaultACPArgs
// (parent full-access flags then `acp` — see cursor.go).
// Flags MUST precede `acp`: the parent CLI owns --force /
// --sandbox / --trust / --approve-mcps.
//
// The defensive copy means later mutation of the caller's slice
// does not affect us.
func NewStarter(name, command string, args []string) *Starter {
	return &Starter{
		name:           name,
		command:        command,
		defaultCommand: command,
		args:           append([]string(nil), args...),
	}
}

// Info returns the fixed metadata for this starter. Observable at
// any time; used by `nightme agents` and any other spec-only
// consumer.
func (s *Starter) Info() agent.Info {
	return agent.NewInfo(s.name, agent.ModeACP, s.command, s.args, nil)
}

// Detect verifies the configured command resolves to an invokable
// binary (absolute path or PATH-relative name). Called by Spawner
// before Start; an error aborts session creation.
func (s *Starter) Detect() error {
	return agent.ResolveCommand(s.command)
}

// Init overrides the executable path used by Detect and
// Info. cfg.Agents path overrides flow through
// agentregistry.Build. The mutation hits the singleton
// held in agent.Builtins; tests that exercise cfg.Agents
// overrides should snapshot and restore via Command().
func (s *Starter) Init(command string) {
	if command == "" {
		s.command = s.defaultCommand
		return
	}
	s.command = command
}

// Command returns the current executable path. Used by tests
// to snapshot Builtins state before mutations from
// agentregistry.Build.
func (s *Starter) Command() string { return s.command }

// Start spawns `cursor-agent` + s.args under a PTY (via the
// generic acp bridge), runs the initialize + session/new
// handshake, and returns a live *agent.Agent.
//
// The runtime state (transport / rpc / events / driver) lives
// inside the generic acp bridge — this package only contributes:
//   - Per-bridge session context fields (AgentName=cursor,
//     Workspace=cfg.Workspace) stamped on every event.
//
// Unlike opencode, cursor does NOT need a sessionUpdate
// translator. Cursor's ACP server emits standard sessionUpdate
// events that the generic acp bridge handles via its fallback
// path (text/tool events). If future Cursor CLI versions emit
// custom sessionUpdate variants, a translator can be added
// here.
//
// cfg.SessionID, when non-empty, is forwarded to the generic ACP
// bridge. cursor-agent advertises loadSession and not
// sessionCapabilities.resume, so the handshake reopens that id
// with session/load. The id is the sessionId from session/new.
// session/load succeeds after a session/prompt has written
// ~/.cursor/acp-sessions/<id>/store.db. A load failure returns
// agent.ErrResumeUnhealthy; the chat layer handles resume rejection.
func (s *Starter) Start(ctx context.Context, cfg agent.StartConfig) (*agent.Agent, error) {
	if cfg.Workspace == "" {
		return nil, errors.New("cursor: workspace is required")
	}
	// ensureStubStoreDB bridges cursor-agent's session/new→store.db
	// timing gap: cursor's session/load fails -32602 until the first
	// session/prompt writes store.db, so the runtime can't safely
	// persist the freshly-assigned id. We pre-write a minimal stub
	// SQLite db so session/load succeeds immediately. See stub.go.
	a, err := s.acpStarter().Start(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("agent %s: spawn: %w", s.Info().Name, err)
	}
	return s.attachMethodHandler(a)
}

// acpStarter builds the generic ACP starter this bridge drives.
func (s *Starter) acpStarter() *acp.Starter {
	return acp.NewStarter(s.name, s.command, s.args, nil, 0, 0,
		acp.WithSessionIDHook(ensureStubStoreDB))
}

// attachMethodHandler installs the Cursor-specific extension method
// handler (cursor/update_todos, cursor/create_plan, cursor/task,
// cursor/ask_question, cursor/generate_image). Tolerates a missing
// DriverHandle so the bridge returns the live *Agent either way —
// extension events just fall through to the generic acp bridge in
// that case (rare; only happens with future refactors that swap
// the driver type).
func (s *Starter) attachMethodHandler(a *agent.Agent) (*agent.Agent, error) {
	drv, ok := a.Driver().(*acp.DriverHandle)
	if !ok {
		cLog("Start: driver type assert failed; cursor extensions disabled",
			"type", fmt.Sprintf("%T", a.Driver()))
		return a, nil
	}
	drv.SetMethodHandler(NewMethodHandler(drv.View()))
	return a, nil
}

// RunOnce is the one-shot counterpart to Start. The turn runs over
// the session transport — Start → SendBlocks → drain → Close — so
// the prompt travels over the ACP pipe instead of argv. A prompt
// larger than the platform's argv limit (131072 bytes per string on
// Linux, 32767 characters per command line on Windows) therefore
// still reaches the agent.
//
// The turn always opens a fresh session, so it never splices itself
// into the caller's conversation.
func (s *Starter) RunOnce(ctx context.Context, cfg agent.StartConfig, blocks []agent.ContentBlock, opts ...agent.RunOnceOption) (agent.RunResult, error) {
	return agent.RunSession(ctx, s, cfg, blocks, opts...)
}

// Review implements /review for the cursor bridge via the shared
// agent.ReviewDispatch. cursor-agent reads the precomputed diff
// and outputs the structured review; ocr delegate rules fold in
// when ocr is on $PATH.
//
// If the user wants cursor-agent's built-in Bugbot skill
// (`/review-bugbot`), they send that slash command directly in
// chat — NightMe forwards it transparently to the selected agent.
func (s *Starter) Review(ctx context.Context, cfg agent.StartConfig, opts ...agent.RunOnceOption) (agent.RunResult, error) {
	return agent.ReviewDispatch(ctx, s, cfg, opts...)
}
