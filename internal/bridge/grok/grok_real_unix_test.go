//go:build !windows

// The opt-in probe against the real Grok CLI.
//
// The tests run only when NIGHTME_REAL_GROK=1 because they spawn the
// user's CLI. Logging in is a user-side prerequisite (`grok login` or
// XAI_API_KEY in the environment); a logged-out CLI is skipped rather
// than failed.

package grok

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/cnlangzi/nightme/internal/agent"
)

func requireRealGrok(t *testing.T) {
	t.Helper()
	if os.Getenv("NIGHTME_REAL_GROK") == "" {
		t.Skip("NIGHTME_REAL_GROK not set; skipping the real-CLI probe")
	}
	if _, err := exec.LookPath("grok"); err != nil {
		t.Skipf("grok not on PATH: %v", err)
	}
}

func isRealGrokAuthFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "authentication required") ||
		strings.Contains(msg, "no non-interactive auth method") ||
		strings.Contains(msg, "grok login")
}

func TestGrok_RealCLI_StartPromptAndPing(t *testing.T) {
	requireRealGrok(t)

	s := NewStarter("grok", "grok", DefaultACPArgs)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	ag, err := s.Start(ctx, agent.StartConfig{Workspace: t.TempDir()})
	if err != nil {
		if isRealGrokAuthFailure(err) {
			t.Skipf("grok is not logged in (run `grok login` or set XAI_API_KEY): %v", err)
		}
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = ag.Close() })

	if err := ag.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	sendDone := make(chan error, 1)
	go func() {
		sendDone <- ag.SendBlocks(ctx, []agent.ContentBlock{
			{Type: agent.ContentText, Text: "Reply with exactly: PONG"},
		})
	}()

	var reply strings.Builder
	var doneSeen bool
	var turnErr error
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) && !doneSeen {
		select {
		case ev, ok := <-ag.Events():
			if !ok {
				t.Fatal("event stream closed before the turn ended")
			}
			switch ev.Kind {
			case agent.EventAgentText:
				reply.WriteString(ev.Text)
			case agent.EventAgentDone:
				doneSeen = true
			case agent.EventAgentError:
				turnErr = ev.Err
				doneSeen = true
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !doneSeen {
		t.Fatal("turn did not end before the deadline")
	}
	if turnErr != nil {
		if isRealGrokAuthFailure(turnErr) {
			t.Skipf("grok is not logged in: %v", turnErr)
		}
		t.Fatalf("turn error: %v", turnErr)
	}
	if strings.TrimSpace(reply.String()) == "" {
		t.Error("the turn produced no reply text")
	}
	select {
	case err := <-sendDone:
		if err != nil {
			t.Errorf("SendBlocks: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("SendBlocks did not return after the turn ended")
	}
}
