package messages

import "testing"

func TestEncodeDecodeQuestionPicks(t *testing.T) {
	in := []QuestionPick{
		{ID: "q1", Selected: []string{"A"}},
		{ID: "q2", Selected: []string{}},
		{ID: "q3", Selected: []string{}, Custom: "typed outside options"},
	}
	s := EncodeQuestionPicks(in)
	got, err := DecodeQuestionPicks(s)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got == nil {
		t.Fatalf("decode nil; encode = %q", s)
	}
	if len(got) != 3 || got[0].ID != "q1" || len(got[0].Selected) != 1 || got[0].Selected[0] != "A" {
		t.Errorf("got = %+v", got)
	}
	if len(got[1].Selected) != 0 {
		t.Errorf("skip pick selected = %v", got[1].Selected)
	}
	if got[2].Custom != "typed outside options" || len(got[2].Selected) != 0 {
		t.Errorf("custom pick = %+v", got[2])
	}
}

func TestDecodeQuestionPicks_PlainLabel(t *testing.T) {
	got, err := DecodeQuestionPicks("仅 REPL 启动(裸 nightme)")
	if err != nil {
		t.Fatalf("plain label error = %v", err)
	}
	if got != nil {
		t.Fatal("plain label must not decode as batch")
	}
}

func TestDecodeQuestionPicks_Corrupt(t *testing.T) {
	_, err := DecodeQuestionPicks(QuestionBatchPrefix + "{")
	if err == nil {
		t.Fatal("want error for prefix plus invalid JSON")
	}
}

func TestParseStoredQuestionPick(t *testing.T) {
	if p := ParseStoredQuestionPick("q1", ""); len(p.Selected) != 0 || p.Custom != "" {
		t.Errorf("skip = %+v", p)
	}
	if p := ParseStoredQuestionPick("q1", "A"); len(p.Selected) != 1 || p.Selected[0] != "A" {
		t.Errorf("option = %+v", p)
	}
	if p := ParseStoredQuestionPick("q1", StoreQuestionCustom("typed")); p.Custom != "typed" || len(p.Selected) != 0 {
		t.Errorf("custom = %+v", p)
	}
}

func TestStoreQuestionMulti_RoundTrip(t *testing.T) {
	stored := StoreQuestionMulti([]string{"a", "b"}, "x")
	p := ParseStoredQuestionPick("q", stored)
	if p.ID != "q" {
		t.Errorf("id = %q", p.ID)
	}
	if len(p.Selected) != 2 || p.Selected[0] != "a" || p.Selected[1] != "b" {
		t.Errorf("selected = %v", p.Selected)
	}
	if p.Custom != "x" {
		t.Errorf("custom = %q", p.Custom)
	}
}

func TestParseStoredQuestionPick_MultiSlotWithoutCustom(t *testing.T) {
	p := ParseStoredQuestionPick("q", StoreQuestionMulti([]string{"a"}, ""))
	if len(p.Selected) != 1 || p.Selected[0] != "a" {
		t.Errorf("selected = %v", p.Selected)
	}
	if p.Custom != "" {
		t.Errorf("custom = %q", p.Custom)
	}
}

func TestParseStoredQuestionPick_MultiSlotDeduplicates(t *testing.T) {
	p := ParseStoredQuestionPick("q", StoreQuestionMulti([]string{"a", "b", "a"}, ""))
	if len(p.Selected) != 2 || p.Selected[0] != "a" || p.Selected[1] != "b" {
		t.Errorf("selected = %v", p.Selected)
	}
}

func TestParseStoredQuestionPick_MultiSlotCorrupt(t *testing.T) {
	p := ParseStoredQuestionPick("q", QuestionMultiPrefix+"{")
	if len(p.Selected) != 0 || p.Custom != "" {
		t.Errorf("corrupt multi slot = %+v", p)
	}
}

func TestToggleQuestionSelection(t *testing.T) {
	selected := ToggleQuestionSelection(nil, "a")
	if len(selected) != 1 || selected[0] != "a" {
		t.Errorf("add = %v", selected)
	}
	selected = ToggleQuestionSelection(selected, "b")
	if len(selected) != 2 || selected[0] != "a" || selected[1] != "b" {
		t.Errorf("add second = %v", selected)
	}
	selected = ToggleQuestionSelection(selected, "a")
	if len(selected) != 1 || selected[0] != "b" {
		t.Errorf("remove = %v", selected)
	}
	selected = ToggleQuestionSelection(selected, "a")
	if len(selected) != 2 || selected[0] != "b" || selected[1] != "a" {
		t.Errorf("re-add = %v", selected)
	}
}

func TestNarrowQuestionPicks(t *testing.T) {
	questions := []ChoiceQuestion{
		{ID: "q1", Multi: true},
		{ID: "q2"},
	}
	picks := []QuestionPick{
		{ID: "q1", Selected: []string{"a", "b"}},
		{ID: "q2", Selected: []string{"x", "y"}},
	}
	if !NarrowQuestionPicks(questions, picks) {
		t.Fatal("want narrowed")
	}
	if len(picks[0].Selected) != 2 {
		t.Errorf("multi pick = %v", picks[0].Selected)
	}
	if len(picks[1].Selected) != 1 || picks[1].Selected[0] != "x" {
		t.Errorf("single pick = %v", picks[1].Selected)
	}
}
