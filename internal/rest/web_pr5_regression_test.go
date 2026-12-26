package rest_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/davasorus/engram/internal/core"
)

func TestTitlesReturnsLightweightPrefixMatches(t *testing.T) {
	api := newAPI()
	for _, payload := range []string{
		`{"title":"Deploy Notes","body":"one","project":"engram"}`,
		`{"title":"Deployment Guide","body":"two","project":"engram"}`,
		`{"title":"Other","body":"three","project":"other"}`,
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/notes", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		api.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("seed write = %d: %s", rec.Code, rec.Body.String())
		}
	}

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/titles?prefix=deploy&project=engram&limit=8", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("titles = %d: %s", rec.Code, rec.Body.String())
	}
	var got []core.TitleEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("entries = %d, want 2: %s", len(got), rec.Body.String())
	}
	for _, entry := range got {
		if entry.Project != "engram" || entry.ID == "" || entry.Title == "" {
			t.Fatalf("bad title entry: %+v", entry)
		}
		if strings.Contains(rec.Body.String(), `"body"`) {
			t.Fatalf("title response must not include note bodies: %s", rec.Body.String())
		}
	}
}

func TestTitlesRejectsInvalidProject(t *testing.T) {
	rec := httptest.NewRecorder()
	newAPI().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/titles?project=../etc", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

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
