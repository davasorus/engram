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

// revisionStore supplies deterministic revision and tombstone lookups for the
// revision/deleted pages. GetRevision and ListRevisionsBefore intentionally
// implement the real store contract, including exclusive before cursors.
type revisionStore struct {
	*ms
	revisions []core.Revision
	tombstone *core.Tombstone
}

func (s *revisionStore) GetRevision(_ context.Context, noteID string, revision int64) (*core.Revision, error) {
	for _, rev := range s.revisions {
		if rev.NoteID == noteID && (revision <= 0 || rev.Revision == revision) {
			r := rev
			return &r, nil
		}
	}
	return nil, nil
}

func (s *revisionStore) ListRevisionsBefore(_ context.Context, noteID string, before int64, limit int) ([]core.Revision, error) {
	var out []core.Revision
	for _, rev := range s.revisions {
		if rev.NoteID == noteID && (before <= 0 || rev.Revision < before) {
			out = append(out, rev)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

func (s *revisionStore) ListRevisions(_ context.Context, noteID string, limit int) ([]core.Revision, error) {
	var out []core.Revision
	for _, rev := range s.revisions {
		if rev.NoteID == noteID {
			out = append(out, rev)
			if limit > 0 && len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

func (s *revisionStore) GetTombstone(_ context.Context, noteID string) (*core.Tombstone, error) {
	if s.tombstone != nil && s.tombstone.NoteID == noteID {
		return s.tombstone, nil
	}
	return nil, nil
}

func TestRevisionViewRendersSnapshotAndDiff(t *testing.T) {
	created := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	store := &revisionStore{
		ms: &ms{n: map[string]core.Note{
			"n1": {ID: "n1", Title: "Current", Body: "current"},
		}},
		revisions: []core.Revision{
			{NoteID: "n1", Revision: 2, Op: core.RevisionUpdate, Title: "Version 2", Body: "same\nnew line\nend", ContentHash: "h2", Created: created},
			{NoteID: "n1", Revision: 1, Op: core.RevisionCreate, Title: "Version 1", Body: "same\nold line\nend", ContentHash: "h1", Created: created.Add(-time.Hour)},
		},
	}
	mux := newHistoryServer(t, store)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/revision/n1?revision=2", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Revision 2",
		"Version 2",
		"Changes from revision 1",
		`class="diff-del"`,
		`class="diff-add"`,
		"old line",
		"new line",
		"Version 2",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("revision page missing %q", want)
		}
	}
}

func TestRevisionViewNoPreviousAndBadRevision(t *testing.T) {
	store := &revisionStore{
		ms: &ms{n: map[string]core.Note{"n1": {ID: "n1", Title: "Current", Body: "current"}}},
		revisions: []core.Revision{
			{NoteID: "n1", Revision: 1, Op: core.RevisionCreate, Title: "Only", Body: "body"},
		},
	}
	mux := newHistoryServer(t, store)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/revision/n1?revision=1", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "first retained revision") {
		t.Fatalf("first revision page: status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/revision/n1?revision=nope", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad revision status = %d, want 400", rec.Code)
	}
}

func TestDeletedPageRendersAndRestores(t *testing.T) {
	deleted := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	store := &revisionStore{
		ms: &ms{n: map[string]core.Note{}},
		revisions: []core.Revision{
			{NoteID: "gone", Revision: 3, Op: core.RevisionDelete, Title: "Gone", Body: "recover me", ContentHash: "h3", Created: deleted},
		},
		tombstone: &core.Tombstone{NoteID: "gone", Project: "p", Title: "Gone", Revision: 3, DeletedAt: deleted},
	}
	mux := newHistoryServer(t, store)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/deleted/gone", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Deleted",
		"Gone",
		"recover me",
		`data-note-id="gone"`,
		`data-revision="3"`,
		"restore revision 3",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("deleted page missing %q", want)
		}
	}

	// History for a deleted note renders its full revision stream with a
	// restore action rather than 404ing.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/history/gone", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("deleted history status = %d; body=%s", rec.Code, rec.Body.String())
	}
	history := rec.Body.String()
	for _, want := range []string{"Deleted", "Gone", "restore final revision", `data-revision="3"`, "rev-op-delete"} {
		if !strings.Contains(history, want) {
			t.Errorf("deleted history missing %q", want)
		}
	}
}

func TestDeletedPageLiveNoteRedirectsToCurrent(t *testing.T) {
	mux := newHistoryServer(t, &revisionStore{
		ms: &ms{n: map[string]core.Note{"live": {ID: "live", Title: "Live", Body: "body"}}},
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/deleted/live", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/note/live" {
		t.Fatalf("deleted live redirect = %d %q", rec.Code, rec.Header().Get("Location"))
	}
}
