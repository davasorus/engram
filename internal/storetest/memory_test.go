package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

func TestMemoryExportSnapshotFiltersIDsAndHistory(t *testing.T) {
	ctx := context.Background()
	m := New()
	base := time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC)
	for _, n := range []core.Note{
		{ID: "a", Project: "p", Title: "A", Body: "a", Created: base, Updated: base},
		{ID: "b", Project: "p", Title: "B", Body: "b", Created: base, Updated: base.Add(time.Hour)},
		{ID: "c", Project: "q", Title: "C", Body: "c", Created: base, Updated: base.Add(2 * time.Hour)},
	} {
		n.ContentHash = "h-" + n.ID
		if err := m.Upsert(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Delete(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	// Orphan a revision stream: no live note and no tombstone.
	m.Mu.Lock()
	m.Revisions["ghost"] = []core.Revision{{
		NoteID: "ghost", Revision: 1, Op: core.RevisionCreate, Title: "Ghost", Body: "gone",
		Created: base, Updated: base, RecordedAt: base,
	}}
	m.Mu.Unlock()

	var ids []string
	for batch, err := range m.ExportSnapshot(ctx, core.ExportRequest{
		Filter: core.NoteFilter{Project: "p"}, IncludeHistory: true,
	}) {
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range batch.Notes {
			ids = append(ids, n.ID)
		}
		for _, s := range batch.Tombstones {
			ids = append(ids, "stone:"+s.NoteID)
		}
	}
	want := []string{"a", "stone:b"}
	if len(ids) != len(want) || ids[0] != want[0] || ids[1] != want[1] {
		t.Fatalf("filtered export = %v, want %v", ids, want)
	}

	// Exact-ID export skips other notes and includes orphaned history even
	// when the live note and tombstone no longer exist.
	var foundGhost bool
	var count int
	for batch, err := range m.ExportSnapshot(ctx, core.ExportRequest{
		IDs: []string{"c", "ghost"}, IncludeHistory: true,
	}) {
		if err != nil {
			t.Fatal(err)
		}
		count += len(batch.Notes)
		for _, r := range batch.Revisions {
			if r.NoteID == "ghost" {
				foundGhost = true
			}
		}
	}
	if count != 1 || !foundGhost {
		t.Fatalf("exact-id export notes=%d ghostRevisions=%v", count, foundGhost)
	}

	// Early termination from yield must stop the sequence.
	for _, err := range m.ExportSnapshot(ctx, core.ExportRequest{}) {
		if err != nil {
			t.Fatal(err)
		}
		break
	}
}

func TestMemoryListFilteredPagingAndLimits(t *testing.T) {
	ctx := context.Background()
	m := New()
	base := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	for i, id := range []string{"a", "b", "c", "d"} {
		n := core.Note{
			ID: id, Project: "p", Title: id, Body: id,
			Created: base.Add(time.Duration(i) * time.Hour),
			Updated: base.Add(time.Duration(i) * time.Hour),
		}
		n.ContentHash = id
		if err := m.Upsert(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	page, err := m.List(ctx, "p", 2, 1)
	if err != nil || len(page) != 2 || page[0].ID != "c" || page[1].ID != "b" {
		t.Fatalf("offset page = %+v, %v", page, err)
	}
	after, err := m.ListAfter(ctx, "b", 2)
	if err != nil || len(after) != 2 || after[0].ID != "c" || after[1].ID != "d" {
		t.Fatalf("list after = %+v, %v", after, err)
	}
	all, err := m.ListFiltered(ctx, core.ListQuery{Filter: core.NoteFilter{Project: "p"}, Limit: 10, Offset: 99})
	if err != nil || len(all) != 0 {
		t.Fatalf("offset past end = %+v, %v", all, err)
	}
	keyset, err := m.ListFiltered(ctx, core.ListQuery{
		Filter: core.NoteFilter{Project: "p"},
		After:  &core.NoteCursor{Updated: base.Add(2 * time.Hour), ID: "c"},
	})
	if err != nil || len(keyset) != 2 || keyset[0].ID != "b" || keyset[1].ID != "a" {
		t.Fatalf("keyset page = %+v, %v", keyset, err)
	}
	limited, err := m.ListFiltered(ctx, core.ListQuery{Filter: core.NoteFilter{Project: "p"}, Limit: 1})
	if err != nil || len(limited) != 1 || limited[0].ID != "d" {
		t.Fatalf("limited page = %+v, %v", limited, err)
	}
	// Mismatched-length vectors produce zero cosine, not a panic.
	hits, err := m.SearchSemanticFiltered(ctx, core.NoteFilter{}, []float32{1}, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.Score != 0 {
			t.Fatalf("mismatched vector score = %v", h.Score)
		}
	}
}

func TestMemoryHistoryRetentionAndTombstones(t *testing.T) {
	ctx := context.Background()
	m := New()
	base := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	n := core.Note{ID: "h", Project: "p", Title: "H", Body: "v1", Created: base, Updated: base}
	n.ContentHash = "h1"
	if err := m.Upsert(ctx, n); err != nil {
		t.Fatal(err)
	}
	for i, body := range []string{"v2", "v3", "v4"} {
		n.Body = body
		n.Updated = base.Add(time.Duration(i+1) * time.Hour)
		n.ContentHash = body
		if err := m.Upsert(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	// Backdate recorded_at so retention has something to remove. Keep the
	// latest revision and the tombstone-referenced revision.
	m.Mu.Lock()
	for i := range m.Revisions["h"] {
		m.Revisions["h"][i].RecordedAt = base.Add(-time.Duration(10-i) * time.Hour)
	}
	m.Mu.Unlock()
	if err := m.Delete(ctx, "h"); err != nil {
		t.Fatal(err)
	}
	if got, err := m.ListTombstones(ctx, 1); err != nil || len(got) != 1 {
		t.Fatalf("tombstones = %+v, %v", got, err)
	}
	if got, err := m.ListTombstonesAfter(ctx, "a", 1); err != nil || len(got) != 1 || got[0].NoteID != "h" {
		t.Fatalf("tombstones after = %+v, %v", got, err)
	}
	count, err := m.CountPurgeRevisions(ctx, base)
	if err != nil || count != 4 {
		t.Fatalf("purge count = %d, %v", count, err)
	}
	removed, err := m.PurgeRevisions(ctx, base)
	if err != nil || removed != 4 {
		t.Fatalf("purged = %d, %v", removed, err)
	}
	remaining, err := m.ListRevisions(ctx, "h", 10)
	if err != nil || len(remaining) != 1 { // only the tombstone revision survives
		t.Fatalf("remaining revisions = %d, %v", len(remaining), err)
	}
	latest, err := m.GetRevision(ctx, "h", 0)
	if err != nil || latest == nil || latest.Revision != 5 || latest.Op != core.RevisionDelete {
		t.Fatalf("latest revision = %+v, %v", latest, err)
	}
	after, err := m.ListRevisionsAfter(ctx, "h", 2, 10)
	if err != nil || len(after) != 1 || after[0].Revision != 5 {
		t.Fatalf("revisions after = %+v, %v", after, err)
	}
	before, err := m.ListRevisionsBefore(ctx, "h", 6, 1)
	if err != nil || len(before) != 1 || before[0].Revision != 5 {
		t.Fatalf("revisions before = %+v, %v", before, err)
	}
	titles, err := m.SearchTitles(ctx, "", "", 1)
	if err != nil || len(titles) != 0 {
		t.Fatalf("deleted note titles = %+v, %v", titles, err)
	}
	live := core.Note{ID: "live", Project: "p", Title: "Live Note", Body: "body", Created: base, Updated: base}
	live.ContentHash = "live"
	if err := m.Upsert(ctx, live); err != nil {
		t.Fatal(err)
	}
	titles, err = m.SearchTitles(ctx, "", "", 1)
	if err != nil || len(titles) != 1 {
		t.Fatalf("limited titles = %+v, %v", titles, err)
	}
	titles, err = m.SearchTitles(ctx, "Live", "p", 10)
	if err != nil || len(titles) != 1 || titles[0].ID != "live" {
		t.Fatalf("prefixed titles = %+v, %v", titles, err)
	}
}

func TestMemoryInitUpsertAndRevisionEdges(t *testing.T) {
	ctx := context.Background()
	// Zero-value Memory initializes its maps lazily.
	m := &Memory{}
	n := core.Note{ID: "x", Title: "X", Body: "one"}
	if err := m.Upsert(ctx, n); err != nil {
		t.Fatal(err)
	}
	if m.Notes["x"].Created.IsZero() || m.Notes["x"].Updated.IsZero() {
		t.Fatal("Upsert did not default timestamps")
	}
	// A failed conditional upsert leaves the note untouched.
	n.Expect = &core.NoteVersion{ContentHash: "wrong"}
	if err := m.Upsert(ctx, n); !core.IsConflict(err) {
		t.Fatalf("conditional upsert = %v", err)
	}
	// SkipRevision and an explicit revision op are honored.
	n.Expect = nil
	n.Body = "two"
	n.SkipRevision = true
	if err := m.Upsert(ctx, n); err != nil {
		t.Fatal(err)
	}
	if revs, _ := m.ListRevisions(ctx, "x", 10); len(revs) != 1 {
		t.Fatalf("skip-revision history = %d", len(revs))
	}
	n.SkipRevision = false
	n.RevisionOp = core.RevisionUpdate
	n.Body = "three"
	n.Updated = n.Updated.Add(time.Hour)
	if err := m.Upsert(ctx, n); err != nil {
		t.Fatal(err)
	}
	// Embedded nil maps on a zero-value store are repaired by init.
	m2 := &Memory{}
	n2 := core.Note{ID: "y", Title: "Y", Body: "b"}
	if err := m2.Upsert(ctx, n2); err != nil {
		t.Fatal(err)
	}
	// Delete then delete again reports not found and preserves history.
	if err := m2.Delete(ctx, "y"); err != nil {
		t.Fatal(err)
	}
	if err := m2.Delete(ctx, "y"); !core.IsNotFound(err) {
		t.Fatalf("second delete = %v", err)
	}
	if revs, _ := m2.ListRevisions(ctx, "y", 10); len(revs) != 2 {
		t.Fatalf("delete history = %d", len(revs))
	}
}

func TestMemorySearchTitlesSortLimitAndVectors(t *testing.T) {
	ctx := context.Background()
	m := New()
	base := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	for _, n := range []core.Note{
		{ID: "b", Project: "p", Title: "Same", Body: "b", Created: base, Updated: base},
		{ID: "a", Project: "p", Title: "Same", Body: "a", Created: base, Updated: base.Add(time.Hour)},
		{ID: "c", Project: "q", Title: "Other", Body: "c", Created: base, Updated: base.Add(2 * time.Hour)},
	} {
		n.ContentHash = n.ID
		if err := m.Upsert(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	titles, err := m.SearchTitles(ctx, "", "", 10)
	if err != nil || len(titles) != 3 || titles[0].ID != "c" || titles[1].ID != "a" || titles[2].ID != "b" {
		t.Fatalf("sorted titles = %+v, %v", titles, err)
	}
	titles, err = m.SearchTitles(ctx, "", "", 2)
	if err != nil || len(titles) != 2 {
		t.Fatalf("limited titles = %+v, %v", titles, err)
	}
	// A zero query vector yields zero scores for all notes.
	hits, err := m.SearchSemanticFiltered(ctx, core.NoteFilter{}, []float32{0, 0}, 10)
	if err != nil || len(hits) != 0 {
		t.Fatalf("zero-vector semantic = %+v, %v", hits, err)
	}
}

func TestMemoryVersionAndValidityHelpers(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 123456789, time.UTC)
	n := core.Note{ContentHash: "h", Updated: base}
	v := core.NoteVersion{ContentHash: "h", Updated: base.Truncate(time.Microsecond)}
	if !VersionMatches(n, v) {
		t.Fatal("version should match at microsecond precision")
	}
	if VersionMatches(n, core.NoteVersion{ContentHash: "other", Updated: v.Updated}) {
		t.Fatal("hash mismatch should fail")
	}
	if VersionMatches(n, core.NoteVersion{ContentHash: "h", Updated: base.Add(time.Second)}) {
		t.Fatal("updated mismatch should fail")
	}
	if !VersionMatches(n, core.NoteVersion{ContentHash: "h"}) {
		t.Fatal("zero updated in version should match")
	}
	for _, tc := range []struct {
		a, b []float32
		want float64
	}{
		{nil, nil, 0},
		{[]float32{1}, []float32{1}, 1},
		{[]float32{1}, []float32{1, 2}, 0},
		{[]float32{0}, []float32{0}, 0},
	} {
		if got := Cosine(tc.a, tc.b); got != tc.want {
			t.Fatalf("Cosine(%v,%v) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
