package agentsession

import (
	"context"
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
