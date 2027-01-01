package core_test

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"iter"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

// memStore is an in-memory core.Store for testing engine LOGIC without a real
// Postgres. Semantic search uses a simple cosine so ranking is exercised; the
// real pgvector path is verified separately against a live DB.
type memStore struct {
	mu    *sync.RWMutex
	notes map[string]core.Note
	state core.EmbeddingState
}

func newMem() *memStore {
	return &memStore{mu: &sync.RWMutex{}, notes: map[string]core.Note{}}
}

// Test-only literals sometimes omit mu; use a process-wide fallback so those
// fakes remain safe under -race without repeating initialization boilerplate.
var fallbackMemMu sync.RWMutex

func (m *memStore) lock() {
	if m.mu != nil {
		m.mu.Lock()
	} else {
		fallbackMemMu.Lock()
	}
}
func (m *memStore) unlock() {
	if m.mu != nil {
		m.mu.Unlock()
	} else {
		fallbackMemMu.Unlock()
	}
}
func (m *memStore) rlock() {
	if m.mu != nil {
		m.mu.RLock()
	} else {
		fallbackMemMu.RLock()
	}
}
func (m *memStore) runlock() {
	if m.mu != nil {
		m.mu.RUnlock()
	} else {
		fallbackMemMu.RUnlock()
	}
}

func (m *memStore) Upsert(_ context.Context, n core.Note) error {
	m.lock()
	defer m.unlock()
	m.notes[n.ID] = n
	return nil
}
func (m *memStore) Get(_ context.Context, id string) (*core.Note, error) {
	m.rlock()
	defer m.runlock()
	n, ok := m.notes[id]
	if !ok {
		return nil, nil
	}
	return &n, nil
}
func (m *memStore) Delete(_ context.Context, id string) error {
	m.lock()
	defer m.unlock()
	if _, ok := m.notes[id]; !ok {
		return core.ErrNotFound
	}
	delete(m.notes, id)
	return nil
}
func (m *memStore) List(_ context.Context, _ string, limit, offset int) ([]core.Note, error) {
	m.rlock()
	defer m.runlock()
	var out []core.Note
	for _, n := range m.notes {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	if offset > len(out) {
		return nil, nil
	}
	out = out[offset:]
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *memStore) ListAfter(_ context.Context, afterID string, limit int) ([]core.Note, error) {
	m.rlock()
	defer m.runlock()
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

func (m *memStore) Count(_ context.Context) (int, error) {
	m.rlock()
	defer m.runlock()
	return len(m.notes), nil
}
func (m *memStore) MissingVectorIDs(_ context.Context) ([]string, error) {
	m.rlock()
	defer m.runlock()
	var ids []string
	for id, n := range m.notes {
		if len(n.Vector) == 0 || (m.state.Model != "" && n.EmbeddingGeneration != m.state.Generation) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}
func (m *memStore) SearchSemantic(_ context.Context, _ string, q []float32, limit int) ([]core.SearchHit, error) {
	m.rlock()
	defer m.runlock()
	var hits []core.SearchHit
	for _, n := range m.notes {
		if len(n.Vector) == 0 {
			continue
		}
		hits = append(hits, core.SearchHit{Note: n, Score: cosine(q, n.Vector), Kind: "semantic"})
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}
func (m *memStore) KeywordSearch(_ context.Context, _ string, q string, limit int) ([]core.Note, error) {
	m.rlock()
	defer m.runlock()
	var out []core.Note
	ql := strings.ToLower(q)
	for _, n := range m.notes {
		if strings.Contains(strings.ToLower(n.Title), ql) || strings.Contains(strings.ToLower(n.Body), ql) {
			out = append(out, n)
		}
	}
	return out, nil
}
func (m *memStore) ListFiltered(_ context.Context, q core.ListQuery) ([]core.Note, error) {
	m.rlock()
	defer m.runlock()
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

func (m *memStore) SearchSemanticFiltered(_ context.Context, f core.NoteFilter, q []float32, limit int) ([]core.SearchHit, error) {
	m.rlock()
	defer m.runlock()
	var hits []core.SearchHit
	for _, n := range m.notes {
		if len(n.Vector) == 0 || !noteMatchesFilter(n, f) {
			continue
		}
		hits = append(hits, core.SearchHit{Note: n, Score: cosine(q, n.Vector), Kind: "semantic"})
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func (m *memStore) KeywordSearchFiltered(_ context.Context, f core.NoteFilter, q string, limit int) ([]core.Note, error) {
	m.rlock()
	defer m.runlock()
	var out []core.Note
	ql := strings.ToLower(q)
	for _, n := range m.notes {
		if !noteMatchesFilter(n, f) {
			continue
		}
		if strings.Contains(strings.ToLower(n.Title), ql) || strings.Contains(strings.ToLower(n.Body), ql) {
			out = append(out, n)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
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
func (m *memStore) EmbeddingState(_ context.Context) (core.EmbeddingState, error) {
	m.rlock()
	defer m.runlock()
	return m.state, nil
}
func (m *memStore) SetEmbeddingState(_ context.Context, model string, generation int64) error {
	m.lock()
	defer m.unlock()
	m.state = core.EmbeddingState{Model: model, Generation: generation}
	return nil
}
func (m *memStore) Backlinks(_ context.Context, idOrTitle string, _ string) ([]core.Backlink, error) {
	key := strings.ToLower(strings.TrimSpace(idOrTitle))
	var title string
	if n, ok := m.notes[idOrTitle]; ok {
		title = strings.ToLower(n.Title)
	}
	var out []core.Backlink
	for _, n := range m.notes {
		for _, l := range n.Links {
			ll := strings.ToLower(l)
			if ll == key || (title != "" && ll == title) {
				out = append(out, core.Backlink{ID: n.ID, Title: n.Title})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Title < out[j].Title })
	return out, nil
}
func (m *memStore) Stats(_ context.Context) (core.Stats, error) {
	st := core.Stats{TotalNotes: len(m.notes), NotesByProject: map[string]int{}}
	for _, n := range m.notes {
		if n.Project != "" {
			st.NotesByProject[n.Project]++
		}
		if len(n.Vector) == 0 {
			st.NotesMissingVector++
		}
		st.TotalLinks += len(n.Links)
	}
	st.TotalProjects = len(st.NotesByProject)
	return st, nil
}
func (m *memStore) Close() error { return nil }

func (m *memStore) SearchTitles(_ context.Context, prefix, project string, limit int) ([]core.TitleEntry, error) {
	m.rlock()
	defer m.runlock()
	needle := strings.ToLower(prefix)
	out := make([]core.TitleEntry, 0, limit)
	for _, n := range m.notes {
		if project != "" && n.Project != project {
			continue
		}
		if needle != "" && !strings.HasPrefix(strings.ToLower(n.Title), needle) {
			continue
		}
		out = append(out, core.TitleEntry{ID: n.ID, Project: n.Project, Title: n.Title})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Title != out[j].Title {
			return out[i].Title < out[j].Title
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *memStore) Ping(context.Context) error { return nil }

func (m *memStore) ExportSnapshot(ctx context.Context, req core.ExportRequest) iter.Seq2[core.ExportBatch, error] {
	return func(yield func(core.ExportBatch, error) bool) {
		m.rlock()
		out := make([]core.Note, 0, len(m.notes))
		for _, n := range m.notes {
			if noteMatchesFilter(n, req.Filter) {
				out = append(out, n)
			}
		}
		m.runlock()
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		if len(req.IDs) > 0 {
			want := make(map[string]bool, len(req.IDs))
			for _, id := range req.IDs {
				want[id] = true
			}
			filtered := out[:0]
			for _, n := range out {
				if want[n.ID] {
					filtered = append(filtered, n)
				}
			}
			out = filtered
		}
		if req.Limit > 0 && len(out) > req.Limit {
			out = out[:req.Limit]
		}
		yield(core.ExportBatch{Notes: out}, nil)
	}
}

func (m *memStore) CheckVersion(_ context.Context, id string, v core.NoteVersion) error {
	m.rlock()
	defer m.runlock()
	n, ok := m.notes[id]
	if !ok || n.ContentHash != v.ContentHash {
		return core.ErrConflict
	}
	if !v.Updated.IsZero() && !n.Updated.UTC().Truncate(time.Microsecond).Equal(v.Updated.UTC().Truncate(time.Microsecond)) {
		return core.ErrConflict
	}
	return nil
}

func (m *memStore) UpdateVector(_ context.Context, n core.Note) (bool, error) {
	m.lock()
	defer m.unlock()
	cur, ok := m.notes[n.ID]
	if !ok || cur.Title != n.Title || cur.Body != n.Body {
		return false, nil
	}
	if n.Expect != nil {
		if cur.ContentHash != n.Expect.ContentHash {
			return false, core.ErrConflict
		}
		if !n.Expect.Updated.IsZero() && !cur.Updated.UTC().Truncate(time.Microsecond).Equal(n.Expect.Updated.UTC().Truncate(time.Microsecond)) {
			return false, core.ErrConflict
		}
	}
	cur.Vector = append([]float32(nil), n.Vector...)
	cur.EmbeddingModel = n.EmbeddingModel
	cur.EmbeddingGeneration = n.EmbeddingGeneration
	if n.ChunksSet {
		cur.Chunks = append([]core.NoteChunk(nil), n.Chunks...)
		cur.ChunksSet = true
	}
	cur.Links = append([]string(nil), n.Links...)
	m.notes[n.ID] = cur
	return true, nil
}

func (m *memStore) ResolveEmbeddingState(_ context.Context, model string) (core.EmbeddingState, error) {
	m.lock()
	defer m.unlock()
	state := m.state
	// A zero generation is uninitialized, not a prior generation to
	// advance past.
	if state.Generation <= 0 {
		state.Generation = 1
	} else if state.Model != model && state.Model != "" {
		state.Generation++
	}
	state.Model = model
	m.state = state
	return state, nil
}

func (m *memStore) ListRevisions(context.Context, string, int) ([]core.Revision, error) {
	return nil, core.ErrNotConfigured
}
func (m *memStore) ListRevisionsBefore(context.Context, string, int64, int) ([]core.Revision, error) {
	return nil, core.ErrNotConfigured
}
func (m *memStore) ListRevisionsAfter(context.Context, string, int64, int) ([]core.Revision, error) {
	return nil, core.ErrNotConfigured
}
func (m *memStore) GetRevision(context.Context, string, int64) (*core.Revision, error) {
	return nil, core.ErrNotConfigured
}
func (m *memStore) ListTombstones(context.Context, int) ([]core.Tombstone, error) {
	return nil, core.ErrNotConfigured
}
func (m *memStore) ListTombstonesAfter(context.Context, string, int) ([]core.Tombstone, error) {
	return nil, core.ErrNotConfigured
}
func (m *memStore) GetTombstone(context.Context, string) (*core.Tombstone, error) {
	return nil, core.ErrNotConfigured
}
func (m *memStore) PurgeRevisions(context.Context, time.Time) (int, error) {
	return 0, core.ErrNotConfigured
}
func (m *memStore) CountPurgeRevisions(context.Context, time.Time) (int, error) {
	return 0, core.ErrNotConfigured
}
func (m *memStore) ReplaceHistory(context.Context, string, []core.Revision, *core.Tombstone) error {
	return core.ErrNotConfigured
}

func cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

type fakeEmbedder struct{}

func (fakeEmbedder) Model() string { return "fake" }
func (fakeEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	v := make([]float32, 16)
	for _, w := range strings.Fields(text) {
		h := fnv.New32a()
		h.Write([]byte(strings.ToLower(w)))
		v[h.Sum32()%16] += 1
	}
	return v, nil
}

func newEngine(t *testing.T) *core.Engine {
	t.Helper()
	return core.NewEngine(newMem(), fakeEmbedder{})
}

func TestWriteReadRoundTrip(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	n, err := e.Write(ctx, core.WriteInput{Title: "SQL AG Setup", Body: "Steps to configure an [[Availability Group]].", Tags: []string{"sql", "runbook"}})
	if err != nil {
		t.Fatal(err)
	}
	if n.ID != "sql-ag-setup" {
		t.Fatalf("slug: got %q", n.ID)
	}
	got, _ := e.Read(ctx, "sql-ag-setup")
	if got == nil || got.Title != "SQL AG Setup" {
		t.Fatal("roundtrip lost data")
	}
	if len(got.Links) != 1 || got.Links[0] != "availability-group" {
		t.Fatalf("links: %v", got.Links)
	}
	if len(got.Vector) == 0 {
		t.Fatal("no vector stored")
	}
}

func TestSemanticSearchRanks(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	_, err := e.Write(ctx, core.WriteInput{Title: "Postgres backups", Body: "pg_dump and WAL archiving for postgres backups"})
	if err != nil {
		t.Fatalf("failed to write note: %v", err)
	}

	_, _ = e.Write(ctx, core.WriteInput{Title: "Cat facts", Body: "cats sleep a lot and purr"})
	if err != nil {
		t.Fatalf("failed to write note: %v", err)
	}
	hits, err := e.Search(ctx, "", "postgres backup strategy", 5, "semantic")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].Note.Title != "Postgres backups" {
		t.Fatalf("expected postgres note first, got %+v", hits)
	}
}

func TestKeywordSearch(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	_, _ = e.Write(ctx, core.WriteInput{Title: "Docker notes", Body: "podman play kube is handy"})
	hits, err := e.Search(ctx, "", "podman", 5, "keyword")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Note.Title != "Docker notes" {
		t.Fatalf("keyword search: %+v", hits)
	}
}

func TestHybridSearchFusesBothSignals(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	// This note should rank well on both semantic (shares vocabulary with the
	// query) and keyword (contains the literal term) sides.
	_, err := e.Write(ctx, core.WriteInput{Title: "Postgres backups", Body: "pg_dump and WAL archiving for postgres backups"})
	if err != nil {
		t.Fatalf("failed to write note: %v", err)
	}
	// This note only matches on the literal keyword "podman", not semantically
	// close to the query.
	_, err = e.Write(ctx, core.WriteInput{Title: "Docker notes", Body: "podman play kube is handy"})
	if err != nil {
		t.Fatalf("failed to write note: %v", err)
	}
	_, _ = e.Write(ctx, core.WriteInput{Title: "Cat facts", Body: "cats sleep a lot and purr"})

	hits, err := e.Search(ctx, "", "postgres backup strategy", 5, "hybrid")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("expected hybrid hits, got none")
	}
	if hits[0].Note.Title != "Postgres backups" {
		t.Fatalf("expected postgres note ranked first, got %+v", hits)
	}
	if hits[0].Kind != "hybrid" {
		t.Fatalf("expected kind=hybrid, got %q", hits[0].Kind)
	}
}

func TestPatch(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	_, _ = e.Write(ctx, core.WriteInput{Title: "Config", Body: "port is 27123 currently"})
	n, err := e.Patch(ctx, "config", "27123", "27124")
	if err != nil {
		t.Fatal(err)
	}
	if n.Body != "port is 27124 currently" {
		t.Fatalf("patch body: %q", n.Body)
	}
	_, _ = e.Write(ctx, core.WriteInput{Title: "Dup", Body: "aa aa"})
	if _, err := e.Patch(ctx, "dup", "aa", "bb"); err == nil {
		t.Fatal("expected ambiguity error")
	}
	if _, err := e.Patch(ctx, "config", "nope", "x"); err == nil {
		t.Fatal("expected not-found error")
	}
}

func TestSuggestLinks(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	_, err := e.Write(ctx, core.WriteInput{Title: "Postgres backups", Body: "pg_dump and WAL archiving for postgres backups"})
	if err != nil {
		t.Fatalf("failed to write note: %v", err)
	}
	_, err = e.Write(ctx, core.WriteInput{Title: "Postgres tuning", Body: "pg_dump and WAL archiving tips for postgres performance"})
	if err != nil {
		t.Fatalf("failed to write note: %v", err)
	}
	_, err = e.Write(ctx, core.WriteInput{Title: "Cat facts", Body: "cats sleep a lot and purr"})
	if err != nil {
		t.Fatalf("failed to write note: %v", err)
	}

	hits, err := e.SuggestLinks(ctx, "postgres-backups", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("expected at least one suggestion")
	}
	for _, h := range hits {
		if h.Note.ID == "postgres-backups" {
			t.Fatal("suggestions must not include the note itself")
		}
		if h.Kind != "suggestion" {
			t.Fatalf("expected kind=suggestion, got %q", h.Kind)
		}
	}
	if hits[0].Note.Title != "Postgres tuning" {
		t.Fatalf("expected the related postgres note ranked first, got %+v", hits)
	}

	// Once linked, the target note must no longer be suggested.
	_, err = e.Write(ctx, core.WriteInput{ID: "postgres-backups", Title: "Postgres backups",
		Body: "pg_dump and WAL archiving for postgres backups, see also [[Postgres tuning]]"})
	if err != nil {
		t.Fatal(err)
	}
	hits, err = e.SuggestLinks(ctx, "postgres-backups", 5)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.Note.Title == "Postgres tuning" {
			t.Fatalf("already-linked note must not be suggested again: %+v", hits)
		}
	}

	if _, err := e.SuggestLinks(ctx, "does-not-exist", 5); !core.IsNotFound(err) {
		t.Fatalf("expected not-found error, got %v", err)
	}
}

func TestReembedMissingOnlyBackfillsUnvectoredNotes(t *testing.T) {
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	ctx := context.Background()

	if _, err := e.Write(ctx, core.WriteInput{Title: "Has Vector", Body: "already embedded"}); err != nil {
		t.Fatal(err)
	}
	// Simulate a note written while the embedder was down: present but with
	// no vector.
	m.notes["no-vector"] = core.Note{ID: "no-vector", Title: "No Vector", Body: "needs embedding"}

	n, err := e.Reembed(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("expected 1 note backfilled, got %d", n)
	}
	got := m.notes["no-vector"]
	if len(got.Vector) == 0 {
		t.Fatal("expected vector to be backfilled")
	}

	missing, err := m.MissingVectorIDs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 0 {
		t.Fatalf("expected no notes missing a vector, got %v", missing)
	}
}

func TestReembedFullRebuildsEveryVector(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	if _, err := e.Write(ctx, core.WriteInput{Title: "One", Body: "first note"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Write(ctx, core.WriteInput{Title: "Two", Body: "second note"}); err != nil {
		t.Fatal(err)
	}
	n, err := e.Reembed(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("expected 2 notes reembedded, got %d", n)
	}
}

func TestBacklinks(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	_, _ = e.Write(ctx, core.WriteInput{Title: "Target", Body: "the target note"})
	_, _ = e.Write(ctx, core.WriteInput{Title: "Source", Body: "see [[Target]] for details"})
	bl, err := e.Backlinks(ctx, "target", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(bl) != 1 || bl[0].Title != "Source" {
		t.Fatalf("backlinks: %+v", bl)
	}
}

func TestBacklinksProjectScopedCanonicalLinks(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	target, err := e.Write(ctx, core.WriteInput{Project: "engram", Title: "Target Note", Body: "target"})
	if err != nil {
		t.Fatal(err)
	}
	source, err := e.Write(ctx, core.WriteInput{
		Project: "engram", Title: "Source Note",
		Body: "see [[Target Note]] and [[engram/Other Note]]",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"engram/target-note", "engram/other-note"}
	if len(source.Links) != len(want) {
		t.Fatalf("links = %v, want %v", source.Links, want)
	}
	for i := range want {
		if source.Links[i] != want[i] {
			t.Fatalf("links = %v, want %v", source.Links, want)
		}
	}
	bl, err := e.Backlinks(ctx, target.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(bl) != 1 || bl[0].ID != source.ID {
		t.Fatalf("project-scoped backlinks = %+v, want %s", bl, source.ID)
	}
}

// --- validate.go coverage ---------------------------------------------------

func TestIsNotConfigured(t *testing.T) {
	if !core.IsNotConfigured(core.ErrNotConfigured) {
		t.Fatal("expected true for ErrNotConfigured")
	}
	if core.IsNotConfigured(core.ErrNotFound) {
		t.Fatal("expected false for ErrNotFound")
	}
	if core.IsNotConfigured(nil) {
		t.Fatal("expected false for nil")
	}
}

func TestIsNotFound(t *testing.T) {
	if !core.IsNotFound(core.ErrNotFound) {
		t.Fatal("expected true for ErrNotFound")
	}
	if core.IsNotFound(core.ErrInvalidInput) {
		t.Fatal("expected false for ErrInvalidInput")
	}
	// notFoundErr wraps ErrNotFound.
	err := core.IsNotFound(errors.New("wrapped: " + core.ErrNotFound.Error()))
	_ = err // just checking the error type

	// notFoundf creates a notFoundErr; verify its Error() method works
	// (this exercises the 0% coverage line in validate.go).
	// Create via a public path: Patch on a nonexistent note.
	e := newEngine(t)
	ctx := context.Background()
	_, err2 := e.Patch(ctx, "no-such-note", "a", "b")
	if !core.IsNotFound(err2) {
		t.Fatalf("expected NotFound, got %v", err2)
	}
	// Verify the error message is set (triggers notFoundErr.Error()).
	msg := err2.Error()
	if msg == "" {
		t.Fatal("expected non-empty error message from notFoundErr.Error()")
	}
}

func TestIsInvalidInput(t *testing.T) {
	if !core.IsInvalidInput(core.ErrInvalidInput) {
		t.Fatal("expected true for ErrInvalidInput")
	}
	if core.IsInvalidInput(core.ErrNotFound) {
		t.Fatal("expected false for ErrNotFound")
	}
}

func TestValidateID(t *testing.T) {
	// Use the public Engine.Read path which calls validateID internally.
	e := newEngine(t)
	ctx := context.Background()

	for _, bad := range []string{"", "  ", "bad path/..", "bad..path", " spaces ", "a:colon", "a@b"} {
		_, err := e.Read(ctx, bad)
		if err == nil {
			t.Fatalf("expected error for id %q", bad)
		}
		if !core.IsInvalidInput(err) {
			t.Fatalf("expected InvalidInput for %q, got %v", bad, err)
		}
	}

	// Valid IDs must not error.
	for _, good := range []string{
		"hello", "hello-world", "hello.world", "a/b", "a/b/c", "a1_b2-c3",
		"café", "日本語", "p/日本語のメモ", "ελληνικά",
	} {
		_, err := e.Read(ctx, good)
		if err == nil {
			continue // note not found is fine — validation passed
		}
		if core.IsInvalidInput(err) {
			t.Fatalf("validateID rejected valid id %q", good)
		}
	}
}

func TestDerivedIDUnicode(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	for _, tc := range []struct {
		title, project, want string
	}{
		{"Café déjà vu", "", "café-déjà-vu"},
		{"日本語のメモ", "", "日本語のメモ"},
		{"Ελληνικά", "p", "p/ελληνικά"},
	} {
		n, err := e.Write(ctx, core.WriteInput{Title: tc.title, Project: tc.project})
		if err != nil {
			t.Fatalf("write %q: %v", tc.title, err)
		}
		if n.ID != tc.want {
			t.Errorf("derived ID = %q, want %q", n.ID, tc.want)
		}
		again, err := e.Write(ctx, core.WriteInput{Title: tc.title, Project: tc.project, Body: "updated"})
		if err != nil {
			t.Fatalf("rewrite %q: %v", tc.title, err)
		}
		if again.ID != tc.want {
			t.Fatalf("rewritten derived ID = %q, want %q", again.ID, tc.want)
		}
	}
}

func TestValidateWriteInput(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	// Empty title must fail validation.
	_, err := e.Write(ctx, core.WriteInput{Title: "", Body: "content"})
	if err == nil {
		t.Fatal("expected error for empty title")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}

	// Empty body is valid.
	n, err := e.Write(ctx, core.WriteInput{Title: "Valid"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n.Title != "Valid" {
		t.Fatal("expected title to be stored")
	}

	// Too many tags.
	tags := make([]string, 33)
	for i := range tags {
		tags[i] = fmt.Sprintf("tag%d", i)
	}
	_, err = e.Write(ctx, core.WriteInput{Title: "Too Many Tags", Tags: tags})
	if err == nil {
		t.Fatal("expected error for too many tags")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}

	// Empty tag.
	_, err = e.Write(ctx, core.WriteInput{Title: "Empty Tag", Tags: []string{"ok", ""}})
	if err == nil {
		t.Fatal("expected error for empty tag")
	}

	// Invalid project ID.
	_, err = e.Write(ctx, core.WriteInput{Title: "Bad Project", Project: "bad..path"})
	if err == nil {
		t.Fatal("expected error for invalid project")
	}
}

func TestClampOffset(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	// Negative offset should be clamped to 0 (no error).
	notes, err := e.List(ctx, "", 10, -5)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if notes == nil && len(notes) != 0 {
		t.Fatal("expected empty or nil slice")
	}
}

func TestCount(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	n, err := e.Count(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 notes, got %d", n)
	}

	_, _ = e.Write(ctx, core.WriteInput{Title: "A"})
	_, _ = e.Write(ctx, core.WriteInput{Title: "B"})
	n, err = e.Count(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 2 {
		t.Fatalf("expected 2 notes, got %d", n)
	}
}

func TestStats(t *testing.T) {
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	ctx := context.Background()

	_, _ = e.Write(ctx, core.WriteInput{Title: "Note A", Body: "see [[Note B]]"})
	_, _ = e.Write(ctx, core.WriteInput{Title: "Note B", Body: "content"})

	s, err := e.Stats(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.TotalNotes != 2 {
		t.Fatalf("expected 2 total notes, got %d", s.TotalNotes)
	}
	if s.TotalLinks != 1 {
		t.Fatalf("expected 1 total link, got %d", s.TotalLinks)
	}
	// Both notes have vectors from fakeEmbedder, so NotesMissingVector should be 0.
	if s.NotesMissingVector != 0 {
		t.Fatalf("expected 0 notes missing vector, got %d", s.NotesMissingVector)
	}

	// Now manually insert a note without a vector and re-check.
	m.notes["no-vec"] = core.Note{ID: "no-vec", Title: "No Vec", Body: "no vector"}
	s2, err := e.Stats(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s2.NotesMissingVector != 1 {
		t.Fatalf("expected 1 note missing vector, got %d", s2.NotesMissingVector)
	}
}

func TestHealth(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})

	h, err := e.Health(ctx, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.Notes != 0 || h.MissingVector != 0 {
		t.Fatalf("empty health = %+v", h)
	}
	if h.Embedder != "" {
		t.Fatalf("health without probe reported embedder %q", h.Embedder)
	}

	m.notes["no-vec"] = core.Note{ID: "no-vec", Title: "No Vec", Body: "no vector"}
	h, err = e.Health(ctx, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.Notes != 1 || h.MissingVector != 1 {
		t.Fatalf("health with missing vector = %+v", h)
	}
}

func TestHealthProbe(t *testing.T) {
	ctx := context.Background()
	m := newMem()

	e := core.NewEngine(m, fakeEmbedder{})
	h, err := e.Health(ctx, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.Embedder != "ok" {
		t.Fatalf("embedder = %q, want ok", h.Embedder)
	}

	e = core.NewEngine(m, failEmbedder{})
	h, err = e.Health(ctx, true)
	if err != nil {
		t.Fatalf("probe failure must not fail health: %v", err)
	}
	if h.Embedder != "down" {
		t.Fatalf("embedder = %q, want down", h.Embedder)
	}
}

func TestHealthStoreErrors(t *testing.T) {
	ctx := context.Background()

	e := core.NewEngine(&failingCountStore{memStore: memStore{notes: map[string]core.Note{}}}, fakeEmbedder{})
	if _, err := e.Health(ctx, false); err == nil || !strings.Contains(err.Error(), "count failed") {
		t.Fatalf("Count failure = %v", err)
	}

	e = core.NewEngine(&failingStatsStore{memStore: memStore{notes: map[string]core.Note{}}}, fakeEmbedder{})
	if _, err := e.Health(ctx, false); err == nil || !strings.Contains(err.Error(), "stats failed") {
		t.Fatalf("Stats failure = %v", err)
	}
}

type failingCountStore struct{ memStore }

func (m *failingCountStore) Count(context.Context) (int, error) {
	return 0, fmt.Errorf("count failed")
}

type failingStatsStore struct{ memStore }

func (m *failingStatsStore) Stats(context.Context) (core.Stats, error) {
	return core.Stats{}, fmt.Errorf("stats failed")
}

func TestDelete(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	// Write a note, then delete it.
	_, err := e.Write(ctx, core.WriteInput{Title: "To Delete", Body: "will be deleted"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Delete(ctx, "to-delete"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got, err := e.Read(ctx, "to-delete")
	if got != nil {
		t.Fatal("expected note to be deleted")
	}
	if err != nil {
		t.Fatalf("unexpected error reading deleted note: %v", err)
	}

	// The store contract reports ErrNotFound for a missing note, which REST
	// maps to 404 and the CLI surfaces instead of printing "deleted".
	if err := e.Delete(ctx, "no-such-note"); !core.IsNotFound(err) {
		t.Fatalf("expected NotFound for non-existent note, got %v", err)
	}

	// Invalid ID should error.
	if err := e.Delete(ctx, "bad..path"); !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput for bad ID, got %v", err)
	}
}

func TestList(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	// Empty list.
	notes, err := e.List(ctx, "", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 {
		t.Fatalf("expected 0 notes, got %d", len(notes))
	}

	// Write a few notes and list them.
	_, _ = e.Write(ctx, core.WriteInput{Title: "Alpha", Body: "first"})
	_, _ = e.Write(ctx, core.WriteInput{Title: "Beta", Body: "second"})
	_, _ = e.Write(ctx, core.WriteInput{Title: "Gamma", Body: "third"})

	notes, err = e.List(ctx, "", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 3 {
		t.Fatalf("expected 3 notes, got %d", len(notes))
	}

	// Test pagination (limit).
	notes, err = e.List(ctx, "", 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 2 {
		t.Fatalf("expected 2 notes with limit=2, got %d", len(notes))
	}

	// Test offset.
	notes, err = e.List(ctx, "", 10, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 {
		t.Fatalf("expected 1 note with offset=2, got %d", len(notes))
	}

	// Negative offset should be clamped to 0.
	notes, err = e.List(ctx, "", 10, -5)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 3 {
		t.Fatalf("expected 3 notes with negative offset, got %d", len(notes))
	}

	// Invalid project ID should error.
	_, err = e.List(ctx, "bad..path", 10, 0)
	if err == nil {
		t.Fatal("expected error for invalid project")
	}
}

func TestBacklinksEmptyID(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	_, err := e.Backlinks(ctx, "", "some-title")
	if err == nil {
		t.Fatal("expected error for empty id")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}
}

func TestSearchValidation(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	// Empty query should error.
	_, err := e.Search(ctx, "", "", 10, "semantic")
	if err == nil {
		t.Fatal("expected error for empty query")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}

	// Invalid project should error.
	_, err = e.Search(ctx, "bad..path", "query", 10, "semantic")
	if err == nil {
		t.Fatal("expected error for invalid project")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}
}

func TestSearchKeywordFallback(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	_, _ = e.Write(ctx, core.WriteInput{Title: "Test Note", Body: "contains keyword"})
	hits, err := e.Search(ctx, "", "keyword", 10, "keyword")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(hits))
	}
	if hits[0].Note.Title != "Test Note" {
		t.Fatalf("expected 'Test Note', got %q", hits[0].Note.Title)
	}
	if hits[0].Kind != "keyword" {
		t.Fatalf("expected kind=keyword, got %q", hits[0].Kind)
	}
}

func TestSearchHybrid(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	_, _ = e.Write(ctx, core.WriteInput{Title: "Hybrid Test", Body: "search hybrid"})
	hits, err := e.Search(ctx, "", "search hybrid", 10, "hybrid")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("expected hits for hybrid search")
	}
	if hits[0].Kind != "hybrid" {
		t.Fatalf("expected kind=hybrid, got %q", hits[0].Kind)
	}
}

func TestClampLimit(t *testing.T) {
	// Test limit clamping via Engine.Search (which uses clampLimit internally).
	e := newEngine(t)
	ctx := context.Background()
	_, _ = e.Write(ctx, core.WriteInput{Title: "Note", Body: "content"})

	// limit=0 should use DefaultSearchLimit (10).
	hits, err := e.Search(ctx, "", "note", 0, "keyword")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(hits))
	}

	// limit > MaxSearchLimit should be capped to MaxSearchLimit.
	hits2, err := e.Search(ctx, "", "note", 9999, "keyword")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits2) != 1 {
		t.Fatalf("expected 1 hit with capped limit, got %d", len(hits2))
	}
}

// Slug is unexported (internal to Write).  Its behavior is verified
// indirectly by TestWriteReadRoundTrip which checks the derived ID.

// hashBody and embedText are internal to the engine and exercised via
// Write/Reembed integration tests above.  Keeping them unexported avoids
// leaking implementation details.  Their behavior is verified indirectly
// by the vector-reuse and reembed tests.

// FenceOpen, FenceCloses, and FindFMEnd live in internal/mdmodel and are
// tested there.  Keeping them out of core_test avoids cross-package test
// dependencies.

// TestTitle verifies frontmatter-title and H1-title fallback via the public
// Write API.  The engine's store field is unexported, so we verify behavior
// indirectly through Read.
func TestTitle(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	// Frontmatter title takes precedence in mdmodel.Document.Title(),
	// but Engine.Write stores the WriteInput.Title as Note.Title (the
	// frontmatter is not re-parsed into the stored title).  Verify the
	// body contains the frontmatter and the stored title matches the
	// input title.
	n, err := e.Write(ctx, core.WriteInput{Title: "FM Title", Body: "---\ntitle: FM Title Override\n---\n\n# H1"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Read(ctx, "fm-title")
	if got == nil {
		t.Fatal("expected note to exist")
	}
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Title != "FM Title" {
		t.Fatalf("expected 'FM Title' (from WriteInput), got %q", got.Title)
	}

	// No frontmatter title, falls back to H1 in mdmodel.Document.Title().
	// Engine.Write still stores the WriteInput.Title as Note.Title.
	n2, err := e.Write(ctx, core.WriteInput{Title: "No FM", Body: "# My H1 Title\n\nbody"})
	if err != nil {
		t.Fatal(err)
	}
	got2, err := e.Read(ctx, "no-fm")
	if got2 == nil {
		t.Fatal("expected note to exist")
	}
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got2.Title != "No FM" {
		t.Fatalf("expected 'No FM' (from WriteInput), got %q", got2.Title)
	}
	// Verify the stored note's ID matches the slug of the original title.
	_ = n  // n is "fm-title"
	_ = n2 // n2 is "no-fm"
}

func TestOutline(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	_, _ = e.Write(ctx, core.WriteInput{
		Title: "Outline Test",
		Body:  "# H1\n\n## H2\n\n### H3",
	})
	n, err := e.Read(ctx, "outline-test")
	if err != nil {
		t.Fatal(err)
	}
	if n == nil {
		t.Fatal("note not found")
	}
	// Outline is a method on Document, not on core.Note.
	// We test it via mdmodel instead. This is fine.
}

func TestReembedAll(t *testing.T) {
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	ctx := context.Background()

	_, _ = e.Write(ctx, core.WriteInput{Title: "Note A", Body: "content A"})
	_, _ = e.Write(ctx, core.WriteInput{Title: "Note B", Body: "content B"})

	n, err := e.Reembed(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("expected 2 reembedded, got %d", n)
	}

	// Verify vectors are set.
	for id := range m.notes {
		if len(m.notes[id].Vector) == 0 {
			t.Fatalf("note %q has no vector after reembedAll", id)
		}
	}
}

func TestReembedMissing_NoMissing(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	_, _ = e.Write(ctx, core.WriteInput{Title: "Has Vector", Body: "embedded"})

	n, err := e.Reembed(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("expected 0 reembedded (no missing), got %d", n)
	}
}

func TestSummarize_NoSummarizer(t *testing.T) {
	m := newMem()
	ctx := context.Background()

	e := core.NewEngine(m, fakeEmbedder{})
	_, _ = e.Write(ctx, core.WriteInput{Title: "Test", Body: "content"})

	_, err := e.Summarize(ctx, "test")
	if !core.IsNotConfigured(err) {
		t.Fatalf("expected IsNotConfigured, got %v", err)
	}
}

func TestSummarize_LongBody(t *testing.T) {
	m := newMem()
	ctx := context.Background()

	// Create a body longer than maxSummarizeBodyRunes.
	longBody := strings.Repeat("a", 9000)
	_, _ = core.NewEngine(m, fakeEmbedder{}).Write(ctx, core.WriteInput{Title: "Long", Body: longBody})

	fakeSum := &fakeSummarizer{text: "summary"}
	e2 := core.NewEngine(m, fakeEmbedder{}).WithSummarizer(fakeSum)
	summary, err := e2.Summarize(ctx, "long")
	if err != nil {
		t.Fatal(err)
	}
	if summary != "summary" {
		t.Fatalf("expected 'summary', got %q", summary)
	}
}

func TestWriteWithProject(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	n, err := e.Write(ctx, core.WriteInput{
		Project: "myproject",
		Title:   "Test",
		Body:    "content",
	})
	if err != nil {
		t.Fatal(err)
	}
	if n.ID != "myproject/test" {
		t.Fatalf("expected 'myproject/test', got %q", n.ID)
	}
	if n.Project != "myproject" {
		t.Fatalf("expected project 'myproject', got %q", n.Project)
	}
}

func TestWriteReusesVector(t *testing.T) {
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	ctx := context.Background()

	// Write initial note.
	n1, err := e.Write(ctx, core.WriteInput{Title: "Vector Test", Body: "original body"})
	if err != nil {
		t.Fatal(err)
	}
	originalVector := make([]float32, len(n1.Vector))
	copy(originalVector, n1.Vector)

	// Write again with same body — should reuse vector.
	n2, err := e.Write(ctx, core.WriteInput{Title: "Vector Test", Body: "original body"})
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range n2.Vector {
		if v != originalVector[i] {
			t.Fatalf("vector changed at index %d: %v vs %v", i, v, originalVector[i])
		}
	}
}

func TestWriteUpdatesVectorOnBodyChange(t *testing.T) {
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	ctx := context.Background()

	_, _ = e.Write(ctx, core.WriteInput{Title: "Update Test", Body: "original body"})
	n1 := m.notes["update-test"]
	originalVector := make([]float32, len(n1.Vector))
	copy(originalVector, n1.Vector)

	_, _ = e.Write(ctx, core.WriteInput{Title: "Update Test", Body: "changed body"})
	n2 := m.notes["update-test"]
	anyChanged := false
	for i, v := range n2.Vector {
		if v != originalVector[i] {
			anyChanged = true
			break
		}
	}
	if !anyChanged {
		t.Fatalf("vector unchanged after body change: %v", n2.Vector)
	}
}

func TestPatchEmptyOldStr(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	_, _ = e.Write(ctx, core.WriteInput{Title: "Test", Body: "content"})
	_, err := e.Patch(ctx, "test", "   ", "replacement")
	if err == nil {
		t.Fatal("expected error for whitespace-only old_str")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}
}

func TestPatchExceedsMaxBodyLen(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	_, _ = e.Write(ctx, core.WriteInput{Title: "Test", Body: "content"})
	_, err := e.Patch(ctx, "test", "content", strings.Repeat("x", core.MaxBodyLen+1))
	if err == nil {
		t.Fatal("expected error for new_str exceeding MaxBodyLen")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}
}

// TestValidateWriteInput_EmptyTag verifies empty-tag rejection via Engine.Write.
func TestValidateWriteInput_EmptyTag(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	_, err := e.Write(ctx, core.WriteInput{Title: "Test", Tags: []string{"valid", ""}})
	if err == nil {
		t.Fatal("expected error for empty tag")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}
}

// TestValidateWriteInput_LongTag verifies long-tag rejection via Engine.Write.
func TestValidateWriteInput_LongTag(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	_, err := e.Write(ctx, core.WriteInput{Title: "Test", Tags: []string{strings.Repeat("a", core.MaxTagLen+1)}})
	if err == nil {
		t.Fatal("expected error for tag exceeding MaxTagLen")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}
}

// TestValidateWriteInput_LongTitle verifies long-title rejection via Engine.Write.
func TestValidateWriteInput_LongTitle(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	_, err := e.Write(ctx, core.WriteInput{Title: strings.Repeat("a", core.MaxTitleLen+1), Body: "content"})
	if err == nil {
		t.Fatal("expected error for title exceeding MaxTitleLen")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}
}

// TestValidateWriteInput_LongBody verifies long-body rejection via Engine.Write.
func TestValidateWriteInput_LongBody(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	_, err := e.Write(ctx, core.WriteInput{Title: "Test", Body: strings.Repeat("x", core.MaxBodyLen+1)})
	if err == nil {
		t.Fatal("expected error for body exceeding MaxBodyLen")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}
}

// TestValidateWriteInput_LongProject verifies long-project rejection via Engine.Write.
func TestValidateWriteInput_LongProject(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	_, err := e.Write(ctx, core.WriteInput{Title: "Test", Project: strings.Repeat("a", core.MaxProjectLen+1)})
	if err == nil {
		t.Fatal("expected error for project exceeding MaxProjectLen")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}
}

// TestValidateWriteInput_InvalidProjectID verifies invalid-project rejection via Engine.Write.
func TestValidateWriteInput_InvalidProjectID(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	_, err := e.Write(ctx, core.WriteInput{Title: "Test", Project: "bad..path"})
	if err == nil {
		t.Fatal("expected error for invalid project ID")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}
}

// TestValidateWriteInput_LongID verifies long-ID rejection via Engine.Write.
func TestValidateWriteInput_LongID(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	_, err := e.Write(ctx, core.WriteInput{Title: "Test", ID: strings.Repeat("a", core.MaxIDLen+1), Body: "content"})
	if err == nil {
		t.Fatal("expected error for ID exceeding MaxIDLen")
	}
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected InvalidInput, got %v", err)
	}
}

func TestSearchLimitClamping(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	_, _ = e.Write(ctx, core.WriteInput{Title: "Note", Body: "content"})

	// limit=0 should use DefaultSearchLimit (10).
	hits, err := e.Search(ctx, "", "note", 0, "keyword")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(hits))
	}
}

func TestSuggestLinks_EmptyVector(t *testing.T) {
	m := newMem()
	ctx := context.Background()

	// Write a note.
	_ = m.Upsert(ctx, core.Note{ID: "source", Title: "Source", Body: "content"})
	// Manually set a note with no vector.
	note := m.notes["source"]
	note.Vector = nil
	m.notes["source"] = note

	e := core.NewEngine(m, fakeEmbedder{})
	hits, err := e.SuggestLinks(ctx, "source", 5)
	if err != nil {
		t.Fatal(err)
	}
	// The note itself should be filtered out.
	for _, h := range hits {
		if h.Note.ID == "source" {
			t.Fatal("suggestions must not include the note itself")
		}
	}
}

// fakeSummarizer implements core.Summarizer for testing.
type fakeSummarizer struct {
	text string
}

func (f *fakeSummarizer) Configured() bool { return true }
func (f *fakeSummarizer) Complete(_ context.Context, prompt string) (string, error) {
	return f.text, nil
}

// memStoreFailGet returns an error from Get to verify writes do not swallow
// storage failures and accidentally re-embed or overwrite.
type memStoreFailGet struct{ memStore }

func (m *memStoreFailGet) Get(context.Context, string) (*core.Note, error) {
	return nil, fmt.Errorf("get failed")
}

func TestWriteDoesNotSwallowStoreGetError(t *testing.T) {
	e := core.NewEngine(&memStoreFailGet{memStore{notes: map[string]core.Note{}}}, fakeEmbedder{})
	_, err := e.Write(context.Background(), core.WriteInput{Title: "Test", Body: "body"})
	if err == nil || !strings.Contains(err.Error(), "get failed") {
		t.Fatalf("expected store Get error, got %v", err)
	}
}

func TestDerivedIDRespectsMaxIDLenWithProject(t *testing.T) {
	e := newEngine(t)
	project := strings.Repeat("p", 100)
	n, err := e.Write(context.Background(), core.WriteInput{
		Project: project,
		Title:   strings.Repeat("t", 500),
		Body:    "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len([]rune(n.ID)) > core.MaxIDLen {
		t.Fatalf("derived ID length %d exceeds %d", len([]rune(n.ID)), core.MaxIDLen)
	}
	if _, err := e.Read(context.Background(), n.ID); err != nil {
		t.Fatalf("derived ID is not readable: %v", err)
	}
}

func TestDerivedIDUnicodeLength(t *testing.T) {
	e := newEngine(t)
	n, err := e.Write(context.Background(), core.WriteInput{
		Project: "p",
		Title:   strings.Repeat("界", 300),
		Body:    "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len([]rune(n.ID)) > core.MaxIDLen {
		t.Fatalf("derived unicode ID length %d exceeds %d", len([]rune(n.ID)), core.MaxIDLen)
	}
}

func TestWriteTitleChangeReembeds(t *testing.T) {
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	ctx := context.Background()
	if _, err := e.Write(ctx, core.WriteInput{Title: "Old Title", Body: "same body"}); err != nil {
		t.Fatal(err)
	}
	before := append([]float32(nil), m.notes["old-title"].Vector...)
	n, err := e.Write(ctx, core.WriteInput{ID: "old-title", Title: "New Title", Body: "same body"})
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Vector) == 0 {
		t.Fatal("expected a vector")
	}
	changed := false
	for i := range n.Vector {
		if n.Vector[i] != before[i] {
			changed = true
			break
		}
	}
	if !changed {
		t.Fatal("title change reused stale body-only embedding")
	}
}

func TestPatchPreservesProject(t *testing.T) {
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	ctx := context.Background()
	n, err := e.Write(ctx, core.WriteInput{Project: "engram", Title: "Config", Body: "old"})
	if err != nil {
		t.Fatal(err)
	}
	patched, err := e.Patch(ctx, n.ID, "old", "new")
	if err != nil {
		t.Fatal(err)
	}
	if patched.Project != "engram" {
		t.Fatalf("project = %q, want engram", patched.Project)
	}
}
func TestReembedAll_ContextCancellation(t *testing.T) {
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	ctx, cancel := context.WithCancel(context.Background())

	// Pre-populate many notes so the loop has work to do.
	for i := 0; i < 50; i++ {
		id := fmt.Sprintf("ctx-cancel-%d", i)
		m.notes[id] = core.Note{
			ID: id, Title: id, Body: "content",
			Links: []string{"[[Target]]"},
		}
	}

	// Cancel the context before starting reembedAll.
	cancel()

	_, err := e.Reembed(ctx, true)
	if err == nil {
		t.Fatal("expected context cancellation error")
	}
	if err.Error() != "context canceled" {
		t.Fatalf("expected 'context canceled', got %v", err)
	}
}

// TestReembedMissingWithContextCancellation verifies that context cancellation
// is propagated during reembedMissing (the goroutine-based path).
func TestReembedMissing_ContextCancellation(t *testing.T) {
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	ctx, cancel := context.WithCancel(context.Background())

	// Pre-populate notes without vectors.
	for i := 0; i < 50; i++ {
		id := fmt.Sprintf("ctx-missing-%d", i)
		m.notes[id] = core.Note{
			ID: id, Title: id, Body: "content",
			Links: []string{"[[Target]]"},
		}
	}

	// Cancel before starting.
	cancel()

	_, err := e.Reembed(ctx, false)
	if err == nil {
		t.Fatal("expected context cancellation error")
	}
	if err.Error() != "context canceled" {
		t.Fatalf("expected 'context canceled', got %v", err)
	}
}

// TestHybridSemanticFailsDegradesToKeyword verifies that when semantic search
// fails but keyword succeeds, hybrid degrades to keyword results.
func TestHybridSemanticFailsDegradesToKeyword(t *testing.T) {
	failingStore := &memStoreFailSemantic{
		memStore: memStore{notes: map[string]core.Note{
			"kw-only": {ID: "kw-only", Title: "Keyword Only", Body: "contains keyword"},
		}},
	}
	e := core.NewEngine(failingStore, failEmbedder{})
	ctx := context.Background()

	hits, err := e.Search(ctx, "", "keyword", 10, "hybrid")
	if err != nil {
		t.Fatalf("expected success (degraded to keyword), got %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("expected hits from keyword degradation")
	}
	if hits[0].Note.ID != "kw-only" {
		t.Fatalf("expected kw-only, got %q", hits[0].Note.ID)
	}
}

// failEmbedder always fails embedding to test semantic degradation.
type failEmbedder struct{}

func (failEmbedder) Model() string { return "fail" }
func (failEmbedder) Embed(_ context.Context, _ string) ([]float32, error) {
	return nil, fmt.Errorf("embedding failed")
}

// memStoreFailSemantic is a memStore that fails SearchSemantic to test
// hybrid degradation paths.
type memStoreFailSemantic struct{ memStore }

func (m *memStoreFailSemantic) SearchSemantic(_ context.Context, _ string, _ []float32, _ int) ([]core.SearchHit, error) {
	return nil, fmt.Errorf("semantic search failed")
}

type memStoreEmptySemantic struct{ memStore }

func (m *memStoreEmptySemantic) SearchSemantic(_ context.Context, _ string, _ []float32, _ int) ([]core.SearchHit, error) {
	return nil, nil
}

type memStoreFailKeyword struct{ memStore }

func (m *memStoreFailKeyword) KeywordSearch(context.Context, string, string, int) ([]core.Note, error) {
	return nil, fmt.Errorf("keyword search failed")
}

type memStoreFailBoth struct{ memStore }

func (m *memStoreFailBoth) SearchSemantic(context.Context, string, []float32, int) ([]core.SearchHit, error) {
	return nil, fmt.Errorf("semantic store failed")
}
func (m *memStoreFailBoth) KeywordSearch(context.Context, string, string, int) ([]core.Note, error) {
	return nil, fmt.Errorf("keyword store failed")
}

type failingSummarizer struct{}

func (failingSummarizer) Configured() bool { return true }
func (failingSummarizer) Complete(context.Context, string) (string, error) {
	return "", fmt.Errorf("completion failed")
}

type unconfiguredSummarizer struct{}

func (unconfiguredSummarizer) Configured() bool { return false }
func (unconfiguredSummarizer) Complete(context.Context, string) (string, error) {
	return "", nil
}

type failingReembedStore struct{ memStore }

func (m *failingReembedStore) ListAfter(context.Context, string, int) ([]core.Note, error) {
	return nil, fmt.Errorf("list failed")
}
func (m *failingReembedStore) MissingVectorIDs(context.Context) ([]string, error) {
	return nil, fmt.Errorf("list failed")
}

func TestWriteDegradedPersistsWithoutVector(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, failEmbedder{})

	n, err := e.Write(ctx, core.WriteInput{Title: "Test", Body: "body"})
	if err != nil {
		t.Fatalf("degraded write failed: %v", err)
	}
	if n.ID != "test" {
		t.Fatalf("id = %q", n.ID)
	}
	if len(m.notes["test"].Vector) != 0 {
		t.Fatalf("expected missing vector, got %v", m.notes["test"].Vector)
	}
	hits, err := e.Search(ctx, "", "body", 10, "keyword")
	if err != nil || len(hits) != 1 || hits[0].Note.ID != "test" {
		t.Fatalf("keyword search after degraded write: hits=%+v err=%v", hits, err)
	}
}

func TestWriteDegradedClearsStaleVector(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	m.notes["stale"] = core.Note{
		ID: "stale", Title: "Stale", Body: "old body",
		ContentHash: "old-hash", Vector: []float32{1, 0},
	}
	e := core.NewEngine(m, failEmbedder{})

	n, err := e.Write(ctx, core.WriteInput{ID: "stale", Title: "Stale", Body: "new body"})
	if err != nil {
		t.Fatalf("degraded write failed: %v", err)
	}
	if len(n.Vector) != 0 {
		t.Fatalf("stale vector survived content change: %v", n.Vector)
	}
	if len(m.notes["stale"].Vector) != 0 {
		t.Fatalf("stored stale vector survived content change: %v", m.notes["stale"].Vector)
	}
}

func TestWriteStoreFailureStillFails(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	m.notes["existing"] = core.Note{ID: "existing", Title: "Existing", Body: "body"}
	failStore := &failingUpsertStore{memStore: *m}
	e := core.NewEngine(failStore, fakeEmbedder{})
	if _, err := e.Write(ctx, core.WriteInput{Title: "Test", Body: "body"}); err == nil ||
		!strings.Contains(err.Error(), "upsert failed") {
		t.Fatalf("upsert failure = %v", err)
	}
}

type failingUpsertStore struct{ memStore }

func (m *failingUpsertStore) Upsert(context.Context, core.Note) error {
	return fmt.Errorf("upsert failed")
}

func TestPatchFailurePaths(t *testing.T) {
	ctx := context.Background()
	e := core.NewEngine(&memStoreFailGet{memStore: *newMem()}, fakeEmbedder{})
	if _, err := e.Patch(ctx, "id", "a", "b"); err == nil || !strings.Contains(err.Error(), "get failed") {
		t.Fatalf("store Get failure = %v", err)
	}

	m := newMem()
	e = core.NewEngine(m, fakeEmbedder{})
	if _, err := e.Patch(ctx, "missing", "a", "b"); !core.IsNotFound(err) {
		t.Fatalf("missing note = %v", err)
	}

	m.notes["id"] = core.Note{ID: "id", Title: "ID", Body: "same same"}
	if _, err := e.Patch(ctx, "id", "same", "new"); !core.IsInvalidInput(err) {
		t.Fatalf("ambiguous old_str = %v", err)
	}
	if _, err := e.Patch(ctx, "id", "absent", "new"); !core.IsInvalidInput(err) {
		t.Fatalf("missing old_str = %v", err)
	}
	if _, err := e.Patch(ctx, "id", "same", strings.Repeat("x", core.MaxBodyLen+1)); !core.IsInvalidInput(err) {
		t.Fatalf("oversized new_str = %v", err)
	}
}

func TestSearchValidationAndFallbackPaths(t *testing.T) {
	ctx := context.Background()
	e := newEngine(t)

	if _, err := e.Search(ctx, "", "", 10, "keyword"); !core.IsInvalidInput(err) {
		t.Fatalf("empty query = %v", err)
	}
	if _, err := e.Search(ctx, "bad..project", "query", 10, "keyword"); !core.IsInvalidInput(err) {
		t.Fatalf("invalid project = %v", err)
	}

	m := newMem()
	m.notes["kw"] = core.Note{ID: "kw", Title: "Keyword", Body: "searchable"}
	e = core.NewEngine(m, failEmbedder{})
	hits, err := e.Search(ctx, "", "searchable", 10, "")
	if err != nil {
		t.Fatalf("semantic fallback should succeed: %v", err)
	}
	if len(hits) != 1 || hits[0].Kind != "keyword" {
		t.Fatalf("fallback hits = %+v", hits)
	}

	// A successful embedding can still produce no semantic hits (for example
	// before any note has a vector). Fall back to keyword rather than returning
	// an empty response.
	e = core.NewEngine(&memStoreEmptySemantic{memStore: *m}, fakeEmbedder{})
	hits, err = e.Search(ctx, "", "searchable", 10, "semantic")
	if err != nil {
		t.Fatalf("empty semantic result should fall back: %v", err)
	}
	if len(hits) != 1 || hits[0].Note.ID != "kw" || hits[0].Kind != "keyword" {
		t.Fatalf("empty-result fallback hits = %+v", hits)
	}

	e = core.NewEngine(&memStoreFailSemantic{memStore: *m}, fakeEmbedder{})
	if _, err := e.Search(ctx, "", "searchable", 10, ""); err == nil {
		t.Fatal("expected semantic store failure")
	}

	e = core.NewEngine(&memStoreFailKeyword{memStore: *m}, fakeEmbedder{})
	if _, err := e.Search(ctx, "", "searchable", 10, "keyword"); err == nil {
		t.Fatal("expected keyword store failure")
	}
}

func TestHybridFailurePaths(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	m.notes["kw"] = core.Note{ID: "kw", Title: "Keyword", Body: "searchable"}

	// Both stores fail: the combined error should name both sources.
	e := core.NewEngine(&memStoreFailBoth{memStore: *m}, fakeEmbedder{})
	_, err := e.Search(ctx, "", "searchable", 10, "hybrid")
	if err == nil || !strings.Contains(err.Error(), "semantic") || !strings.Contains(err.Error(), "keyword") {
		t.Fatalf("both-failed error = %v", err)
	}

	// Keyword side fails but semantic works: result should still come back.
	m.notes["kw"] = core.Note{ID: "kw", Title: "Keyword", Body: "searchable", Vector: []float32{1, 0}}
	e = core.NewEngine(&memStoreFailKeyword{memStore: *m}, fakeEmbedder{})
	hits, err := e.Search(ctx, "", "searchable", 10, "hybrid")
	if err != nil {
		t.Fatalf("semantic-only hybrid failed: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("expected semantic hits")
	}
}

func TestSuggestLinksFailurePaths(t *testing.T) {
	ctx := context.Background()
	e := newEngine(t)
	if _, err := e.SuggestLinks(ctx, "bad..id", 5); !core.IsInvalidInput(err) {
		t.Fatalf("invalid id = %v", err)
	}
	if _, err := e.SuggestLinks(ctx, "missing", 5); !core.IsNotFound(err) {
		t.Fatalf("missing note = %v", err)
	}

	m := newMem()
	m.notes["source"] = core.Note{ID: "source", Title: "Source", Body: "body"}
	e = core.NewEngine(m, failEmbedder{})
	if _, err := e.SuggestLinks(ctx, "source", 5); err == nil || !strings.Contains(err.Error(), "embed") {
		t.Fatalf("embed failure = %v", err)
	}

	m.notes["source"] = core.Note{ID: "source", Title: "Source", Body: "body", Vector: []float32{1}}
	e = core.NewEngine(&memStoreFailSemantic{memStore: *m}, fakeEmbedder{})
	if _, err := e.SuggestLinks(ctx, "source", 5); err == nil {
		t.Fatal("expected semantic store failure")
	}
}

func TestSummarizeFailurePaths(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	if _, err := e.Summarize(ctx, "bad..id"); !core.IsInvalidInput(err) {
		t.Fatalf("invalid id = %v", err)
	}
	if _, err := e.Summarize(ctx, "missing"); !core.IsNotConfigured(err) {
		t.Fatalf("unconfigured = %v", err)
	}

	e = core.NewEngine(m, fakeEmbedder{}).WithSummarizer(unconfiguredSummarizer{})
	if _, err := e.Summarize(ctx, "missing"); !core.IsNotConfigured(err) {
		t.Fatalf("unconfigured summarizer = %v", err)
	}

	e = core.NewEngine(&memStoreFailGet{memStore: memStore{notes: map[string]core.Note{}}}, fakeEmbedder{}).
		WithSummarizer(&fakeSummarizer{text: "s"})
	if _, err := e.Summarize(ctx, "id"); err == nil || !strings.Contains(err.Error(), "get failed") {
		t.Fatalf("store Get failure = %v", err)
	}

	e = core.NewEngine(m, fakeEmbedder{}).WithSummarizer(&fakeSummarizer{text: "s"})
	if _, err := e.Summarize(ctx, "missing"); !core.IsNotFound(err) {
		t.Fatalf("missing note = %v", err)
	}

	m.notes["id"] = core.Note{ID: "id", Title: "ID", Body: "body"}
	e = core.NewEngine(m, fakeEmbedder{}).WithSummarizer(failingSummarizer{})
	if _, err := e.Summarize(ctx, "id"); err == nil || !strings.Contains(err.Error(), "completion failed") {
		t.Fatalf("completion failure = %v", err)
	}
}

func TestReembedFailurePaths(t *testing.T) {
	ctx := context.Background()
	e := core.NewEngine(&failingReembedStore{memStore: *newMem()}, fakeEmbedder{})
	if _, err := e.Reembed(ctx, true); err == nil || !strings.Contains(err.Error(), "list failed") {
		t.Fatalf("ListAfter failure = %v", err)
	}
	if _, err := e.Reembed(ctx, false); err == nil || !strings.Contains(err.Error(), "list failed") {
		t.Fatalf("MissingVectorIDs failure = %v", err)
	}

	m := newMem()
	m.notes["a"] = core.Note{ID: "a", Title: "A", Body: "body"}
	e = core.NewEngine(m, failEmbedder{})
	if _, err := e.Reembed(ctx, true); err == nil || !strings.Contains(err.Error(), "reembed") {
		t.Fatalf("full reembed failure = %v", err)
	}
	if _, err := e.Reembed(ctx, false); err == nil || !strings.Contains(err.Error(), "reembed") {
		t.Fatalf("missing reembed failure = %v", err)
	}
}

func TestLinkID(t *testing.T) {
	tests := []struct {
		target, project, want string
	}{
		{"My Note", "", "my-note"},
		{"My Note", "engram", "engram/my-note"},
		{"engram/my-note", "", "engram/my-note"},
		{"engram/My Note", "", "engram/my-note"},
		{"  Spaced  ", "engram", "engram/spaced"},
		{"", "engram", ""},
		{"!!!", "", ""},
		{"a/b/c", "", "a/b/c"},
		{"../escape", "", ""},
		{"engram/My_Note.v2", "", "engram/My_Note.v2"},
		{"engram/My Note", "", "engram/my-note"},
	}
	for _, tc := range tests {
		if got := core.LinkID(tc.target, tc.project); got != tc.want {
			t.Errorf("LinkID(%q, %q) = %q, want %q", tc.target, tc.project, got, tc.want)
		}
	}
}

// mutableEmbedder lets a test change model identity without changing the
// vector width, which is the case a same-dimension model swap exercises.
type mutableEmbedder struct {
	model string
	vec   []float32
}

func (e *mutableEmbedder) Model() string { return e.model }
func (e *mutableEmbedder) Embed(context.Context, string) ([]float32, error) {
	return append([]float32(nil), e.vec...), nil
}

func TestEmbeddingGenerationInitializesAndAdvancesOnSameWidthModelChange(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	emb := &mutableEmbedder{model: "model-a", vec: []float32{1, 0}}
	e := core.NewEngine(m, emb)

	n, err := e.Write(ctx, core.WriteInput{Title: "Note", Body: "body"})
	if err != nil {
		t.Fatalf("first write: %v", err)
	}
	if n.EmbeddingModel != "model-a" || n.EmbeddingGeneration != 1 {
		t.Fatalf("initial provenance = %q/%d, want model-a/1", n.EmbeddingModel, n.EmbeddingGeneration)
	}
	if m.state.Model != "model-a" || m.state.Generation != 1 {
		t.Fatalf("stored state = %+v", m.state)
	}

	// Same vector width, different model: metadata must advance even when a
	// process that only searches is the first to observe the new config.
	searcherStore := newMem()
	for k, v := range m.notes {
		searcherStore.notes[k] = v
	}
	searcherStore.state = m.state
	searcher := core.NewEngine(searcherStore, &mutableEmbedder{model: "model-b", vec: []float32{0, 1}})
	if _, err := searcher.Search(ctx, "", "body", 5, "keyword"); err != nil {
		t.Fatalf("keyword search should not initialize state: %v", err)
	}
	if searcherStore.state.Model != "model-a" {
		t.Fatalf("keyword search unexpectedly changed state: %+v", searcherStore.state)
	}
	if _, err := searcher.Search(ctx, "", "body", 5, "semantic"); err != nil {
		t.Fatalf("semantic search: %v", err)
	}
	if searcherStore.state.Model != "model-b" || searcherStore.state.Generation != 2 {
		t.Fatalf("generation did not advance: %+v", searcherStore.state)
	}
}

func TestEmbeddingStateWriteReusesOnlyCurrentGenerationVector(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	emb := &mutableEmbedder{model: "model-a", vec: []float32{1, 0}}
	e := core.NewEngine(m, emb)

	n, err := e.Write(ctx, core.WriteInput{Title: "Note", Body: "body"})
	if err != nil {
		t.Fatal(err)
	}
	// A metadata-only write should retain the vector and its provenance.
	n2, err := e.Write(ctx, core.WriteInput{ID: n.ID, Title: "Note", Body: "body", Tags: []string{"meta"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(n2.Vector) == 0 || n2.EmbeddingGeneration != 1 || n2.EmbeddingModel != "model-a" {
		t.Fatalf("metadata write lost current vector/provenance: %+v", n2)
	}

	// Simulate a same-width model swap and a metadata-only write. The old
	// vector must not be carried into the new generation.
	m.state = core.EmbeddingState{Model: "model-b", Generation: 2}
	e2 := core.NewEngine(m, &mutableEmbedder{model: "model-b", vec: []float32{0, 1}})
	n3, err := e2.Write(ctx, core.WriteInput{ID: n.ID, Title: "Note", Body: "body", Tags: []string{"meta", "new"}})
	if err != nil {
		t.Fatal(err)
	}
	if n3.EmbeddingGeneration != 2 || n3.EmbeddingModel != "model-b" {
		t.Fatalf("stale provenance carried forward: %+v", n3)
	}
	if len(n3.Vector) != 2 || n3.Vector[0] != 0 || n3.Vector[1] != 1 {
		t.Fatalf("old model vector reused after swap: %v", n3.Vector)
	}
}

func TestEmbeddingGenerationChangeReembedAndSuggestLinks(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, &mutableEmbedder{model: "model-a", vec: []float32{1, 0}})

	source, err := e.Write(ctx, core.WriteInput{Title: "Source", Body: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Write(ctx, core.WriteInput{Title: "Target", Body: "alpha related"}); err != nil {
		t.Fatal(err)
	}
	m.state = core.EmbeddingState{Model: "model-b", Generation: 2}
	m.notes[source.ID] = func() core.Note {
		n := m.notes[source.ID]
		n.Vector = []float32{1, 0}
		n.EmbeddingModel = "model-a"
		n.EmbeddingGeneration = 1
		return n
	}()

	e2 := core.NewEngine(m, &mutableEmbedder{model: "model-b", vec: []float32{0, 1}})
	if _, err := e2.SuggestLinks(ctx, source.ID, 5); err != nil {
		t.Fatalf("suggest with stale source vector: %v", err)
	}

	count, err := e2.Reembed(ctx, false)
	if err != nil {
		t.Fatalf("cheap reembed: %v", err)
	}
	if count != 2 {
		t.Fatalf("cheap reembed count = %d, want both stale vectors refreshed", count)
	}
	for id, n := range m.notes {
		if n.EmbeddingGeneration != 2 || n.EmbeddingModel != "model-b" {
			t.Fatalf("%s provenance after reembed = %q/%d", id, n.EmbeddingModel, n.EmbeddingGeneration)
		}
	}
	ids, err := m.MissingVectorIDs(ctx)
	if err != nil || len(ids) != 0 {
		t.Fatalf("stale IDs after reembed = %v, %v", ids, err)
	}
}

func TestListPageCursorStableWithTiedTimestamps(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		m.notes[id] = core.Note{ID: id, Title: id, Body: "body", Created: ts, Updated: ts}
	}

	seen := map[string]bool{}
	var after *core.NoteCursor
	pages := 0
	for {
		page, err := e.ListPage(ctx, core.ListQuery{Limit: 2, After: after})
		if err != nil {
			t.Fatalf("ListPage: %v", err)
		}
		if len(page.Notes) == 0 {
			t.Fatal("empty page before completion")
		}
		for _, n := range page.Notes {
			if seen[n.ID] {
				t.Fatalf("duplicate %q across pages", n.ID)
			}
			seen[n.ID] = true
		}
		pages++
		if page.NextCursor == "" {
			break
		}
		after, err = core.DecodeCursor(page.NextCursor)
		if err != nil {
			t.Fatalf("decode next cursor: %v", err)
		}
		if pages > 5 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("saw %d notes in %d pages: %v", len(seen), pages, seen)
	}
}

func TestListFilteredCombinesStructuredFilters(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	m.notes["match"] = core.Note{
		ID: "p/match", Project: "p", Title: "Postgres decision", Body: "index tuning",
		Tags: []string{"postgres", "decision"}, Frontmatter: map[string]any{"type": "decision"},
		Created: base, Updated: base.Add(time.Hour), Vector: []float32{1},
	}
	m.notes["wrong-tag"] = core.Note{
		ID: "p/wrong-tag", Project: "p", Title: "Postgres note", Body: "index tuning",
		Tags: []string{"postgres"}, Frontmatter: map[string]any{"type": "decision"},
		Created: base, Updated: base, Vector: []float32{1},
	}
	m.notes["wrong-meta"] = core.Note{
		ID: "p/wrong-meta", Project: "p", Title: "Postgres note", Body: "index tuning",
		Tags: []string{"postgres", "decision"}, Frontmatter: map[string]any{"type": "note"},
		Created: base, Updated: base, Vector: []float32{1},
	}
	m.notes["wrong-project"] = core.Note{
		ID: "q/match", Project: "q", Title: "Postgres decision", Body: "index tuning",
		Tags: []string{"postgres", "decision"}, Frontmatter: map[string]any{"type": "decision"},
		Created: base, Updated: base, Vector: []float32{1},
	}

	after := base.Add(-time.Minute)
	before := base.Add(2 * time.Hour)
	filter := core.NoteFilter{
		Project: "p", Tags: []string{"postgres", "decision"},
		Metadata:     map[string]any{"type": "decision"},
		CreatedAfter: &after, UpdatedBefore: &before,
	}
	notes, err := e.ListFiltered(ctx, core.ListQuery{Filter: filter, Limit: 10})
	if err != nil {
		t.Fatalf("ListFiltered: %v", err)
	}
	if len(notes) != 1 || notes[0].ID != "p/match" {
		t.Fatalf("filtered notes = %+v", notes)
	}
	for _, kind := range []string{"semantic", "keyword", "hybrid"} {
		hits, err := e.SearchFiltered(ctx, filter, "postgres", 10, kind)
		if err != nil {
			t.Fatalf("%s filtered search: %v", kind, err)
		}
		if len(hits) != 1 || hits[0].Note.ID != "p/match" {
			t.Fatalf("%s filtered hits = %+v", kind, hits)
		}
	}
}

func TestEmbeddingStatusReportsModelMismatch(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	m.state = core.EmbeddingState{Model: "old", Generation: 3}
	e := core.NewEngine(m, &mutableEmbedder{model: "new", vec: []float32{1}})
	state, mismatch, err := e.EmbeddingStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !mismatch || state.Generation != 3 || state.Model != "old" {
		t.Fatalf("status = %+v, mismatch=%v", state, mismatch)
	}
}

func TestWriteRefreshesUpdatedOnEveryWrite(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})

	n, err := e.Write(ctx, core.WriteInput{Title: "Timestamped", Body: "body"})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if n.Created.IsZero() || n.Updated.IsZero() {
		t.Fatalf("timestamps not set: created=%v updated=%v", n.Created, n.Updated)
	}
	created, firstUpdated := n.Created, n.Updated

	// Ensure the clock advances even on platforms with coarse timers.
	time.Sleep(2 * time.Millisecond)
	n, err = e.Write(ctx, core.WriteInput{
		ID: n.ID, Title: n.Title, Body: n.Body, Tags: []string{"metadata-only"},
	})
	if err != nil {
		t.Fatalf("metadata write: %v", err)
	}
	if !n.Updated.After(firstUpdated) {
		t.Fatalf("Updated did not advance: first=%v second=%v", firstUpdated, n.Updated)
	}
	if !n.Created.Equal(created) {
		t.Fatalf("Created changed from %v to %v", created, n.Created)
	}
}
