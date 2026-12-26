package web

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/davasorus/engram/internal/core"
)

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
