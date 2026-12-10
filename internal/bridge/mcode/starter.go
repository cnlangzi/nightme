// starter.go — the spawn recipe for the mcode ACP bridge.
//
// Model choice:
//
//   - Long-lived chat sessions spawn `mcode acp` under a PTY and
//     drive the standard ACP JSON-RPC 2.0 wire (initialize →
//     session/new → session/prompt → ... → session/cancel). One
//     mcode process per chat session; many turns over its lifetime.
//
//   - One-shot invocations (/gtw commit, /gtw pr) run over the same
//     ACP transport. The prompt travels over the protocol pipe, so it
//     is not bounded by the platform's argv limit.
//
// The two paths share the same Starter; only RunOnce differs from
// Start: it opens a fresh session and closes it again when the turn
// ends.
//
// No per-bridge UpdateHandler is installed: MiniMax Code's wire is
// ACP-spec conformant, and the vendor-private mcode/* methods it
// advertises are never sent by the generic bridge. One MethodHandler
// is installed — the one that answers MiniMax Code's questionnaires
// over elicitation/create. See docs/bridge/mcode.md for the
// differences between MiniMax Code's ACP surface and the generic one.
package mcode

import (
	"context"
	"errors"
	"fmt"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/acp"
)

// Starter is the mcode spawn recipe. Held in agent.Builtins as a
// singleton per agent name.
//
// Mode is ModeACP: the chat-session runtime needs to know the
// bridge speaks Agent Client Protocol so it can apply the right
// per-mode behavior (timeout settings, event queue routing,
// /stop propagation).
type Starter struct {
	name           string
	command        string
	defaultCommand string
	args           []string
}

// NewStarter constructs the mcode spawn recipe. Entry point used at
// registration time (cmd/nightme/agents.go calls it from init()).
//
// args are the protocol flags. The bridge passes them as-is to the
// mcode binary; the canonical value is DefaultACPArgs (`acp`).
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
//
// Env is empty: the bridge injects no environment entries. Model,
// provider and credentials flow from the user's own MiniMax Code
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
// snapshot Builtins state before mutations from
// agentregistry.Build.
func (s *Starter) Command() string { return s.command }

// Start spawns `mcode acp` under a PTY (via the generic acp bridge),
// runs the initialize + session/new handshake, and returns a live
// *agent.Agent.
//
// The runtime state (transport / rpc / events / driver) lives inside
// the generic acp bridge. This package adds three behaviours on top:
// the full-access permission injection, the notification-shaped
// session/cancel and the questionnaire channel.
//
// cfg.Workspace is the child's cwd and is required: nightme's CWD is
// the project, and a child spawned without one would run in
// whatever directory the daemon happened to be in.
//
// cfg.SessionID, when non-empty, is forwarded to the generic ACP
// bridge, which reopens that session via session/resume or
// session/load.
func (s *Starter) Start(ctx context.Context, cfg agent.StartConfig) (*agent.Agent, error) {
	if cfg.Workspace == "" {
		return nil, errors.New("mcode: workspace is required")
	}
	a, err := s.acpStarter(cfg.PermissionMode).Start(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("agent %s: spawn: %w", s.Info().Name, err)
	}
	return s.attachMethodHandler(a)
}

// attachMethodHandler installs the handler that answers MiniMax
// Code's questionnaires (elicitation/create). Tolerates a missing
// DriverHandle so the bridge returns the live *Agent either way —
// the questionnaires then fall back to the permission channel, which
// is what the agent did before the capability was announced.
func (s *Starter) attachMethodHandler(a *agent.Agent) (*agent.Agent, error) {
	drv, ok := a.Driver().(*acp.DriverHandle)
	if !ok {
		cLog("Start: driver type assert failed; questionnaires disabled",
			"type", fmt.Sprintf("%T", a.Driver()))
		return a, nil
	}
	drv.SetMethodHandler(NewMethodHandler(drv.View()))
	return a, nil
}

// acpStarter builds the generic ACP starter this bridge drives.
//
// The session-id hook puts the session into its permission mode once
// the session is open — the caller's requested mode when there is
// one, the bridge's full-access posture otherwise — and the cancel
// opt-in makes /stop send session/cancel as a notification, the shape
// MiniMax Code registers the method under.
//
// The elicitation opt-in announces that the client answers form-mode
// elicitation requests. MiniMax Code picks the questionnaire channel
// by that capability: with it, a questionnaire arrives as one
// elicitation/create request the chat can answer as a question card;
// without it, every step degrades into a permission request and a
// multi-select step is abandoned.
func (s *Starter) acpStarter(permissionMode string) *acp.Starter {
	return acp.NewStarter(s.name, s.command, s.args, nil, 0, 0,
		acp.WithSessionIDHook(func(d *acp.DriverHandle, _ string) error {
			return injectPermissionMode(d, permissionMode)
		}),
		acp.WithCancelAsNotification(),
		acp.WithElicitation(),
	)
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

// Review implements /review for the mcode bridge: delegate to the
// shared agent.ReviewDispatch (three-tier dispatch, docs/REVIEW.md).
// The acp-driven chat agent reads the precomputed diff and outputs
// the structured review; ocr delegate rules fold in when ocr is on
// $PATH.
func (s *Starter) Review(ctx context.Context, cfg agent.StartConfig, opts ...agent.RunOnceOption) (agent.RunResult, error) {
	return agent.ReviewDispatch(ctx, s, cfg, opts...)
}
