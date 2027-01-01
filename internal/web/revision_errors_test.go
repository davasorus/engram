package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/davasorus/engram/internal/core"
)

// failingRevisionStore injects failures into individual history lookups.
type failingRevisionStore struct {
	*revisionStore
	getErr, beforeErr, listErr, stoneErr error
}

func (s *failingRevisionStore) GetRevision(ctx context.Context, id string, revision int64) (*core.Revision, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.revisionStore.GetRevision(ctx, id, revision)
}

func (s *failingRevisionStore) ListRevisionsBefore(ctx context.Context, id string, before int64, limit int) ([]core.Revision, error) {
	if s.beforeErr != nil {
		return nil, s.beforeErr
	}
	return s.revisionStore.ListRevisionsBefore(ctx, id, before, limit)
}

func (s *failingRevisionStore) ListRevisions(ctx context.Context, id string, limit int) ([]core.Revision, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.revisionStore.ListRevisions(ctx, id, limit)
}

func (s *failingRevisionStore) GetTombstone(ctx context.Context, id string) (*core.Tombstone, error) {
	if s.stoneErr != nil {
		return nil, s.stoneErr
	}
	return s.revisionStore.GetTombstone(ctx, id)
}

func TestRevisionPagesErrorPaths(t *testing.T) {
	live := map[string]core.Note{"live": {ID: "live", Title: "Live", Body: "body"}}
	liveRev := core.Revision{NoteID: "live", Revision: 2, Title: "Live", Body: "body"}
	stone := &core.Tombstone{NoteID: "gone", Title: "Gone", Revision: 3}
	goneRev := core.Revision{NoteID: "gone", Revision: 3, Title: "Gone", Body: "body"}

	tests := []struct {
		name  string
		path  string
		setup func(*failingRevisionStore)
		want  int
	}{
		{"revision lookup fails", "/revision/live", func(s *failingRevisionStore) { s.getErr = errTest }, http.StatusInternalServerError},
		{"revision missing", "/revision/live?revision=9", nil, http.StatusNotFound},
		{"revision note read fails", "/revision/live", func(s *failingRevisionStore) { s.err = errTest }, http.StatusInternalServerError},
		{"previous revision fails", "/revision/live", func(s *failingRevisionStore) { s.beforeErr = errTest }, http.StatusInternalServerError},
		{"deleted read fails", "/deleted/gone", func(s *failingRevisionStore) { s.err = errTest }, http.StatusInternalServerError},
		{"deleted tombstone fails", "/deleted/gone", func(s *failingRevisionStore) { s.stoneErr = errTest }, http.StatusInternalServerError},
		{"deleted without tombstone", "/deleted/never", nil, http.StatusNotFound},
		{"deleted bad revision", "/deleted/gone?revision=nope", nil, http.StatusBadRequest},
		{"deleted revision fails", "/deleted/gone", func(s *failingRevisionStore) { s.getErr = errTest }, http.StatusInternalServerError},
		{"deleted revision missing", "/deleted/gone?revision=9", nil, http.StatusNotFound},
		{"deleted history tombstone fails", "/history/gone", func(s *failingRevisionStore) { s.stoneErr = errTest }, http.StatusInternalServerError},
		{"deleted history list fails", "/history/gone", func(s *failingRevisionStore) { s.listErr = errTest }, http.StatusInternalServerError},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := &failingRevisionStore{revisionStore: &revisionStore{
				ms:        &ms{n: live},
				revisions: []core.Revision{liveRev, goneRev},
				tombstone: stone,
			}}
			if tc.setup != nil {
				tc.setup(store)
			}
			rec := httptest.NewRecorder()
			newHistoryServer(t, store).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.want, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "secret") {
				t.Fatalf("backend error leaked: %s", rec.Body.String())
			}
		})
	}
}
