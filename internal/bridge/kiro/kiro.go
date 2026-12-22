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
//     markup out of the user's reply,
//   - the full-access posture: the session config option autopilot
//     is set to on once the session is open. v3 has no spawn-time
//     approval flag, and the bridge does not write ~/.kiro/.
//
// The bridge injects nothing else: no model, no provider, no
// credentials, no configuration file. Kiro picks its own model and
// credentials from the user's own configuration; nightme only reads
// the model back for display.
package kiro

import (
	"strings"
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

// dsmlPrefixes are the proper prefixes of the marker, longest first.
// A reply that ends with one of them may still grow into the marker
// in the next chunk, so the filter holds that fragment back.
//
// The prefixes are whole runes: a chunk's text is a JSON string, so
// it is always valid UTF-8 and a cut can never land inside the
// fullwidth vertical line.
var dsmlPrefixes = []string{"<｜DSML", "<｜DSM", "<｜DS", "<｜D", "<｜", "<"}

// dsmlFilter screens the deepseek models' tool-call markup out of the
// reply text.
//
// The models encode a tool call as DSML and kiro forwards the block
// verbatim as ordinary reply text, so the markup would reach the chat
// as part of the reply.
//
// The markup is a suffix of the reply's last text chunk: the prose
// comes first, the marker after it. The server chooses where to cut a
// chunk, so the filter cannot assume the marker arrives whole — a cut
// can land inside it, and then neither half contains the marker. The
// filter therefore holds back a trailing fragment that could still
// grow into the marker and re-checks it against the next chunk.
//
// A chunk that holds nothing but the marker carries no prose, so it
// is dropped rather than delivered as an empty reply.
//
// One filter serves one session: the driver applies it on the read
// pump, and the bridge installs a fresh one whenever the session is
// (re)opened.
type dsmlFilter struct {
	// pending is a trailing fragment that could still grow into the
	// marker. It is re-checked against the next chunk.
	pending string
}

// newDSMLFilter returns a filter with no held-back fragment.
func newDSMLFilter() *dsmlFilter { return &dsmlFilter{} }

// filter is the driver's TextFilter.
func (f *dsmlFilter) filter(text string) (string, bool) {
	text = f.pending + text
	f.pending = ""

	if i := strings.Index(text, dsmlMarker); i >= 0 {
		keep := text[:i]
		if strings.TrimSpace(keep) == "" {
			return "", false
		}
		return keep, true
	}

	// No marker yet: hold back a tail that could still grow into one.
	for _, prefix := range dsmlPrefixes {
		if strings.HasSuffix(text, prefix) {
			f.pending = text[len(text)-len(prefix):]
			text = text[:len(text)-len(prefix)]
			break
		}
	}
	if text == "" {
		return "", false
	}
	return text, true
}
