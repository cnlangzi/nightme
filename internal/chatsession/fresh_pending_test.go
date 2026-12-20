// Tests for the "next session must start fresh" intent that /new
// records on an AgentSession (freshPending).
//
// The intent has to survive a daemon restart: the AgentSession is
// hydrated lazily from agent_sessions.json, so an entry that only
// lives in that file is the normal state right after a restart.
package chatsession

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/cnlangzi/nightme/internal/agentsession/agentstest"
	"github.com/cnlangzi/nightme/internal/chatstore"
	"github.com/cnlangzi/nightme/internal/registry"
)

// newFileOnlyChat returns a ChatSession whose pool is empty but whose
// agent_sessions.json holds one entry for (chat, cwd) — the state a
// daemon restart leaves behind.
func newFileOnlyChat(t *testing.T, chatID, agentName, cwd string) (*ChatSession, *registry.AgentSessionFile, *registry.AgentSessionEntry) {
	t.Helper()
	cs, err := New(chatID, "cc")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := cs.SetSelectedCwd(cwd); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}
	asFile, err := registry.OpenAgentSessionFile(filepath.Join(t.TempDir(), "agent_sessions.json"))
	if err != nil {
		t.Fatalf("OpenAgentSessionFile: %v", err)
	}
	cs.WithPersistence(nil, asFile)

	entry := &registry.AgentSessionEntry{
		ID:            "as_file_only",
		ChatSessionID: cs.ID,
		Agent:         agentName,
		Cwd:           cwd,
		Status:        registry.StatusRunning, // as left behind by the pre-restart daemon
		SessionID:     "stale-session-id",
	}
	if err := asFile.Upsert(entry); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	return cs, asFile, entry
}

// TestNewActiveAgentSessions_FileOnlyEntryIsMarkedFresh verifies the
// daemon-restart case: the AS lives only in agent_sessions.json, so
// /new must reach it there — clearing the stale session id and
// recording the fresh intent.
func TestNewActiveAgentSessions_FileOnlyEntryIsMarkedFresh(t *testing.T) {
	cwd := t.TempDir()
	cs, asFile, entry := newFileOnlyChat(t, "chat-file-only", "cc", cwd)

	matched, reset, results, err := cs.NewActiveAgentSessions(context.Background(), "")
	if err != nil {
		t.Fatalf("NewActiveAgentSessions: %v", err)
	}
	if matched != 1 || reset != 1 {
		t.Fatalf("want (1,1), got (%d,%d)", matched, reset)
	}
	if len(results) != 1 {
		t.Fatalf("want 1 result, got %d", len(results))
	}
	if results[0].Action != "marked-fresh" {
		t.Errorf("Action = %q, want marked-fresh", results[0].Action)
	}
	if results[0].Session != nil {
		t.Errorf("Session should be nil for a file-only entry")
	}

	got, ok := asFile.Get(entry.ID)
	if !ok {
		t.Fatalf("entry disappeared from agent_sessions.json")
	}
	if got.SessionID != "" {
		t.Errorf("persisted SessionID = %q, want empty", got.SessionID)
	}
	if !got.FreshPending {
		t.Errorf("persisted FreshPending = false, want true")
	}
}

// TestNewActiveAgentSessions_FileOnlyEntryDoesNotHydrate verifies the
// file-only branch does not enlarge the active working set: the entry
// stays on disk, it is not mounted into the pool.
func TestNewActiveAgentSessions_FileOnlyEntryDoesNotHydrate(t *testing.T) {
	cwd := t.TempDir()
	cs, _, _ := newFileOnlyChat(t, "chat-file-only-no-hydrate", "cc", cwd)

	if _, _, _, err := cs.NewActiveAgentSessions(context.Background(), ""); err != nil {
		t.Fatalf("NewActiveAgentSessions: %v", err)
	}
	cs.mu.RLock()
	pooled := len(cs.pool)
	cs.mu.RUnlock()
	if pooled != 0 {
		t.Errorf("pool holds %d entries, want 0 (/new must not hydrate)", pooled)
	}
}

// TestNewActiveAgentSessions_FileOnlyEntryRespectsAgentFilter
// verifies /new <agent> only touches that agent's entries — on the
// file side as well as the pool side.
func TestNewActiveAgentSessions_FileOnlyEntryRespectsAgentFilter(t *testing.T) {
	cwd := t.TempDir()
	cs, asFile, entry := newFileOnlyChat(t, "chat-file-only-agent", "codex", cwd)

	matched, _, _, err := cs.NewActiveAgentSessions(context.Background(), "cc")
	if err != nil {
		t.Fatalf("NewActiveAgentSessions: %v", err)
	}
	if matched != 0 {
		t.Fatalf("matched = %d, want 0 (agent filter)", matched)
	}
	got, _ := asFile.Get(entry.ID)
	if got.SessionID == "" || got.FreshPending {
		t.Errorf("entry of another agent was touched: %+v", got)
	}

	matched, _, _, err = cs.NewActiveAgentSessions(context.Background(), "codex")
	if err != nil {
		t.Fatalf("NewActiveAgentSessions: %v", err)
	}
	if matched != 1 {
		t.Fatalf("matched = %d, want 1", matched)
	}
	got, _ = asFile.Get(entry.ID)
	if got.SessionID != "" || !got.FreshPending {
		t.Errorf("entry was not marked fresh: %+v", got)
	}
}

// TestNewActiveAgentSessions_FileOnlyEntryIgnoresOtherChat verifies
// the file scan is scoped to the calling chat.
func TestNewActiveAgentSessions_FileOnlyEntryIgnoresOtherChat(t *testing.T) {
	cwd := t.TempDir()
	_, asFile, entry := newFileOnlyChat(t, "chat-file-only-other", "cc", cwd)

	other, err := New("chat-other", "cc")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := other.SetSelectedCwd(cwd); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}
	other.WithPersistence(nil, asFile)

	matched, _, _, err := other.NewActiveAgentSessions(context.Background(), "")
	if err != nil {
		t.Fatalf("NewActiveAgentSessions: %v", err)
	}
	if matched != 0 {
		t.Fatalf("matched = %d, want 0 (entry belongs to another chat)", matched)
	}
	got, _ := asFile.Get(entry.ID)
	if got.SessionID == "" || got.FreshPending {
		t.Errorf("another chat's entry was touched: %+v", got)
	}
}

// TestNewActiveAgentSessions_DeadEntrySetsFreshPending verifies the
// pool-side dead branch records the intent as well — the session id
// alone is not enough: it can be put back by a failed in-place reset.
func TestNewActiveAgentSessions_DeadEntrySetsFreshPending(t *testing.T) {
	cs, _ := New("chat-dead-fresh", "cc")
	cwd := t.TempDir()
	if err := cs.SetSelectedCwd(cwd); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}
	asFile, err := registry.OpenAgentSessionFile(filepath.Join(t.TempDir(), "agent_sessions.json"))
	if err != nil {
		t.Fatalf("OpenAgentSessionFile: %v", err)
	}
	cs.WithPersistence(nil, asFile)

	as := NewAgentSession(newAgentSessionID(), cs.ID, "cc", cwd, nil)
	as.SetSessionID("claude-sess-dead-xyz")
	as.SetExited(0)
	cs.mu.Lock()
	cs.pool[agentCwdKey{Agent: "cc", Cwd: cwd}] = as
	cs.mu.Unlock()
	if err := asFile.Upsert(as.Entry()); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	if _, _, _, err := cs.NewActiveAgentSessions(context.Background(), ""); err != nil {
		t.Fatalf("NewActiveAgentSessions: %v", err)
	}

	if !as.FreshPending() {
		t.Errorf("in-memory FreshPending = false, want true")
	}
	entry, ok := asFile.Get(as.ID)
	if !ok {
		t.Fatalf("entry should still be in the registry")
	}
	if entry.SessionID != "" {
		t.Errorf("persisted SessionID = %q, want empty", entry.SessionID)
	}
	if !entry.FreshPending {
		t.Errorf("persisted FreshPending = false, want true")
	}
}

// TestNewActiveAgentSessions_RunningResetClearsFreshPending verifies
// a successful in-place reset fulfils the intent: the flag is
// cleared, so the next respawn does not drop the session id the new
// conversation just got.
func TestNewActiveAgentSessions_RunningResetClearsFreshPending(t *testing.T) {
	cs, _ := New("chat-running-clear", "cc")
	cwd := t.TempDir()
	if err := cs.SetSelectedCwd(cwd); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}
	asFile, err := registry.OpenAgentSessionFile(filepath.Join(t.TempDir(), "agent_sessions.json"))
	if err != nil {
		t.Fatalf("OpenAgentSessionFile: %v", err)
	}
	cs.WithPersistence(nil, asFile)

	as := injectAS(t, cs, "cc", cwd, (&callRecordingAS{fakeAgentSession: newFakeAgentSession(1)}).buildLive())
	as.SetSessionID("old-session")
	as.SetFreshPending(true)
	if err := asFile.Upsert(as.Entry()); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	matched, reset, _, err := cs.NewActiveAgentSessions(context.Background(), "")
	if err != nil {
		t.Fatalf("NewActiveAgentSessions: %v", err)
	}
	if matched != 1 || reset != 1 {
		t.Fatalf("want (1,1), got (%d,%d)", matched, reset)
	}
	if as.FreshPending() {
		t.Errorf("in-memory FreshPending = true, want false after a successful reset")
	}
	entry, ok := asFile.Get(as.ID)
	if !ok {
		t.Fatalf("entry should still be in the registry")
	}
	if entry.FreshPending {
		t.Errorf("persisted FreshPending = true, want false after a successful reset")
	}
}

// TestNewActiveAgentSessions_FailedResetSetsFreshPending verifies the
// failure branch: the error reaches the user and the intent is
// recorded, so the next spawn starts from zero even though the bridge
// kept its session id.
func TestNewActiveAgentSessions_FailedResetSetsFreshPending(t *testing.T) {
	cs, _ := New("chat-running-fail", "cc")
	cwd := t.TempDir()
	if err := cs.SetSelectedCwd(cwd); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}
	asFile, err := registry.OpenAgentSessionFile(filepath.Join(t.TempDir(), "agent_sessions.json"))
	if err != nil {
		t.Fatalf("OpenAgentSessionFile: %v", err)
	}
	cs.WithPersistence(nil, asFile)

	as := injectAS(t, cs, "cc", cwd, (&failingNewAS{fakeAgentSession: newFakeAgentSession(1)}).buildLive())
	as.SetSessionID("old-session")
	if err := asFile.Upsert(as.Entry()); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	matched, _, results, err := cs.NewActiveAgentSessions(context.Background(), "")
	if !errors.Is(err, errInjected) {
		t.Fatalf("want errInjected, got %v", err)
	}
	if matched != 1 {
		t.Fatalf("matched = %d, want 1", matched)
	}
	if len(results) != 1 || results[0].Error == nil {
		t.Fatalf("the failing row must carry the error: %+v", results)
	}
	if !as.FreshPending() {
		t.Errorf("in-memory FreshPending = false, want true after a failed reset")
	}
	entry, ok := asFile.Get(as.ID)
	if !ok {
		t.Fatalf("entry should still be in the registry")
	}
	if !entry.FreshPending {
		t.Errorf("persisted FreshPending = false, want true after a failed reset")
	}
}

// TestNewActiveAgentSessions_PTYFallbackClearsFreshPending verifies
// the PTY fallback (kill + respawn) ends on a fresh session, so the
// intent is fulfilled and the flag is cleared.
func TestNewActiveAgentSessions_PTYFallbackClearsFreshPending(t *testing.T) {
	cs, _ := New("chat-running-pty", "cc")
	cwd := t.TempDir()
	if err := cs.SetSelectedCwd(cwd); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}
	asFile, err := registry.OpenAgentSessionFile(filepath.Join(t.TempDir(), "agent_sessions.json"))
	if err != nil {
		t.Fatalf("OpenAgentSessionFile: %v", err)
	}
	cs.WithPersistence(nil, asFile)

	as := injectAS(t, cs, "cc", cwd, (&restartErrAS{fakeAgentSession: newFakeAgentSession(1)}).buildLive())
	as.SetSessionID("old-session")
	as.SetFreshPending(true)
	if err := asFile.Upsert(as.Entry()); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	spawner := &fakeRestartSpawner{handle: (&callRecordingAS{fakeAgentSession: newFakeAgentSession(2)}).buildLive()}
	cs.WithSpawner(spawner)

	matched, reset, _, err := cs.NewActiveAgentSessions(context.Background(), "")
	if err != nil {
		t.Fatalf("NewActiveAgentSessions: %v", err)
	}
	if matched != 1 || reset != 1 {
		t.Fatalf("want (1,1), got (%d,%d)", matched, reset)
	}
	if spawner.calledWithResumeID != "" {
		t.Errorf("fallback spawn got sessionID %q, want empty", spawner.calledWithResumeID)
	}
	if as.FreshPending() {
		t.Errorf("in-memory FreshPending = true, want false after the fallback respawn")
	}
	entry, ok := asFile.Get(as.ID)
	if !ok {
		t.Fatalf("entry should still be in the registry")
	}
	if entry.FreshPending {
		t.Errorf("persisted FreshPending = true, want false after the fallback respawn")
	}
}

// TestNewActiveAgentSessions_HydratedDuringScanIsResetLive covers the
// race the review flagged: a lookup hydrates the AgentSession from
// the file while /new is scanning it. The live AgentSession runs on
// the old conversation and its own persist would drop the fresh
// intent, so /new has to treat it as a live target.
func TestNewActiveAgentSessions_HydratedDuringScanIsResetLive(t *testing.T) {
	cwd := t.TempDir()
	cs, asFile, entry := newFileOnlyChat(t, "chat-hydrated-during-scan", "cc", cwd)

	// The AgentSession shows up in the pool right after the file scan
	// — same id, same conversation as the file entry.
	live := NewAgentSession(entry.ID, cs.ID, "cc", cwd, nil)
	agentstest.SetHandle(live, (&callRecordingAS{fakeAgentSession: newFakeAgentSession(3)}).buildLive())
	live.SetSessionID(entry.SessionID)
	live.SetRunning(1)
	cs.mu.Lock()
	cs.pool[agentCwdKey{Agent: "cc", Cwd: cwd}] = live
	cs.mu.Unlock()
	cs.WithSpawner(&fakeRestartSpawner{handle: (&callRecordingAS{fakeAgentSession: newFakeAgentSession(3)}).buildLive()})

	matched, _, results, err := cs.NewActiveAgentSessions(context.Background(), "")
	if err != nil {
		t.Fatalf("NewActiveAgentSessions: %v", err)
	}
	if matched != 1 {
		t.Fatalf("matched = %d, want 1", matched)
	}
	if len(results) != 1 {
		t.Fatalf("want 1 result, got %d", len(results))
	}
	if results[0].Session != live {
		t.Errorf("the live AgentSession should own the row")
	}
	if live.FreshPending() {
		t.Errorf("live FreshPending = true, want false after the in-place reset")
	}
	got, _ := asFile.Get(entry.ID)
	if got.FreshPending {
		t.Errorf("persisted FreshPending = true, want false after the in-place reset")
	}
}

// TestNewActiveAgentSessions_ConcurrentPersistIsRaceFree exercises the
// store's write path concurrently with /new: the mark must not touch
// the entry the store owns in place — the store marshals every entry
// while writing, so an in-place mutation races with it.
func TestNewActiveAgentSessions_ConcurrentPersistIsRaceFree(t *testing.T) {
	cwd := t.TempDir()
	cs, asFile, _ := newFileOnlyChat(t, "chat-race", "cc", cwd)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = asFile.Upsert(&registry.AgentSessionEntry{
				ID:            "as_other",
				ChatSessionID: cs.ID,
				Agent:         "codex",
				Cwd:           cwd,
			})
		}
	}()

	for i := 0; i < 30; i++ {
		if _, _, _, err := cs.NewActiveAgentSessions(context.Background(), ""); err != nil {
			t.Fatalf("NewActiveAgentSessions: %v", err)
		}
	}
	close(stop)
	<-done
}

// TestNewThenLookup_SpawnsFreshAfterRestart walks the whole path the
// issue describes: the daemon restarts (the AgentSession is only in
// agent_sessions.json), /new marks it, and the next message spawns a
// fresh session instead of resuming the old one.
func TestNewThenLookup_SpawnsFreshAfterRestart(t *testing.T) {
	dir := t.TempDir()
	csFile, err := chatstore.New(filepath.Join(dir, "chat_sessions.json"))
	if err != nil {
		t.Fatalf("chatstore.New: %v", err)
	}
	asFile, err := registry.OpenAgentSessionFile(filepath.Join(dir, "agent_sessions.json"))
	if err != nil {
		t.Fatalf("OpenAgentSessionFile: %v", err)
	}
	cwd := t.TempDir()
	if err := csFile.Save(&registry.ChatSessionEntry{
		ID:            "cs_restart",
		ChatID:        "oc_restart",
		SelectedCwd:   cwd,
		SelectedAgent: "claude",
		PrimaryAgent:  "claude",
	}); err != nil {
		t.Fatalf("csFile.Save: %v", err)
	}
	if err := asFile.Upsert(&registry.AgentSessionEntry{
		ID:            "as_restart",
		ChatSessionID: "cs_restart",
		Agent:         "claude",
		Cwd:           cwd,
		Status:        registry.StatusRunning, // as the pre-restart daemon left it
		SessionID:     "old-session-id",
	}); err != nil {
		t.Fatalf("asFile.Upsert: %v", err)
	}

	spawner := &fakeRestartSpawner{handle: (&callRecordingAS{fakeAgentSession: newFakeAgentSession(7)}).buildLive()}
	mgr := NewManager().
		WithPersistence(csFile, asFile).
		WithAgentSessionPool(NewAgentSessionPool()).
		WithSpawner(spawner)
	cs, err := mgr.GetOrCreate("oc_restart", "claude")
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if got := len(cs.Pool()); got != 0 {
		t.Fatalf("pool after hydrate: got %d, want 0 until Lookup", got)
	}

	if _, _, _, err := cs.NewActiveAgentSessions(context.Background(), ""); err != nil {
		t.Fatalf("NewActiveAgentSessions: %v", err)
	}

	as, err := cs.LookupSelectedAgentSession()
	if err != nil {
		t.Fatalf("LookupSelectedAgentSession: %v", err)
	}
	if spawner.calledWithResumeID != "" {
		t.Errorf("spawn got sessionID %q, want empty (fresh)", spawner.calledWithResumeID)
	}
	if got := as.SessionID(); got != "" {
		t.Errorf("SessionID = %q, want empty until the bridge reports the new one", got)
	}
	if as.FreshPending() {
		t.Errorf("FreshPending = true after the fresh spawn")
	}
	entry, ok := asFile.Get("as_restart")
	if !ok {
		t.Fatalf("entry should still be in the registry")
	}
	if entry.FreshPending {
		t.Errorf("persisted FreshPending = true after the fresh spawn")
	}
}
