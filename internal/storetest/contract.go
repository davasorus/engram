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
