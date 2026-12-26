package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/davasorus/engram/internal/core"
)

func TestEditPageCarriesInitialSnapshot(t *testing.T) {
	s, err := New(core.NewEngine(&ms{n: map[string]core.Note{
		"x": {ID: "x", Title: "T", Body: "hello", Tags: []string{"a", "b"}, Frontmatter: map[string]any{"type": "note"}},
	}}, fe{}))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/edit/x", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{`data-etag=`, `data-initial=`, `aria-label="Note title"`, `role="listbox"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("edit page missing %q", want)
		}
	}
}

func TestViewInvalidIDReturns400(t *testing.T) {
	s, err := New(core.NewEngine(&ms{n: map[string]core.Note{}}, fe{}))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/note/..%2F..%2Fetc", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestEditInvalidIDReturns400(t *testing.T) {
	s, err := New(core.NewEngine(&ms{n: map[string]core.Note{}}, fe{}))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/edit/..%2F..%2Fetc", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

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
