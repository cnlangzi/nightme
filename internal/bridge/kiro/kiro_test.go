// Package kiro — the DSML filter.
//
// The deepseek models encode a tool call as DSML and kiro forwards the
// block as ordinary reply text. The filter keeps the prose and drops
// the markup.
package kiro

import (
	"strings"
	"testing"
)

// TestDSMLMarker_Codepoints pins the marker's exact bytes. The
// models emit the fullwidth vertical line (U+FF5C), not the ASCII
// pipe — a match on "|" would never fire, and a marker that lost its
// fullwidth form would silently stop filtering.
func TestDSMLMarker_Codepoints(t *testing.T) {
	want := []rune{'<', '｜', 'D', 'S', 'M', 'L', '｜'}
	got := []rune(dsmlMarker)
	if len(got) != len(want) {
		t.Fatalf("dsmlMarker = %q (%d runes), want %q (%d runes)", dsmlMarker, len(got), string(want), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("dsmlMarker rune %d = U+%04X, want U+%04X", i, got[i], want[i])
		}
	}
}

// TestStripDSML_KeepsProseBeforeMarker: the prose before the marker
// is the reply; the marker and everything after it are markup.
func TestStripDSML_KeepsProseBeforeMarker(t *testing.T) {
	keep, ok := stripDSML("prose.\n\n<｜DSML｜function_calls")
	if !ok {
		t.Fatal("stripDSML ok = false, want true (the chunk carries prose)")
	}
	if keep != "prose.\n\n" {
		t.Errorf("keep = %q, want %q", keep, "prose.\n\n")
	}
}

// TestStripDSML_DropsMarkupOnlyChunk: a chunk that holds nothing but
// the marker carries no prose, so it is dropped whole.
func TestStripDSML_DropsMarkupOnlyChunk(t *testing.T) {
	keep, ok := stripDSML("\n\n<｜DSML｜function_calls")
	if ok {
		t.Errorf("stripDSML ok = true, want false (the chunk carries no prose)")
	}
	if keep != "" {
		t.Errorf("keep = %q, want empty", keep)
	}
}

// TestStripDSML_KeepsTextWithoutMarker: text the models wrote
// without a tool call passes through untouched.
func TestStripDSML_KeepsTextWithoutMarker(t *testing.T) {
	const text = "A plain reply with no tool call."
	keep, ok := stripDSML(text)
	if !ok {
		t.Fatal("stripDSML ok = false, want true")
	}
	if keep != text {
		t.Errorf("keep = %q, want %q", keep, text)
	}
}

// TestStripDSML_KeepsTextWithASCIIPipe: the ASCII pipe is not the
// marker — a reply that mentions one is prose.
func TestStripDSML_KeepsTextWithASCIIPipe(t *testing.T) {
	const text = "Use the pipe character | in the output."
	keep, ok := stripDSML(text)
	if !ok {
		t.Fatal("stripDSML ok = false, want true")
	}
	if keep != text {
		t.Errorf("keep = %q, want %q", keep, text)
	}
}

// TestStripDSML_TruncatesAtFirstMarker: only the first marker ends
// the prose; the rest of the chunk is markup either way.
func TestStripDSML_TruncatesAtFirstMarker(t *testing.T) {
	keep, ok := stripDSML("prose<｜DSML｜a<｜DSML｜b")
	if !ok {
		t.Fatal("stripDSML ok = false, want true")
	}
	if keep != "prose" {
		t.Errorf("keep = %q, want %q", keep, "prose")
	}
}

// TestStripDSML_StreamingShape: the models stream the reply in
// pieces and put the marker in the last one. The earlier pieces are
// prose and pass through; the last one keeps its prose and loses the
// marker.
func TestStripDSML_StreamingShape(t *testing.T) {
	pieces := []string{
		"I'll create the",
		" file `probe.txt` with the word \"x\" inside it.\n\n<｜DSML｜function_calls",
	}
	var kept []string
	for _, piece := range pieces {
		keep, ok := stripDSML(piece)
		if !ok {
			t.Fatalf("stripDSML(%q) dropped a piece that carries prose", piece)
		}
		kept = append(kept, keep)
	}
	joined := strings.Join(kept, "")
	if strings.Contains(joined, "DSML") {
		t.Errorf("joined = %q, want the marker stripped", joined)
	}
	if !strings.Contains(joined, "probe.txt") {
		t.Errorf("joined = %q, want the prose kept", joined)
	}
}
