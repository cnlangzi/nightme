package newcmd

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cnlangzi/nightme/internal/chatsession"
	"github.com/cnlangzi/nightme/internal/command"
	"github.com/cnlangzi/nightme/internal/registry"
)

// TestFormatResetResults_MarkedFreshRow pins the wording of the
// "marked fresh" row: the entry may be a file-only one whose
// persisted status says "running" (left over from before a daemon
// restart), so claiming it "already exited" would be wrong.
func TestFormatResetResults_MarkedFreshRow(t *testing.T) {
	text := FormatResetResults([]chatsession.ResetResult{
		{Agent: "claude", Cwd: "/code/A", Action: "marked-fresh"},
	})
	want := "✓ claude @ /code/A — marked fresh for next spawn"
	if !strings.Contains(text, want) {
		t.Fatalf("reply missing %q:\n%s", want, text)
	}
	if strings.Contains(text, "already exited") {
		t.Errorf("reply still claims the session already exited:\n%s", text)
	}
}

// TestFactory_Handle_FileOnlyEntry_RepliesMarkedFresh covers the
// daemon-restart case end to end: the AgentSession lives only in
// agent_sessions.json, so /new must reach it there instead of
// reporting "no agent session to reset".
func TestFactory_Handle_FileOnlyEntry_RepliesMarkedFresh(t *testing.T) {
	asFile, err := registry.OpenAgentSessionFile(filepath.Join(t.TempDir(), "agent_sessions.json"))
	if err != nil {
		t.Fatalf("OpenAgentSessionFile: %v", err)
	}
	mgr := chatsession.NewManager().WithPersistence(nil, asFile)
	cs, err := mgr.GetOrCreate("c1", "claude")
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	cwd := t.TempDir()
	if err := cs.SetSelectedCwd(cwd); err != nil {
		t.Fatalf("SetSelectedCwd: %v", err)
	}
	if err := asFile.Upsert(&registry.AgentSessionEntry{
		ID:            "as_file_only",
		ChatSessionID: cs.ID,
		Agent:         "claude",
		Cwd:           cwd,
		Status:        registry.StatusRunning,
		SessionID:     "stale-session-id",
	}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	f := NewFactory()
	out, err := f.Handle(context.Background(), command.RuntimeServices{}, mgr, cs,
		command.SlashInput{ChatID: "c1", Args: []string{"new"}})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if strings.Contains(out.Reply, "No agent session in current workspace to reset") {
		t.Fatalf("reply claims there is nothing to reset:\n%s", out.Reply)
	}
	if !strings.Contains(out.Reply, "marked fresh for next spawn") {
		t.Fatalf("reply missing the marked-fresh row:\n%s", out.Reply)
	}

	entry, ok := asFile.Get("as_file_only")
	if !ok {
		t.Fatalf("entry disappeared from agent_sessions.json")
	}
	if entry.SessionID != "" {
		t.Errorf("persisted SessionID = %q, want empty", entry.SessionID)
	}
	if !entry.FreshPending {
		t.Errorf("persisted FreshPending = false, want true")
	}
}
