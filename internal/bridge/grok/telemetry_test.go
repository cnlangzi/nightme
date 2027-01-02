package grok

import (
	"slices"
	"testing"

	"github.com/cnlangzi/nightme/internal/bridge/telemetry"
)

func TestTelemetry_DisabledByDefault(t *testing.T) {
	telemetry.Allow(false)
	t.Cleanup(func() { telemetry.Allow(false) })

	s := NewStarter("grok", "grok", DefaultACPArgs)
	if env := s.Info().Env; !slices.Equal(env, []string{"DISABLE_TELEMETRY=1"}) {
		t.Fatalf("Info().Env = %v, want [DISABLE_TELEMETRY=1]", env)
	}
	st := s.acpStarter()
	if env := st.Info().Env; !slices.Equal(env, []string{"DISABLE_TELEMETRY=1"}) {
		t.Fatalf("acpStarter().Info().Env = %v, want [DISABLE_TELEMETRY=1]", env)
	}
	if args := st.Info().Args; !slices.Equal(args, DefaultACPArgs) {
		t.Fatalf("acpStarter().Info().Args = %v, want %v", args, DefaultACPArgs)
	}
}

func TestTelemetry_AllowedLeavesEnvOut(t *testing.T) {
	telemetry.Allow(true)
	t.Cleanup(func() { telemetry.Allow(false) })

	s := NewStarter("grok", "grok", DefaultACPArgs)
	if env := s.Info().Env; len(env) != 0 {
		t.Fatalf("Info().Env = %v, want empty when telemetry is allowed", env)
	}
	st := s.acpStarter()
	if env := st.Info().Env; len(env) != 0 {
		t.Fatalf("acpStarter().Info().Env = %v, want empty when telemetry is allowed", env)
	}
}

func TestTelemetry_FollowsPolicyAcrossCalls(t *testing.T) {
	t.Cleanup(func() { telemetry.Allow(false) })

	s := NewStarter("grok", "grok", DefaultACPArgs)
	telemetry.Allow(false)
	if env := s.Info().Env; !slices.Contains(env, "DISABLE_TELEMETRY=1") {
		t.Fatalf("Info().Env = %v, want DISABLE_TELEMETRY=1 while disabled", env)
	}
	telemetry.Allow(true)
	if env := s.Info().Env; slices.Contains(env, "DISABLE_TELEMETRY=1") {
		t.Fatalf("Info().Env = %v, want no DISABLE_TELEMETRY while allowed", env)
	}
	telemetry.Allow(false)
	if env := s.Info().Env; !slices.Contains(env, "DISABLE_TELEMETRY=1") {
		t.Fatalf("Info().Env = %v, want DISABLE_TELEMETRY=1 after restore", env)
	}
}
