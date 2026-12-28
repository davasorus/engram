package cliclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

// newTestClient returns a Client pointing at ts, and closes the server on test exit.
func newTestClient(t *testing.T, ts *httptest.Server) *Client {
	t.Helper()
	c := New(ts.URL)
	t.Cleanup(func() { ts.Close() })
	return c
}

func TestNewChecked(t *testing.T) {
	if _, err := NewChecked("http://localhost:8088"); err != nil {
		t.Fatalf("http URL rejected: %v", err)
	}
	if _, err := NewChecked("https://example.com/"); err != nil {
		t.Fatalf("https URL rejected: %v", err)
	}
	for _, raw := range []string{"ftp://example.com", "http://", "not a url"} {
		if _, err := NewChecked(raw); err == nil {
			t.Errorf("NewChecked(%q) unexpectedly succeeded", raw)
		}
	}
}

func TestNew_TrimsTrailingSlash(t *testing.T) {
	c := New("http://example.com/")
	if c.BaseURL != "http://example.com" {
		t.Errorf("BaseURL = %q; want http://example.com", c.BaseURL)
	}
}

func TestNew_NoTrailingSlash(t *testing.T) {
	c := New("http://example.com")
	if c.BaseURL != "http://example.com" {
		t.Errorf("BaseURL = %q; want http://example.com", c.BaseURL)
	}
}

func TestNew_DefaultTimeout(t *testing.T) {
	c := New("http://example.com")
	if c.HTTP.Timeout != 30*time.Second {
		t.Errorf("Timeout = %v; want 30s", c.HTTP.Timeout)
	}
}

func TestDo_ConnectionRefused(t *testing.T) {
	c := &Client{
		BaseURL: "http://127.0.0.1:1", // unlikely to be listening
		HTTP:    &http.Client{Timeout: 100 * time.Millisecond},
	}
	_, err := c.Health(context.Background())
	if err == nil {
		t.Fatal("expected error on connection refused")
	}
	if !strings.Contains(err.Error(), "request to") {
		t.Errorf("error = %v; want 'request to'", err)
	}
}

func TestDo_ContextTimeout(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer ts.Close()
	c := New(ts.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := c.Health(ctx)
	if err == nil {
		t.Fatal("expected context timeout error")
	}
	if !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Errorf("error = %v; want 'context deadline exceeded'", err)
	}
}

func TestDo_ContextCancellation(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer ts.Close()
	c := New(ts.URL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately
	_, err := c.Health(ctx)
	if err == nil {
		t.Fatal("expected context cancelled error")
	}
	if !strings.Contains(err.Error(), "canceled") {
		t.Errorf("error = %v; want 'canceled'", err)
	}
}

func TestDo_Non2xxJSONBody(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "bad request"})
		// ignore encode error in test
	}))
	defer ts.Close()
	c := New(ts.URL)
	_, err := c.Health(context.Background())
	if err == nil {
		t.Fatal("expected error on non-2xx")
	}
	if !strings.Contains(err.Error(), "bad request") {
		t.Errorf("error = %v; want 'bad request'", err)
	}
}

func TestDo_Non2xxNoJSONBody(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("not found"))
	}))
	defer ts.Close()
	c := New(ts.URL)
	_, err := c.Health(context.Background())
	if err == nil {
		t.Fatal("expected error on non-2xx")
	}
	if !strings.Contains(err.Error(), "404") {
		t.Errorf("error = %v; want '404'", err)
	}
}

func TestDo_2xxMalformedJSON(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not json"))
	}))
	defer ts.Close()
	c := New(ts.URL)
	_, err := c.Health(context.Background())
	if err == nil {
		t.Fatal("expected error on malformed JSON")
	}
	if !strings.Contains(err.Error(), "decode response") {
		t.Errorf("error = %v; want 'decode response'", err)
	}
}

func TestDo_NoOutput(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()
	c := New(ts.URL)
	// Delete passes out=nil; it should not error on empty body.
	err := c.do(context.Background(), http.MethodDelete, "/api/notes/id", nil, nil)
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestDo_SetsContentType(t *testing.T) {
	var gotContentType string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotContentType = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	defer ts.Close()
	c := New(ts.URL)
	_, err := c.Write(context.Background(), core.WriteInput{ID: "x", Title: "t", Body: "b"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotContentType != "application/json" {
		t.Errorf("Content-Type = %q; want application/json", gotContentType)
	}
}

func TestDo_URLPathEscape(t *testing.T) {
	var gotRequestURI string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequestURI = r.RequestURI
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	defer ts.Close()
	c := New(ts.URL)
	id := "note/with spaces&special"
	_, err := c.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	escaped := url.PathEscape(id)
	expected := "/api/notes/" + escaped
	if gotRequestURI != expected {
		t.Errorf("RequestURI = %q; want %q", gotRequestURI, expected)
	}
}

// TestProjectScopedID_EscapedSlashReachesMux pins the transport assumption
// the cliclient depends on: an escaped slash must arrive as one path value.
func TestProjectScopedID_EscapedSlashReachesMux(t *testing.T) {
	var gotID string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/notes/{id}", func(w http.ResponseWriter, r *http.Request) {
		gotID = r.PathValue("id")
		w.WriteHeader(http.StatusOK)
	})
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/notes/proj%2Fslug", nil))
	if gotID != "proj/slug" {
		t.Fatalf("PathValue(id) = %q, want %q", gotID, "proj/slug")
	}
}

func TestDo_OversizedResponse(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
		_, _ = w.Write(make([]byte, maxResponseBytes))
	}))
	c := newTestClient(t, ts)

	err := c.do(context.Background(), http.MethodGet, "/api/health", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected oversized-response error, got %v", err)
	}
}

func TestDo_ErrorResponseTruncated(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(strings.Repeat("C", maxErrorBytes*4)))
	}))
	c := newTestClient(t, ts)

	err := c.do(context.Background(), http.MethodGet, "/api/health", nil, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if len(err.Error()) > maxErrorBytes+100 {
		t.Fatalf("error text not truncated: %d bytes", len(err.Error()))
	}
}

func TestHealth(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s; want GET", r.Method)
		}
		if r.URL.Path != "/api/health" {
			t.Errorf("path = %s; want /api/health", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	out, err := c.Health(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out["status"] != "ok" {
		t.Errorf("status = %v; want ok", out["status"])
	}
}

func TestSearch_AllParams(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("q") != "hello" {
			t.Errorf("q param = %q; want hello", q.Get("q"))
		}
		if q.Get("project") != "myproj" {
			t.Errorf("project param = %q; want myproj", q.Get("project"))
		}
		if q.Get("limit") != "10" {
			t.Errorf("limit param = %q; want 10", q.Get("limit"))
		}
		if q.Get("kind") != "semantic" {
			t.Errorf("kind param = %q; want semantic", q.Get("kind"))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]core.SearchHit{})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	hits, err := c.Search(context.Background(), "myproj", "hello", 10, "semantic")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if hits == nil {
		t.Error("hits is nil; want empty slice")
	}
}

func TestSearch_MinimalParams(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("project") != "" {
			t.Errorf("project param = %q; want empty", q.Get("project"))
		}
		if q.Get("limit") != "" {
			t.Errorf("limit param = %q; want empty", q.Get("limit"))
		}
		if q.Get("kind") != "" {
			t.Errorf("kind param = %q; want empty", q.Get("kind"))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]core.SearchHit{})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	hits, err := c.Search(context.Background(), "", "query", 0, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if hits == nil {
		t.Error("hits is nil; want empty slice")
	}
}

func TestList_AllParams(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("project") != "myproj" {
			t.Errorf("project param = %q; want myproj", q.Get("project"))
		}
		if q.Get("limit") != "20" {
			t.Errorf("limit param = %q; want 20", q.Get("limit"))
		}
		if q.Get("offset") != "5" {
			t.Errorf("offset param = %q; want 5", q.Get("offset"))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]core.Note{})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	notes, err := c.List(context.Background(), "myproj", 20, 5)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if notes == nil {
		t.Error("notes is nil; want empty slice")
	}
}

func TestList_MinimalParams(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("project") != "" {
			t.Errorf("project param = %q; want empty", q.Get("project"))
		}
		if q.Get("limit") != "" {
			t.Errorf("limit param = %q; want empty", q.Get("limit"))
		}
		if q.Get("offset") != "" {
			t.Errorf("offset param = %q; want empty", q.Get("offset"))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]core.Note{})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	notes, err := c.List(context.Background(), "", 0, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if notes == nil {
		t.Error("notes is nil; want empty slice")
	}
}

func TestGet_Success(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/notes/my-id" {
			t.Errorf("path = %s; want /api/notes/my-id", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(core.Note{ID: "my-id", Title: "Test"})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	note, err := c.Get(context.Background(), "my-id")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if note == nil || note.ID != "my-id" {
		t.Errorf("ID = %q; want my-id", note.ID)
	}
}

func TestGet_NotFound(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	note, err := c.Get(context.Background(), "missing")
	if err == nil {
		t.Fatal("expected error on 404")
	}
	if note != nil {
		t.Error("note should be nil on error")
	}
}

func TestWrite_Success(t *testing.T) {
	var payload writeBody
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s; want POST", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(core.Note{ID: "new-id", Title: "Test"})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	note, err := c.Write(context.Background(), core.WriteInput{
		ID:      "new-id",
		Project: "proj",
		Title:   "Test",
		Body:    "body",
		Frontmatter: map[string]any{
			"owner": "agent",
		},
		Tags: []string{"tag1"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if note.ID != "new-id" {
		t.Errorf("ID = %q; want new-id", note.ID)
	}
	if payload.Frontmatter["owner"] != "agent" {
		t.Errorf("frontmatter was not sent: %#v", payload.Frontmatter)
	}
}

func TestWrite_Minimal(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(core.Note{ID: "x", Title: "T"})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	note, err := c.Write(context.Background(), core.WriteInput{ID: "x", Title: "T", Body: "b"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if note == nil {
		t.Fatal("note is nil; want non-nil")
	}
}

func TestPatch_Success(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			t.Errorf("method = %s; want PATCH", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(core.Note{ID: "patched-id", Title: "Updated"})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	note, err := c.Patch(context.Background(), "patched-id", "old", "new")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if note == nil {
		t.Fatal("note is nil; want non-nil")
	}
}

func TestPatch_URLPathEscape(t *testing.T) {
	var gotRequestURI string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequestURI = r.RequestURI
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	id := "note/with spaces&special"
	_, err := c.Patch(context.Background(), id, "a", "b")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	escaped := url.PathEscape(id)
	expected := "/api/notes/" + escaped
	if gotRequestURI != expected {
		t.Errorf("RequestURI = %q; want %q", gotRequestURI, expected)
	}
}

func TestDelete_Success(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("method = %s; want DELETE", r.Method)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	err := c.Delete(context.Background(), "del-id")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLinks_Success(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/notes/link-id/links" {
			t.Errorf("path = %s; want /api/notes/link-id/links", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]core.Backlink{})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	links, err := c.Links(context.Background(), "link-id")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if links == nil {
		t.Error("links is nil; want empty slice")
	}
}

func TestSuggestions_Success(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("limit") != "5" {
			t.Errorf("limit param = %q; want 5", q.Get("limit"))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]core.SearchHit{})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	hits, err := c.Suggestions(context.Background(), "sug-id", 5)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if hits == nil {
		t.Error("hits is nil; want empty slice")
	}
}

func TestSuggestions_NoLimit(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("limit") != "" {
			t.Errorf("limit param = %q; want empty", q.Get("limit"))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]core.SearchHit{})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	hits, err := c.Suggestions(context.Background(), "sug-id", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if hits == nil {
		t.Error("hits is nil; want empty slice")
	}
}

func TestSummary_Success(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(summaryResponse{Summary: "A short summary."})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	summary, err := c.Summary(context.Background(), "sum-id")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if summary != "A short summary." {
		t.Errorf("summary = %q; want 'A short summary.'", summary)
	}
}

func TestReembed_Full(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/reembed" || r.URL.RawQuery != "full=1" {
			t.Errorf("path/query = %s?%s; want /api/reembed?full=1", r.URL.Path, r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reembedResponse{Reembedded: 42})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	count, err := c.Reembed(context.Background(), true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if count != 42 {
		t.Errorf("count = %d; want 42", count)
	}
}

func TestReembed_NotFull(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/reembed" {
			t.Errorf("path = %s; want /api/reembed", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reembedResponse{Reembedded: 0})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	count, err := c.Reembed(context.Background(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if count != 0 {
		t.Errorf("count = %d; want 0", count)
	}
}

func TestStats_Success(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(core.Stats{TotalNotes: 10, TotalProjects: 2, TotalLinks: 3, NotesMissingVector: 0, UpdatedLast7Days: 5})
	}))
	defer ts.Close()
	c := newTestClient(t, ts)
	stats, err := c.Stats(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stats.TotalNotes != 10 {
		t.Errorf("TotalNotes = %d; want 10", stats.TotalNotes)
	}
	if stats.TotalLinks != 3 {
		t.Errorf("TotalLinks = %d; want 3", stats.TotalLinks)
	}
}

func TestWithTimeout(t *testing.T) {
	base := New("http://example.com")
	c := base.WithTimeout(2 * time.Minute)
	if c.BaseURL != base.BaseURL {
		t.Errorf("BaseURL = %q, want %q", c.BaseURL, base.BaseURL)
	}
	if c.HTTP.Timeout != 2*time.Minute {
		t.Errorf("Timeout = %v, want 2m", c.HTTP.Timeout)
	}
	if base.HTTP.Timeout != 30*time.Second {
		t.Errorf("WithTimeout mutated the original client: %v", base.HTTP.Timeout)
	}
}

func TestNewChecked_InvalidURL(t *testing.T) {
	if _, err := NewChecked("http://[::1"); err == nil {
		t.Fatal("expected malformed URL error")
	}
}

func TestAddFilterParams(t *testing.T) {
	createdAfter := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.FixedZone("west", -8*60*60))
	createdBefore := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	updatedAfter := time.Date(2026, 3, 4, 5, 6, 7, 999999999, time.UTC)
	updatedBefore := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	q := url.Values{}
	err := addFilterParams(q, core.NoteFilter{
		Project:       "proj",
		Tags:          []string{"one", "two"},
		CreatedAfter:  &createdAfter,
		CreatedBefore: &createdBefore,
		UpdatedAfter:  &updatedAfter,
		UpdatedBefore: &updatedBefore,
		Metadata:      map[string]any{"owner": "agent"},
	})
	if err != nil {
		t.Fatalf("addFilterParams: %v", err)
	}
	want := map[string]string{
		"project":        "proj",
		"tags":           "one,two",
		"created_after":  createdAfter.UTC().Format(time.RFC3339Nano),
		"created_before": createdBefore.UTC().Format(time.RFC3339Nano),
		"updated_after":  updatedAfter.UTC().Format(time.RFC3339Nano),
		"updated_before": updatedBefore.UTC().Format(time.RFC3339Nano),
		"metadata":       `{"owner":"agent"}`,
	}
	for key, value := range want {
		if got := q.Get(key); got != value {
			t.Errorf("%s = %q, want %q", key, got, value)
		}
	}
}

func TestAddFilterParams_Empty(t *testing.T) {
	q := url.Values{}
	if err := addFilterParams(q, core.NoteFilter{}); err != nil {
		t.Fatalf("addFilterParams: %v", err)
	}
	if len(q) != 0 {
		t.Errorf("empty filter produced query parameters: %v", q)
	}
}

func TestAddFilterParams_MetadataError(t *testing.T) {
	q := url.Values{}
	err := addFilterParams(q, core.NoteFilter{Metadata: map[string]any{"bad": make(chan int)}})
	if err == nil || !strings.Contains(err.Error(), "metadata filter") {
		t.Fatalf("expected metadata marshal error, got %v", err)
	}
}

func TestSearchFiltered_FilterError(t *testing.T) {
	c := New("http://example.com")
	_, err := c.SearchFiltered(context.Background(), SearchOptions{
		Filter: core.NoteFilter{Metadata: map[string]any{"bad": make(chan int)}},
		Query:  "q",
	})
	if err == nil {
		t.Fatal("expected filter error")
	}
}

func TestListFiltered(t *testing.T) {
	t.Run("legacy array with all filters", func(t *testing.T) {
		var got url.Values
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.URL.Query()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]core.Note{{ID: "one"}})
		}))
		defer ts.Close()

		created := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
		page, err := New(ts.URL).ListFiltered(context.Background(), ListOptions{
			Filter: core.NoteFilter{
				Project:      "proj",
				Tags:         []string{"a", "b"},
				CreatedAfter: &created,
				Metadata:     map[string]any{"k": "v"},
			},
			Limit:   25,
			Offset:  10,
			Summary: true,
		})
		if err != nil {
			t.Fatalf("ListFiltered: %v", err)
		}
		if len(page.Notes) != 1 || page.Notes[0].ID != "one" {
			t.Errorf("notes = %+v, want one note", page.Notes)
		}
		if page.NextCursor != "" {
			t.Errorf("next_cursor = %q, want empty", page.NextCursor)
		}
		for key, want := range map[string]string{
			"project": "proj", "tags": "a,b", "limit": "25", "offset": "10",
			"created_after": created.Format(time.RFC3339Nano),
			"metadata":      `{"k":"v"}`,
			"include_body":  "false",
		} {
			if got := got.Get(key); got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}
		if _, ok := got["cursor"]; ok {
			t.Error("legacy list request unexpectedly set cursor")
		}
		if got.Get("excerpt_chars") != "" {
			t.Errorf("excerpt_chars = %q, want omitted", got.Get("excerpt_chars"))
		}
	})

	t.Run("paginate envelope", func(t *testing.T) {
		var got url.Values
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.URL.Query()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(core.NotePage{Notes: []core.Note{{ID: "one"}}, NextCursor: "next"})
		}))
		defer ts.Close()

		page, err := New(ts.URL).ListFiltered(context.Background(), ListOptions{Paginate: true, Limit: 1})
		if err != nil {
			t.Fatalf("ListFiltered: %v", err)
		}
		if page.NextCursor != "next" {
			t.Errorf("next_cursor = %q, want next", page.NextCursor)
		}
		if values, ok := got["cursor"]; !ok || len(values) != 1 || values[0] != "" {
			t.Errorf("cursor = %v, want one empty value", values)
		}
	})

	t.Run("continue cursor", func(t *testing.T) {
		var got url.Values
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.URL.Query()
			_, _ = w.Write([]byte(`{"notes":[]}`))
		}))
		defer ts.Close()

		_, err := New(ts.URL).ListFiltered(context.Background(), ListOptions{Cursor: "abc"})
		if err != nil {
			t.Fatalf("ListFiltered: %v", err)
		}
		if got.Get("cursor") != "abc" {
			t.Errorf("cursor = %q, want abc", got.Get("cursor"))
		}
	})

	t.Run("filter error", func(t *testing.T) {
		_, err := New("http://example.com").ListFiltered(context.Background(), ListOptions{
			Filter: core.NoteFilter{Metadata: map[string]any{"bad": make(chan int)}},
		})
		if err == nil {
			t.Fatal("expected filter error")
		}
	})
}

func TestDo_InvalidRequest(t *testing.T) {
	c := New("http://example.com")
	err := c.do(context.Background(), http.MethodGet, "/\n", nil, nil)
	if err == nil {
		t.Fatal("expected request construction error")
	}
}

func TestWrite_MarshalError(t *testing.T) {
	c := New("http://example.com")
	note, err := c.Write(context.Background(), core.WriteInput{
		Title:       "bad",
		Frontmatter: map[string]any{"bad": make(chan int)},
	})
	if err == nil {
		t.Fatal("expected marshal error")
	}
	if note != nil {
		t.Errorf("note = %+v, want nil", note)
	}
}

func TestWrite_HTTPError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"write failed"}`))
	}))
	defer ts.Close()

	note, err := New(ts.URL).Write(context.Background(), core.WriteInput{Title: "t"})
	if err == nil {
		t.Fatal("expected HTTP error")
	}
	if note != nil {
		t.Errorf("note = %+v, want nil", note)
	}
}

func TestPatch_MarshalError(t *testing.T) {
	c := New("http://example.com")
	note, err := c.Patch(context.Background(), "id", string([]byte{0xff}), "new")
	if err == nil {
		t.Fatal("expected marshal error")
	}
	if note != nil {
		t.Errorf("note = %+v, want nil", note)
	}
}

func TestPatch_HTTPError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"patch failed"}`))
	}))
	defer ts.Close()

	note, err := New(ts.URL).Patch(context.Background(), "id", "old", "new")
	if err == nil {
		t.Fatal("expected HTTP error")
	}
	if note != nil {
		t.Errorf("note = %+v, want nil", note)
	}
}

func TestSearchFilteredPreservesFractionalTimeBounds(t *testing.T) {
	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	created := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.FixedZone("offset", -7*60*60))
	updated := time.Date(2026, 2, 3, 4, 5, 6, 987654321, time.UTC)
	_, err := New(srv.URL).SearchFiltered(context.Background(), SearchOptions{
		Filter: core.NoteFilter{
			CreatedAfter:  &created,
			UpdatedBefore: &updated,
		},
		Query: "precision",
	})
	if err != nil {
		t.Fatalf("SearchFiltered: %v", err)
	}
	if want := created.UTC().Format(time.RFC3339Nano); got.Get("created_after") != want {
		t.Errorf("created_after = %q, want %q", got.Get("created_after"), want)
	}
	if want := updated.Format(time.RFC3339Nano); got.Get("updated_before") != want {
		t.Errorf("updated_before = %q, want %q", got.Get("updated_before"), want)
	}
}

// --- revision history and portability -------------------------------------

func TestHistoryAndRestore(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/notes/n1/history":
			if r.URL.Query().Get("limit") != "10" {
				t.Errorf("limit = %q", r.URL.Query().Get("limit"))
			}
			_ = json.NewEncoder(w).Encode([]core.Revision{{NoteID: "n1", Revision: 2, Title: "v2"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/notes/n1/history/2":
			_ = json.NewEncoder(w).Encode(core.Revision{NoteID: "n1", Revision: 2, Title: "v2"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/notes/n1/restore":
			var body map[string]int64
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("restore body: %v", err)
			}
			if body["revision"] != 2 {
				t.Errorf("restore payload = %v", body)
			}
			_ = json.NewEncoder(w).Encode(core.Note{ID: "n1", Title: "v2", Created: created})
		default:
			http.NotFound(w, r)
		}
	}))
	c := newTestClient(t, ts)
	ctx := context.Background()

	revs, err := c.History(ctx, "n1", 10)
	if err != nil || len(revs) != 1 || revs[0].Revision != 2 {
		t.Fatalf("History = %+v, %v", revs, err)
	}
	rev, err := c.Revision(ctx, "n1", 2)
	if err != nil || rev.Title != "v2" {
		t.Fatalf("Revision = %+v, %v", rev, err)
	}
	n, err := c.Restore(ctx, "n1", 2)
	if err != nil || n.Title != "v2" {
		t.Fatalf("Restore = %+v, %v", n, err)
	}
}

func TestTombstonesAndPurgeHistory(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/tombstones":
			if r.URL.Query().Get("limit") != "5" {
				t.Errorf("limit = %q", r.URL.Query().Get("limit"))
			}
			_ = json.NewEncoder(w).Encode([]core.Tombstone{{NoteID: "gone", Revision: 4}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/revisions/purge":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("purge body: %v", err)
			}
			if body["before"] != "2026-01-01T00:00:00Z" {
				t.Errorf("before = %q", body["before"])
			}
			_, _ = w.Write([]byte(`{"purged":7}`))
		default:
			http.NotFound(w, r)
		}
	}))
	c := newTestClient(t, ts)
	ctx := context.Background()

	stones, err := c.Tombstones(ctx, 5)
	if err != nil || len(stones) != 1 || stones[0].NoteID != "gone" {
		t.Fatalf("Tombstones = %+v, %v", stones, err)
	}
	n, err := c.PurgeHistory(ctx, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil || n != 7 {
		t.Fatalf("PurgeHistory = %d, %v", n, err)
	}
}

func TestExportStreamsAndChecksQuery(t *testing.T) {
	var gotQuery url.Values
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte("{\"id\":\"a\"}\n"))
	}))
	c := newTestClient(t, ts)
	var buf strings.Builder
	err := c.Export(context.Background(), ExportOptions{
		Format: "jsonl", ID: "p/n", Revision: 3, Project: "p", Tags: "a,b", Limit: 9,
	}, &buf)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if buf.String() != "{\"id\":\"a\"}\n" {
		t.Fatalf("Export body = %q", buf.String())
	}
	for key, want := range map[string]string{
		"format": "jsonl", "id": "p/n", "revision": "3",
		"project": "p", "tags": "a,b", "limit": "9",
	} {
		if gotQuery.Get(key) != want {
			t.Errorf("query %s = %q, want %q", key, gotQuery.Get(key), want)
		}
	}
}

func TestExportLimitFailsBeforeCompleting(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 100)))
	}))
	c := newTestClient(t, ts)
	old := maxExportBytes
	maxExportBytes = 16
	t.Cleanup(func() { maxExportBytes = old })

	var buf strings.Builder
	err := c.Export(context.Background(), ExportOptions{Format: "jsonl"}, &buf)
	if err == nil || !strings.Contains(err.Error(), "export exceeds") {
		t.Fatalf("err = %v, want export limit", err)
	}
}

func TestImportSendsFormatPolicyAndBody(t *testing.T) {
	var gotQuery url.Values
	var gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"imported":1}`))
	}))
	c := newTestClient(t, ts)
	raw, err := c.Import(context.Background(), "jsonl", "overwrite", true, strings.NewReader("record\n"))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if string(raw) != `{"imported":1}` {
		t.Fatalf("Import result = %s", raw)
	}
	if gotQuery.Get("format") != "jsonl" || gotQuery.Get("policy") != "overwrite" || gotQuery.Get("dry_run") != "1" {
		t.Fatalf("import query = %v", gotQuery)
	}
	if gotBody != "record\n" {
		t.Fatalf("import body = %q", gotBody)
	}
}

func TestImportHTTPErrorPreservesStructuredResult(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"failed":1,"errors":[{"id":"a","error":"note already exists"}]}`))
	}))
	c := newTestClient(t, ts)
	raw, err := c.Import(context.Background(), "jsonl", "fail", false, strings.NewReader(""))
	if err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("err = %v, want HTTP 409", err)
	}
	if string(raw) != `{"failed":1,"errors":[{"id":"a","error":"note already exists"}]}` {
		t.Fatalf("raw = %s", raw)
	}
}

// --- new revision/history portability coverage -----------------------------

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// errorReadCloser returns err from every Read, exercising response-body read
// failure paths without a real network connection.
type errorReadCloser struct {
	data []byte
	err  error
}

func (r *errorReadCloser) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

func (r *errorReadCloser) Close() error { return nil }

func testResponse(status string, code int, body io.ReadCloser) *http.Response {
	return &http.Response{
		Status:     status,
		StatusCode: code,
		Header:     make(http.Header),
		Body:       body,
	}
}

func transportClient(baseURL string, rt http.RoundTripper) *Client {
	return &Client{BaseURL: baseURL, HTTP: &http.Client{Transport: rt}}
}

func TestRevision_RequestAndDecode(t *testing.T) {
	var gotMethod, gotURI string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotURI = r.RequestURI
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(core.Revision{
			NoteID: "proj/note", Revision: 3, Op: core.RevisionUpdate, Title: "v3",
		})
	}))
	c := newTestClient(t, ts)

	rev, err := c.Revision(context.Background(), "proj/note", 3)
	if err != nil {
		t.Fatalf("Revision: %v", err)
	}
	if rev == nil || rev.Revision != 3 || rev.Title != "v3" || rev.NoteID != "proj/note" {
		t.Fatalf("Revision = %+v", rev)
	}
	if gotMethod != http.MethodGet {
		t.Errorf("method = %s, want GET", gotMethod)
	}
	if want := "/api/notes/" + url.PathEscape("proj/note") + "/history/3"; gotURI != want {
		t.Errorf("RequestURI = %q, want %q", gotURI, want)
	}
}

func TestRevision_ServerError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"revision failed"}`))
	}))
	c := newTestClient(t, ts)

	rev, err := c.Revision(context.Background(), "n1", 1)
	if err == nil || !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "revision failed") {
		t.Fatalf("err = %v, want HTTP 500 with server message", err)
	}
	if rev != nil {
		t.Errorf("Revision = %+v, want nil on error", rev)
	}
}

func TestRevision_MalformedSuccessJSON(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"revision":`))
	}))
	c := newTestClient(t, ts)

	rev, err := c.Revision(context.Background(), "n1", 1)
	if err == nil || !strings.Contains(err.Error(), "decode response") {
		t.Fatalf("err = %v, want decode response error", err)
	}
	if rev != nil {
		t.Errorf("Revision = %+v, want nil on decode error", rev)
	}
}

func TestRestore_RejectsNegativeWithoutRequest(t *testing.T) {
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	c := newTestClient(t, ts)

	n, err := c.Restore(context.Background(), "n1", -1)
	if err == nil || !strings.Contains(err.Error(), "revision must not be negative") {
		t.Fatalf("err = %v, want negative revision error", err)
	}
	if n != nil {
		t.Errorf("Restore = %+v, want nil", n)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("server received %d requests, want 0", got)
	}
}

func TestRestore_RequestAndDecode(t *testing.T) {
	var gotMethod, gotPath, gotContentType string
	var payload map[string]int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode restore payload: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(core.Note{ID: "n1", Title: "restored"})
	}))
	c := newTestClient(t, ts)

	n, err := c.Restore(context.Background(), "n1", 0)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if n == nil || n.Title != "restored" {
		t.Fatalf("Restore = %+v", n)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %s, want POST", gotMethod)
	}
	if gotPath != "/api/notes/n1/restore" {
		t.Errorf("path = %q, want /api/notes/n1/restore", gotPath)
	}
	if gotContentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", gotContentType)
	}
	if payload["revision"] != 0 {
		t.Errorf("payload = %v, want revision 0", payload)
	}
}

func TestRestore_ServerError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"restore failed"}`))
	}))
	c := newTestClient(t, ts)

	n, err := c.Restore(context.Background(), "n1", 2)
	if err == nil || !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "restore failed") {
		t.Fatalf("err = %v, want HTTP 400 with server message", err)
	}
	if n != nil {
		t.Errorf("Restore = %+v, want nil on error", n)
	}
}

func TestRestore_MalformedSuccessJSON(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`not json`))
	}))
	c := newTestClient(t, ts)

	n, err := c.Restore(context.Background(), "n1", 2)
	if err == nil || !strings.Contains(err.Error(), "decode response") {
		t.Fatalf("err = %v, want decode response error", err)
	}
	if n != nil {
		t.Errorf("Restore = %+v, want nil on decode error", n)
	}
}

func TestPurgeHistory_RequestError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"purge failed"}`))
	}))
	c := newTestClient(t, ts)

	n, err := c.PurgeHistory(context.Background(), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err == nil || !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "purge failed") {
		t.Fatalf("err = %v, want HTTP 500 with server message", err)
	}
	if n != 0 {
		t.Errorf("purged = %d, want 0 on error", n)
	}
}

func TestPurgeHistory_MalformedSuccessJSON(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"purged":`))
	}))
	c := newTestClient(t, ts)

	n, err := c.PurgeHistory(context.Background(), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err == nil || !strings.Contains(err.Error(), "decode response") {
		t.Fatalf("err = %v, want decode response error", err)
	}
	if n != 0 {
		t.Errorf("purged = %d, want 0 on decode error", n)
	}
}

func TestExport_IncludeHistoryAndMethod(t *testing.T) {
	var gotMethod, gotPath string
	var gotQuery url.Values
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotQuery = r.URL.Query()
		_, _ = w.Write([]byte("history\n"))
	}))
	c := newTestClient(t, ts)

	var buf strings.Builder
	if err := c.Export(context.Background(), ExportOptions{IncludeHistory: true}, &buf); err != nil {
		t.Fatalf("Export: %v", err)
	}
	if buf.String() != "history\n" {
		t.Errorf("body = %q", buf.String())
	}
	if gotMethod != http.MethodGet {
		t.Errorf("method = %s, want GET", gotMethod)
	}
	if gotPath != "/api/export" {
		t.Errorf("path = %q, want /api/export", gotPath)
	}
	if gotQuery.Get("include") != "history" {
		t.Errorf("include = %q, want history", gotQuery.Get("include"))
	}
}

func TestExport_ServerErrors(t *testing.T) {
	t.Run("json error message", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"export failed"}`))
		}))
		c := newTestClient(t, ts)

		err := c.Export(context.Background(), ExportOptions{}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "export failed") {
			t.Fatalf("err = %v, want HTTP 500 with server message", err)
		}
	})

	t.Run("plain text body", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("bad gateway"))
		}))
		c := newTestClient(t, ts)

		err := c.Export(context.Background(), ExportOptions{}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "502") || !strings.Contains(err.Error(), "bad gateway") {
			t.Fatalf("err = %v, want HTTP 502 with body text", err)
		}
	})
}

func TestExport_TransportError(t *testing.T) {
	c := transportClient("http://example.com", roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial boom")
	}))

	err := c.Export(context.Background(), ExportOptions{}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "request to") || !strings.Contains(err.Error(), "dial boom") {
		t.Fatalf("err = %v, want wrapped transport error", err)
	}
}

func TestExport_WriterErrors(t *testing.T) {
	writerErr := errors.New("writer boom")

	t.Run("underlying writer failure", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("payload"))
		}))
		c := newTestClient(t, ts)

		err := c.Export(context.Background(), ExportOptions{}, errorWriter{err: writerErr})
		if err == nil || !errors.Is(err, writerErr) {
			t.Fatalf("err = %v, want writer error", err)
		}
	})

	t.Run("writer failure while enforcing export bound", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("x", 100)))
		}))
		c := newTestClient(t, ts)

		old := maxExportBytes
		maxExportBytes = 4
		t.Cleanup(func() { maxExportBytes = old })

		err := c.Export(context.Background(), ExportOptions{}, errorWriter{err: writerErr})
		if err == nil || !errors.Is(err, writerErr) {
			t.Fatalf("err = %v, want writer error", err)
		}
	})
}

type errorWriter struct {
	err error
}

func (w errorWriter) Write([]byte) (int, error) { return 0, w.err }

func TestExport_ResponseReadError(t *testing.T) {
	readErr := errors.New("body read boom")
	c := transportClient("http://example.com", roundTripFunc(func(*http.Request) (*http.Response, error) {
		return testResponse("200 OK", http.StatusOK, &errorReadCloser{
			data: []byte("partial"), err: readErr,
		}), nil
	}))

	var buf strings.Builder
	err := c.Export(context.Background(), ExportOptions{}, &buf)
	if err == nil || !errors.Is(err, readErr) {
		t.Fatalf("err = %v, want response read error", err)
	}
	if buf.String() != "partial" {
		t.Errorf("body = %q, want partial data before failure", buf.String())
	}
}

func TestImport_MarkdownContentType(t *testing.T) {
	var gotMethod, gotPath, gotContentType string
	var gotQuery url.Values
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		gotQuery = r.URL.Query()
		_, _ = w.Write([]byte(`{"imported":2}`))
	}))
	c := newTestClient(t, ts)

	raw, err := c.Import(context.Background(), "markdown", "", false, strings.NewReader("# note\n"))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if string(raw) != `{"imported":2}` {
		t.Errorf("raw = %s", raw)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %s, want POST", gotMethod)
	}
	if gotPath != "/api/import" {
		t.Errorf("path = %q, want /api/import", gotPath)
	}
	if gotContentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", gotContentType)
	}
	if gotQuery.Get("format") != "markdown" {
		t.Errorf("format = %q, want markdown", gotQuery.Get("format"))
	}
	if _, ok := gotQuery["policy"]; ok {
		t.Errorf("policy unexpectedly set: %v", gotQuery)
	}
	if _, ok := gotQuery["dry_run"]; ok {
		t.Errorf("dry_run unexpectedly set: %v", gotQuery)
	}
}

func TestImport_StructuredErrorWithPreservedMessage(t *testing.T) {
	const body = `{"error":"import conflict","failed":1}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(body))
	}))
	c := newTestClient(t, ts)

	raw, err := c.Import(context.Background(), "jsonl", "fail", false, strings.NewReader(""))
	if err == nil || !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), "import conflict") {
		t.Fatalf("err = %v, want HTTP 409 with server message", err)
	}
	if string(raw) != body {
		t.Fatalf("raw = %s, want preserved structured body %s", raw, body)
	}
}

func TestImport_TransportError(t *testing.T) {
	c := transportClient("http://example.com", roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial boom")
	}))

	raw, err := c.Import(context.Background(), "jsonl", "", false, strings.NewReader(""))
	if err == nil || !strings.Contains(err.Error(), "request to") || !strings.Contains(err.Error(), "dial boom") {
		t.Fatalf("err = %v, want wrapped transport error", err)
	}
	if raw != nil {
		t.Errorf("raw = %s, want nil", raw)
	}
}

func TestImport_ResponseReadError(t *testing.T) {
	readErr := errors.New("body read boom")
	c := transportClient("http://example.com", roundTripFunc(func(*http.Request) (*http.Response, error) {
		return testResponse("200 OK", http.StatusOK, &errorReadCloser{err: readErr}), nil
	}))

	raw, err := c.Import(context.Background(), "jsonl", "", false, strings.NewReader(""))
	if err == nil || !strings.Contains(err.Error(), "read response") || !errors.Is(err, readErr) {
		t.Fatalf("err = %v, want response read error", err)
	}
	if raw != nil {
		t.Errorf("raw = %s, want nil", raw)
	}
}

func TestImport_ResponseTooLarge(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
		_, _ = w.Write(make([]byte, maxResponseBytes))
	}))
	c := newTestClient(t, ts)

	raw, err := c.Import(context.Background(), "jsonl", "", false, strings.NewReader(""))
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v, want oversized-response error", err)
	}
	if raw != nil {
		t.Errorf("raw = %s, want nil", raw)
	}
}

func TestDo_ResponseReadError(t *testing.T) {
	readErr := errors.New("body read boom")
	c := transportClient("http://example.com", roundTripFunc(func(*http.Request) (*http.Response, error) {
		return testResponse("200 OK", http.StatusOK, &errorReadCloser{err: readErr}), nil
	}))

	_, err := c.Health(context.Background())
	if err == nil || !strings.Contains(err.Error(), "read response") || !errors.Is(err, readErr) {
		t.Fatalf("err = %v, want response read error", err)
	}
}

func TestPortabilityMethods_RequestConstructionErrors(t *testing.T) {
	// A control character in BaseURL makes http.NewRequestWithContext fail
	// before any transport is used.
	c := New("http://example.com/\n")
	ctx := context.Background()

	if _, err := c.Revision(ctx, "n1", 1); err == nil {
		t.Error("Revision: expected request construction error")
	}
	if _, err := c.Restore(ctx, "n1", 1); err == nil {
		t.Error("Restore: expected request construction error")
	}
	if err := c.Export(ctx, ExportOptions{}, io.Discard); err == nil {
		t.Error("Export: expected request construction error")
	}
	if _, err := c.Import(ctx, "jsonl", "", false, strings.NewReader("")); err == nil {
		t.Error("Import: expected request construction error")
	}
	if _, err := c.PurgeHistory(ctx, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Error("PurgeHistory: expected request construction error")
	}
}

func TestCLISendsAuthToken(t *testing.T) {
	t.Setenv("ENGRAM_AUTH_TOKEN", "secret")
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()
	if _, err := New(srv.URL).Health(context.Background()); err != nil {
		t.Fatalf("Health: %v", err)
	}
	if gotAuth != "Bearer secret" {
		t.Fatalf("Authorization = %q, want %q", gotAuth, "Bearer secret")
	}
}

func TestCLIOmitsAuthTokenWhenUnset(t *testing.T) {
	t.Setenv("ENGRAM_AUTH_TOKEN", "")
	var hasAuth bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hasAuth = r.Header["Authorization"]
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()
	if _, err := New(srv.URL).Health(context.Background()); err != nil {
		t.Fatalf("Health: %v", err)
	}
	if hasAuth {
		t.Fatal("Authorization header must be absent without ENGRAM_AUTH_TOKEN")
	}
}
