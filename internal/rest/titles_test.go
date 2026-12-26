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
