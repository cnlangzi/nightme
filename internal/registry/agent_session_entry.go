// Package registry — AgentSessionEntry (v5 schema).
//
// See docs/SPEC.md v1.2 §1.2 and docs/feat/F-chat-session.md
// for the full model.
//
// v5 changes (fresh pending):
//   - FreshPending field added; JSON key "freshPending".
//   - Load compat: legacy JSON without the key is silently ignored
//     (FreshPending defaults to false).
//
// v3 changes (SessionID rename + compaction removal):
//   - ResumeID field renamed to SessionID; JSON key "resumeId" → "sessionId".
//   - CompactionCount field removed entirely (compression tracking
//     deleted across the runtime; no consumer remains).
//   - Load compat: legacy JSON with "resumeId" key is silently
//     ignored (SessionID defaults to "" → next spawn starts fresh).
//     Legacy JSON with "compactionCount" key is silently ignored.
//
// v4 changes (suspect state removed):
//   - SuspectReason / SuspectSince removed entirely.
//   - Load compat: legacy JSON with "suspectReason" / "suspectSince"
//     keys is silently ignored.
package registry

import (
	"time"
)

// AgentSessionEntry is the persisted form of one AgentSession.
//
// (ChatSessionID, Agent, Cwd) is unique within a ChatSession's pool;
// the storage layer enforces this so a (claude, /code/A) AgentSession
// can be looked up unambiguously within its parent ChatSession.
//
// Persistence file: agent_sessions.json
//
// Field semantics:
//
//	ID              — natural key, UUID v7 (preserved across respawn).
//	ChatSessionID   — FK to ChatSessionEntry.ID; "" for legacy orphan
//	                 entries (see migrate.go).
//	Agent           — IMMUTABLE agent name (claude / codex / opencode / ...).
//	Cwd             — IMMUTABLE workspace; the AgentSession cannot change
//	                 cwd post-spawn. /cwd at the ChatSession level does
//	                 NOT mutate this; it creates a new AgentSession or
//	                 reuses an existing one with matching (agent, cwd).
//	PID             — OS process ID; 0 when not running (Detached or Exited).
//	Status          — running | detached | exited (mirrors registry.Status).
//	Args            — spawn arguments; preserved for respawn.
//	SessionID       — agent's own session id (e.g. Claude Code's
//	                 `system/init.session_id`); persisted so a future
//	                 respawn can pass `--resume <id>` back to the agent.
//	                 Empty if the agent has no resume semantics (ACP / Pi
//	                 / PTY) or has not yet emitted its init event.
//	CreatedAt       — first spawn time.
//	LastRunAt       — last event time or status change.
//	ExitCode        — exit code when Status == exited; nil otherwise.
//	Model           — F-45: model captured on first EventAgentReady (e.g.
//	                 "claude-opus-4-5-20250929"). Empty before the
//	                 first init event lands. Stable for the session
//	                 identity's lifetime; reset only when bridge New()
//	                 re-emits EventAgentReady with a new model (post-/new).
//	FreshPending    — true when the next session on this AgentSession
//	                 must start from zero: the spawn must not carry
//	                 the resume id. Set by `/new` when the agent is
//	                 not running (or when the in-place reset failed),
//	                 cleared once a fresh session has been spawned.
type AgentSessionEntry struct {
	ID            string    `json:"id"`
	ChatSessionID string    `json:"chatSessionId"`
	Agent         string    `json:"agent"`
	Cwd           string    `json:"cwd"`
	PID           int       `json:"pid"`
	Status        Status    `json:"status"`
	Args          []string  `json:"args,omitempty"`
	SessionID     string    `json:"sessionId,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	LastRunAt     time.Time `json:"lastRunAt"`
	ExitCode      *int      `json:"exitCode,omitempty"`
	Model         string    `json:"model,omitempty"`
	FreshPending  bool      `json:"freshPending,omitempty"`

	// SessionID (already declared above) doubles as the dsh web
	// sessionId for the dsh bridge. The persisted id is replayed on
	// the next spawn: the bridge sends session.create({sessionId:
	// SessionID, cwd: Cwd}) and dsh returns the same session when the
	// id + cwd match. A mismatch (different cwd or a stale id)
	// surfaces as an error to the dispatcher; the stored id is left
	// untouched, so `/retry` replays the same id and `/new` starts
	// fresh. See docs/bridge/dsh.md.
	//
	// For non-dsh bridges (claudecode / opencode / pi), SessionID
	// stays opaque — only the owning bridge interprets it. Nothing
	// replays it at boot; the daemon starts no agent process until a
	// chat asks for one.
}

// AgentSessionFileVersion is the on-disk format version for
// agent_sessions.json. It is a write-only marker: the loader ignores
// it and is permissive about unknown fields, so an older file loads
// with the fields it lacks defaulting to zero values.
const AgentSessionFileVersion = 5
