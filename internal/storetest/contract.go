// Package storetest contains the shared conformance suite for core.Store
// implementations. It is test-only: callers provide a fresh store and a
// cleanup function, then run the same checks against every backend.
package storetest

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

// Factory returns a fresh store for one contract test.
type Factory func(t *testing.T) core.Store

// RunStoreContract exercises behavior every full store must satisfy: CRUD,
// filtered listing, revision history, tombstones, exact history replacement,
// and consistent export paging. It intentionally avoids backend-specific
// types.
func RunStoreContract(t *testing.T, factory Factory) {
	t.Helper()
	t.Run("crud and list", func(t *testing.T) { testCRUDAndList(t, factory) })
	t.Run("revision history", func(t *testing.T) { testRevisionHistory(t, factory) })
	t.Run("tombstones", func(t *testing.T) { testTombstones(t, factory) })
	t.Run("exact history replace", func(t *testing.T) { testReplaceHistory(t, factory) })
	t.Run("export snapshot", func(t *testing.T) { testExportSnapshot(t, factory) })
	t.Run("search and lookup", func(t *testing.T) { testSearchAndLookup(t, factory) })
	t.Run("embedding state and vector", func(t *testing.T) { testEmbeddingStateAndVector(t, factory) })
	t.Run("history pagination and retention", func(t *testing.T) { testHistoryPaginationAndRetention(t, factory) })
	t.Run("concurrent writes", func(t *testing.T) { testConcurrentWrites(t, factory) })
}

func note(id, project, title, body string) core.Note {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	return core.Note{
		ID: id, Project: project, Title: title, Body: body,
		Tags: []string{"contract"}, ContentHash: "hash-" + id,
		Created: now, Updated: now, Vector: []float32{1, 0, 0, 0},
	}
}

func testCRUDAndList(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	n := note("p/a", "p", "A", "alpha")
	if err := st.Upsert(ctx, n); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	got, err := st.Get(ctx, "p/a")
	if err != nil || got == nil || got.Title != "A" {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if missing, err := st.Get(ctx, "missing"); err != nil || missing != nil {
		t.Fatalf("missing get = %+v, %v", missing, err)
	}
	list, err := st.ListFiltered(ctx, core.ListQuery{Filter: core.NoteFilter{Project: "p"}, Limit: 10})
	if err != nil || len(list) != 1 || list[0].ID != "p/a" {
		t.Fatalf("filtered list = %+v, %v", list, err)
	}
	n.Title = "A2"
	n.Body = "updated"
	n.Updated = n.Updated.Add(time.Hour)
	if err := st.Upsert(ctx, n); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, err = st.Get(ctx, "p/a")
	if err != nil || got.Title != "A2" || got.Body != "updated" {
		t.Fatalf("updated get = %+v, %v", got, err)
	}
	if err := st.Delete(ctx, "p/a"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got, err := st.Get(ctx, "p/a"); err != nil || got != nil {
		t.Fatalf("deleted get = %+v, %v", got, err)
	}
	if err := st.Delete(ctx, "p/a"); !core.IsNotFound(err) {
		t.Fatalf("second delete = %v, want not found", err)
	}
}

func testRevisionHistory(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	n := note("n", "", "N", "one")
	if err := st.Upsert(ctx, n); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"two", "three"} {
		n.Body = body
		n.Updated = n.Updated.Add(time.Hour)
		if err := st.Upsert(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	revs, err := st.ListRevisions(ctx, "n", 10)
	if err != nil || len(revs) != 3 {
		t.Fatalf("revisions = %+v, %v", revs, err)
	}
	if revs[0].Revision != 3 || revs[0].Body != "three" || revs[2].Revision != 1 {
		t.Fatalf("revision order/content = %+v", revs)
	}
	latest, err := st.GetRevision(ctx, "n", 0)
	if err != nil || latest == nil || latest.Revision != 3 {
		t.Fatalf("latest revision = %+v, %v", latest, err)
	}
	forward, err := st.ListRevisionsAfter(ctx, "n", 1, 10)
	if err != nil || len(forward) != 2 || forward[0].Revision != 2 {
		t.Fatalf("revisions after = %+v, %v", forward, err)
	}
}

func testTombstones(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	n := note("gone", "", "Gone", "recoverable")
	if err := st.Upsert(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := st.Delete(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	stone, err := st.GetTombstone(ctx, "gone")
	if err != nil || stone == nil || stone.Revision != 2 {
		t.Fatalf("tombstone = %+v, %v", stone, err)
	}
	stones, err := st.ListTombstonesAfter(ctx, "", 10)
	if err != nil || len(stones) != 1 || stones[0].NoteID != "gone" {
		t.Fatalf("tombstones = %+v, %v", stones, err)
	}
	rev, err := st.GetRevision(ctx, "gone", 2)
	if err != nil || rev == nil || rev.Op != core.RevisionDelete || rev.Body != "recoverable" {
		t.Fatalf("delete revision = %+v, %v", rev, err)
	}
}

func testReplaceHistory(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	revs := []core.Revision{
		{NoteID: "imported", Revision: 1, Op: core.RevisionCreate, Title: "Imported", Body: "v1", Created: base, Updated: base, RecordedAt: base},
		{NoteID: "imported", Revision: 2, Op: core.RevisionUpdate, Title: "Imported", Body: "v2", Created: base, Updated: base.Add(time.Hour), RecordedAt: base.Add(time.Hour)},
	}
	if err := st.ReplaceHistory(ctx, "imported", revs, nil); err != nil {
		t.Fatalf("replace live history: %v", err)
	}
	got, err := st.Get(ctx, "imported")
	if err != nil || got == nil || got.Body != "v2" {
		t.Fatalf("replaced live note = %+v, %v", got, err)
	}
	stone := &core.Tombstone{NoteID: "imported", Title: "Imported", Revision: 3, DeletedAt: base.Add(2 * time.Hour)}
	deleted := append(append([]core.Revision(nil), revs...), core.Revision{
		NoteID: "imported", Revision: 3, Op: core.RevisionDelete,
		Title: "Imported", Body: "v2", Created: base, Updated: base.Add(2 * time.Hour),
		RecordedAt: base.Add(2 * time.Hour),
	})
	if err := st.ReplaceHistory(ctx, "imported", deleted, stone); err != nil {
		t.Fatalf("replace deleted history: %v", err)
	}
	if got, err := st.Get(ctx, "imported"); err != nil || got != nil {
		t.Fatalf("deleted imported note = %+v, %v", got, err)
	}
	if got, err := st.GetTombstone(ctx, "imported"); err != nil || got == nil || got.Revision != 3 {
		t.Fatalf("imported tombstone = %+v, %v", got, err)
	}
}

func testExportSnapshot(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	for _, id := range []string{"a", "b", "c"} {
		if err := st.Upsert(ctx, note(id, "p", id, id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Delete(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	var ids []string
	var stones []string
	for batch, err := range st.ExportSnapshot(ctx, core.ExportRequest{
		Filter: core.NoteFilter{Project: "p"}, IncludeHistory: true,
	}) {
		if err != nil {
			t.Fatalf("export: %v", err)
		}
		for _, n := range batch.Notes {
			ids = append(ids, n.ID)
		}
		for _, s := range batch.Tombstones {
			stones = append(stones, s.NoteID)
		}
	}
	if fmt.Sprint(ids) != "[a c]" || fmt.Sprint(stones) != "[b]" {
		t.Fatalf("export notes=%v tombstones=%v", ids, stones)
	}
	limited := 0
	for batch, err := range st.ExportSnapshot(ctx, core.ExportRequest{Limit: 1}) {
		if err != nil {
			t.Fatal(err)
		}
		limited += len(batch.Notes)
	}
	if limited != 1 {
		t.Fatalf("limited export returned %d notes", limited)
	}
}

func testSearchAndLookup(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	base := time.Date(2026, 3, 1, 8, 0, 0, 0, time.UTC)
	fixtures := []core.Note{
		{ID: "alpha", Project: "p", Title: "Alpha", Body: "deployment notes", Tags: []string{"ops", "prod"}, Frontmatter: map[string]any{"env": "prod"}, Vector: []float32{1, 0, 0, 0}, Created: base, Updated: base},
		{ID: "beta", Project: "p", Title: "Beta", Body: "alpha reference", Tags: []string{"ops"}, Frontmatter: map[string]any{"env": "dev"}, Vector: []float32{0.9, 0.1, 0, 0}, Created: base.Add(time.Hour), Updated: base.Add(time.Hour), Links: []string{"alpha"}},
		{ID: "gamma", Project: "q", Title: "Gamma", Body: "unrelated", Tags: []string{"misc"}, Frontmatter: map[string]any{"env": "prod"}, Vector: []float32{0, 1, 0, 0}, Created: base.Add(2 * time.Hour), Updated: base.Add(2 * time.Hour)},
	}
	for _, n := range fixtures {
		n := n
		n.ContentHash = "hash-" + n.ID
		if err := st.Upsert(ctx, n); err != nil {
			t.Fatalf("upsert %s: %v", n.ID, err)
		}
	}

	list, err := st.List(ctx, "p", 1, 0)
	if err != nil || len(list) != 1 || list[0].ID != "beta" {
		t.Fatalf("list page = %+v, %v", list, err)
	}
	after, err := st.ListAfter(ctx, "alpha", 1)
	if err != nil || len(after) != 1 || after[0].ID != "beta" {
		t.Fatalf("list after = %+v, %v", after, err)
	}
	filtered, err := st.ListFiltered(ctx, core.ListQuery{
		Filter: core.NoteFilter{Tags: []string{"ops"}, Metadata: map[string]any{"env": "prod"}},
	})
	if err != nil || len(filtered) != 1 || filtered[0].ID != "alpha" {
		t.Fatalf("tag/metadata filter = %+v, %v", filtered, err)
	}
	createdAfter := base.Add(30 * time.Minute)
	createdBefore := base.Add(90 * time.Minute)
	windowed, err := st.ListFiltered(ctx, core.ListQuery{Filter: core.NoteFilter{
		CreatedAfter: &createdAfter, CreatedBefore: &createdBefore,
	}})
	if err != nil || len(windowed) != 1 || windowed[0].ID != "beta" {
		t.Fatalf("created window = %+v, %v", windowed, err)
	}
	updatedAfter := base.Add(90 * time.Minute)
	updated, err := st.ListFiltered(ctx, core.ListQuery{Filter: core.NoteFilter{UpdatedAfter: &updatedAfter}})
	if err != nil || len(updated) != 1 || updated[0].ID != "gamma" {
		t.Fatalf("updated window = %+v, %v", updated, err)
	}
	if _, err := st.Count(ctx); err != nil {
		t.Fatalf("count: %v", err)
	}
	if ids, err := st.MissingVectorIDs(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("missing vectors = %v, %v", ids, err)
	}
	sem, err := st.SearchSemantic(ctx, "p", []float32{1, 0, 0, 0}, 5)
	if err != nil || len(sem) != 2 || sem[0].Note.ID != "alpha" {
		t.Fatalf("semantic = %+v, %v", sem, err)
	}
	semFiltered, err := st.SearchSemanticFiltered(ctx, core.NoteFilter{Project: "p", Tags: []string{"ops"}}, []float32{1, 0, 0, 0}, 1)
	if err != nil || len(semFiltered) != 1 || semFiltered[0].Note.ID != "alpha" {
		t.Fatalf("semantic filtered = %+v, %v", semFiltered, err)
	}
	kw, err := st.KeywordSearch(ctx, "p", "alpha", 10)
	if err != nil || len(kw) != 2 {
		t.Fatalf("keyword = %+v, %v", kw, err)
	}
	kwFiltered, err := st.KeywordSearchFiltered(ctx, core.NoteFilter{Project: "p", Tags: []string{"ops"}}, "deployment", 10)
	if err != nil || len(kwFiltered) != 1 || kwFiltered[0].ID != "alpha" {
		t.Fatalf("keyword filtered = %+v, %v", kwFiltered, err)
	}
	links, err := st.Backlinks(ctx, "alpha", "Alpha")
	if err != nil || len(links) != 1 || links[0].ID != "beta" {
		t.Fatalf("backlinks = %+v, %v", links, err)
	}
	titles, err := st.SearchTitles(ctx, "alp", "p", 10)
	if err != nil || len(titles) != 1 || titles[0].ID != "alpha" {
		t.Fatalf("titles = %+v, %v", titles, err)
	}
	stats, err := st.Stats(ctx)
	if err != nil || stats.TotalNotes != 3 || stats.TotalProjects != 2 || stats.TotalLinks != 1 {
		t.Fatalf("stats = %+v, %v", stats, err)
	}
	if err := st.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	_ = st.Close()
}

func testEmbeddingStateAndVector(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	state, err := st.ResolveEmbeddingState(ctx, "model-a")
	if err != nil || state.Model != "model-a" || state.Generation != 1 {
		t.Fatalf("initial state = %+v, %v", state, err)
	}
	state, err = st.ResolveEmbeddingState(ctx, "model-a")
	if err != nil || state.Generation != 1 {
		t.Fatalf("same state = %+v, %v", state, err)
	}
	state, err = st.ResolveEmbeddingState(ctx, "model-b")
	if err != nil || state.Generation != 2 {
		t.Fatalf("changed state = %+v, %v", state, err)
	}
	if got, err := st.EmbeddingState(ctx); err != nil || got.Model != "model-b" || got.Generation != 2 {
		t.Fatalf("embedding state = %+v, %v", got, err)
	}
	n := note("vec", "p", "Vec", "body")
	n.Vector = nil
	n.ContentHash = "h1"
	if err := st.Upsert(ctx, n); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.MissingVectorIDs(ctx); err != nil || len(ids) != 1 || ids[0] != "vec" {
		t.Fatalf("missing vectors = %v, %v", ids, err)
	}
	n.Vector = []float32{0, 1, 0, 0}
	n.EmbeddingModel = "model-b"
	n.EmbeddingGeneration = 2
	if ok, err := st.UpdateVector(ctx, n); err != nil || !ok {
		t.Fatalf("update vector = %v, %v", ok, err)
	}
	if ok, err := st.UpdateVector(ctx, n); err != nil || !ok {
		t.Fatalf("idempotent vector = %v, %v", ok, err)
	}
	stale := n
	stale.Body = "changed after embedding"
	if ok, err := st.UpdateVector(ctx, stale); err != nil || ok {
		t.Fatalf("stale vector = %v, %v", ok, err)
	}
	conflict := n
	conflict.Expect = &core.NoteVersion{ContentHash: "wrong"}
	if _, err := st.UpdateVector(ctx, conflict); !core.IsConflict(err) {
		t.Fatalf("conditional vector error = %v", err)
	}
	current, _ := st.Get(ctx, "vec")
	version := core.NoteVersion{ContentHash: current.ContentHash, Updated: current.Updated}
	if err := st.CheckVersion(ctx, "vec", version); err != nil {
		t.Fatalf("check version: %v", err)
	}
	if err := st.CheckVersion(ctx, "vec", core.NoteVersion{ContentHash: "bad", Updated: current.Updated}); !core.IsConflict(err) {
		t.Fatalf("check version conflict = %v", err)
	}
	if err := st.CheckVersion(ctx, "missing", version); !core.IsConflict(err) {
		t.Fatalf("check version missing = %v", err)
	}
	if _, err := st.UpdateVector(ctx, core.Note{ID: "missing", Title: "Vec", Body: "body"}); err != nil {
		t.Fatalf("update missing vector: %v", err)
	}
	if err := st.SetEmbeddingState(ctx, "manual", 9); err != nil {
		t.Fatalf("set state: %v", err)
	}
	if got, _ := st.EmbeddingState(ctx); got.Model != "manual" || got.Generation != 9 {
		t.Fatalf("manual state = %+v", got)
	}
}

func testHistoryPaginationAndRetention(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	n := note("h", "p", "H", "v1")
	if err := st.Upsert(ctx, n); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"v2", "v3", "v4"} {
		n.Body = body
		n.Updated = n.Updated.Add(time.Hour)
		if err := st.Upsert(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	before, err := st.ListRevisionsBefore(ctx, "h", 4, 2)
	if err != nil || len(before) != 2 || before[0].Revision != 3 || before[1].Revision != 2 {
		t.Fatalf("revisions before = %+v, %v", before, err)
	}
	allBefore, err := st.ListRevisionsBefore(ctx, "h", 0, 10)
	if err != nil || len(allBefore) != 4 {
		t.Fatalf("all revisions before = %d, %v", len(allBefore), err)
	}
	stones, err := st.ListTombstones(ctx, 10)
	if err != nil || len(stones) != 0 {
		t.Fatalf("empty tombstones = %+v, %v", stones, err)
	}
	if err := st.Delete(ctx, "h"); err != nil {
		t.Fatal(err)
	}
	stone, err := st.GetTombstone(ctx, "h")
	if err != nil || stone == nil {
		t.Fatalf("tombstone = %+v, %v", stone, err)
	}
	stones, err = st.ListTombstones(ctx, 10)
	if err != nil || len(stones) != 1 {
		t.Fatalf("tombstones = %+v, %v", stones, err)
	}
	// Retention keeps the latest revision and the one named by the tombstone.
	if _, err := st.PurgeRevisions(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("purge: %v", err)
	}
	purged, err := st.CountPurgeRevisions(ctx, time.Now().Add(time.Hour))
	if err != nil || purged != 0 {
		t.Fatalf("count after purge = %d, %v", purged, err)
	}
	remaining, err := st.ListRevisions(ctx, "h", 10)
	if err != nil || len(remaining) == 0 {
		t.Fatalf("remaining revisions = %+v, %v", remaining, err)
	}
	if err := st.ReplaceHistory(ctx, "h", []core.Revision{{
		NoteID: "h", Revision: 1, Op: core.RevisionCreate, Title: "H", Body: "v1",
		Created: n.Created, Updated: n.Created, RecordedAt: n.Created,
	}}, nil); err != nil {
		t.Fatalf("replace history: %v", err)
	}
	live, err := st.Get(ctx, "h")
	if err != nil || live == nil || live.Body != "v1" {
		t.Fatalf("restored note = %+v, %v", live, err)
	}
}

func testConcurrentWrites(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	const writers = 8
	var wg sync.WaitGroup
	var failures atomic.Int64
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			n := note(fmt.Sprintf("n%d", i), "p", "N", "body")
			if err := st.Upsert(ctx, n); err != nil {
				failures.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if failures.Load() != 0 {
		t.Fatalf("concurrent upsert failures = %d", failures.Load())
	}
	count, err := st.Count(ctx)
	if err != nil || count != writers {
		t.Fatalf("count = %d, %v", count, err)
	}
}
