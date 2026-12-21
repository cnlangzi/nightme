package agentsession

import (
	"context"
	"errors"
	"testing"

	"github.com/cnlangzi/nightme/internal/registry"
)

// TestFreshPending_RoundTripsThroughEntry verifies the flag travels
// with the AgentSession through the persisted entry — it is the
// only carrier that survives a daemon restart.
func TestFreshPending_RoundTripsThroughEntry(t *testing.T) {
	as := NewAgentSession(newAgentSessionID(), "cs_test", "cc", "/code", nil)
	if as.FreshPending() {
		t.Fatalf("FreshPending = true on a fresh AS")
	}
	as.SetFreshPending(true)
	if !as.FreshPending() {
		t.Fatalf("FreshPending = false after SetFreshPending(true)")
	}
	if !as.Entry().FreshPending {
		t.Fatalf("Entry().FreshPending = false, want true")
	}

	restored := FromAgentSessionEntry(as.Entry())
	if !restored.FreshPending() {
		t.Fatalf("restored FreshPending = false, want true")
	}
}

// TestFreshPending_RestoredFromLegacyEntry verifies an entry written
// before the flag existed hydrates without the intent.
func TestFreshPending_RestoredFromLegacyEntry(t *testing.T) {
	as := FromAgentSessionEntry(&registry.AgentSessionEntry{
		ID:            "as_1",
		ChatSessionID: "cs_1",
		Agent:         "cc",
		Cwd:           "/code",
		SessionID:     "old-session",
	})
	if as.FreshPending() {
		t.Fatalf("FreshPending = true for a legacy entry")
	}
	if as.SessionID() != "old-session" {
		t.Fatalf("SessionID = %q, want old-session", as.SessionID())
	}
}

// TestRespawn_FreshPending_SpawnsWithoutResumeID verifies the flag's
// core promise: the next spawn carries no resume id, so the agent
// starts a brand new session instead of continuing the old one.
func TestRespawn_FreshPending_SpawnsWithoutResumeID(t *testing.T) {
	as := NewAgentSession(newAgentSessionID(), "cs_test", "cc", "/code", nil)
	as.SetSessionID("old-session")
	as.SetFreshPending(true)

	spawner := &fakeRestartSpawner{handle: (&callRecordingAS{fakeAgentSession: newFakeAgentSession(1)}).buildLive()}
	if err := as.Spawn(context.Background(), spawner); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if spawner.calledWithResumeID != "" {
		t.Errorf("spawner got sessionID %q, want empty (fresh)", spawner.calledWithResumeID)
	}
	if got := as.SessionID(); got != "" {
		t.Errorf("SessionID = %q, want empty after a fresh spawn", got)
	}
}

// TestRespawn_FreshPending_ClearedOnSuccess verifies the intent is
// consumed once the fresh session exists — a stale flag would make
// the NEXT respawn drop the session id the new conversation got.
func TestRespawn_FreshPending_ClearedOnSuccess(t *testing.T) {
	as := NewAgentSession(newAgentSessionID(), "cs_test", "cc", "/code", nil)
	as.SetSessionID("old-session")
	as.SetFreshPending(true)

	var persisted *registry.AgentSessionEntry
	as.SetPersist(func(e *registry.AgentSessionEntry) error {
		persisted = e
		return nil
	})

	spawner := &fakeRestartSpawner{handle: (&callRecordingAS{fakeAgentSession: newFakeAgentSession(1)}).buildLive()}
	if err := as.Spawn(context.Background(), spawner); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if as.FreshPending() {
		t.Errorf("FreshPending = true after a successful fresh spawn")
	}
	if persisted == nil {
		t.Fatalf("nothing was persisted")
	}
	if persisted.FreshPending {
		t.Errorf("persisted FreshPending = true, want false")
	}
}

// TestRespawn_FreshPending_KeptOnFailure verifies a failed spawn
// keeps the intent: the next attempt must still start from zero.
func TestRespawn_FreshPending_KeptOnFailure(t *testing.T) {
	as := NewAgentSession(newAgentSessionID(), "cs_test", "cc", "/code", nil)
	as.SetSessionID("old-session")
	as.SetFreshPending(true)

	spawner := &fakeFailingSpawner{err: errors.New("spawn blew up")}
	if err := as.Spawn(context.Background(), spawner); err == nil {
		t.Fatalf("Spawn should have failed")
	}
	if !as.FreshPending() {
		t.Errorf("FreshPending = false after a failed spawn, want true")
	}
}

// TestRestartFromDeath_FreshPending_SpawnsWithoutResumeID verifies
// the crash-recovery path honours the flag too: a CLI that died
// after /new must come back on a fresh session, not on the old one.
func TestRestartFromDeath_FreshPending_SpawnsWithoutResumeID(t *testing.T) {
	as := NewAgentSession(newAgentSessionID(), "cs_test", "cc", "/code", nil)
	as.SetSessionID("old-session")
	as.SetFreshPending(true)

	spawner := &fakeRestartSpawner{handle: (&callRecordingAS{fakeAgentSession: newFakeAgentSession(1)}).buildLive()}
	if err := as.RestartFromDeath(context.Background(), spawner); err != nil {
		t.Fatalf("RestartFromDeath: %v", err)
	}
	if spawner.calledWithResumeID != "" {
		t.Errorf("spawner got sessionID %q, want empty (fresh)", spawner.calledWithResumeID)
	}
	if as.FreshPending() {
		t.Errorf("FreshPending = true after the crash restart")
	}
}
