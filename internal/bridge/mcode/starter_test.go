// Package mcode — Starter tests.
//
// Unit-level tests for the Starter. The real-binary probes live in
// mcode_real_unix_test.go (build-tagged, opt-in).
package mcode

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/cnlangzi/nightme/internal/agent"
)

// TestStarter_Info verifies the Starter's Info() exposes the
// correct ModeACP + the canonical "acp" arg.
func TestStarter_Info(t *testing.T) {
	s := NewStarter("mcode", "mcode", DefaultACPArgs)
	info := s.Info()
	if info.Name != "mcode" {
		t.Errorf("Info().Name = %q, want mcode", info.Name)
	}
	if info.Mode != agent.ModeACP {
		t.Errorf("Info().Mode = %v, want agent.ModeACP", info.Mode)
	}
	if info.Command != "mcode" {
		t.Errorf("Info().Command = %q, want mcode", info.Command)
	}
	if len(info.Args) != 1 || info.Args[0] != "acp" {
		t.Errorf("Info().Args = %v, want [acp]", info.Args)
	}
}

// TestStarter_Info_NoEnv pins that the bridge injects no
// environment entries: model, provider and credentials flow from
// the user's own MiniMax Code configuration.
func TestStarter_Info_NoEnv(t *testing.T) {
	s := NewStarter("mcode", "mcode", DefaultACPArgs)
	if env := s.Info().Env; len(env) != 0 {
		t.Errorf("Info().Env = %v, want empty", env)
	}
}

// TestStarter_Info_DefensiveCopy verifies mutating the caller's
// args slice after NewStarter does not affect the Starter
// (defensive copy invariant shared with all bridges).
func TestStarter_Info_DefensiveCopy(t *testing.T) {
	args := []string{"acp"}
	s := NewStarter("mcode", "mcode", args)
	args[0] = "MUTATED"
	info := s.Info()
	if info.Args[0] != "acp" {
		t.Errorf("Info().Args[0] = %q, want acp (defensive copy failed)", info.Args[0])
	}
}

// TestStarter_Detect_BinaryNotOnPath verifies Detect returns an
// error for a non-existent binary, so the runtime can surface an
// "mcode not installed" message.
func TestStarter_Detect_BinaryNotOnPath(t *testing.T) {
	s := NewStarter("mcode", "mcode-does-not-exist-xyz-12345", nil)
	if err := s.Detect(); err == nil {
		t.Errorf("Detect() error = nil, want non-nil for missing binary")
	}
}

// TestStarter_Detect_PassForRealBinary is skipped unless the real
// `mcode` binary is on PATH.
func TestStarter_Detect_PassForRealBinary(t *testing.T) {
	if _, err := exec.LookPath("mcode"); err != nil {
		t.Skipf("mcode binary not on PATH: %v", err)
	}
	s := NewStarter("mcode", "mcode", DefaultACPArgs)
	if err := s.Detect(); err != nil {
		t.Errorf("Detect() error = %v, want nil", err)
	}
}

// TestStarter_Init_OverrideAndRestore pins the cfg.Agents path
// override: Init swaps the executable, Init("") puts the default
// back.
func TestStarter_Init_OverrideAndRestore(t *testing.T) {
	s := NewStarter("mcode", "mcode", DefaultACPArgs)
	if got := s.Command(); got != "mcode" {
		t.Fatalf("Command() = %q, want mcode", got)
	}
	s.Init("/opt/mcode/bin/mcode")
	if got := s.Command(); got != "/opt/mcode/bin/mcode" {
		t.Errorf("Command() = %q, want the override", got)
	}
	if got := s.Info().Command; got != "/opt/mcode/bin/mcode" {
		t.Errorf("Info().Command = %q, want the override", got)
	}
	s.Init("")
	if got := s.Command(); got != "mcode" {
		t.Errorf("Command() after Init(\"\") = %q, want the default", got)
	}
}

// TestStarter_Start_RequiresWorkspace pins that a workspace-less
// start fails before anything is spawned — MiniMax Code's session/new
// rejects an empty cwd, and the bridge would only learn that after
// the process is already running.
func TestStarter_Start_RequiresWorkspace(t *testing.T) {
	s := NewStarter("mcode", "mcode", DefaultACPArgs)
	_, err := s.Start(context.Background(), agent.StartConfig{})
	if err == nil {
		t.Fatal("Start() error = nil, want non-nil without a workspace")
	}
	if !strings.Contains(err.Error(), "workspace") {
		t.Errorf("Start() error = %v, want it to name the workspace requirement", err)
	}
}

// TestStarter_AnnouncesElicitation pins that the handshake announces
// the elicitation form capability: MiniMax Code picks the
// questionnaire channel by that capability, and only a client that
// announces it gets the questionnaires as elicitation/create
// requests.
func TestStarter_AnnouncesElicitation(t *testing.T) {
	s := NewStarter("mcode", "mcode", DefaultACPArgs)
	caps := s.acpStarter("").Capabilities()
	elicitation, ok := caps["elicitation"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities[elicitation] = %v, want an object", caps["elicitation"])
	}
	if _, ok := elicitation["form"]; !ok {
		t.Errorf("capabilities[elicitation] = %v, want a form key", elicitation)
	}
}
