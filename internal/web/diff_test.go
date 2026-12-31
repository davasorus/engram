package web

import "testing"

func TestLineDiff(t *testing.T) {
	oldText := "title\nsame\nremoved\nend"
	newText := "title\nsame\nadded\nend"
	lines, ok := lineDiff(oldText, newText)
	if !ok {
		t.Fatal("expected bounded diff")
	}
	var got []string
	for _, line := range lines {
		got = append(got, line.Kind+":"+line.Text)
	}
	want := []string{
		"context:title",
		"context:same",
		"del:removed",
		"add:added",
		"context:end",
	}
	if len(got) != len(want) {
		t.Fatalf("diff = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("diff = %v, want %v", got, want)
		}
	}
}

func TestLineDiffNumbers(t *testing.T) {
	lines, ok := lineDiff("a\nb", "a\nx\nb")
	if !ok {
		t.Fatal("expected bounded diff")
	}
	if len(lines) != 3 {
		t.Fatalf("lines = %+v", lines)
	}
	if lines[1].Kind != "add" || lines[1].OldNo != 0 || lines[1].NewNo != 2 {
		t.Errorf("insert row = %+v", lines[1])
	}
	if lines[2].OldNo != 2 || lines[2].NewNo != 3 {
		t.Errorf("context after insert = %+v", lines[2])
	}
}

func TestLineDiffTooLarge(t *testing.T) {
	text := ""
	for i := 0; i <= maxDiffLines; i++ {
		text += "line\n"
	}
	if _, ok := lineDiff(text, "small"); ok {
		t.Fatal("expected oversized diff to be refused")
	}
}
