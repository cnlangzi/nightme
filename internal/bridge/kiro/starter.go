// starter.go — the spawn recipe for the kiro ACP bridge.
//
// Model choice:
//
//   - Long-lived chat sessions spawn `kiro-cli acp --agent-engine v3`
//     under a PTY and drive the standard ACP JSON-RPC 2.0 wire
//     (initialize → session/new → session/prompt → ... →
//     session/cancel). One kiro-cli process per chat session; many
//     turns over its lifetime.
//
//   - One-shot invocations (/gtw commit, /gtw pr) run over the same
//     ACP transport. The prompt travels over the protocol pipe, so it
//     is not bounded by the platform's argv limit.
//
// The two paths share the same Starter; only RunOnce differs from
// Start: it opens a fresh session and closes it again when the turn
// ends.
//
// No per-bridge UpdateHandler / MethodHandler is installed: the v3
// engine's wire is ACP-spec conformant, and the vendor-private
// `_kiro/*` notifications it emits carry no id, so the generic acp
// bridge ignores them.
package kiro

import (
	"context"
	"errors"
	"fmt"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/acp"
)

// Starter is the kiro spawn recipe. Held in agent.Builtins as a
// singleton per agent name.
//
// Mode is ModeACP: the chat-session runtime needs to know the bridge
// speaks Agent Client Protocol so it can apply the right per-mode
// behavior (timeout settings, event queue routing, /stop propagation).
type Starter struct {
	name           string
	command        string
	defaultCommand string
	args           []string
}

// NewStarter constructs the kiro spawn recipe. Entry point used at
// registration time (cmd/nightme/agents.go calls it from init()).
//
// args are the protocol flags. The bridge passes them as-is to the
// kiro-cli binary; the canonical value is DefaultACPArgs
// (`acp --agent-engine v3`). The defensive copy means later mutation
// of the caller's slice does not affect us.
func NewStarter(name, command string, args []string) *Starter {
	return &Starter{
		name:           name,
		command:        command,
		defaultCommand: command,
		args:           append([]string(nil), args...),
	}
}

// Info returns the fixed metadata for this starter. Observable at
// any time; used by `nightme agents` and any other spec-only consumer.
//
// Env is empty: the bridge injects no environment entries. The CLI
// exposes no telemetry knob, so there is nothing to switch off, and
// model / provider / credentials flow from the user's own kiro
// configuration.
func (s *Starter) Info() agent.Info {
	return agent.NewInfo(s.name, agent.ModeACP, s.command, s.args, nil)
}

// Detect verifies the configured command resolves to an invokable
// binary (absolute path or PATH-relative name). Called by Spawner
// before Start; an error aborts session creation.
func (s *Starter) Detect() error {
	return agent.ResolveCommand(s.command)
}

// Init overrides the executable path used by Detect and Info.
// cfg.Agents path overrides flow through agentregistry.Build. The
// mutation hits the singleton held in agent.Builtins; tests that
// exercise cfg.Agents overrides should snapshot and restore via
// Command().
func (s *Starter) Init(command string) {
	if command == "" {
		s.command = s.defaultCommand
		return
	}
	s.command = command
}

// Command returns the current executable path. Used by tests to
// snapshot Builtins state before mutations from agentregistry.Build.
func (s *Starter) Command() string { return s.command }

// Start spawns `kiro-cli acp --agent-engine v3` under a PTY (via the
// generic acp bridge), runs the initialize + session/new handshake,
// and returns a live *agent.Agent.
//
// cfg.Workspace is the child's cwd and is required: nightme's CWD is
// the project, and a child spawned without one would run in whatever
// directory the daemon happened to be in.
//
// cfg.SessionID, when non-empty, is forwarded to the generic ACP
// bridge, which reopens that session via session/resume or
// session/load. The v3 engine declares loadSession but no resume, so
// the load path is the one that runs.
func (s *Starter) Start(ctx context.Context, cfg agent.StartConfig) (*agent.Agent, error) {
	if cfg.Workspace == "" {
		return nil, errors.New("kiro: workspace is required")
	}
	a, err := s.acpStarter().Start(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("agent %s: spawn: %w", s.Info().Name, err)
	}
	return a, nil
}

// acpStarter builds the generic ACP starter this bridge drives.
//
// The cancel opt-in makes /stop send session/cancel as a
// notification: the v3 engine answers a request-shaped cancel with
// -32603, which the generic bridge's SIGINT fallback would not
// recognise, so the request shape surfaces as a "stop failed" error
// instead of a cancelled turn.
//
// The session hook installs the DSML filter and the full-access
// posture once the session is open and before the first prompt.
// The filter is first and does no I/O; the autopilot write is one
// round trip. A session that is reopened (session/load) gets a
// fresh filter and a fresh autopilot write. A failed write is
// soft: the session stays on the user's own posture, and an
// unattended one-shot turn is auto-allowed by the shared drain.
func (s *Starter) acpStarter() *acp.Starter {
	return acp.NewStarter(s.name, s.command, s.args, nil, 0, 0,
		acp.WithCancelAsNotification(),
		acp.WithSessionIDHook(func(d *acp.DriverHandle, _ string) error {
			d.SetTextFilter(newDSMLFilter().filter)
			return applyFullAccess(d)
		}),
	)
}

// RunOnce is the one-shot counterpart to Start. The turn runs over
// the session transport — Start → SendBlocks → drain → Close — so the
// prompt travels over the ACP pipe instead of argv. A prompt larger
// than the platform's argv limit (131072 bytes per string on Linux,
// 32767 characters per command line on Windows) therefore still
// reaches the agent.
//
// The turn always opens a fresh session, so it never splices itself
// into the caller's conversation.
func (s *Starter) RunOnce(ctx context.Context, cfg agent.StartConfig, blocks []agent.ContentBlock, opts ...agent.RunOnceOption) (agent.RunResult, error) {
	return agent.RunSession(ctx, s, cfg, blocks, opts...)
}

// Review implements /review for the kiro bridge: delegate to the
// shared agent.ReviewDispatch. The acp-driven chat agent reads the
// precomputed diff and outputs the structured review; ocr delegate
// rules fold in when ocr is on $PATH.
func (s *Starter) Review(ctx context.Context, cfg agent.StartConfig, opts ...agent.RunOnceOption) (agent.RunResult, error) {
	return agent.ReviewDispatch(ctx, s, cfg, opts...)
}
