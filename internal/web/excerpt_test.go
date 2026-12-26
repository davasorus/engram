package web

import (
	"strings"
	"testing"
)

func TestExcerptCutsAtRuneBoundary(t *testing.T) {
	body := "日本語のメモ"
	got := excerpt(body, 3)
	if !strings.Contains(got, "日本語") {
		t.Fatalf("excerpt = %q, want three complete runes", got)
	}
	for _, r := range got {
		if r == '�' {
			t.Fatalf("excerpt contains replacement character: %q", got)
		}
	}
}

func TestExcerptCutsMultibyteWithoutSplitting(t *testing.T) {
	got := excerpt("αβγδεζηθ", 5)
	if got != "αβγδε…" {
		t.Fatalf("excerpt = %q", got)
	}
}
