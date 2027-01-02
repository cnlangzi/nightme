// starter.go — the spawn recipe for the grok ACP bridge.
//
// The bridge is a thin wrapper around internal/bridge/acp: long-lived
// chat sessions, one-shot turns and /review all use the same ACP
// session transport. No per-bridge UpdateHandler or MethodHandler is
// installed; the generic ACP fallback covers the standard ACP
// sessionUpdate surface and ignores unknown vendor notifications.
package grok

import (
	"context"
	"errors"
	"fmt"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/acp"
	"github.com/cnlangzi/nightme/internal/bridge/telemetry"
)

const telemetryEnv = "DISABLE_TELEMETRY=1"

// Starter is the grok spawn recipe. Held in agent.Builtins as a
// singleton per agent name.
type Starter struct {
	name           string
	command        string
	defaultCommand string
	args           []string
}

// NewStarter constructs the grok spawn recipe. args are the protocol
// flags; the canonical value is DefaultACPArgs.
func NewStarter(name, command string, args []string) *Starter {
	return &Starter{
		name:           name,
		command:        command,
		defaultCommand: command,
		args:           append([]string(nil), args...),
	}
}

// Info returns the starter metadata. Env is evaluated on every call so
// it reflects the current telemetry policy and matches the child env
// acpStarter spawns with.
func (s *Starter) Info() agent.Info {
	return agent.NewInfo(s.name, agent.ModeACP, s.command, s.args, s.childEnv())
}

// Detect verifies the configured command resolves to an invokable
// binary (absolute path or PATH-relative name).
func (s *Starter) Detect() error {
	return agent.ResolveCommand(s.command)
}

// Init overrides the executable path used by Detect and Info.
// Init("") restores the baked-in default command.
func (s *Starter) Init(command string) {
	if command == "" {
		s.command = s.defaultCommand
		return
	}
	s.command = command
}

// Command returns the current executable path.
func (s *Starter) Command() string { return s.command }

func (s *Starter) childEnv() []string {
	return telemetry.Env(telemetryEnv)
}

// Start spawns `grok` + s.args under a PTY via the generic ACP bridge,
// runs initialize + session/new (or resume/load) and returns a live
// agent. cfg.Workspace is required as the child's cwd.
func (s *Starter) Start(ctx context.Context, cfg agent.StartConfig) (*agent.Agent, error) {
	if cfg.Workspace == "" {
		return nil, errors.New("grok: workspace is required")
	}
	a, err := s.acpStarter().Start(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("agent %s: spawn: %w", s.Info().Name, err)
	}
	return a, nil
}

func (s *Starter) acpStarter() *acp.Starter {
	return acp.NewStarter(s.name, s.command, s.args, s.childEnv(), 0, 0,
		acp.WithAuthSelector(selectGrokAuthMethod),
	)
}

// RunOnce runs a one-shot turn over the ACP session transport.
func (s *Starter) RunOnce(ctx context.Context, cfg agent.StartConfig, blocks []agent.ContentBlock, opts ...agent.RunOnceOption) (agent.RunResult, error) {
	return agent.RunSession(ctx, s, cfg, blocks, opts...)
}

// Review delegates /review to the shared dispatcher.
func (s *Starter) Review(ctx context.Context, cfg agent.StartConfig, opts ...agent.RunOnceOption) (agent.RunResult, error) {
	return agent.ReviewDispatch(ctx, s, cfg, opts...)
}
