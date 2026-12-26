package rest_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/davasorus/engram/internal/core"
)

func TestConditionalWriteConflictIncludesServerNote(t *testing.T) {
	api := newAPI()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/notes", strings.NewReader(`{"title":"Conflict Note","body":"one"}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create = %d: %s", rec.Code, rec.Body.String())
	}
	var created core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/notes/"+created.ID, nil))
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}

	// Update once so the original ETag is stale, then replay it.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/notes", strings.NewReader(
		`{"id":"`+created.ID+`","title":"Conflict Note","body":"two"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-Match", etag)
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("first update = %d: %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/notes", strings.NewReader(
		`{"id":"`+created.ID+`","title":"Conflict Note","body":"three"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-Match", etag)
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale update = %d: %s", rec.Code, rec.Body.String())
	}
	var conflict struct {
		Error string    `json:"error"`
		Note  core.Note `json:"note"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &conflict); err != nil {
		t.Fatalf("conflict body: %v", err)
	}
	if conflict.Note.ID != created.ID || conflict.Note.Body != "two" {
		t.Fatalf("conflict did not include current server note: %s", rec.Body.String())
	}
	if conflict.Note.ETag == "" {
		t.Fatal("server note in conflict response has no ETag")
	}
}
