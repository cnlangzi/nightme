package registry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAgentSessionEntry_FreshPendingRoundTrip ensures the flag
// survives JSON marshal / unmarshal. The flag carries the "next
// session must start from zero" intent across a daemon restart —
// it is worthless if it does not round-trip.
func TestAgentSessionEntry_FreshPendingRoundTrip(t *testing.T) {
	entry := AgentSessionEntry{
		ID:            "as_1",
		ChatSessionID: "cs_1",
		Agent:         "claude",
		Cwd:           "/code/A",
		SessionID:     "old-session",
		FreshPending:  true,
	}
	data, err := json.Marshal(entry)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got AgentSessionEntry
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !got.FreshPending {
		t.Errorf("round-trip FreshPending = false, want true")
	}
}

// TestAgentSessionEntry_MissingFreshPendingDefaultsToFalse mirrors
// the forward-compat invariant: agent_sessions.json files written
// before the flag existed lack the key. Go's zero-value semantics
// must give them false (no fresh intent — resume as before).
func TestAgentSessionEntry_MissingFreshPendingDefaultsToFalse(t *testing.T) {
	raw := []byte(`{
		"id": "as_1",
		"chatSessionId": "cs_1",
		"agent": "claude",
		"cwd": "/code/A",
		"sessionId": "old-session"
	}`)
	var got AgentSessionEntry
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.FreshPending {
		t.Errorf("FreshPending = true, want false for a legacy entry")
	}
	if got.SessionID != "old-session" {
		t.Errorf("SessionID = %q, want old-session", got.SessionID)
	}
}

// TestAgentSessionFile_OmitsFalseFreshPending pins the on-disk
// shape: a cleared flag must not appear in the file, so a
// conversation that is not marked fresh stays byte-identical to
// what earlier daemons wrote.
func TestAgentSessionFile_OmitsFalseFreshPending(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent_sessions.json")

	f, err := OpenAgentSessionFile(path)
	if err != nil {
		t.Fatalf("OpenAgentSessionFile: %v", err)
	}
	if err := f.Upsert(&AgentSessionEntry{
		ID:            "as_1",
		ChatSessionID: "cs_1",
		Agent:         "claude",
		Cwd:           "/code/A",
	}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(raw), "freshPending") {
		t.Errorf("file mentions freshPending although the flag is false:\n%s", raw)
	}

	// A set flag must reach the file.
	if err := f.Upsert(&AgentSessionEntry{
		ID:            "as_1",
		ChatSessionID: "cs_1",
		Agent:         "claude",
		Cwd:           "/code/A",
		FreshPending:  true,
	}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(raw), `"freshPending": true`) {
		t.Errorf("file does not carry freshPending=true:\n%s", raw)
	}

	// A legacy file (no freshPending key) must load as false.
	legacy := filepath.Join(dir, "legacy.json")
	if err := os.WriteFile(legacy, []byte(`{"version":4,"agentSessions":{"as_1":{"id":"as_1","chatSessionId":"cs_1","agent":"claude","cwd":"/code/A","sessionId":"old"}}}`), 0o600); err != nil {
		t.Fatalf("write legacy: %v", err)
	}
	lf, err := OpenAgentSessionFile(legacy)
	if err != nil {
		t.Fatalf("OpenAgentSessionFile(legacy): %v", err)
	}
	e, ok := lf.Get("as_1")
	if !ok {
		t.Fatalf("legacy entry missing")
	}
	if e.FreshPending {
		t.Errorf("legacy FreshPending = true, want false")
	}
}

// TestAgentSessionFile_Update verifies the atomic read-modify-write:
// the change lands on the stored entry, the file is rewritten, and an
// unknown id is reported instead of silently doing nothing.
func TestAgentSessionFile_Update(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent_sessions.json")

	f, err := OpenAgentSessionFile(path)
	if err != nil {
		t.Fatalf("OpenAgentSessionFile: %v", err)
	}
	if err := f.Upsert(&AgentSessionEntry{
		ID:            "as_1",
		ChatSessionID: "cs_1",
		Agent:         "claude",
		Cwd:           "/code/A",
		SessionID:     "old-session",
	}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	if err := f.Update("as_1", func(e *AgentSessionEntry) {
		e.SessionID = ""
		e.FreshPending = true
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	e, ok := f.Get("as_1")
	if !ok {
		t.Fatalf("entry missing after Update")
	}
	if e.SessionID != "" {
		t.Errorf("SessionID = %q, want empty", e.SessionID)
	}
	if !e.FreshPending {
		t.Errorf("FreshPending = false, want true")
	}
	// The change must have reached the disk.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(raw), `"freshPending": true`) {
		t.Errorf("file does not carry freshPending=true:\n%s", raw)
	}

	if err := f.Update("as_missing", func(*AgentSessionEntry) {}); err == nil {
		t.Errorf("Update of an unknown id should fail")
	}
}
