package acp

import (
	"encoding/json"
	"strings"
	"testing"
)

// The text filter screens the reply text an agent sends as plain
// prose: markup the agent produced for itself and the user must not
// see. The filter runs before the chunk reaches the reply buffer and
// the per-turn accumulator, so neither the streamed reply nor the
// one-shot drain can leak it.

// marker is the markup the filter under test strips. The kiro bridge
// filters the DSML block; the shape of the rule is the same.
const marker = "<MARK>"

// dropAfterMarker is the filter the tests install: keep the prose
// before the marker, drop a chunk that holds nothing else.
func dropAfterMarker(text string) (string, bool) {
	keep, _, found := strings.Cut(text, marker)
	if !found {
		return text, true
	}
	if strings.TrimSpace(keep) == "" {
		return "", false
	}
	return keep, true
}

// thoughtUpdate builds the session/update params carrying an
// agent_thought_chunk.
func thoughtUpdate(text string) json.RawMessage {
	content, _ := json.Marshal(map[string]string{"type": "text", "text": text})
	params, _ := json.Marshal(map[string]any{
		"sessionId": "test-session",
		"update": map[string]any{
			"sessionUpdate": "agent_thought_chunk",
			"content":       json.RawMessage(content),
		},
	})
	return params
}

// TestTextFilter_StripsMarkupBeforeBuffering: the markup never
// reaches the reply buffer or the per-turn accumulator.
func TestTextFilter_StripsMarkupBeforeBuffering(t *testing.T) {
	d := newFlushTestDriver(t)
	d.SetTextFilter(dropAfterMarker)

	d.handleSessionUpdate(chunkUpdate("Visible prose." + marker + "hidden"))

	if got := d.TurnText(); got != "Visible prose." {
		t.Errorf("TurnText() = %q, want %q", got, "Visible prose.")
	}
	if got := d.textBuf.String(); strings.Contains(got, marker) {
		t.Errorf("textBuf = %q, want the markup stripped", got)
	}
}

// TestTextFilter_DropsMarkupOnlyChunk: a chunk that holds nothing
// but the markup carries no prose, so it is dropped whole.
func TestTextFilter_DropsMarkupOnlyChunk(t *testing.T) {
	d := newFlushTestDriver(t)
	d.SetTextFilter(dropAfterMarker)

	d.handleSessionUpdate(chunkUpdate(marker + "hidden"))

	if got := d.TurnText(); got != "" {
		t.Errorf("TurnText() = %q, want empty", got)
	}
	if got := d.textBuf.String(); got != "" {
		t.Errorf("textBuf = %q, want empty", got)
	}
}

// TestTextFilter_LeavesUnmarkedTextAlone: text the filter does not
// object to is delivered unchanged.
func TestTextFilter_LeavesUnmarkedTextAlone(t *testing.T) {
	d := newFlushTestDriver(t)
	d.SetTextFilter(dropAfterMarker)

	d.handleSessionUpdate(chunkUpdate("Plain reply."))

	if got := d.TurnText(); got != "Plain reply." {
		t.Errorf("TurnText() = %q, want %q", got, "Plain reply.")
	}
}

// TestTextFilter_NotInstalledKeepsText: a driver with no filter
// delivers every chunk as it arrived — the filter is opt-in, so the
// other bridges' replies are byte-identical to what they were.
func TestTextFilter_NotInstalledKeepsText(t *testing.T) {
	d := newFlushTestDriver(t)

	raw := "Visible prose." + marker + "hidden"
	d.handleSessionUpdate(chunkUpdate(raw))

	if got := d.TurnText(); got != raw {
		t.Errorf("TurnText() = %q, want %q", got, raw)
	}
	if got := d.textBuf.String(); got != raw {
		t.Errorf("textBuf = %q, want %q", got, raw)
	}
}

// TestTextFilter_NilRemovesFilter: SetTextFilter(nil) restores the
// unfiltered behaviour.
func TestTextFilter_NilRemovesFilter(t *testing.T) {
	d := newFlushTestDriver(t)
	d.SetTextFilter(dropAfterMarker)
	d.SetTextFilter(nil)

	raw := "Visible prose." + marker + "hidden"
	d.handleSessionUpdate(chunkUpdate(raw))

	if got := d.TurnText(); got != raw {
		t.Errorf("TurnText() = %q, want %q", got, raw)
	}
}

// TestTextFilter_LeavesThoughtStreamAlone: the reasoning stream is
// not reply text, so the filter does not see it.
func TestTextFilter_LeavesThoughtStreamAlone(t *testing.T) {
	d := newFlushTestDriver(t)
	d.SetTextFilter(dropAfterMarker)

	d.handleSessionUpdate(thoughtUpdate("thinking " + marker + "about it"))

	if got := d.thoughtBuf.String(); got != "thinking "+marker+"about it" {
		t.Errorf("thoughtBuf = %q, want the reasoning stream untouched", got)
	}
	if got := d.TurnText(); got != "" {
		t.Errorf("TurnText() = %q, want empty (reasoning is not reply text)", got)
	}
}
