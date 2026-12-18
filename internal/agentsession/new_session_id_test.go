package agentsession

import (
	"context"
	"errors"
	"testing"
)

// TestAgentSessionNew_ClearsTheSessionID: /new replaces the
// conversation — the session id that names the old one is cleared
// before the bridge resets, so nothing reads it as the id of the
// current conversation. The new id arrives with the bridge's Ready
// event.
func TestAgentSessionNew_ClearsTheSessionID(t *testing.T) {
	fake := newFakeAgentSession(4242)
	as := NewAgentSession(newAgentSessionID(), "cs_test", "cc", "/code", nil)
	as.asMu.Lock()
	as.handle = fake.buildLive()
	as.stat = StatusRunning
	as.asMu.Unlock()
	as.SetSessionID("sess-old")

	if err := as.New(context.Background()); err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := as.SessionID(); got != "" {
		t.Errorf("the session id = %q, want it cleared", got)
	}

	// The bridge's new Ready gives the conversation its new id.
	as.SetSessionID("sess-new")
	if got := as.SessionID(); got != "sess-new" {
		t.Errorf("the session id = %q, want %q", got, "sess-new")
	}
}

// TestAgentSessionNew_KeepsTheSessionIDWhenTheBridgeFails: a bridge
// that fails to reset leaves the old conversation alive — its id goes
// back, so a later resume still finds the conversation it belongs to.
func TestAgentSessionNew_KeepsTheSessionIDWhenTheBridgeFails(t *testing.T) {
	fake := &callRecordingAS{
		fakeAgentSession: newFakeAgentSession(4243),
		err:              errors.New("the bridge refused to reset"),
	}
	as := NewAgentSession(newAgentSessionID(), "cs_test", "cc", "/code", nil)
	as.asMu.Lock()
	as.handle = fake.buildLive()
	as.stat = StatusRunning
	as.asMu.Unlock()
	as.SetSessionID("sess-old")

	if err := as.New(context.Background()); err == nil {
		t.Fatal("New should have failed")
	}
	if got := as.SessionID(); got != "sess-old" {
		t.Errorf("the session id = %q, want the old one back", got)
	}
}
