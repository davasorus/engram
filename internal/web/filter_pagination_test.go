package web

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

// filterStore is a purpose-built core.Store for the filter/pagination
// contract tests. It returns deterministic notes, records the last ListQuery
// and search filters, and counts legacy (unfiltered) calls so tests can prove
// the web layer uses the keyset/filtered paths.
type filterStore struct {
	fullStoreDefaults
	notes []core.Note

	legacyListCalls      int
	listFilteredCalls    int
	lastListQuery        core.ListQuery
	legacyKeywordCalls   int
	keywordFilteredCalls int
	lastKeywordFilter    core.NoteFilter
}

func newFilterStore(n int) *filterStore {
	base := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	notes := make([]core.Note, 0, n)
	for i := 0; i < n; i++ {
		notes = append(notes, core.Note{
			ID:      fmt.Sprintf("n%03d", i),
			Project: "p",
			Title:   fmt.Sprintf("Note %03d", i),
			Body:    "body",
			Updated: base.Add(-time.Duration(i) * time.Minute),
		})
	}
	return &filterStore{notes: notes}
}

func (s *filterStore) Upsert(context.Context, core.Note) error { return nil }
func (s *filterStore) Get(_ context.Context, id string) (*core.Note, error) {
	for i := range s.notes {
		if s.notes[i].ID == id {
			n := s.notes[i]
			return &n, nil
		}
	}
	return nil, nil
}
func (s *filterStore) Delete(context.Context, string) error { return nil }

func (s *filterStore) List(context.Context, string, int, int) ([]core.Note, error) {
	s.legacyListCalls++
	return nil, nil
}

func (s *filterStore) ListFiltered(_ context.Context, q core.ListQuery) ([]core.Note, error) {
	s.listFilteredCalls++
	s.lastListQuery = q
	n := q.Limit
	if n < 0 {
		n = 0
	}
	if n > len(s.notes) {
		n = len(s.notes)
	}
	return s.notes[:n], nil
}

func (s *filterStore) ListAfter(context.Context, string, int) ([]core.Note, error) {
	return nil, nil
}
func (s *filterStore) Count(context.Context) (int, error) { return len(s.notes), nil }
func (s *filterStore) MissingVectorIDs(context.Context) ([]string, error) {
	return nil, nil
}
func (s *filterStore) Stats(context.Context) (core.Stats, error) {
	return core.Stats{TotalNotes: len(s.notes)}, nil
}
func (s *filterStore) EmbeddingState(context.Context) (core.EmbeddingState, error) {
	return core.EmbeddingState{}, nil
}
func (s *filterStore) SetEmbeddingState(context.Context, string, int64) error { return nil }

func (s *filterStore) SearchSemantic(context.Context, string, []float32, int) ([]core.SearchHit, error) {
	return nil, nil
}
func (s *filterStore) SearchSemanticFiltered(context.Context, core.NoteFilter, []float32, int) ([]core.SearchHit, error) {
	return nil, nil
}
func (s *filterStore) KeywordSearch(context.Context, string, string, int) ([]core.Note, error) {
	s.legacyKeywordCalls++
	return nil, nil
}
func (s *filterStore) KeywordSearchFiltered(_ context.Context, f core.NoteFilter, _ string, _ int) ([]core.Note, error) {
	s.keywordFilteredCalls++
	s.lastKeywordFilter = f
	return []core.Note{{ID: "n000", Project: "p", Title: "Note 000", Body: "body"}}, nil
}
func (s *filterStore) Backlinks(context.Context, string, string) ([]core.Backlink, error) {
	return nil, nil
}
func (s *filterStore) Close() error { return nil }

type filterEmbedder struct{}

func (filterEmbedder) Model() string { return "test-embedder" }
func (filterEmbedder) Embed(context.Context, string) ([]float32, error) {
	return []float32{1, 0}, nil
}

func newFilterServer(t *testing.T, store core.Store) http.Handler {
	t.Helper()
	s, err := New(core.NewEngine(store, filterEmbedder{}))
	if err != nil {
		t.Fatal(err)
	}
	return s.Routes()
}

func filterQuery(values map[string]string) string {
	q := url.Values{}
	for k, v := range values {
		q.Set(k, v)
	}
	return q.Encode()
}

// extractHref finds the href of the anchor containing anchorText, undoing
// html/template's attribute escaping so the URL can be parsed.
func extractHref(t *testing.T, body, anchorText string) *url.URL {
	t.Helper()
	re := regexp.MustCompile(`href="([^"]*)">` + regexp.QuoteMeta(anchorText))
	m := re.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no %q link in page", anchorText)
	}
	u, err := url.Parse(html.UnescapeString(m[1]))
	if err != nil {
		t.Fatalf("parse %q href: %v", anchorText, err)
	}
	return u
}

func mustTime(t *testing.T, raw string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.UTC()
}

func TestIndexFiltersRenderAndReachStore(t *testing.T) {
	store := newFilterStore(3)
	mux := newFilterServer(t, store)

	rawMetadata := `{"type":"decision"}`
	path := "/?" + filterQuery(map[string]string{
		"project":  "p",
		"tags":     "a,b",
		"metadata": rawMetadata,
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	body := rec.Body.String()
	for _, want := range []string{
		`name="project"`, `value="p"`,
		`name="tags"`, `value="a,b"`,
		`value="` + html.EscapeString(rawMetadata) + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("filter input missing %q", want)
		}
	}

	if store.legacyListCalls != 0 {
		t.Errorf("legacy List called %d times, want 0", store.legacyListCalls)
	}
	if store.listFilteredCalls != 1 {
		t.Fatalf("ListFiltered calls = %d, want 1", store.listFilteredCalls)
	}
	got := store.lastListQuery.Filter
	if got.Project != "p" {
		t.Errorf("project = %q, want p", got.Project)
	}
	if !reflect.DeepEqual(got.Tags, []string{"a", "b"}) {
		t.Errorf("tags = %#v, want [a b]", got.Tags)
	}
	if !reflect.DeepEqual(got.Metadata, map[string]any{"type": "decision"}) {
		t.Errorf("metadata = %#v, want type=decision", got.Metadata)
	}
}

func TestIndexUsesKeysetPaginationAndPreservesFilters(t *testing.T) {
	// More than one page so ListPage emits a next cursor. ListPage fetches
	// limit+1 rows; the extra row only signals that a next page exists.
	store := newFilterStore(webListLimit + 1)
	mux := newFilterServer(t, store)

	values := map[string]string{
		"project":        "p",
		"tags":           "a,b",
		"metadata":       `{"type":"decision"}`,
		"created_after":  "2026-01-01T00:00:00Z",
		"updated_before": "2026-03-01T00:00:00Z",
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/?"+filterQuery(values), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	if store.legacyListCalls != 0 {
		t.Errorf("legacy List called %d times, want 0", store.legacyListCalls)
	}
	if store.listFilteredCalls != 1 {
		t.Fatalf("ListFiltered calls = %d, want 1", store.listFilteredCalls)
	}
	q := store.lastListQuery
	if q.After != nil {
		t.Errorf("After = %#v, want nil on first page", q.After)
	}
	// The handler's page size is webListLimit (100); ListPage over-fetches
	// one row to decide whether a next-page link should be rendered.
	if q.Limit != webListLimit+1 {
		t.Errorf("store limit = %d, want %d (page size %d plus lookahead)", q.Limit, webListLimit+1, webListLimit)
	}
	if q.Offset != 0 {
		t.Errorf("offset = %d, want 0 on keyset path", q.Offset)
	}

	next := extractHref(t, rec.Body.String(), "next page →")
	nextQ := next.Query()
	if nextQ.Get("cursor") == "" {
		t.Error("next-page URL has no cursor")
	} else if _, err := core.DecodeCursor(nextQ.Get("cursor")); err != nil {
		t.Errorf("next-page cursor does not decode: %v", err)
	}
	for key, want := range values {
		if got := nextQ.Get(key); got != want {
			t.Errorf("next-page %s = %q, want %q", key, got, want)
		}
	}
}

func TestIndexCursorUsesAfterAndRendersPager(t *testing.T) {
	store := newFilterStore(webListLimit + 1)
	mux := newFilterServer(t, store)

	cursorTime := time.Date(2026, 2, 1, 11, 0, 0, 0, time.UTC)
	encoded := core.EncodeCursor(core.NoteCursor{Updated: cursorTime, ID: "n050"})
	if encoded == "" {
		t.Fatal("EncodeCursor returned empty token")
	}
	values := map[string]string{
		"cursor":  encoded,
		"project": "p",
		"tags":    "a,b",
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/?"+filterQuery(values), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	q := store.lastListQuery
	if q.After == nil {
		t.Fatal("After = nil, want decoded cursor")
	}
	if q.After.ID != "n050" || !q.After.Updated.Equal(cursorTime) {
		t.Errorf("After = %#v, want id=n050 updated=%s", q.After, cursorTime)
	}

	body := rec.Body.String()
	next := extractHref(t, body, "next page →")
	if next.Query().Get("cursor") == "" {
		t.Error("next-page link lost cursor")
	}
	for key, want := range map[string]string{"project": "p", "tags": "a,b"} {
		if got := next.Query().Get(key); got != want {
			t.Errorf("next-page %s = %q, want %q", key, got, want)
		}
	}

	first := extractHref(t, body, "← first page")
	if got := first.Query().Get("cursor"); got != "" {
		t.Errorf("first-page cursor = %q, want empty", got)
	}
	for key, want := range map[string]string{"project": "p", "tags": "a,b"} {
		if got := first.Query().Get(key); got != want {
			t.Errorf("first-page %s = %q, want %q", key, got, want)
		}
	}
}

func TestSearchForwardsStructuredFiltersToKeyword(t *testing.T) {
	values := map[string]string{
		"q":              "hello",
		"kind":           "keyword",
		"project":        "p",
		"tags":           "a,b",
		"metadata":       `{"type":"decision"}`,
		"created_after":  "2026-01-01T00:00:00Z",
		"created_before": "2026-02-01T00:00:00Z",
		"updated_after":  "2026-01-15T00:00:00Z",
		"updated_before": "2026-03-01T00:00:00Z",
	}
	want := core.NoteFilter{
		Project:       "p",
		Tags:          []string{"a", "b"},
		Metadata:      map[string]any{"type": "decision"},
		CreatedAfter:  timePtr(mustTime(t, values["created_after"])),
		CreatedBefore: timePtr(mustTime(t, values["created_before"])),
		UpdatedAfter:  timePtr(mustTime(t, values["updated_after"])),
		UpdatedBefore: timePtr(mustTime(t, values["updated_before"])),
	}

	for _, tc := range []struct {
		path            string
		wantsTimeInputs bool
	}{
		{path: "/search", wantsTimeInputs: true},
		{path: "/frag/search", wantsTimeInputs: false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			store := newFilterStore(1)
			mux := newFilterServer(t, store)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest("GET", tc.path+"?"+filterQuery(values), nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if store.legacyKeywordCalls != 0 {
				t.Errorf("legacy KeywordSearch called %d times, want 0", store.legacyKeywordCalls)
			}
			if store.keywordFilteredCalls != 1 {
				t.Fatalf("KeywordSearchFiltered calls = %d, want 1", store.keywordFilteredCalls)
			}
			if !reflect.DeepEqual(store.lastKeywordFilter, want) {
				t.Errorf("keyword filter = %#v, want %#v", store.lastKeywordFilter, want)
			}
			if tc.wantsTimeInputs {
				for _, name := range []string{"created_after", "created_before", "updated_after", "updated_before"} {
					if !strings.Contains(rec.Body.String(), `name="`+name+`"`) {
						t.Errorf("search form does not expose %s", name)
					}
				}
			}
		})
	}
}

func timePtr(v time.Time) *time.Time { return &v }

func TestInvalidCursorAndTimestampReturnBadRequest(t *testing.T) {
	mux := newFilterServer(t, newFilterStore(1))
	cases := []struct {
		name string
		path string
	}{
		{"invalid cursor", "/?" + filterQuery(map[string]string{"cursor": "!!!not-base64!!!"})},
		{"invalid created_after", "/?" + filterQuery(map[string]string{"created_after": "yesterday"})},
		{"invalid search timestamp", "/search?" + filterQuery(map[string]string{"q": "x", "updated_before": "not-a-time"})},
		{"invalid fragment timestamp", "/frag/search?" + filterQuery(map[string]string{"q": "x", "created_before": "not-a-time"})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest("GET", tc.path, nil))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", rec.Code)
			}
		})
	}
}

func TestSearchPagePreservesFiltersAndExposesTimeInputs(t *testing.T) {
	mux := newFilterServer(t, newFilterStore(1))
	rawMetadata := `{"type":"decision"}`
	values := map[string]string{
		"q":             "hello",
		"kind":          "keyword",
		"project":       "p",
		"tags":          "a,b",
		"metadata":      rawMetadata,
		"created_after": "2026-01-01T00:00:00Z",
		"updated_after": "2026-01-15T00:00:00Z",
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/search?"+filterQuery(values), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	body := rec.Body.String()
	for _, want := range []string{
		`name="sp-kind" value="keyword" checked`,
		`id="sp-project"`,
		`value="p"`,
		`id="sp-tags"`,
		`value="a,b"`,
		`id="sp-metadata"`,
		`value="` + html.EscapeString(rawMetadata) + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("search page missing %q", want)
		}
	}

	// The handler parses and forwards time filters. Keep this contract check
	// active so removing the controls is caught.
	for _, name := range []string{"created_after", "created_before", "updated_after", "updated_before"} {
		if !strings.Contains(body, `name="`+name+`"`) {
			t.Errorf("search form does not expose %s", name)
		}
	}
}

func TestSearchFormUsesOneHtmxTriggerAndDatetimeLocal(t *testing.T) {
	mux := newFilterServer(t, newFilterStore(1))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/search?q=x&created_after=2026-01-01T00:00:00Z", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	form := body
	if start := strings.Index(form, `<form class="searchpage-controls"`); start >= 0 {
		form = form[start:]
		if end := strings.Index(form, "</form>"); end >= 0 {
			form = form[:end]
		}
	}
	if got := strings.Count(form, `hx-get="/frag/search"`); got != 1 {
		t.Errorf("hx-get count = %d, want one form-level trigger; form=%s", got, form)
	}
	for _, want := range []string{
		`hx-trigger="submit, search, keyup changed delay:250ms from:#sp-filters, change from:#sp-filters"`,
		`type="datetime-local" name="created_after"`,
		`value="2026-01-01T00:00:00"`,
		`for="sp-q"`,
		`for="sp-project"`,
		`for="sp-tags"`,
		`for="sp-metadata"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("search form missing %q", want)
		}
	}
}

func TestSearchDatetimeLocalReachesStore(t *testing.T) {
	store := newFilterStore(1)
	mux := newFilterServer(t, store)
	values := url.Values{
		"q":              {"hello"},
		"kind":           {"keyword"},
		"created_after":  {"2026-01-01T02:03"},
		"updated_before": {"2026-02-03T04:05:06"},
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/frag/search?"+values.Encode(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	wantCreated := time.Date(2026, 1, 1, 2, 3, 0, 0, time.UTC)
	wantUpdated := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	if !store.lastKeywordFilter.CreatedAfter.Equal(wantCreated) || !store.lastKeywordFilter.UpdatedBefore.Equal(wantUpdated) {
		t.Fatalf("keyword filter = %#v", store.lastKeywordFilter)
	}
	push := rec.Header().Get("HX-Push-Url")
	if push == "" {
		t.Fatal("missing HX-Push-Url")
	}
	u, err := url.Parse(push)
	if err != nil {
		t.Fatalf("parse HX-Push-Url %q: %v", push, err)
	}
	if u.Path != "/search" || u.Query().Get("q") != "hello" || u.Query().Get("created_after") != "2026-01-01T02:03:00Z" {
		t.Errorf("HX-Push-Url = %s, want canonical /search URL with filters", push)
	}
	if strings.Contains(push, "/frag/") {
		t.Errorf("HX-Push-Url leaks fragment path: %s", push)
	}
}

func TestDropdownSeeAllPreservesAndEscapesFilters(t *testing.T) {
	mux := newFilterServer(t, newFilterStore(1))
	rawMetadata := `{"type":"a&b"}`
	values := map[string]string{
		"q":              "hello & goodbye",
		"kind":           "keyword",
		"project":        "p",
		"tags":           "a,b",
		"metadata":       rawMetadata,
		"created_after":  "2026-01-01T00:00:00Z",
		"created_before": "2026-02-01T00:00:00Z",
		"updated_after":  "2026-01-15T00:00:00Z",
		"updated_before": "2026-03-01T00:00:00Z",
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/frag/search?"+filterQuery(values)+"&mode=dropdown", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	u := extractHref(t, rec.Body.String(), "See all results")
	for key, want := range values {
		if got := u.Query().Get(key); got != want {
			t.Errorf("see-all %s = %q, want %q (href %s)", key, got, want, u)
		}
	}
}
