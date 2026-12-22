// Package kiro is the nightme bridge for the AWS Kiro CLI.
//
// Kiro CLI (binary `kiro-cli`) ships an `acp` subcommand that runs an
// Agent Client Protocol server on stdin/stdout. Its v3 engine speaks
// plain ACP — the same wire surface as opencode / cursor / copilot /
// mcode — so the bridge reuses the generic ACP client in
// internal/bridge/acp and this package supplies only:
//
//   - the spawn recipe: `kiro-cli acp --agent-engine v3`,
//   - the notification-shaped session/cancel the v3 engine accepts,
//   - the DSML filter that keeps the deepseek models' tool-call
//     markup out of the user's reply.
//
// The bridge injects nothing else: no model, no provider, no
// credentials, no configuration file. Kiro picks its own model and
// credentials from the user's own configuration; nightme only reads
// the model back for display.
package kiro

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/cnlangzi/nightme/internal/agent"
	"github.com/cnlangzi/nightme/internal/bridge/acp"
)

// DefaultACPArgs is the argv for the kiro builtin.
//
// `--agent-engine v3` is pinned: without it kiro picks the engine
// itself, and the v2-only flags (--trust-all-tools, --trust-tools,
// --agent, --model, --effort) are mutually exclusive with v3 — the
// CLI refuses to start when they are combined. The v2 engine's wire
// is a set of private `_kiro.dev/*` methods, not ACP.
var DefaultACPArgs = []string{"acp", "--agent-engine", "v3"}

// dsmlMarker opens the DSML block: "<", U+FF5C FULLWIDTH VERTICAL
// LINE, "DSML", U+FF5C. The vertical lines are fullwidth, not ASCII
// pipes — the deepseek models emit the fullwidth form, and a match on
// ASCII "|" would never fire. The block is not closed: the model
// follows the marker with the call payload itself.
const dsmlMarker = "<｜DSML｜"

// stripDSML removes the DSML block the deepseek models append to
// their reply text.
//
// The models encode a tool call as DSML and kiro forwards the block
// verbatim as one agent_message_chunk, so the markup would reach the
// chat as part of the reply. The block is always a suffix: the prose
// comes first, the marker after it.
//
// A chunk that holds nothing but the marker carries no prose, so it
// is dropped rather than delivered as an empty reply.
func stripDSML(text string) (string, bool) {
	keep, _, found := strings.Cut(text, dsmlMarker)
	if !found {
		return text, true
	}
	if strings.TrimSpace(keep) == "" {
		return "", false
	}
	return keep, true
}

// attachTextFilter installs the DSML filter on the live driver.
//
// A driver that is not the acp driver means the bridge was reshaped
// under us; the session still works, it just shows the DSML markup.
// Tolerating that beats failing the spawn.
func (s *Starter) attachTextFilter(a *agent.Agent) {
	drv, ok := a.Driver().(*acp.DriverHandle)
	if !ok {
		slog.Info("[kiro] driver type assert failed; DSML filter disabled",
			"type", fmt.Sprintf("%T", a.Driver()))
		return
	}
	drv.SetTextFilter(stripDSML)
}
