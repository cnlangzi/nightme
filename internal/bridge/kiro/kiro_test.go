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

// TestDSMLFilter_KeepsProseBeforeMarker: the prose before the marker
// is the reply; the marker and everything after it are markup.
func TestDSMLFilter_KeepsProseBeforeMarker(t *testing.T) {
	f := newDSMLFilter()
	keep, ok := f.filter("prose.\n\n<｜DSML｜function_calls")
	if !ok {
		t.Fatal("filter ok = false, want true (the chunk carries prose)")
	}
	if keep != "prose.\n\n" {
		t.Errorf("keep = %q, want %q", keep, "prose.\n\n")
	}
}

// TestDSMLFilter_DropsMarkupOnlyChunk: a chunk that holds nothing but
// the marker carries no prose, so it is dropped whole.
func TestDSMLFilter_DropsMarkupOnlyChunk(t *testing.T) {
	f := newDSMLFilter()
	keep, ok := f.filter("\n\n<｜DSML｜function_calls")
	if ok {
		t.Errorf("filter ok = true, want false (the chunk carries no prose)")
	}
	if keep != "" {
		t.Errorf("keep = %q, want empty", keep)
	}
}

// TestDSMLFilter_KeepsTextWithoutMarker: text the models wrote
// without a tool call passes through untouched.
func TestDSMLFilter_KeepsTextWithoutMarker(t *testing.T) {
	f := newDSMLFilter()
	const text = "A plain reply with no tool call."
	keep, ok := f.filter(text)
	if !ok {
		t.Fatal("filter ok = false, want true")
	}
	if keep != text {
		t.Errorf("keep = %q, want %q", keep, text)
	}
}

// TestDSMLFilter_KeepsTextWithASCIIPipe: the ASCII pipe is not the
// marker — a reply that mentions one is prose.
func TestDSMLFilter_KeepsTextWithASCIIPipe(t *testing.T) {
	f := newDSMLFilter()
	const text = "Use the pipe character | in the output."
	keep, ok := f.filter(text)
	if !ok {
		t.Fatal("filter ok = false, want true")
	}
	if keep != text {
		t.Errorf("keep = %q, want %q", keep, text)
	}
}

// TestDSMLFilter_TruncatesAtFirstMarker: only the first marker ends
// the prose; the rest of the chunk is markup either way.
func TestDSMLFilter_TruncatesAtFirstMarker(t *testing.T) {
	f := newDSMLFilter()
	keep, ok := f.filter("prose<｜DSML｜a<｜DSML｜b")
	if !ok {
		t.Fatal("filter ok = false, want true")
	}
	if keep != "prose" {
		t.Errorf("keep = %q, want %q", keep, "prose")
	}
}

// TestDSMLFilter_StreamingShape: the models stream the reply in
// pieces and put the marker in the last one. The earlier pieces are
// prose and pass through; the last one keeps its prose and loses the
// marker.
func TestDSMLFilter_StreamingShape(t *testing.T) {
	f := newDSMLFilter()
	pieces := []string{
		"I'll create the",
		" file `probe.txt` with the word \"x\" inside it.\n\n<｜DSML｜function_calls",
	}
	var kept []string
	for _, piece := range pieces {
		keep, ok := f.filter(piece)
		if !ok {
			t.Fatalf("filter(%q) dropped a piece that carries prose", piece)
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

// TestDSMLFilter_MarkerSplitAcrossChunks: the server chooses where to
// cut a chunk, so the marker can land across a boundary — and then
// neither half contains it. The filter holds the fragment back and
// re-checks it against the next chunk.
//
// The splits are rune boundaries: a chunk's text is a JSON string,
// so it is always valid UTF-8 and a cut can never land inside the
// fullwidth vertical line.
func TestDSMLFilter_MarkerSplitAcrossChunks(t *testing.T) {
	runes := []rune(dsmlMarker)
	for split := 1; split < len(runes); split++ {
		f := newDSMLFilter()
		head := "prose." + string(runes[:split])
		tail := string(runes[split:]) + "function_calls"

		keep, ok := f.filter(head)
		if strings.Contains(keep, "DSML") {
			t.Errorf("split %d: keep = %q, want the marker held back", split, keep)
		}
		keep, ok = f.filter(tail)
		if ok && strings.Contains(keep, "DSML") {
			t.Errorf("split %d: keep = %q, want the marker stripped", split, keep)
		}
		joined := keep
		if joined == "" {
			// The whole chunk was markup — the prose lives in the
			// first half, which the filter already released.
			joined = "prose."
		}
		if strings.Contains(joined, "DSML") {
			t.Errorf("split %d: the marker reached the reply: %q", split, joined)
		}
	}
}

// TestDSMLFilter_HeldFragmentIsDeliveredWithTheNextChunk: a fragment
// that turns out not to be a marker is prose, and it reaches the
// reply — one chunk later.
func TestDSMLFilter_HeldFragmentIsDeliveredWithTheNextChunk(t *testing.T) {
	f := newDSMLFilter()
	keep, ok := f.filter("a <")
	if !ok {
		t.Fatal("filter ok = false, want true")
	}
	if keep != "a " {
		t.Errorf("keep = %q, want %q (the fragment is held back)", keep, "a ")
	}
	keep, ok = f.filter(" b")
	if !ok {
		t.Fatal("filter ok = false, want true")
	}
	if keep != "< b" {
		t.Errorf("keep = %q, want %q (the held fragment rides along)", keep, "< b")
	}
}

// TestDSMLFilter_FreshFilterHasNoHeldFragment: the bridge installs a
// fresh filter per session, so a fragment held back at the end of one
// session does not leak into the next.
func TestDSMLFilter_FreshFilterHasNoHeldFragment(t *testing.T) {
	first := newDSMLFilter()
	first.filter("a <")

	second := newDSMLFilter()
	keep, ok := second.filter("b")
	if !ok {
		t.Fatal("filter ok = false, want true")
	}
	if keep != "b" {
		t.Errorf("keep = %q, want %q (a fresh filter holds nothing)", keep, "b")
	}
}
