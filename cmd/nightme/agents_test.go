package main

import (
	"slices"
	"testing"

	"github.com/cnlangzi/nightme/internal/agent"
)

func TestBuiltinsRegistrationOrder(t *testing.T) {
	want := []string{
		"claude", "codex", "dsh", "opencode", "cursor",
		"pi", "copilot", "omp", "mcode", "kiro", "grok",
	}
	var got []string
	for _, s := range agent.Builtins.List() {
		got = append(got, s.Info().Name)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Builtins.List() order = %v, want %v", got, want)
	}
	if len(got) == 0 || got[len(got)-1] != "grok" {
		t.Fatalf("last builtin = %v, want grok", got)
	}
}
