// Package kiro — Starter tests.
//
// Unit-level tests for the Starter. The real-binary probes live in
// kiro_real_unix_test.go (build-tagged, opt-in).
package kiro

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/cnlangzi/nightme/internal/agent"
)

// TestStarter_Info verifies the Starter's Info() exposes the correct
// ModeACP, the binary name and the canonical argv.
func TestStarter_Info(t *testing.T) {
	s := NewStarter("kiro", "kiro-cli", DefaultACPArgs)
	info := s.Info()
	if info.Name != "kiro" {
		t.Errorf("Info().Name = %q, want kiro", info.Name)
	}
	if info.Mode != agent.ModeACP {
		t.Errorf("Info().Mode = %v, want agent.ModeACP", info.Mode)
	}
	if info.Command != "kiro-cli" {
		t.Errorf("Info().Command = %q, want kiro-cli", info.Command)
	}
	want := []string{"acp", "--agent-engine", "v3"}
	if !slices.Equal(info.Args, want) {
		t.Errorf("Info().Args = %v, want %v", info.Args, want)
	}
}

// TestStarter_Info_NoEnv pins that the bridge injects no environment
// entries: the CLI exposes no telemetry knob, and model / provider /
// credentials flow from the user's own kiro configuration.
func TestStarter_Info_NoEnv(t *testing.T) {
	s := NewStarter("kiro", "kiro-cli", DefaultACPArgs)
	if env := s.Info().Env; len(env) != 0 {
		t.Errorf("Info().Env = %v, want empty", env)
	}
}

// TestStarter_Info_DefensiveCopy verifies mutating the caller's args
// slice after NewStarter does not affect the Starter.
func TestStarter_Info_DefensiveCopy(t *testing.T) {
	args := []string{"acp", "--agent-engine", "v3"}
	s := NewStarter("kiro", "kiro-cli", args)
	args[0] = "MUTATED"
	if got := s.Info().Args[0]; got != "acp" {
		t.Errorf("Info().Args[0] = %q, want acp (defensive copy failed)", got)
	}
}

// TestDefaultACPArgs_PinsV3Engine: the engine flag is pinned. Without
// it kiro picks the engine itself, and the v2 engine's wire is not
// ACP. The v2-only flags are mutually exclusive with v3, so the argv
// must not carry any of them.
func TestDefaultACPArgs_PinsV3Engine(t *testing.T) {
	if !slices.Contains(DefaultACPArgs, "--agent-engine") {
		t.Fatalf("DefaultACPArgs = %v, want the engine flag", DefaultACPArgs)
	}
	i := slices.Index(DefaultACPArgs, "--agent-engine")
	if i+1 >= len(DefaultACPArgs) || DefaultACPArgs[i+1] != "v3" {
		t.Errorf("DefaultACPArgs = %v, want --agent-engine v3", DefaultACPArgs)
	}
	for _, v2Only := range []string{"--trust-all-tools", "--trust-tools", "--agent", "--model", "--effort"} {
		if slices.Contains(DefaultACPArgs, v2Only) {
			t.Errorf("DefaultACPArgs = %v, want no %s (mutually exclusive with v3)", DefaultACPArgs, v2Only)
		}
	}
}

// TestStarter_Detect_BinaryNotOnPath verifies Detect returns an
// error for a non-existent binary, so the runtime can surface a
// "kiro-cli not installed" message.
func TestStarter_Detect_BinaryNotOnPath(t *testing.T) {
	s := NewStarter("kiro", "kiro-cli-does-not-exist-xyz-12345", nil)
	if err := s.Detect(); err == nil {
		t.Errorf("Detect() error = nil, want non-nil for missing binary")
	}
}

// TestStarter_Detect_PassForRealBinary is skipped unless the real
// `kiro-cli` binary is on PATH.
func TestStarter_Detect_PassForRealBinary(t *testing.T) {
	if _, err := exec.LookPath("kiro-cli"); err != nil {
		t.Skipf("kiro-cli binary not on PATH: %v", err)
	}
	s := NewStarter("kiro", "kiro-cli", DefaultACPArgs)
	if err := s.Detect(); err != nil {
		t.Errorf("Detect() error = %v, want nil", err)
	}
}

// TestStarter_Init_OverrideAndRestore pins the cfg.Agents path
// override: Init swaps the executable, Init("") puts the default
// back.
func TestStarter_Init_OverrideAndRestore(t *testing.T) {
	s := NewStarter("kiro", "kiro-cli", DefaultACPArgs)
	if got := s.Command(); got != "kiro-cli" {
		t.Fatalf("Command() = %q, want kiro-cli", got)
	}
	s.Init("/opt/kiro/bin/kiro-cli")
	if got := s.Command(); got != "/opt/kiro/bin/kiro-cli" {
		t.Errorf("Command() = %q, want the override", got)
	}
	if got := s.Info().Command; got != "/opt/kiro/bin/kiro-cli" {
		t.Errorf("Info().Command = %q, want the override", got)
	}
	s.Init("")
	if got := s.Command(); got != "kiro-cli" {
		t.Errorf("Command() after Init(\"\") = %q, want the default", got)
	}
}

// TestStarter_Start_RequiresWorkspace pins that a workspace-less
// start fails before anything is spawned.
func TestStarter_Start_RequiresWorkspace(t *testing.T) {
	s := NewStarter("kiro", "kiro-cli", DefaultACPArgs)
	_, err := s.Start(context.Background(), agent.StartConfig{})
	if err == nil {
		t.Fatal("Start() error = nil, want non-nil without a workspace")
	}
	if !strings.Contains(err.Error(), "workspace") {
		t.Errorf("Start() error = %v, want it to name the workspace requirement", err)
	}
}
