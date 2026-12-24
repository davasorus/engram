package rest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/rest"
)

// --- minimal in-memory Store + Embedder for handler tests ------------------

type memStore struct {
	notes map[string]core.Note
	fail  map[string]bool // operation names to fail on
}

func newMem() *memStore { return &memStore{notes: map[string]core.Note{}} }

func (m *memStore) setFail(op string) {
	if m.fail == nil {
		m.fail = map[string]bool{}
	}
	m.fail[op] = true
}

func (m *memStore) Upsert(_ context.Context, n core.Note) error {
	if m.fail["Upsert"] {
		return fmt.Errorf("store error: Upsert")
	}
	m.notes[n.ID] = n
	return nil
}
func (m *memStore) UpsertTx(_ context.Context, _ core.Tx, n core.Note) error {
	if m.fail["Upsert"] {
		return fmt.Errorf("store error: Upsert")
	}
	m.notes[n.ID] = n
	return nil
}
func (m *memStore) BeginTx(_ context.Context) (core.Tx, error) { return nil, nil }
func (m *memStore) Get(_ context.Context, id string) (*core.Note, error) {
	if m.fail["Get"] {
		return nil, fmt.Errorf("store error: Get")
	}
	n, ok := m.notes[id]
	if !ok {
		return nil, nil
	}
	return &n, nil
}
func (m *memStore) Delete(_ context.Context, id string) error {
	if m.fail["Delete"] {
		return fmt.Errorf("store error: Delete")
	}
	delete(m.notes, id)
	return nil
}
func (m *memStore) List(_ context.Context, project string, limit, offset int) ([]core.Note, error) {
	if m.fail["List"] {
		return nil, fmt.Errorf("store error: List")
	}
	var out []core.Note
	for _, n := range m.notes {
		if project != "" && n.Project != project {
			continue
		}
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if offset > len(out) {
		return nil, nil
	}
	out = out[offset:]
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (m *memStore) ListFiltered(_ context.Context, q core.ListQuery) ([]core.Note, error) {
	if m.fail["List"] {
		return nil, fmt.Errorf("store error: List")
	}
	var out []core.Note
	for _, n := range m.notes {
		if !noteMatchesFilter(n, q.Filter) {
			continue
		}
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Updated.Equal(out[j].Updated) {
			return out[i].Updated.After(out[j].Updated)
		}
		return out[i].ID > out[j].ID
	})
	if q.After != nil {
		filtered := out[:0]
		for _, n := range out {
			if n.Updated.Before(q.After.Updated) || (n.Updated.Equal(q.After.Updated) && n.ID < q.After.ID) {
				filtered = append(filtered, n)
			}
		}
		out = filtered
	} else if q.Offset > 0 {
		if q.Offset >= len(out) {
			return nil, nil
		}
		out = out[q.Offset:]
	}
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}
func (m *memStore) ListAfter(_ context.Context, afterID string, limit int) ([]core.Note, error) {
	if m.fail["List"] {
		return nil, fmt.Errorf("store error: List")
	}
	var out []core.Note
	for _, n := range m.notes {
		if n.ID > afterID {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (m *memStore) EmbeddingState(_ context.Context) (core.EmbeddingState, error) {
	return core.EmbeddingState{}, nil
}
func (m *memStore) SetEmbeddingState(_ context.Context, _ string, _ int64) error { return nil }
func (m *memStore) Count(_ context.Context) (int, error) {
	if m.fail["Count"] {
		return 0, fmt.Errorf("store error: Count")
	}
	return len(m.notes), nil
}
func (m *memStore) MissingVectorIDs(_ context.Context) ([]string, error) {
	if m.fail["MissingVectorIDs"] {
		return nil, fmt.Errorf("store error: MissingVectorIDs")
	}
	var ids []string
	for id, n := range m.notes {
		if len(n.Vector) == 0 {
			ids = append(ids, id)
		}
	}
	return ids, nil
}
func (m *memStore) Stats(_ context.Context) (core.Stats, error) {
	if m.fail["Stats"] {
		return core.Stats{}, fmt.Errorf("store error: Stats")
	}
	st := core.Stats{TotalNotes: len(m.notes), NotesByProject: map[string]int{}}
	for _, n := range m.notes {
		if n.Project != "" {
			st.NotesByProject[n.Project]++
		}
		if len(n.Vector) == 0 {
			st.NotesMissingVector++
		}
	}
	st.TotalProjects = len(st.NotesByProject)
	return st, nil
}
func (m *memStore) SearchSemantic(_ context.Context, _ string, _ []float32, limit int) ([]core.SearchHit, error) {
	if m.fail["SearchSemantic"] {
		return nil, fmt.Errorf("store error: SearchSemantic")
	}
	var out []core.SearchHit
	for _, n := range m.notes {
		out = append(out, core.SearchHit{Note: n, Score: 1, Kind: "semantic"})
	}
	return out, nil
}
func (m *memStore) KeywordSearch(_ context.Context, _ string, q string, _ int) ([]core.Note, error) {
	var out []core.Note
	for _, n := range m.notes {
		if strings.Contains(strings.ToLower(n.Body), strings.ToLower(q)) {
			out = append(out, n)
		}
	}
	return out, nil
}
func (m *memStore) SearchSemanticFiltered(_ context.Context, f core.NoteFilter, q []float32, limit int) ([]core.SearchHit, error) {
	if m.fail["SearchSemantic"] {
		return nil, fmt.Errorf("store error: SearchSemantic")
	}
	var out []core.SearchHit
	for _, n := range m.notes {
		if !noteMatchesFilter(n, f) {
			continue
		}
		out = append(out, core.SearchHit{Note: n, Score: 1, Kind: "semantic"})
	}
	return out, nil
}
func (m *memStore) KeywordSearchFiltered(_ context.Context, f core.NoteFilter, q string, limit int) ([]core.Note, error) {
	var out []core.Note
	for _, n := range m.notes {
		if !noteMatchesFilter(n, f) {
			continue
		}
		if strings.Contains(strings.ToLower(n.Body), strings.ToLower(q)) {
			out = append(out, n)
		}
	}
	return out, nil
}

func noteMatchesFilter(n core.Note, f core.NoteFilter) bool {
	if f.Project != "" && n.Project != f.Project {
		return false
	}
	for _, want := range f.Tags {
		found := false
		for _, tag := range n.Tags {
			if tag == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if f.CreatedAfter != nil && n.Created.Before(*f.CreatedAfter) {
		return false
	}
	if f.CreatedBefore != nil && n.Created.After(*f.CreatedBefore) {
		return false
	}
	if f.UpdatedAfter != nil && n.Updated.Before(*f.UpdatedAfter) {
		return false
	}
	if f.UpdatedBefore != nil && n.Updated.After(*f.UpdatedBefore) {
		return false
	}
	for key, want := range f.Metadata {
		got, ok := n.Frontmatter[key]
		if !ok || fmt.Sprint(got) != fmt.Sprint(want) {
			return false
		}
	}
	return true
}
func (m *memStore) Backlinks(_ context.Context, idOrTitle string, _ string) ([]core.Backlink, error) {
	if m.fail["Backlinks"] {
		return nil, fmt.Errorf("store error: Backlinks")
	}
	idOrTitle = strings.ToLower(idOrTitle)
	var out []core.Backlink
	for _, n := range m.notes {
		for _, l := range n.Links {
			if strings.ToLower(l) == idOrTitle {
				out = append(out, core.Backlink{ID: n.ID, Title: n.Title})
				break
			}
		}
	}
	return out, nil
}
func (m *memStore) Close() error { return nil }

type fakeEmbedder struct{}

func (fakeEmbedder) Model() string                                    { return "fake" }
func (fakeEmbedder) Embed(context.Context, string) ([]float32, error) { return []float32{1, 0}, nil }

func newAPI() http.Handler {
	eng := core.NewEngine(newMem(), fakeEmbedder{})
	return rest.New(eng).Routes()
}

// newAPIWithFail returns an API where the given store operation fails.
// The op name must match the method name on memStore (e.g. "Upsert", "Get").
func newAPIWithFail(op string) http.Handler {
	st := newMem()
	st.setFail(op)
	eng := core.NewEngine(st, fakeEmbedder{})
	return rest.New(eng).Routes()
}

type fakeSummarizer struct {
	reply string
	err   error
}

func (f fakeSummarizer) Configured() bool { return true }
func (f fakeSummarizer) Complete(context.Context, string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.reply, nil
}

func newAPIWithSummarizer(s core.Summarizer) http.Handler {
	eng := core.NewEngine(newMem(), fakeEmbedder{}).WithSummarizer(s)
	return rest.New(eng).Routes()
}

// newAPIWithSummarizerAndStore builds an API from a specific store and
// summarizer, allowing error-injection tests that need both.
func newAPIWithSummarizerAndStore(st *memStore, s core.Summarizer) http.Handler {
	eng := core.NewEngine(st, fakeEmbedder{}).WithSummarizer(s)
	return rest.New(eng).Routes()
}

// --- tests ------------------------------------------------------------------

type failingEmbedder struct{}

func (failingEmbedder) Model() string { return "fail" }
func (failingEmbedder) Embed(context.Context, string) ([]float32, error) {
	return nil, fmt.Errorf("embedding failed")
}

func TestHealth(t *testing.T) {
	rec := httptest.NewRecorder()
	newAPI().ServeHTTP(rec, httptest.NewRequest("GET", "/api/health", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("failed to unmarshal health body: %v", err)
	}
	if body["status"] != "ok" {
		t.Fatalf("health body: %v", body)
	}
	if body["missing_vectors"] != float64(0) {
		t.Fatalf("missing_vectors = %v, want 0", body["missing_vectors"])
	}
	if _, ok := body["embedder"]; ok {
		t.Fatalf("health without probe should omit embedder: %v", body)
	}
}

func TestHealthReportsMissingVectors(t *testing.T) {
	st := newMem()
	st.notes["unembedded"] = core.Note{ID: "unembedded", Title: "Unembedded", Body: "body"}
	api := rest.New(core.NewEngine(st, fakeEmbedder{})).Routes()

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body["notes"] != float64(1) {
		t.Fatalf("notes = %v, want 1", body["notes"])
	}
	if body["missing_vectors"] != float64(1) {
		t.Fatalf("missing_vectors = %v, want 1", body["missing_vectors"])
	}
}

func TestHealthProbeReportsEmbedderStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		emb  core.Embedder
		want string
	}{
		{name: "ok", emb: fakeEmbedder{}, want: "ok"},
		{name: "down", emb: failingEmbedder{}, want: "down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := rest.New(core.NewEngine(newMem(), tc.emb)).Routes()
			rec := httptest.NewRecorder()
			api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/health?probe=1", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if body["embedder"] != tc.want {
				t.Fatalf("embedder = %v, want %q", body["embedder"], tc.want)
			}
		})
	}
}

func TestWriteThenGet(t *testing.T) {
	api := newAPI()
	// write
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(`{"title":"Hello","body":"world [[x]]"}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("write status %d: %s", rec.Code, rec.Body.String())
	}
	var n core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &n); err != nil {
		t.Fatalf("failed to unmarshal note body: %v", err)
	}
	if n.ID != "hello" {
		t.Fatalf("id: %q", n.ID)
	}
	// get
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/hello", nil))
	if rec.Code != 200 {
		t.Fatalf("get status %d", rec.Code)
	}
	var got core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("failed to unmarshal note body: %v", err)
	}
	if got.Title != "Hello" {
		t.Fatalf("get title: %q", got.Title)
	}
}

func TestGetMissing404(t *testing.T) {
	rec := httptest.NewRecorder()
	newAPI().ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestWriteFrontmatterRoundTrip(t *testing.T) {
	body := "---\ntype: decision\ntags: [body-tag]\n---\nbody"
	payload := `{"title":"FM","body":` + strconv.Quote(body) + `,"tags":["caller"],"frontmatter":{"owner":"agent"}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	newAPI().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("write status %d: %s", rec.Code, rec.Body.String())
	}
	var n core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &n); err != nil {
		t.Fatal(err)
	}
	if n.Body != body {
		t.Fatalf("body not preserved: %q", n.Body)
	}
	if n.Frontmatter["type"] != "decision" || n.Frontmatter["owner"] != "agent" {
		t.Fatalf("frontmatter: %#v", n.Frontmatter)
	}
	if len(n.Tags) != 1 || n.Tags[0] != "body-tag" {
		t.Fatalf("tags: %v", n.Tags)
	}
}

func TestWriteMissingTitle(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(`{"body":"no title"}`))
	req.Header.Set("Content-Type", "application/json")
	newAPI().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestSearchEndpoint(t *testing.T) {
	api := newAPI()
	req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(`{"title":"Doc","body":"podman notes"}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(httptest.NewRecorder(), req)

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/search?q=podman&kind=keyword", nil))
	if rec.Code != 200 {
		t.Fatalf("search status %d", rec.Code)
	}
	var hits []core.SearchHit
	_ = json.Unmarshal(rec.Body.Bytes(), &hits)
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(hits))
	}
}

// TestSearchHybridEndpoint confirms kind=hybrid is accepted end-to-end and
// returns fused hits tagged with kind "hybrid".
func TestSearchHybridEndpoint(t *testing.T) {
	api := newAPI()
	req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(`{"title":"Doc","body":"podman notes"}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(httptest.NewRecorder(), req)

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/search?q=podman&kind=hybrid", nil))
	if rec.Code != 200 {
		t.Fatalf("search status %d: %s", rec.Code, rec.Body.String())
	}
	var hits []core.SearchHit
	if err := json.Unmarshal(rec.Body.Bytes(), &hits); err != nil {
		t.Fatalf("failed to unmarshal hits: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("expected at least one hybrid hit")
	}
	if hits[0].Kind != "hybrid" {
		t.Fatalf("expected kind=hybrid, got %q", hits[0].Kind)
	}
}

// TestSuggestionsEndpoint confirms GET /api/notes/{id}/suggestions returns
// hits tagged "suggestion" and rejects a missing note with 404.
func TestSuggestionsEndpoint(t *testing.T) {
	api := newAPI()
	for _, body := range []string{
		`{"title":"Postgres backups","body":"pg_dump and WAL archiving"}`,
		`{"title":"Postgres tuning","body":"pg_dump and WAL archiving tips"}`,
	} {
		req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		api.ServeHTTP(httptest.NewRecorder(), req)
	}

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/postgres-backups/suggestions", nil))
	if rec.Code != 200 {
		t.Fatalf("suggestions status %d: %s", rec.Code, rec.Body.String())
	}
	var hits []core.SearchHit
	if err := json.Unmarshal(rec.Body.Bytes(), &hits); err != nil {
		t.Fatalf("failed to unmarshal hits: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("expected at least one suggestion")
	}
	if hits[0].Kind != "suggestion" {
		t.Fatalf("expected kind=suggestion, got %q", hits[0].Kind)
	}

	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/nope/suggestions", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSearchMissingQuery(t *testing.T) {
	rec := httptest.NewRecorder()
	newAPI().ServeHTTP(rec, httptest.NewRequest("GET", "/api/search", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

// TestGetInvalidID400 confirms an invalid id (e.g. path traversal) is a
// client error, not a 500: writeEngErr must map core.ErrInvalidInput to 400.
func TestGetInvalidID400(t *testing.T) {
	rec := httptest.NewRecorder()
	newAPI().ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/..%2Fetc%2Fpasswd", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestPatchMissingNote404 confirms a patch against a note that does not
// exist reports 404 (core.ErrNotFound), not 400 or 500.
func TestPatchMissingNote404(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PATCH", "/api/notes/nope", strings.NewReader(`{"old_str":"a","new_str":"b"}`))
	req.Header.Set("Content-Type", "application/json")
	newAPI().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestSummaryEndpoint_NotConfigured confirms a deployment with no
// completion endpoint reports 501, not a generic 500.
func TestSummaryEndpoint_NotConfigured(t *testing.T) {
	api := newAPI()
	req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(`{"title":"Doc","body":"some body text"}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(httptest.NewRecorder(), req)

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/doc/summary", nil))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestSummaryEndpoint_Configured confirms a configured summarizer returns
// its completion text through GET /api/notes/{id}/summary.
func TestSummaryEndpoint_Configured(t *testing.T) {
	api := newAPIWithSummarizer(fakeSummarizer{reply: "a short summary"})
	req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(`{"title":"Doc","body":"some body text"}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(httptest.NewRecorder(), req)

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/doc/summary", nil))
	if rec.Code != 200 {
		t.Fatalf("summary status %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("failed to unmarshal summary body: %v", err)
	}
	if body["summary"] != "a short summary" {
		t.Fatalf("summary: %q", body["summary"])
	}
}

// TestWriteBodyTooLarge confirms an oversized request body is rejected
// before it reaches JSON decoding or the engine.
func TestWriteBodyTooLarge(t *testing.T) {
	huge := strings.Repeat("a", 5*1024*1024)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(`{"title":"t","body":"`+huge+`"}`))
	req.Header.Set("Content-Type", "application/json")
	newAPI().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestWriteRejectsUnknownFieldsAndTrailingData(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"unknown field", `{"title":"T","body":"b","bogus":1}`},
		{"trailing garbage", `{"title":"T","body":"b"} xyz`},
		{"trailing value", `{"title":"T","body":"b"} {"title":"U"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			newAPI().ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if body["error"] != "invalid JSON body" {
				t.Fatalf("error = %q, want invalid JSON body", body["error"])
			}
		})
	}
}

func TestPatchRejectsUnknownFields(t *testing.T) {
	api := newAPI()
	_, _ = writeNote(api, "Doc", "hello")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PATCH", "/api/notes/doc", strings.NewReader(`{"old_str":"hello","new_str":"world","extra":true}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// --- List endpoint ---

func TestListEndpoint(t *testing.T) {
	api := newAPI()
	// Write a few notes first.
	for _, b := range []string{
		`{"title":"Alpha","body":"first"}`,
		`{"title":"Beta","body":"second"}`,
		`{"title":"Gamma","body":"third"}`,
	} {
		req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		api.ServeHTTP(httptest.NewRecorder(), req)
	}

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list status %d: %s", rec.Code, rec.Body.String())
	}
	var notes []core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &notes); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(notes) != 3 {
		t.Fatalf("expected 3 notes, got %d", len(notes))
	}
}

func TestListWithPagination(t *testing.T) {
	api := newAPI()
	for i := 0; i < 5; i++ {
		body := fmt.Sprintf(`{"title":"Note%d","body":"body%d"}`, i, i)
		req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		api.ServeHTTP(httptest.NewRecorder(), req)
	}

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes?limit=2&offset=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list status %d: %s", rec.Code, rec.Body.String())
	}
	var notes []core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &notes); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(notes) != 2 {
		t.Fatalf("expected 2 notes, got %d", len(notes))
	}
}

func TestListWithProjectFilter(t *testing.T) {
	api := newAPI()
	for _, b := range []string{
		`{"title":"A","body":"a","project":"proj1"}`,
		`{"title":"B","body":"b","project":"proj1"}`,
		`{"title":"C","body":"c","project":"proj2"}`,
	} {
		req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		api.ServeHTTP(httptest.NewRecorder(), req)
	}

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes?project=proj1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list status %d: %s", rec.Code, rec.Body.String())
	}
	var notes []core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &notes); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(notes) != 2 {
		t.Fatalf("expected 2 notes in proj1, got %d", len(notes))
	}
}

// --- Delete endpoint ---

func TestDeleteEndpoint(t *testing.T) {
	api := newAPI()
	req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(`{"title":"To Delete","body":"gone"}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(httptest.NewRecorder(), req)

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("DELETE", "/api/notes/to-delete", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body["deleted"] != "to-delete" {
		t.Fatalf("deleted id: %q", body["deleted"])
	}

	// Verify it's gone
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/to-delete", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", rec.Code)
	}
}

// --- Links endpoint ---

func TestLinksEndpoint(t *testing.T) {
	api := newAPI()
	// Write two notes where one links to the other.
	_, _ = writeNote(api, "Target", "the target")
	_, _ = writeNote(api, "Source", "see [[Target]] for details")

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/target/links", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("links status %d: %s", rec.Code, rec.Body.String())
	}
	var links []core.Backlink
	if err := json.Unmarshal(rec.Body.Bytes(), &links); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(links) != 1 || links[0].Title != "Source" {
		t.Fatalf("expected backlink from Source, got %+v", links)
	}
}

// --- Stats endpoint ---

func TestStatsEndpoint(t *testing.T) {
	api := newAPI()
	_, _ = writeNote(api, "Note One", "first")
	_, _ = writeNote(api, "Note Two", "second")

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/stats", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("stats status %d: %s", rec.Code, rec.Body.String())
	}
	var stats core.Stats
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if stats.TotalNotes != 2 {
		t.Fatalf("expected 2 total notes, got %d", stats.TotalNotes)
	}
}

// --- Reembed endpoint ---

func TestReembedEndpoint(t *testing.T) {
	api := newAPI()
	_, _ = writeNote(api, "Reembed Me", "content")

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("POST", "/api/reembed?full=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("reembed status %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]int
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body["reembedded"] != 1 {
		t.Fatalf("expected 1 reembedded, got %d", body["reembedded"])
	}
}

func TestReembedEndpointDefaultMode(t *testing.T) {
	api := newAPI()
	// Default mode (full=0) should still succeed.
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("POST", "/api/reembed", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("reembed status %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Search with project ---

func TestSearchWithProject(t *testing.T) {
	api := newAPI()
	_, _ = writeNote(api, "Alpha", "alpha body", "project", "proj1")
	_, _ = writeNote(api, "Beta", "beta body", "project", "proj2")

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/search?q=alpha&kind=keyword&project=proj1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("search status %d: %s", rec.Code, rec.Body.String())
	}
	var hits []core.SearchHit
	if err := json.Unmarshal(rec.Body.Bytes(), &hits); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(hits) != 1 || hits[0].Note.Title != "Alpha" {
		t.Fatalf("expected Alpha hit, got %+v", hits)
	}
}

// --- Write with tags ---

func TestWriteWithTags(t *testing.T) {
	api := newAPI()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(`{"title":"Tagged","body":"has tags","tags":["a","b","c"]}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("write status %d: %s", rec.Code, rec.Body.String())
	}
	var n core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &n); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(n.Tags) != 3 {
		t.Fatalf("expected 3 tags, got %d", len(n.Tags))
	}
}

// --- Write with project ---

func TestWriteWithProject(t *testing.T) {
	api := newAPI()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(`{"title":"Scoped","body":"scoped body","project":"my-proj"}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("write status %d: %s", rec.Code, rec.Body.String())
	}
	var n core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &n); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if n.Project != "my-proj" {
		t.Fatalf("expected project my-proj, got %q", n.Project)
	}
}

// --- Search semantic with project ---

func TestSearchSemanticWithProject(t *testing.T) {
	api := newAPI()
	_, _ = writeNote(api, "Target Note", "relevant content", "project", "proj1")

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/search?q=relevant&project=proj1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("search status %d: %s", rec.Code, rec.Body.String())
	}
	var hits []core.SearchHit
	if err := json.Unmarshal(rec.Body.Bytes(), &hits); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(hits))
	}
}

// --- Helper: write a note and return the response body ---

func writeNote(api http.Handler, title, body string, kv ...string) (string, error) {
	params := map[string]string{"title": title, "body": body}
	for i := 0; i < len(kv); i += 2 {
		params[kv[i]] = kv[i+1]
	}
	data, _ := json.Marshal(params)
	req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(string(data)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return "", fmt.Errorf("write failed: %s", rec.Body.String())
	}
	return rec.Body.String(), nil
}

// --- Phase 5: PATCH success path (task 5.1) ---

func TestPatchSuccess(t *testing.T) {
	api := newAPI()
	_, err := writeNote(api, "Patch Test", "hello world")
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PATCH", "/api/notes/patch-test",
		strings.NewReader(`{"old_str":"hello","new_str":"goodbye"}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch status %d: %s", rec.Code, rec.Body.String())
	}
	var n core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &n); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !strings.Contains(n.Body, "goodbye") {
		t.Fatalf("expected body to contain 'goodbye', got %q", n.Body)
	}
}

// TestPatchAmbiguousOldStr returns 400 when oldStr appears multiple times.
func TestPatchAmbiguousOldStr(t *testing.T) {
	api := newAPI()
	_, err := writeNote(api, "Ambiguous", "foo bar foo")
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PATCH", "/api/notes/ambiguous",
		strings.NewReader(`{"old_str":"foo","new_str":"baz"}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Phase 5: bodyDecodeErr sentinel comparison (task 5.7) ---

// TestBodyDecodeErrOversized confirms the oversized-body message is used
// when the request exceeds maxBodyBytes, rather than the generic message.
func TestBodyDecodeErrOversized(t *testing.T) {
	huge := strings.Repeat("a", 5*1024*1024)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/notes",
		strings.NewReader(`{"title":"t","body":"`+huge+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rest.New(core.NewEngine(newMem(), fakeEmbedder{})).Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body["error"] != "request body too large" {
		t.Fatalf("expected 'request body too large', got %q", body["error"])
	}
}

// TestBodyDecodeErrInvalidJSON confirms the generic message is used for
// malformed JSON that is not oversized.
func TestBodyDecodeErrInvalidJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(`{not json}`))
	req.Header.Set("Content-Type", "application/json")
	rest.New(core.NewEngine(newMem(), fakeEmbedder{})).Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body["error"] != "invalid JSON body" {
		t.Fatalf("expected 'invalid JSON body', got %q", body["error"])
	}
}

func TestRESTInternalErrorsDoNotLeakDetails(t *testing.T) {
	const secret = "store error: Upsert"
	for _, tc := range []struct {
		name string
		req  *http.Request
		fail string
	}{
		{"health", httptest.NewRequest(http.MethodGet, "/api/health", nil), "Count"},
		{"stats", httptest.NewRequest(http.MethodGet, "/api/stats", nil), "Stats"},
		{"write", httptest.NewRequest(http.MethodPost, "/api/notes", strings.NewReader(`{"title":"x"}`)), "Get"},
		{"list", httptest.NewRequest(http.MethodGet, "/api/notes", nil), "List"},
		{"search", httptest.NewRequest(http.MethodGet, "/api/search?q=x", nil), "SearchSemantic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newMem()
			st.setFail(tc.fail)
			api := rest.New(core.NewEngine(st, fakeEmbedder{})).Routes()
			rec := httptest.NewRecorder()
			api.ServeHTTP(rec, tc.req)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), secret) || !strings.Contains(rec.Body.String(), "internal server error") {
				t.Fatalf("internal detail leaked in response: %s", rec.Body.String())
			}
		})
	}
}

// --- Phase 5: health error path ---

// TestHealthStoreError confirms a store failure in Count returns 500.
func TestHealthStoreError(t *testing.T) {
	api := newAPIWithFail("Count")
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/health", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Phase 5: search error path ---

// TestSearchStoreError confirms a store failure in SearchSemantic returns 500.
func TestSearchStoreError(t *testing.T) {
	// SearchSemantic is called after Embed succeeds (fakeEmbedder always works).
	// The store must fail on SearchSemantic.
	st := newMem()
	st.setFail("SearchSemantic")
	eng := core.NewEngine(st, fakeEmbedder{})
	api := rest.New(eng).Routes()

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/search?q=test", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Phase 5: list error path ---

// TestListStoreError confirms a store failure in List returns 500.
func TestListStoreError(t *testing.T) {
	api := newAPIWithFail("List")
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Phase 5: delete error path ---

// TestDeleteStoreError confirms a store failure in Delete returns 500.
func TestDeleteStoreError(t *testing.T) {
	st := newMem()
	if err := st.Upsert(context.Background(), core.Note{ID: "delete-error", Title: "Delete Error", Body: "body"}); err != nil {
		t.Fatal(err)
	}
	st.setFail("Delete")
	eng := core.NewEngine(st, fakeEmbedder{})
	api := rest.New(eng).Routes()

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("DELETE", "/api/notes/delete-error", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Phase 5: links error path ---

// TestLinksStoreError confirms a store failure in Backlinks returns 500.
func TestLinksStoreError(t *testing.T) {
	st := newMem()
	st.setFail("Backlinks")
	eng := core.NewEngine(st, fakeEmbedder{})
	api := rest.New(eng).Routes()

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/foo/links", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Phase 5: stats error path ---

// TestStatsStoreError confirms a store failure in Stats returns 500.
func TestStatsStoreError(t *testing.T) {
	st := newMem()
	st.setFail("Stats")
	eng := core.NewEngine(st, fakeEmbedder{})
	api := rest.New(eng).Routes()

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/stats", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Phase 5: reembed error path ---

// TestReembedStoreError confirms a store failure in Reembed returns 500.
func TestReembedStoreError(t *testing.T) {
	st := newMem()
	st.setFail("MissingVectorIDs")
	eng := core.NewEngine(st, fakeEmbedder{})
	api := rest.New(eng).Routes()

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("POST", "/api/reembed", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Phase 5: write error path ---

// TestWriteStoreError confirms a store failure in Write returns 500.
func TestWriteStoreError(t *testing.T) {
	st := newMem()
	st.setFail("Upsert")
	eng := core.NewEngine(st, fakeEmbedder{})
	api := rest.New(eng).Routes()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/notes",
		strings.NewReader(`{"title":"Fail","body":"body"}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Phase 5: get error path ---

// TestGetStoreError confirms a store failure in Read returns 500.
func TestGetStoreError(t *testing.T) {
	st := newMem()
	st.setFail("Get")
	eng := core.NewEngine(st, fakeEmbedder{})
	api := rest.New(eng).Routes()

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/foo", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Phase 5: patch error path ---

// TestPatchStoreError confirms a store failure in Patch returns 500.
func TestPatchStoreError(t *testing.T) {
	// Patch calls Get first (to read the note), then Write (which calls Upsert).
	// We need a note to exist so Get doesn't return 404 first.
	st := newMem()
	_ = st.Upsert(context.Background(), core.Note{ID: "foo", Title: "Foo", Body: "hello world"})
	st.setFail("Upsert")
	eng := core.NewEngine(st, fakeEmbedder{})
	api := rest.New(eng).Routes()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PATCH", "/api/notes/foo",
		strings.NewReader(`{"old_str":"hello","new_str":"goodbye"}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Phase 5: suggestions error path ---

// TestSuggestionsStoreError confirms a store failure in SuggestLinks returns 500.
func TestSuggestionsStoreError(t *testing.T) {
	// SuggestLinks calls Get first, then SearchSemantic.
	// Write a note first, then fail on SearchSemantic.
	st := newMem()
	_ = st.Upsert(context.Background(), core.Note{ID: "foo", Title: "Foo", Body: "content", Vector: []float32{1, 0}})
	st.setFail("SearchSemantic")
	eng := core.NewEngine(st, fakeEmbedder{})
	api := rest.New(eng).Routes()

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/foo/suggestions", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Phase 5: summary error path ---

// TestSummaryStoreError confirms a store failure in Summarize returns 500.
func TestSummaryStoreError(t *testing.T) {
	st := newMem()
	st.setFail("Get")
	api := newAPIWithSummarizerAndStore(st, fakeSummarizer{})

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/foo/summary", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Phase 5: summary completion error path ---

// TestSummaryEndpoint_CompletionError confirms a Summarizer completion
// failure returns 500, not a different status.
func TestSummaryEndpoint_CompletionError(t *testing.T) {
	api := newAPIWithSummarizer(fakeSummarizer{err: fmt.Errorf("model timeout")})
	req := httptest.NewRequest("POST", "/api/notes",
		strings.NewReader(`{"title":"Doc","body":"some body text"}`))
	req.Header.Set("Content-Type", "application/json")
	api.ServeHTTP(httptest.NewRecorder(), req)

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes/doc/summary", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- structured filters and keyset pagination contracts --------------------

func TestListCursorEnvelopeAndTraversal(t *testing.T) {
	api := newAPI()
	for i := 0; i < 5; i++ {
		body := fmt.Sprintf(`{"title":"Note%d","body":"common","project":"p"}`, i)
		req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		api.ServeHTTP(httptest.NewRecorder(), req)
	}

	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		path := "/api/notes?limit=2&cursor=" + cursor
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("page status = %d: %s", rec.Code, rec.Body.String())
		}
		var page core.NotePage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode page: %v", err)
		}
		if page.Notes == nil {
			t.Fatal("paged response has null notes")
		}
		for _, n := range page.Notes {
			if seen[n.ID] {
				t.Fatalf("duplicate %q across pages", n.ID)
			}
			seen[n.ID] = true
			if n.Project != "p" {
				t.Fatalf("unexpected project %q", n.Project)
			}
		}
		pages++
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
		if pages > 4 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("saw %d notes in %d pages", len(seen), pages)
	}

	// The cursor parameter opts into the envelope; its absence preserves the
	// legacy array response.
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes?limit=2", nil))
	var legacy []core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &legacy); err != nil {
		t.Fatalf("legacy list response changed shape: %v", err)
	}
	if len(legacy) != 2 {
		t.Fatalf("legacy list len = %d", len(legacy))
	}
}

func TestListCursorInvalidAndFiltered(t *testing.T) {
	api := newAPI()
	for _, b := range []string{
		`{"title":"A","body":"alpha","project":"p","tags":["x"],"frontmatter":{"type":"decision"}}`,
		`{"title":"B","body":"alpha","project":"p","tags":["x","y"],"frontmatter":{"type":"note"}}`,
		`{"title":"C","body":"alpha","project":"q","tags":["x"],"frontmatter":{"type":"decision"}}`,
	} {
		req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		api.ServeHTTP(httptest.NewRecorder(), req)
	}

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes?cursor=not-a-cursor", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid cursor status = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/notes?project=p&tags=x,y&metadata=%7B%22type%22%3A%22note%22%7D", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered list status = %d: %s", rec.Code, rec.Body.String())
	}
	var notes []core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &notes); err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].Title != "B" {
		t.Fatalf("filtered notes = %+v", notes)
	}
}

func TestListPageTiedTimestampsTraversesInUpdatedAndIDOrder(t *testing.T) {
	st := newMem()
	api := rest.New(core.NewEngine(st, fakeEmbedder{})).Routes()
	ts := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	fixtures := []struct {
		id      string
		updated time.Time
	}{
		{id: "tie-new", updated: ts.Add(24 * time.Hour)},
		{id: "tie-a", updated: ts},
		{id: "tie-b", updated: ts},
		{id: "tie-c", updated: ts},
		{id: "tie-d", updated: ts},
		{id: "tie-e", updated: ts},
		{id: "tie-old", updated: ts.Add(-24 * time.Hour)},
	}
	for _, f := range fixtures {
		if err := st.Upsert(context.Background(), core.Note{
			ID: f.id, Title: f.id, Body: "same timestamp", Created: f.updated, Updated: f.updated,
		}); err != nil {
			t.Fatalf("upsert %s: %v", f.id, err)
		}
	}

	var got []string
	cursor := ""
	var pageSizes []int
	for page := 0; ; page++ {
		if page > 4 {
			t.Fatal("pagination did not terminate")
		}
		path := "/api/notes?cursor=" + url.QueryEscape(cursor) + "&limit=2"
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("page %d status = %d: %s", page, rec.Code, rec.Body.String())
		}
		var body core.NotePage
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode page %d: %v", page, err)
		}
		if body.Notes == nil {
			t.Fatalf("page %d has null notes", page)
		}
		pageSizes = append(pageSizes, len(body.Notes))
		for _, n := range body.Notes {
			got = append(got, n.ID)
		}
		if body.NextCursor == "" {
			break
		}
		cursor = body.NextCursor
	}

	want := []string{"tie-new", "tie-e", "tie-d", "tie-c", "tie-b", "tie-a", "tie-old"}
	if len(got) != len(want) {
		t.Fatalf("traversed IDs = %v, want %v", got, want)
	}
	seen := map[string]int{}
	for i, id := range got {
		seen[id]++
		if id != want[i] {
			t.Fatalf("traversal order = %v, want %v", got, want)
		}
	}
	for _, id := range want {
		if seen[id] != 1 {
			t.Fatalf("ID %q appeared %d times in traversal %v", id, seen[id], got)
		}
	}
	if !slices.Equal(pageSizes, []int{2, 2, 2, 1}) {
		t.Fatalf("page sizes = %v, want [2 2 2 1]", pageSizes)
	}
}

func TestListCursorPreservesFiltersAcrossPages(t *testing.T) {
	st := newMem()
	api := rest.New(core.NewEngine(st, fakeEmbedder{})).Routes()
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"keep-a", "keep-b", "keep-c", "keep-d", "keep-e"} {
		n := core.Note{
			ID: id, Project: "p", Title: id, Body: "kept",
			Tags: []string{"keep"}, Frontmatter: map[string]any{"kind": "decision"},
			Created: base, Updated: base.Add(time.Duration(i) * time.Minute),
		}
		if err := st.Upsert(context.Background(), n); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}
	for i, id := range []string{"drop-a", "drop-b", "drop-c"} {
		n := core.Note{
			ID: id, Project: "other", Title: id, Body: "filtered out",
			Tags: []string{"drop"}, Frontmatter: map[string]any{"kind": "note"},
			Created: base, Updated: base.Add(time.Duration(i) * time.Minute),
		}
		if err := st.Upsert(context.Background(), n); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}

	query := "project=p&tags=keep&metadata=" + url.QueryEscape(`{"kind":"decision"}`)
	var got []string
	cursor := ""
	for page := 0; ; page++ {
		if page > 3 {
			t.Fatal("pagination did not terminate")
		}
		path := "/api/notes?cursor=" + url.QueryEscape(cursor) + "&limit=2&" + query
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("page %d status = %d: %s", page, rec.Code, rec.Body.String())
		}
		var body core.NotePage
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode page %d: %v", page, err)
		}
		if body.Notes == nil {
			t.Fatalf("page %d has null notes", page)
		}
		for _, n := range body.Notes {
			if n.Project != "p" || len(n.Tags) != 1 || n.Tags[0] != "keep" || n.Frontmatter["kind"] != "decision" {
				t.Fatalf("page %d escaped filter: %+v", page, n)
			}
			got = append(got, n.ID)
		}
		if body.NextCursor == "" {
			break
		}
		cursor = body.NextCursor
	}

	want := []string{"keep-e", "keep-d", "keep-c", "keep-b", "keep-a"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("filtered traversal = %v, want %v", got, want)
	}
}

func TestListCursorLimitOneReturnsNextAndContinues(t *testing.T) {
	st := newMem()
	api := rest.New(core.NewEngine(st, fakeEmbedder{})).Routes()
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"one", "two", "three"} {
		n := core.Note{
			ID: id, Title: id, Body: "body", Created: base,
			Updated: base.Add(time.Duration(i) * time.Minute),
		}
		if err := st.Upsert(context.Background(), n); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/notes?cursor=&limit=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("first page status = %d: %s", rec.Code, rec.Body.String())
	}
	var first core.NotePage
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if len(first.Notes) != 1 || first.Notes[0].ID != "three" {
		t.Fatalf("first page = %+v, want only newest note", first)
	}
	if first.NextCursor == "" {
		t.Fatal("limit=1 first page has no next_cursor")
	}

	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/api/notes?cursor="+url.QueryEscape(first.NextCursor)+"&limit=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("second page status = %d: %s", rec.Code, rec.Body.String())
	}
	var second core.NotePage
	if err := json.Unmarshal(rec.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if len(second.Notes) != 1 || second.Notes[0].ID != "two" {
		t.Fatalf("second page = %+v, want next note exactly once", second)
	}
	if second.NextCursor == "" {
		t.Fatal("limit=1 second page has no next_cursor")
	}
}

func TestListAndSearchRejectInvalidFilterParameters(t *testing.T) {
	api := newAPI()
	cases := []struct {
		name string
		path string
	}{
		{"metadata is not JSON", "/api/notes?metadata=not-json"},
		{"metadata is not an object", "/api/notes?metadata=null"},
		{"created_after is not RFC3339", "/api/notes?created_after=yesterday"},
		{"created range is reversed", "/api/notes?created_after=2026-01-02T00%3A00%3A00Z&created_before=2026-01-01T00%3A00%3A00Z"},
		{"updated range is reversed", "/api/notes?updated_after=2026-01-02T00%3A00%3A00Z&updated_before=2026-01-01T00%3A00%3A00Z"},
		{"invalid metadata on search", "/api/search?q=anything&metadata=not-json"},
		{"invalid time on search", "/api/search?q=anything&updated_before=not-a-time"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("error response is not JSON: %v", err)
			}
			if strings.TrimSpace(body["error"]) == "" {
				t.Fatal("400 response has empty error message")
			}
		})
	}
}

func TestSearchFiltersKeywordAndSemanticResults(t *testing.T) {
	st := newMem()
	api := rest.New(core.NewEngine(st, fakeEmbedder{})).Routes()
	base := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	notes := []core.Note{
		{
			ID: "wanted", Project: "p", Title: "Shared title", Body: "shared keyword",
			Tags: []string{"keep", "decision"}, Frontmatter: map[string]any{"kind": "decision"},
			Created: base.Add(time.Hour), Updated: base.Add(time.Hour), Vector: []float32{1, 0},
		},
		{
			ID: "wrong-project", Project: "q", Title: "Shared title", Body: "shared keyword",
			Tags: []string{"keep", "decision"}, Frontmatter: map[string]any{"kind": "decision"},
			Created: base.Add(time.Hour), Updated: base.Add(time.Hour), Vector: []float32{1, 0},
		},
		{
			ID: "wrong-tags", Project: "p", Title: "Shared title", Body: "shared keyword",
			Tags: []string{"keep"}, Frontmatter: map[string]any{"kind": "decision"},
			Created: base.Add(time.Hour), Updated: base.Add(time.Hour), Vector: []float32{1, 0},
		},
		{
			ID: "wrong-metadata", Project: "p", Title: "Shared title", Body: "shared keyword",
			Tags: []string{"keep", "decision"}, Frontmatter: map[string]any{"kind": "note"},
			Created: base.Add(time.Hour), Updated: base.Add(time.Hour), Vector: []float32{1, 0},
		},
		{
			ID: "wrong-time", Project: "p", Title: "Shared title", Body: "shared keyword",
			Tags: []string{"keep", "decision"}, Frontmatter: map[string]any{"kind": "decision"},
			Created: base.Add(-time.Hour), Updated: base.Add(-time.Hour), Vector: []float32{1, 0},
		},
	}
	for _, n := range notes {
		if err := st.Upsert(context.Background(), n); err != nil {
			t.Fatalf("upsert %s: %v", n.ID, err)
		}
	}

	filterQuery := "project=p&tags=keep,decision&metadata=" + url.QueryEscape(`{"kind":"decision"}`) +
		"&created_after=" + url.QueryEscape(base.Format(time.RFC3339)) +
		"&created_before=" + url.QueryEscape(base.Add(2*time.Hour).Format(time.RFC3339)) +
		"&updated_after=" + url.QueryEscape(base.Format(time.RFC3339)) +
		"&updated_before=" + url.QueryEscape(base.Add(2*time.Hour).Format(time.RFC3339))
	for _, kind := range []string{"keyword", "semantic"} {
		t.Run(kind, func(t *testing.T) {
			path := "/api/search?q=shared&kind=" + kind + "&" + filterQuery
			rec := httptest.NewRecorder()
			api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			var hits []core.SearchHit
			if err := json.Unmarshal(rec.Body.Bytes(), &hits); err != nil {
				t.Fatal(err)
			}
			if len(hits) != 1 || hits[0].Note.ID != "wanted" {
				t.Fatalf("hits = %+v, want only filtered note %q", hits, "wanted")
			}
			if hits[0].Kind != kind {
				t.Fatalf("hit kind = %q, want %q", hits[0].Kind, kind)
			}
		})
	}
}

func TestListLegacyArrayAndEmptyPagedNotesContracts(t *testing.T) {
	st := newMem()
	api := rest.New(core.NewEngine(st, fakeEmbedder{})).Routes()

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/notes?project=missing", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy empty status = %d: %s", rec.Code, rec.Body.String())
	}
	// NOTE: the legacy empty list currently serializes as JSON null because
	// both store implementations return a nil slice. That is a pre-existing
	// production behavior; this test deliberately only enforces the paged
	// empty-array contract, not the legacy null quirk.
	var legacyEmpty []core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &legacyEmpty); err != nil {
		t.Fatalf("legacy empty response is not an array-compatible value: %v", err)
	}

	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/notes?cursor=&project=missing", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("paged empty status = %d: %s", rec.Code, rec.Body.String())
	}
	var page core.NotePage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode empty page: %v", err)
	}
	if page.Notes == nil {
		t.Fatalf("empty paged notes = null, want []: %s", rec.Body.String())
	}
	if len(page.Notes) != 0 {
		t.Fatalf("empty paged notes = %+v", page.Notes)
	}
	if page.NextCursor != "" {
		t.Fatalf("empty paged next_cursor = %q, want empty", page.NextCursor)
	}

	// Without the cursor parameter the response must remain an array even for
	// a non-empty result; adding the envelope unconditionally breaks clients.
	if err := st.Upsert(context.Background(), core.Note{ID: "one", Title: "One", Body: "body"}); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/notes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy status = %d: %s", rec.Code, rec.Body.String())
	}
	var notes []core.Note
	if err := json.Unmarshal(rec.Body.Bytes(), &notes); err != nil {
		t.Fatalf("legacy list response changed shape: %v", err)
	}
	if len(notes) != 1 || notes[0].ID != "one" {
		t.Fatalf("legacy notes = %+v", notes)
	}
}

func TestSearchForwardsStructuredFilters(t *testing.T) {
	api := newAPI()
	for _, b := range []string{
		`{"title":"A","body":"alpha","project":"p","tags":["x"],"frontmatter":{"type":"decision"}}`,
		`{"title":"B","body":"alpha","project":"p","tags":["x","y"],"frontmatter":{"type":"note"}}`,
		`{"title":"C","body":"alpha","project":"q","tags":["x"],"frontmatter":{"type":"decision"}}`,
	} {
		req := httptest.NewRequest("POST", "/api/notes", strings.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		api.ServeHTTP(httptest.NewRecorder(), req)
	}

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/search?q=alpha&kind=keyword&project=p&tags=x,y&metadata=%7B%22type%22%3A%22note%22%7D", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("search status = %d: %s", rec.Code, rec.Body.String())
	}
	var hits []core.SearchHit
	if err := json.Unmarshal(rec.Body.Bytes(), &hits); err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Note.Title != "B" {
		t.Fatalf("search hits = %+v", hits)
	}

	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("GET", "/api/search?q=alpha&created_after=yesterday", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid filter status = %d, want 400", rec.Code)
	}
}
