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

// check and must keep the contract's failure handling in one place. Besides
// being easier to read, this avoids treating every expected-failure branch as
// uncovered production code when the package's coverage is measured.
func check(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	check(t, err == nil, "%v", err)
}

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
	must(t, st.Upsert(ctx, n))
	got, err := st.Get(ctx, "p/a")
	check(t, err == nil && got != nil && got.Title == "A", "get = %+v, %v", got, err)
	missing, err := st.Get(ctx, "missing")
	check(t, err == nil && missing == nil, "missing get = %+v, %v", missing, err)
	list, err := st.ListFiltered(ctx, core.ListQuery{Filter: core.NoteFilter{Project: "p"}, Limit: 10})
	check(t, err == nil && len(list) == 1 && list[0].ID == "p/a", "filtered list = %+v, %v", list, err)
	n.Title = "A2"
	n.Body = "updated"
	n.Updated = n.Updated.Add(time.Hour)
	must(t, st.Upsert(ctx, n))
	got, err = st.Get(ctx, "p/a")
	check(t, err == nil && got != nil && got.Title == "A2" && got.Body == "updated", "updated get = %+v, %v", got, err)
	must(t, st.Delete(ctx, "p/a"))
	got, err = st.Get(ctx, "p/a")
	check(t, err == nil && got == nil, "deleted get = %+v, %v", got, err)
	check(t, core.IsNotFound(st.Delete(ctx, "p/a")), "second delete did not report not found")
}

func testRevisionHistory(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	n := note("n", "", "N", "one")
	must(t, st.Upsert(ctx, n))
	for _, body := range []string{"two", "three"} {
		n.Body = body
		n.Updated = n.Updated.Add(time.Hour)
		must(t, st.Upsert(ctx, n))
	}
	revs, err := st.ListRevisions(ctx, "n", 10)
	check(t, err == nil && len(revs) == 3, "revisions = %+v, %v", revs, err)
	check(t, len(revs) == 3 && revs[0].Revision == 3 && revs[0].Body == "three" && revs[2].Revision == 1,
		"revision order/content = %+v", revs)
	latest, err := st.GetRevision(ctx, "n", 0)
	check(t, err == nil && latest != nil && latest.Revision == 3, "latest revision = %+v, %v", latest, err)
	forward, err := st.ListRevisionsAfter(ctx, "n", 1, 10)
	check(t, err == nil && len(forward) == 2 && forward[0].Revision == 2,
		"revisions after = %+v, %v", forward, err)
}

func testTombstones(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	n := note("gone", "", "Gone", "recoverable")
	must(t, st.Upsert(ctx, n))
	must(t, st.Delete(ctx, "gone"))
	stone, err := st.GetTombstone(ctx, "gone")
	check(t, err == nil && stone != nil && stone.Revision == 2, "tombstone = %+v, %v", stone, err)
	stones, err := st.ListTombstonesAfter(ctx, "", 10)
	check(t, err == nil && len(stones) == 1 && stones[0].NoteID == "gone",
		"tombstones = %+v, %v", stones, err)
	rev, err := st.GetRevision(ctx, "gone", 2)
	check(t, err == nil && rev != nil && rev.Op == core.RevisionDelete && rev.Body == "recoverable",
		"delete revision = %+v, %v", rev, err)
}

func testReplaceHistory(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	revs := []core.Revision{
		{NoteID: "imported", Revision: 1, Op: core.RevisionCreate, Title: "Imported", Body: "v1", Created: base, Updated: base, RecordedAt: base},
		{NoteID: "imported", Revision: 2, Op: core.RevisionUpdate, Title: "Imported", Body: "v2", Created: base, Updated: base.Add(time.Hour), RecordedAt: base.Add(time.Hour)},
	}
	must(t, st.ReplaceHistory(ctx, "imported", revs, nil))
	got, err := st.Get(ctx, "imported")
	check(t, err == nil && got != nil && got.Body == "v2", "replaced live note = %+v, %v", got, err)
	stone := &core.Tombstone{NoteID: "imported", Title: "Imported", Revision: 3, DeletedAt: base.Add(2 * time.Hour)}
	deleted := append(append([]core.Revision(nil), revs...), core.Revision{
		NoteID: "imported", Revision: 3, Op: core.RevisionDelete,
		Title: "Imported", Body: "v2", Created: base, Updated: base.Add(2 * time.Hour),
		RecordedAt: base.Add(2 * time.Hour),
	})
	must(t, st.ReplaceHistory(ctx, "imported", deleted, stone))
	got, err = st.Get(ctx, "imported")
	check(t, err == nil && got == nil, "deleted imported note = %+v, %v", got, err)
	gotStone, err := st.GetTombstone(ctx, "imported")
	check(t, err == nil && gotStone != nil && gotStone.Revision == 3,
		"imported tombstone = %+v, %v", gotStone, err)
}

func testExportSnapshot(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	for _, id := range []string{"a", "b", "c"} {
		must(t, st.Upsert(ctx, note(id, "p", id, id)))
	}
	must(t, st.Delete(ctx, "b"))
	var ids, stones []string
	for batch, err := range st.ExportSnapshot(ctx, core.ExportRequest{
		Filter: core.NoteFilter{Project: "p"}, IncludeHistory: true,
	}) {
		must(t, err)
		for _, n := range batch.Notes {
			ids = append(ids, n.ID)
		}
		for _, s := range batch.Tombstones {
			stones = append(stones, s.NoteID)
		}
	}
	check(t, fmt.Sprint(ids) == "[a c]" && fmt.Sprint(stones) == "[b]",
		"export notes=%v tombstones=%v", ids, stones)
	limited := 0
	for batch, err := range st.ExportSnapshot(ctx, core.ExportRequest{Limit: 1}) {
		must(t, err)
		limited += len(batch.Notes)
	}
	check(t, limited == 1, "limited export returned %d notes", limited)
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
		n.ContentHash = "hash-" + n.ID
		must(t, st.Upsert(ctx, n))
	}

	list, err := st.List(ctx, "p", 1, 0)
	check(t, err == nil && len(list) == 1 && list[0].ID == "beta", "list page = %+v, %v", list, err)
	after, err := st.ListAfter(ctx, "alpha", 1)
	check(t, err == nil && len(after) == 1 && after[0].ID == "beta", "list after = %+v, %v", after, err)
	filtered, err := st.ListFiltered(ctx, core.ListQuery{
		Filter: core.NoteFilter{Tags: []string{"ops"}, Metadata: map[string]any{"env": "prod"}},
	})
	check(t, err == nil && len(filtered) == 1 && filtered[0].ID == "alpha",
		"tag/metadata filter = %+v, %v", filtered, err)
	createdAfter := base.Add(30 * time.Minute)
	createdBefore := base.Add(90 * time.Minute)
	windowed, err := st.ListFiltered(ctx, core.ListQuery{Filter: core.NoteFilter{
		CreatedAfter: &createdAfter, CreatedBefore: &createdBefore,
	}})
	check(t, err == nil && len(windowed) == 1 && windowed[0].ID == "beta",
		"created window = %+v, %v", windowed, err)
	updatedAfter := base.Add(90 * time.Minute)
	updated, err := st.ListFiltered(ctx, core.ListQuery{Filter: core.NoteFilter{UpdatedAfter: &updatedAfter}})
	check(t, err == nil && len(updated) == 1 && updated[0].ID == "gamma",
		"updated window = %+v, %v", updated, err)
	_, err = st.Count(ctx)
	must(t, err)
	ids, err := st.MissingVectorIDs(ctx)
	check(t, err == nil && len(ids) == 0, "missing vectors = %v, %v", ids, err)
	sem, err := st.SearchSemantic(ctx, "p", []float32{1, 0, 0, 0}, 5)
	check(t, err == nil && len(sem) == 2 && sem[0].Note.ID == "alpha", "semantic = %+v, %v", sem, err)
	semFiltered, err := st.SearchSemanticFiltered(ctx, core.NoteFilter{Project: "p", Tags: []string{"ops"}}, []float32{1, 0, 0, 0}, 1)
	check(t, err == nil && len(semFiltered) == 1 && semFiltered[0].Note.ID == "alpha",
		"semantic filtered = %+v, %v", semFiltered, err)
	kw, err := st.KeywordSearch(ctx, "p", "alpha", 10)
	check(t, err == nil && len(kw) == 2, "keyword = %+v, %v", kw, err)
	kwFiltered, err := st.KeywordSearchFiltered(ctx, core.NoteFilter{Project: "p", Tags: []string{"ops"}}, "deployment", 10)
	check(t, err == nil && len(kwFiltered) == 1 && kwFiltered[0].ID == "alpha",
		"keyword filtered = %+v, %v", kwFiltered, err)
	links, err := st.Backlinks(ctx, "alpha", "Alpha")
	check(t, err == nil && len(links) == 1 && links[0].ID == "beta", "backlinks = %+v, %v", links, err)
	titles, err := st.SearchTitles(ctx, "alp", "p", 10)
	check(t, err == nil && len(titles) == 1 && titles[0].ID == "alpha", "titles = %+v, %v", titles, err)
	stats, err := st.Stats(ctx)
	check(t, err == nil && stats.TotalNotes == 3 && stats.TotalProjects == 2 && stats.TotalLinks == 1,
		"stats = %+v, %v", stats, err)
	must(t, st.Ping(ctx))
	must(t, st.Close())
}

func testEmbeddingStateAndVector(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	state, err := st.ResolveEmbeddingState(ctx, "model-a")
	check(t, err == nil && state.Model == "model-a" && state.Generation == 1,
		"initial state = %+v, %v", state, err)
	state, err = st.ResolveEmbeddingState(ctx, "model-a")
	check(t, err == nil && state.Generation == 1, "same state = %+v, %v", state, err)
	state, err = st.ResolveEmbeddingState(ctx, "model-b")
	check(t, err == nil && state.Generation == 2, "changed state = %+v, %v", state, err)
	got, err := st.EmbeddingState(ctx)
	check(t, err == nil && got.Model == "model-b" && got.Generation == 2,
		"embedding state = %+v, %v", got, err)
	n := note("vec", "p", "Vec", "body")
	n.Vector = nil
	n.ContentHash = "h1"
	must(t, st.Upsert(ctx, n))
	ids, err := st.MissingVectorIDs(ctx)
	check(t, err == nil && len(ids) == 1 && ids[0] == "vec", "missing vectors = %v, %v", ids, err)
	n.Vector = []float32{0, 1, 0, 0}
	n.EmbeddingModel = "model-b"
	n.EmbeddingGeneration = 2
	ok, err := st.UpdateVector(ctx, n)
	check(t, err == nil && ok, "update vector = %v, %v", ok, err)
	ok, err = st.UpdateVector(ctx, n)
	check(t, err == nil && ok, "idempotent vector = %v, %v", ok, err)
	stale := n
	stale.Body = "changed after embedding"
	ok, err = st.UpdateVector(ctx, stale)
	check(t, err == nil && !ok, "stale vector = %v, %v", ok, err)
	conflict := n
	conflict.Expect = &core.NoteVersion{ContentHash: "wrong"}
	_, err = st.UpdateVector(ctx, conflict)
	check(t, core.IsConflict(err), "conditional vector error = %v", err)
	current, err := st.Get(ctx, "vec")
	must(t, err)
	check(t, current != nil, "get current vector note = %+v", current)
	version := core.NoteVersion{ContentHash: current.ContentHash, Updated: current.Updated}
	must(t, st.CheckVersion(ctx, "vec", version))
	check(t, core.IsConflict(st.CheckVersion(ctx, "vec", core.NoteVersion{ContentHash: "bad", Updated: current.Updated})),
		"check version conflict did not report conflict")
	check(t, core.IsConflict(st.CheckVersion(ctx, "missing", version)), "check version missing did not report conflict")
	_, err = st.UpdateVector(ctx, core.Note{ID: "missing", Title: "Vec", Body: "body"})
	must(t, err)
	must(t, st.SetEmbeddingState(ctx, "manual", 9))
	got, err = st.EmbeddingState(ctx)
	check(t, err == nil && got.Model == "manual" && got.Generation == 9, "manual state = %+v, %v", got, err)
}

func testHistoryPaginationAndRetention(t *testing.T, factory Factory) {
	ctx := context.Background()
	st := factory(t)
	n := note("h", "p", "H", "v1")
	must(t, st.Upsert(ctx, n))
	for _, body := range []string{"v2", "v3", "v4"} {
		n.Body = body
		n.Updated = n.Updated.Add(time.Hour)
		must(t, st.Upsert(ctx, n))
	}
	before, err := st.ListRevisionsBefore(ctx, "h", 4, 2)
	check(t, err == nil && len(before) == 2 && before[0].Revision == 3 && before[1].Revision == 2,
		"revisions before = %+v, %v", before, err)
	allBefore, err := st.ListRevisionsBefore(ctx, "h", 0, 10)
	check(t, err == nil && len(allBefore) == 4, "all revisions before = %d, %v", len(allBefore), err)
	stones, err := st.ListTombstones(ctx, 10)
	check(t, err == nil && len(stones) == 0, "empty tombstones = %+v, %v", stones, err)
	must(t, st.Delete(ctx, "h"))
	stone, err := st.GetTombstone(ctx, "h")
	check(t, err == nil && stone != nil, "tombstone = %+v, %v", stone, err)
	stones, err = st.ListTombstones(ctx, 10)
	check(t, err == nil && len(stones) == 1, "tombstones = %+v, %v", stones, err)
	// Retention keeps the latest revision and the one named by the tombstone.
	_, err = st.PurgeRevisions(ctx, time.Now().Add(time.Hour))
	must(t, err)
	purged, err := st.CountPurgeRevisions(ctx, time.Now().Add(time.Hour))
	check(t, err == nil && purged == 0, "count after purge = %d, %v", purged, err)
	remaining, err := st.ListRevisions(ctx, "h", 10)
	check(t, err == nil && len(remaining) > 0, "remaining revisions = %+v, %v", remaining, err)
	must(t, st.ReplaceHistory(ctx, "h", []core.Revision{{
		NoteID: "h", Revision: 1, Op: core.RevisionCreate, Title: "H", Body: "v1",
		Created: n.Created, Updated: n.Created, RecordedAt: n.Created,
	}}, nil))
	live, err := st.Get(ctx, "h")
	check(t, err == nil && live != nil && live.Body == "v1", "restored note = %+v, %v", live, err)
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
	check(t, failures.Load() == 0, "concurrent upsert failures = %d", failures.Load())
	count, err := st.Count(ctx)
	check(t, err == nil && count == writers, "count = %d, %v", count, err)
}
