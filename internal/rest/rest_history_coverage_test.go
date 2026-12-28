package rest_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/portability"
)

func TestHistoryRevisionTombstoneAndRestoreErrors(t *testing.T) {
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	newStore := func() *revisionStore {
		st := newRevisionStore()
		st.revisions = []core.Revision{
			{NoteID: "n", Revision: 2, Op: core.RevisionUpdate, Title: "v2", Body: "two", Created: base, Updated: base},
			{NoteID: "n", Revision: 1, Op: core.RevisionCreate, Title: "v1", Body: "one", Created: base, Updated: base},
		}
		return st
	}

	for _, tc := range []struct {
		name string
		op   string
		path string
		want int
	}{
		{"history store", "ListRevisions", "/api/notes/n/history", http.StatusInternalServerError},
		{"history page store", "ListRevisionsBefore", "/api/notes/n/history?before=2", http.StatusInternalServerError},
		{"revision store", "GetRevision", "/api/notes/n/history/1", http.StatusInternalServerError},
		{"tombstones store", "ListTombstones", "/api/tombstones", http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newStore()
			st.fail = map[string]bool{tc.op: true}
			rec := httptest.NewRecorder()
			newAPIWithStore(st).ServeHTTP(rec, httptest.NewRequest("GET", tc.path, nil))
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}

	rec := httptest.NewRecorder()
	newAPIWithStore(newStore()).ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/n/history/99", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing revision status = %d", rec.Code)
	}

	for _, path := range []string{"/api/tombstones?limit=-1", "/api/tombstones?limit=nope"} {
		rec = httptest.NewRecorder()
		newAPIWithStore(newStore()).ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400", path, rec.Code)
		}
	}
	rec = httptest.NewRecorder()
	newAPI().ServeHTTP(rec, httptest.NewRequest("GET", "/api/tombstones", nil))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("unconfigured tombstones status = %d", rec.Code)
	}

	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"negative", `{"revision":-1}`, http.StatusBadRequest},
		{"wrong type", `{"revision":"one"}`, http.StatusBadRequest},
		{"oversized", strings.Repeat(" ", 5000), http.StatusBadRequest},
	} {
		t.Run("restore "+tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/api/notes/n/restore", strings.NewReader(tc.body))
			newAPIWithStore(newStore()).ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}

	st := newStore()
	st.fail = map[string]bool{"GetRevision": true}
	rec = httptest.NewRecorder()
	newAPIWithStore(st).ServeHTTP(rec, httptest.NewRequest("POST", "/api/notes/n/restore", strings.NewReader(`{"revision":1}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("restore store error status = %d", rec.Code)
	}

	st = newStore()
	rec = httptest.NewRecorder()
	newAPIWithStore(st).ServeHTTP(rec, httptest.NewRequest("POST", "/api/notes/n/restore", strings.NewReader(`{"revision":99}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing restore revision status = %d", rec.Code)
	}
}

func TestExportValidationAndFallbacks(t *testing.T) {
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	st := newMem()
	st.notes["n"] = core.Note{ID: "n", Title: "Note", Body: "body", Created: base, Updated: base}
	api := newAPIWithStore(st)

	for _, path := range []string{
		"/api/export?format=xml",
		"/api/export?limit=-1",
		"/api/export?limit=nope",
		"/api/export?id=n&revision=1&project=p",
		"/api/export?created_after=yesterday",
	} {
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400: %s", path, rec.Code, rec.Body.String())
		}
	}

	for _, path := range []string{"/api/export?id=n", "/api/export?include=history"} {
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d: %s", path, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/export?id=missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing export id status = %d", rec.Code)
	}

	for _, tc := range []struct {
		name string
		fail map[string]bool
		path string
	}{
		{"list page", map[string]bool{"ListFiltered": true}, "/api/export"},
		{"revision", map[string]bool{"GetRevision": true}, "/api/export?id=n&revision=1"},
		{"history revisions", map[string]bool{"ListRevisionsAfter": true}, "/api/export?id=n&include=history"},
		{"tombstone", map[string]bool{"GetTombstone": true}, "/api/export?id=n&include=history"},
		{"all tombstones", map[string]bool{"ListTombstonesAfter": true}, "/api/export?include=history"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rst := newRevisionStore()
			rst.fail = tc.fail
			if tc.name == "list page" {
				rst.memStore.fail = tc.fail
			}
			rst.revisions = []core.Revision{{NoteID: "n", Revision: 1, Op: core.RevisionCreate, Title: "Note", Body: "body"}}
			rec := httptest.NewRecorder()
			newAPIWithStore(rst).ServeHTTP(rec, httptest.NewRequest("GET", tc.path, nil))
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestExportHistoryPagingAndTombstonePaging(t *testing.T) {
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st := newRevisionStore()
	st.revisions = make([]core.Revision, 0, core.MaxListLimit+3)
	for i := core.MaxListLimit + 1; i >= 1; i-- {
		st.revisions = append(st.revisions, core.Revision{
			NoteID: "long", Revision: int64(i), Op: core.RevisionUpdate,
			Title: "Long", Body: "body", Created: base, Updated: base,
		})
	}
	st.stones = []core.Tombstone{
		{NoteID: "gone-a", Project: "p", Title: "Gone", Revision: 1, DeletedAt: base},
		{NoteID: "gone-b", Project: "q", Title: "Gone", Revision: 1, DeletedAt: base},
	}
	st.revisions = append(st.revisions,
		core.Revision{NoteID: "gone-a", Revision: 1, Op: core.RevisionDelete, Project: "p", Title: "Gone", Body: "x", Created: base, Updated: base},
		core.Revision{NoteID: "gone-b", Revision: 1, Op: core.RevisionDelete, Project: "q", Title: "Gone", Body: "x", Created: base, Updated: base},
	)
	api := newAPIWithStore(st)

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/export?id=long&include=history", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("paged history status = %d: %s", rec.Code, rec.Body.String())
	}
	records, err := portability.ReadJSONL(strings.NewReader(rec.Body.String()))
	if err != nil || len(records) != core.MaxListLimit+1 {
		t.Fatalf("paged records = %d, %v", len(records), err)
	}

	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/export?include=history&project=p", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("tombstone history status = %d: %s", rec.Code, rec.Body.String())
	}
	records, err = portability.ReadJSONL(strings.NewReader(rec.Body.String()))
	if err != nil {
		t.Fatal(err)
	}
	var stoneA, stoneB int
	for _, r := range records {
		if r.Kind == portability.KindTombstone {
			switch r.ID {
			case "gone-a":
				stoneA++
			case "gone-b":
				stoneB++
			}
		}
	}
	if stoneA != 1 || stoneB != 0 {
		t.Fatalf("project-filtered tombstones: a=%d b=%d", stoneA, stoneB)
	}
}

func TestImportMarkdownAndConflictResponse(t *testing.T) {
	base := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	bundle := portability.Markdown([]portability.Record{{
		Version: portability.FormatVersion, ID: "from-md", Title: "From Markdown",
		Body: "body", Created: base, Updated: base,
	}})
	raw, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}

	api := newAPI()
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("POST", "/api/import?format=markdown&dry_run=true", strings.NewReader(string(raw))))
	if rec.Code != http.StatusOK {
		t.Fatalf("markdown dry-run status = %d: %s", rec.Code, rec.Body.String())
	}
	var result map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result["dry_run"] != true || result["would"].(map[string]any)["imported"] != float64(1) {
		t.Fatalf("dry-run result = %v", result)
	}

	for _, tc := range []struct {
		name string
		path string
		body string
		want int
	}{
		{"bad markdown json", "/api/import?format=markdown", `{`, http.StatusBadRequest},
		{"bad markdown bundle", "/api/import?format=markdown", `{"manifest":[{"id":"x"}],"files":{}}`, http.StatusBadRequest},
		{"bad jsonl", "/api/import", `{`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			api.ServeHTTP(rec, httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body)))
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}

	line := `{"version":1,"id":"dupe","title":"Dupe","body":"one","created":"2026-01-01T00:00:00Z","updated":"2026-01-01T00:00:00Z"}` + "\n"
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("POST", "/api/import", strings.NewReader(line)))
	if rec.Code != http.StatusOK {
		t.Fatalf("seed import status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("POST", "/api/import?policy=fail", strings.NewReader(line)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("conflict result: %v", err)
	}
}

func TestPurgeRevisionsEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"valid", `{"before":"2026-01-01T00:00:00Z"}`, http.StatusOK},
		{"bad json", `{`, http.StatusBadRequest},
		{"bad timestamp", `{"before":"yesterday"}`, http.StatusBadRequest},
		{"dry run", `{"before":"2026-01-01T00:00:00Z","dry_run":true}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/api/revisions/purge", strings.NewReader(tc.body))
			newAPIWithStore(newRevisionStore()).ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}

	rec := httptest.NewRecorder()
	newAPI().ServeHTTP(rec, httptest.NewRequest("POST", "/api/revisions/purge", strings.NewReader(`{"before":"2026-01-01T00:00:00Z"}`)))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("unconfigured purge status = %d", rec.Code)
	}

	st := newRevisionStore()
	st.fail = map[string]bool{"PurgeRevisions": true}
	rec = httptest.NewRecorder()
	newAPIWithStore(st).ServeHTTP(rec, httptest.NewRequest("POST", "/api/revisions/purge", strings.NewReader(`{"before":"2026-01-01T00:00:00Z"}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("purge store error status = %d", rec.Code)
	}
}

// TestQueryValidationRejectsBadNumbers verifies API-5: malformed or
// negative limit/offset values are client errors, not silent defaults.
func TestQueryValidationRejectsBadNumbers(t *testing.T) {
	for _, path := range []string{
		"/api/search?q=x&limit=abc",
		"/api/search?q=x&limit=-1",
		"/api/titles?limit=abc",
		"/api/notes?limit=abc",
		"/api/notes?offset=abc",
		"/api/notes?limit=-3",
		"/api/notes/n1/suggestions?limit=abc",
		"/api/export?limit=abc",
	} {
		rec := httptest.NewRecorder()
		newAPI().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400: %s", path, rec.Code, rec.Body.String())
		}
	}
}
