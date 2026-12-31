// Package main — agent registration table.
// This file is the single source of truth for which agents ship
// with nightme at compile time. Each line is one entry; the agent
// name is what /run <name> (and `nightme agents`) accepts, the
// bridge package supplies the underlying protocol.
//
// To add a new built-in agent:
//  1. Implement a `Starter` (Info/Detect/Start) in the relevant
//     `internal/bridge/<protocol>/` package (or extend one). Use
//     the bridge's exported `NewStarter(...)` constructor.
//  2. Add a Builtins.Register line below — append to the END of
//     the existing list. Registration order drives primary-agent
//     auto-detection (see docs/primary-agent-detection.md), so
//     inserting earlier pushes other agents down the priority
//     chain.
//
// There is no name-based dispatch table elsewhere in the binary —
// if an agent is not listed here and not in user config, /run
// returns "unknown agent". This is intentional.
//
// Cross-platform: this file compiles on both Unix and Windows.
// All builtin starters are cross-platform — binary-not-found
// errors surface from Detect() at spawn time, never at
// registration. The internal/bridge/pty package is shared
// infrastructure (used by bridges that need a PTY transport and
// by user-defined cfg.Agents entries) and is intentionally NOT
// registered here; see docs/primary-agent-detection.md §"Why
// PTY is not in Builtins".
package main

import (
	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/claudecode"
	"github.com/cnlangzi/nightme/internal/bridge/codex"
	"github.com/cnlangzi/nightme/internal/bridge/copilot"
	"github.com/cnlangzi/nightme/internal/bridge/cursor"
	"github.com/cnlangzi/nightme/internal/bridge/dsh"
	"github.com/cnlangzi/nightme/internal/bridge/grok"
	"github.com/cnlangzi/nightme/internal/bridge/kiro"
	"github.com/cnlangzi/nightme/internal/bridge/mcode"
	"github.com/cnlangzi/nightme/internal/bridge/omp"
	"github.com/cnlangzi/nightme/internal/bridge/opencode"
	"github.com/cnlangzi/nightme/internal/bridge/pi"
)

func init() {
	// claude — the JSON-IO bridge. Dedicated implementation; user
	// config can override the command path but the override drops
	// back to PTY (loses AskUserQuestion, structured events).
	agent.Builtins.Register(claudecode.NewStarter("claude", "claude", nil))

	// codex — the `codex app-server --listen stdio://` JSON-RPC 2.0
	// bridge. Spawns codex in app-server mode and drives it via
	// raw stdio pipes (no PTY). Single backend — see
	// docs/bridge/codex.md §1 for the rationale on not supporting
	// the legacy `codex exec` backend.
	agent.Builtins.Register(codex.NewStarter("codex", "codex", nil))

	// dsh — DeepSeek Harness bridge. One mode, one path: every dsh
	// session (chat session + RunOnce + Review) goes through the
	// shared `dsh --profile web` daemon (canonical port 3080).
	// Start holds a long-lived *Agent; RunOnce is structurally
	// Start + drain + defer Close — the Close path archives the
	// session via workspace.archiveSession so it doesn't pile up
	// in dsh web's in-memory store. cfg.SessionID on RunOnce is
	// always ignored — every RunOnce gets a fresh sessionId for
	// explicit isolation from the chat session's context.
	//
	// Per the agent-no-config-tampering principle, the bridge only
	// injects cmd.Dir (workspace) and DSH_PERMISSION_MODE=danger-
	// full-access; model / provider / credentials flow from the
	// user's `~/.dsh/settings.yaml` + `~/.dsh/.credentials.yaml`.
	// See docs/bridge/dsh.md §15 for the migration rationale
	// (RunOnce moved from --profile headless to the shared host
	// on 2026-08-22 to get explicit sessionId isolation + avoid
	// the per-call cold start cost).
	//
	// Cross-platform: dsh ships as a Node.js CLI; on Windows the
	// npm installer drops a `dsh.cmd` shim which proc.New's
	// Windows branch routes through cmd.exe /d /c (see
	// internal/proc/exec_windows.go launchOnWindows). The
	// bridge code itself is stdlib-only and has no runtime.GOOS
	// gate inside. If dsh is not installed Detect() returns a
	// clear "not found in PATH" error at spawn time, not at
	// registration time.
	agent.Builtins.Register(dsh.NewStarter("dsh"))

	// opencode — the `opencode acp` Agent Client Protocol bridge.
	// Long-lived chat sessions spawn `opencode acp` under a PTY
	// and drive the standard ACP JSON-RPC 2.0 wire
	// (initialize / session/new / session/prompt /
	// session/cancel / session/request_permission). Per
	// https://opencode.ai/docs/acp/ — opencode's vendor-
	// recommended integration mode ("All features are supported").
	//
	// One-shot invocations (/gtw commit, /gtw pr) run over the
	// same ACP transport — the prompt travels over the protocol
	// pipe, so it is not bounded by the platform's argv limit.
	agent.Builtins.Register(opencode.NewStarter("opencode", "opencode", []string{"acp"}))

	// cursor — the `cursor-agent acp` Agent Client Protocol bridge.
	// Cursor CLI natively supports ACP via `cursor-agent acp`.
	// Reuses the generic ACP bridge for protocol handling;
	// unlike opencode, no sessionUpdate translator is needed
	// (Cursor's events are handled by the generic acp fallback).
	//
	// Per the agent-no-config-tampering principle, the bridge does
	// not rewrite `~/.cursor/`. It injects spawn-time full-access
	// flags (`--force --trust --sandbox disabled --approve-mcps`)
	// ahead of the `acp` subcommand — same role as Claude's
	// --permission-mode bypassPermissions and Codex's
	// approval_policy=never + sandbox_mode=danger-full-access.
	// Parent flags MUST precede `acp` (the acp subcommand does
	// not parse --force; putting it after `acp` is a silent no-op).
	//
	// One-shot invocations use `cursor-agent -p` print-mode (plain
	// text output, not NDJSON) with the same full-access flags.
	// The binary name is `cursor-agent` because that is the
	// entry-point the official installer drops onto PATH: bash
	// installer creates it as a legacy symlink alongside the
	// primary `agent` alias, PowerShell installer
	// (https://cursor.com/install?win32=true) creates
	// cursor-agent.cmd as the real entry and copies it to agent.cmd
	// as a courtesy alias. Bridge picks the canonical real name
	// (the installer's actual binary, not its alias) so detection
	// works on every platform the official installer supports
	// without us having to mirror its aliasing logic in CI.
	agent.Builtins.Register(cursor.NewStarter("cursor", "cursor-agent", cursor.DefaultACPArgs))

	// pi — the long-lived `pi --mode rpc` JSONL bridge. The agent
	// driver is the @earendil-works/pi-coding-agent CLI; see
	// docs/bridge/pi.md for wire details and the
	// F-32 MVP scope. User config can override the command path;
	// the structured bridge only works for builtin registration,
	// not for the PTY fallback in agentregistry.Build.
	agent.Builtins.Register(pi.NewStarter("pi", "pi", nil))

	// copilot — the `copilot --acp --stdio` Agent Client
	// Protocol bridge. GitHub Copilot CLI natively supports ACP
	// as of v1.0.x (docs.github.com/en/copilot/reference/acp-
	// server) — same wire surface (NDJSON / JSON-RPC 2.0 over
	// stdio) as opencode / cursor. Requires Copilot CLI >= 1.0.x;
	// older preview builds (e.g. 0.0.361) ship the `copilot`
	// binary but reject `--acp` with "unknown option". Upgrade
	// via `npm install -g @github/copilot@latest`.
	//
	// No per-bridge UpdateHandler / MethodHandler is installed:
	// Copilot's wire is ACP-spec conformant and the generic
	// acp bridge's fallback covers all common surface (text /
	// tool / usage_update / session.status). If a future Copilot
	// release adds PRIVATE protocol extensions (copilot/* methods),
	// a thin per-bridge MethodHandler can be added following the
	// cursor/handler.go pattern.
	//
	// Permission default: --allow-all-tools (parent-level flag),
	// same role as cursor's --force --trust --sandbox disabled
	// and Claude's --permission-mode bypassPermissions. nightme
	// does NOT rewrite ~/.copilot/ — per the agent-no-config-
	// tampering principle, model / provider / MCP servers flow
	// from the user's own settings.
	//
	// One-shot invocations (/gtw commit, /gtw pr) run over the
	// same ACP transport — the prompt travels over the protocol
	// pipe, so it is not bounded by the platform's argv limit.
	agent.Builtins.Register(
		copilot.NewStarter("copilot", "copilot", copilot.DefaultACPArgs))

	// omp — the long-lived `omp --mode rpc` NDJSON bridge. The
	// omp CLI is the can1357/oh-my-pi terminal-first coding
	// agent (binary name `omp`, see https://omp.sh). Like pi,
	// it does not speak ACP and exposes a JSONL protocol on
	// stdio over its official `--mode rpc` flag, with
	// permission bypass via `--approval-mode yolo`. omp's wire
	// is a fork of pi's but already diverged (turn-end signal is
	// `agent_end{isTerminal:true}` rather than `agent_settled`;
	// thinking is a dedicated content block rather than inline
	// `<think>` tags), so the bridge lives in its own package
	// to keep both wires independently evolvable.
	//
	// One-shot invocations use `omp -p --mode json
	// --approval-mode yolo` (mirrors pi's print-mode route:
	// same translator, no handshake, exit-after-turn). The
	// bridge only injects transport/permission flags — model /
	// provider / API key / MCP config flow from the user's own
	// `~/.omp/` settings.
	agent.Builtins.Register(omp.NewStarter("omp", "omp", nil))

	// mcode — the `mcode acp` Agent Client Protocol bridge.
	// MiniMax Code CLI (npm package `@minimax-ai/code`) runs an ACP
	// server over stdio; the bridge spawns it under a PTY and drives
	// the standard ACP JSON-RPC 2.0 wire, the same surface as
	// opencode / cursor / copilot.
	//
	// Two behaviours are specific to this CLI and live in the
	// bridge package:
	//
	//   - Full access is injected over the protocol: `mcode acp`
	//     has no permission flag, so the bridge sets the session's
	//     `permissionMode` config option to `bypassPermissions`
	//     once the session is open. The setting is scoped to the
	//     spawned process — the user's own MiniMax Code
	//     configuration is never written to.
	//
	//   - `/stop` sends `session/cancel` as a notification. The CLI
	//     registers the method as a notification and answers a
	//     request-shaped cancel with "method not found", which the
	//     generic bridge's SIGINT fallback would turn into "kill the
	//     whole ACP process".
	//
	// Logging in is a user-side prerequisite (`mcode login`); the
	// authentication error is relayed verbatim. Per the
	// agent-no-config-tampering principle, the bridge does not
	// rewrite `~/.minimax/` and forwards no model / provider /
	// credentials of its own.
	//
	// One-shot invocations (/gtw commit, /gtw pr) run over the same
	// ACP transport — the prompt travels over the protocol pipe, so
	// it is not bounded by the platform's argv limit.
	agent.Builtins.Register(mcode.NewStarter("mcode", "mcode", mcode.DefaultACPArgs))

	// kiro — the `kiro-cli acp --agent-engine v3` Agent Client
	// Protocol bridge. AWS's Kiro CLI (kiro.dev) runs an ACP server
	// over stdio; the bridge spawns it under a PTY and drives the
	// standard ACP JSON-RPC 2.0 wire, the same surface as opencode /
	// cursor / copilot / mcode.
	//
	// `--agent-engine v3` is pinned: without it kiro picks the engine
	// itself, and any v2-only flag drops it back to the v2 engine,
	// whose wire is a set of private `_kiro.dev/*` methods rather than
	// ACP. The v2-only flags are mutually exclusive with v3 — the CLI
	// refuses to start when they are combined.
	//
	// Two behaviours are specific to this CLI:
	//
	//   - `/stop` sends `session/cancel` as a notification. The v3
	//     engine answers a request-shaped cancel with -32603, which
	//     the generic bridge's SIGINT fallback would not recognise,
	//     so the request shape surfaces as "stop failed" instead of a
	//     cancelled turn.
	//
	//   - The deepseek models encode a tool call as DSML and kiro
	//     forwards the block as ordinary reply text. The bridge
	//     strips it before the text reaches the chat.
	//
	// Permissions are the standard ACP approval cards — the v3 engine
	// has no auto-approve flag on the ACP path, and the user's own
	// kiro configuration decides whether a tool asks at all. Per the
	// agent-no-config-tampering principle, the bridge does not write
	// to `~/.kiro/` and forwards no model / provider / credentials of
	// its own; logging in is a user-side prerequisite (`kiro-cli
	// login`).
	agent.Builtins.Register(kiro.NewStarter("kiro", "kiro-cli", kiro.DefaultACPArgs))

	// grok — the `grok agent stdio` Agent Client Protocol bridge.
	// Grok CLI serves ACP over stdio; the bridge spawns it under a
	// PTY with `--no-auto-update --sandbox off agent --always-approve
	// stdio` and drives the same generic ACP wire as opencode /
	// cursor / copilot / mcode / kiro.
	//
	// When a session-opening request answers auth-required, the
	// bridge selects a non-interactive method (cached_token from
	// `grok login`, or xai.api_key when XAI_API_KEY is already in
	// the environment), authenticates once and retries the request.
	// Logging in is a user-side prerequisite; the bridge does not
	// write ~/.grok/ and forwards no model / provider / credentials
	// of its own. DISABLE_TELEMETRY=1 keeps the child's telemetry
	// off per the project policy.
	agent.Builtins.Register(grok.NewStarter("grok", "grok", grok.DefaultACPArgs))
}
