// Package mcode is the nightme bridge for the MiniMax Code CLI.
//
// MiniMax Code (npm package `@minimax-ai/code`, binary `mcode`)
// speaks the Agent Client Protocol natively: `mcode acp` runs an
// ACP server on stdin/stdout and keeps its logs on stderr. The
// bridge therefore reuses the generic ACP client in
// internal/bridge/acp — same wire surface as opencode / cursor /
// copilot — and this package supplies only the spawn recipe and the
// three agent-specific behaviours:
//
//   - Full access is injected over the protocol, not through argv:
//     `mcode acp` has no permission flag, so the bridge sets the
//     session's `permissionMode` config option to
//     `bypassPermissions` once the session is open. The setting is
//     scoped to the spawned process; the user's own configuration is
//     never written to.
//
//   - `/stop` sends `session/cancel` as a JSON-RPC notification.
//     MiniMax Code registers the method as a notification, and
//     answers a request-shaped cancel with "method not found" —
//     which the generic bridge's SIGINT fallback would turn into
//     "kill the whole ACP process". The opt-in is spelled out in
//     docs/bridge/mcode.md.
//
//   - The questionnaire channel: the handshake announces the
//     elicitation form capability, so MiniMax Code sends a
//     questionnaire as one elicitation/create request instead of
//     degrading every step into a permission request — a
//     degradation that abandons a questionnaire with a multi-select
//     step. See elicitation.go.
//
// The bridge injects nothing else: no model, no provider, no
// credentials, no system prompt. MiniMax Code picks its own model
// from the user's configuration, and the bridge only reads the
// model back for display.
package mcode

import (
	"log/slog"
	"os"
	"strings"
)

// DefaultACPArgs is the argv for the mcode builtin. `acp` is a
// subcommand, not a flag — it runs the CLI as an ACP server.
var DefaultACPArgs = []string{"acp"}

// bridgeName labels the bridge's own log lines. The AgentName on
// the events comes from the starter's name (Info().Name).
const bridgeName = "mcode"

// mcodeDebug toggles the bridge's detailed debug logging.
// Default ON so a "why is mcode stuck" incident produces a usable
// breadcrumb trail. Silence with NIGHTME_MCODE_DEBUG=0 (also
// accepts "false", "no", "off", case-folded).
//
// Mirrors the cursor / opencode / codex / pi cLog pattern so log
// scrapers see a consistent component label across all bridges.
var mcodeDebug = mcodeDebugEnabled()

func mcodeDebugEnabled() bool {
	v := os.Getenv("NIGHTME_MCODE_DEBUG")
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "1", "true", "yes", "on":
		return true
	}
	return false
}

// cLog emits an info-level message tagged [mcode] when debug is
// enabled. The tag and the component label match the other bridges'
// cLog so log scrapers see one component naming scheme.
func cLog(msg string, args ...any) {
	if !mcodeDebug {
		return
	}
	all := make([]any, 0, len(args)+2)
	all = append(all, "component", bridgeName)
	all = append(all, args...)
	slog.Default().Info("["+bridgeName+"] "+msg, all...)
}
