package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

type historyStore struct {
	*ms
	revisions []core.Revision
	gotLimit  int
	histErr   error
}

func (s *historyStore) ListRevisions(_ context.Context, noteID string, limit int) ([]core.Revision, error) {
	s.gotLimit = limit
	if s.histErr != nil {
		return nil, s.histErr
	}
	out := make([]core.Revision, 0, len(s.revisions))
	for _, rev := range s.revisions {
		if rev.NoteID == "" || rev.NoteID == noteID {
			out = append(out, rev)
		}
	}
	return out, nil
}

func (s *historyStore) GetRevision(context.Context, string, int64) (*core.Revision, error) {
	return nil, nil
}
func (s *historyStore) ListTombstones(context.Context, int) ([]core.Tombstone, error) {
	return nil, nil
}
func (s *historyStore) PurgeRevisions(context.Context, time.Time) (int, error) { return 0, nil }

func newHistoryServer(t *testing.T, store core.Store) http.Handler {
	t.Helper()
	s, err := New(core.NewEngine(store, fe{}))
	if err != nil {
		t.Fatal(err)
	}
	return s.Routes()
}

func TestViewLinksToHistory(t *testing.T) {
	mux := newHistoryServer(t, &ms{n: map[string]core.Note{
		"engram/roadmap": {ID: "engram/roadmap", Project: "engram", Title: "Roadmap", Body: "body"},
	}})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/note/engram/roadmap", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `href="/history/engram/roadmap"`) {
		t.Errorf("view missing history link: %s", rec.Body.String())
	}
}

func TestHistory_RendersRevisionRows(t *testing.T) {
	created := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	store := &historyStore{
		ms: &ms{n: map[string]core.Note{
			"engram/roadmap": {ID: "engram/roadmap", Project: "engram", Title: "Roadmap", Body: "body"},
		}},
		revisions: []core.Revision{
			{NoteID: "engram/roadmap", Revision: 2, Op: core.RevisionUpdate, Title: "Roadmap v2", ContentHash: "hash2", Created: created},
			{NoteID: "engram/roadmap", Revision: 1, Op: core.RevisionCreate, Title: "Roadmap v1", ContentHash: "hash1", Created: created.Add(-time.Hour)},
		},
	}
	mux := newHistoryServer(t, store)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/history/engram/roadmap", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	if store.gotLimit != webHistoryLimit {
		t.Errorf("history limit = %d, want %d", store.gotLimit, webHistoryLimit)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`href="/note/engram/roadmap"`,
		`href="/revision/engram/roadmap?revision=2"`,
		`>2</a>`,
		`rev-op-update`,
		`rev-op-create`,
		`Roadmap v2`,
		`Roadmap v1`,
		`>hash2</code>`,
		`>hash1</code>`,
		`2026-03-04 05:06:07`,
		`data-note-id="engram/roadmap"`,
		`data-revision="2"`,
		`data-revision="1"`,
		`class="restorebtn"`,
		`>view</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("history page missing %q", want)
		}
	}
}

func TestHistory_EscapesRevisionTitle(t *testing.T) {
	store := &historyStore{
		ms: &ms{n: map[string]core.Note{"n1": {ID: "n1", Title: "Note", Body: "body"}}},
		revisions: []core.Revision{{
			NoteID: "n1", Revision: 1, Op: core.RevisionCreate,
			Title: "<script>alert(1)</script>", ContentHash: "h", Created: time.Unix(0, 0).UTC(),
		}},
	}
	mux := newHistoryServer(t, store)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/history/n1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "<script>alert(1)</script>") {
		t.Fatalf("revision title was not escaped: %s", rec.Body.String())
	}
}

func TestHistory_UnavailableWhenStoreHasNoRevisions(t *testing.T) {
	mux := newHistoryServer(t, &ms{n: map[string]core.Note{
		"n1": {ID: "n1", Title: "Note", Body: "body"},
	}})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/history/n1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Revision history is not available") {
		t.Errorf("expected unavailable message, got: %s", rec.Body.String())
	}
}

func TestHistory_Empty(t *testing.T) {
	store := &historyStore{ms: &ms{n: map[string]core.Note{
		"n1": {ID: "n1", Title: "Note", Body: "body"},
	}}}
	mux := newHistoryServer(t, store)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/history/n1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "No revisions recorded") {
		t.Errorf("expected empty history message, got: %s", rec.Body.String())
	}
}

func TestHistory_NotFound(t *testing.T) {
	mux := newHistoryServer(t, &historyStore{ms: &ms{n: map[string]core.Note{}}})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/history/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestHistory_StoreError(t *testing.T) {
	mux := newHistoryServer(t, &historyStore{ms: &ms{err: errTest}})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/history/n1", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("backend error leaked: %s", rec.Body.String())
	}
}

var errTest = &testError{"secret db failure"}

type testError struct{ msg string }

func (e *testError) Error() string { return e.msg }
