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
