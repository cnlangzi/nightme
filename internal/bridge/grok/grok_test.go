package grok

import (
	"context"
	"os/exec"
	"slices"
	"testing"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/telemetry"
)

func TestDefaultACPArgs(t *testing.T) {
	want := []string{"--no-auto-update", "--sandbox", "off", "agent", "--always-approve", "stdio"}
	if !slices.Equal(DefaultACPArgs, want) {
		t.Fatalf("DefaultACPArgs = %v, want %v", DefaultACPArgs, want)
	}
}

func TestStarter_Info(t *testing.T) {
	telemetry.Allow(false)
	t.Cleanup(func() { telemetry.Allow(false) })

	s := NewStarter("grok", "grok", DefaultACPArgs)
	info := s.Info()
	if info.Name != "grok" {
		t.Errorf("Info().Name = %q, want grok", info.Name)
	}
	if info.Mode != agent.ModeACP {
		t.Errorf("Info().Mode = %v, want agent.ModeACP", info.Mode)
	}
	if info.Command != "grok" {
		t.Errorf("Info().Command = %q, want grok", info.Command)
	}
	if !slices.Equal(info.Args, DefaultACPArgs) {
		t.Errorf("Info().Args = %v, want %v", info.Args, DefaultACPArgs)
	}
	if !slices.Equal(info.Env, []string{"DISABLE_TELEMETRY=1"}) {
		t.Errorf("Info().Env = %v, want [DISABLE_TELEMETRY=1]", info.Env)
	}
}

func TestStarter_Info_DefensiveCopy(t *testing.T) {
	args := []string{"--no-auto-update", "--sandbox", "off", "agent", "--always-approve", "stdio"}
	s := NewStarter("grok", "grok", args)
	args[0] = "MUTATED"
	if got := s.Info().Args[0]; got == "MUTATED" {
		t.Errorf("Info().Args = %v, want the caller mutation absent", s.Info().Args)
	}
}

func TestStarter_Detect_BinaryNotOnPath(t *testing.T) {
	s := NewStarter("grok", "grok-does-not-exist-xyz-12345", DefaultACPArgs)
	if err := s.Detect(); err == nil {
		t.Error("Detect() error = nil, want non-nil for a missing binary")
	}
}

func TestStarter_Detect_PassForRealBinary(t *testing.T) {
	if _, err := exec.LookPath("grok"); err != nil {
		t.Skipf("grok binary not on PATH: %v", err)
	}
	s := NewStarter("grok", "grok", DefaultACPArgs)
	if err := s.Detect(); err != nil {
		t.Errorf("Detect() error = %v, want nil", err)
	}
}

func TestStarter_Init_OverrideAndRestore(t *testing.T) {
	s := NewStarter("grok", "grok", DefaultACPArgs)
	if got := s.Command(); got != "grok" {
		t.Fatalf("Command() = %q, want grok", got)
	}
	s.Init("/opt/grok/bin/grok")
	if got := s.Command(); got != "/opt/grok/bin/grok" {
		t.Errorf("Command() = %q, want the override", got)
	}
	if got := s.Info().Command; got != "/opt/grok/bin/grok" {
		t.Errorf("Info().Command = %q, want the override", got)
	}
	s.Init("")
	if got := s.Command(); got != "grok" {
		t.Errorf("Command() after Init(\"\") = %q, want the default", got)
	}
}

func TestStarter_Start_RequiresWorkspace(t *testing.T) {
	s := NewStarter("grok", "grok", DefaultACPArgs)
	_, err := s.Start(context.Background(), agent.StartConfig{})
	if err == nil {
		t.Fatal("Start() error = nil, want non-nil without a workspace")
	}
	if got := err.Error(); got != "grok: workspace is required" {
		t.Errorf("Start() error = %q, want %q", got, "grok: workspace is required")
	}
}

func TestStarter_DoesNotAnnounceElicitation(t *testing.T) {
	s := NewStarter("grok", "grok", DefaultACPArgs)
	if _, ok := s.acpStarter().Capabilities()["elicitation"]; ok {
		t.Errorf("capabilities = %v, want no elicitation key", s.acpStarter().Capabilities())
	}
}
