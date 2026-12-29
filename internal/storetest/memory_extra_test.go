package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

func TestMemoryEdgeBranches(t *testing.T) {
	ctx := context.Background()
	m := New()

	// Equal timestamps exercise the ID tie-breaker in both sort directions.
	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	for _, n := range []core.Note{
		{ID: "a", Project: "p", Title: "Same", Body: "alpha", Vector: []float32{1, 0}, Created: base, Updated: base},
		{ID: "b", Project: "p", Title: "Same", Body: "beta", Vector: []float32{0, 1}, Created: base, Updated: base},
	} {
		n.ContentHash = n.ID
		if err := m.Upsert(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	list, err := m.ListFiltered(ctx, core.ListQuery{Filter: core.NoteFilter{Project: "p"}, Limit: 10})
	if err != nil || len(list) != 2 || list[0].ID != "b" || list[1].ID != "a" {
		t.Fatalf("tie-ordered list = %+v, %v", list, err)
	}
	hits, err := m.SearchSemanticFiltered(ctx, core.NoteFilter{}, []float32{1, 0}, 10)
	if err != nil || len(hits) != 2 || hits[0].Score != 1 || hits[1].Score != 0 {
		t.Fatalf("semantic hits = %+v, %v", hits, err)
	}

	// Stale generation accounting and session stats.
	if err := m.SetEmbeddingState(ctx, "m", 2); err != nil {
		t.Fatal(err)
	}
	ids, err := m.MissingVectorIDs(ctx)
	if err != nil || len(ids) != 2 {
		t.Fatalf("missing vectors = %v, %v", ids, err)
	}
	stats, err := m.Stats(ctx)
	if err != nil || stats.TotalNotes != 2 || stats.TotalProjects != 1 || stats.NotesMissingVector != 2 {
		t.Fatalf("stats = %+v, %v", stats, err)
	}

	// Empty and mismatched vectors make cosine return zero.
	hits, err = m.SearchSemanticFiltered(ctx, core.NoteFilter{}, nil, 10)
	if err != nil || len(hits) != 2 || hits[0].Score != 0 || hits[1].Score != 0 {
		t.Fatalf("empty-query semantic hits = %+v, %v", hits, err)
	}
	zero := core.Note{ID: "zero", Title: "Zero", Body: "zero", Vector: []float32{0, 0}, ContentHash: "zero"}
	if err := m.Upsert(ctx, zero); err != nil {
		t.Fatal(err)
	}
	hits, err = m.SearchSemanticFiltered(ctx, core.NoteFilter{}, []float32{0, 0}, 10)
	if err != nil || len(hits) != 3 {
		t.Fatalf("zero-vector search = %+v, %v", hits, err)
	}

	// Keyword limits and limit-bearing history/tombstone scans.
	kw, err := m.KeywordSearch(ctx, "p", "a", 1)
	if err != nil || len(kw) != 1 {
		t.Fatalf("limited keyword = %+v, %v", kw, err)
	}
	revs, err := m.ListRevisions(ctx, "a", 1)
	if err != nil || len(revs) != 1 || revs[0].Revision != 1 {
		t.Fatalf("limited revisions = %+v, %v", revs, err)
	}
	revAfter, err := m.ListRevisionsAfter(ctx, "a", 0, 1)
	if err != nil || len(revAfter) != 1 {
		t.Fatalf("limited revisions after = %+v, %v", revAfter, err)
	}

	// Zero-value stores repair nil maps on every write path.
	zeroStore := &Memory{}
	n := core.Note{ID: "x", Title: "X", Body: "one", Created: base, Updated: base, ContentHash: "x"}
	if err := zeroStore.Upsert(ctx, n); err != nil {
		t.Fatal(err)
	}
	n.Body = "two"
	n.Updated = base.Add(time.Hour)
	if err := zeroStore.Upsert(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := zeroStore.Delete(ctx, "x"); err != nil {
		t.Fatal(err)
	}

	// Version matching rejects a zero updated timestamp only through the
	// explicit nonzero-version branch.
	if VersionMatches(core.Note{ContentHash: "h"}, core.NoteVersion{ContentHash: "other"}) {
		t.Fatal("hash mismatch matched")
	}
	if !VersionMatches(core.Note{ContentHash: "h", Updated: base}, core.NoteVersion{ContentHash: "h"}) {
		t.Fatal("zero version updated should match")
	}

	// GetRevision returns nil for an unknown revision.
	rev, err := m.GetRevision(ctx, "a", 99)
	if err != nil || rev != nil {
		t.Fatalf("missing revision = %+v, %v", rev, err)
	}
	stone, err := m.GetTombstone(ctx, "absent")
	if err != nil || stone != nil {
		t.Fatalf("missing tombstone = %+v, %v", stone, err)
	}

	// Export filtered tombstones and exact-ID history, including the
	// not-found/no-revision branch.
	for batch, err := range m.ExportSnapshot(ctx, core.ExportRequest{IDs: []string{"a", "absent"}}) {
		if err != nil {
			t.Fatal(err)
		}
		_ = batch
	}
	// No IncludeHistory: orphan streams are not emitted.
	orphanBatches := 0
	for _, iterErr := range m.ExportSnapshot(ctx, core.ExportRequest{IDs: []string{"ghost"}}) {
		if iterErr != nil {
			t.Fatal(iterErr)
		}
		orphanBatches++
	}
	if orphanBatches != 0 {
		t.Fatalf("orphan history emitted without IncludeHistory: %d batches", orphanBatches)
	}
	// Filtered export skips tombstones from other projects and includes those
	// matching the requested project.
	m2 := New()
	p1 := core.Note{ID: "one", Project: "p1", Title: "One", Body: "one"}
	p2 := core.Note{ID: "two", Project: "p2", Title: "Two", Body: "two"}
	for _, n = range []core.Note{p1, p2} {
		if err := m2.Upsert(ctx, n); err != nil {
			t.Fatal(err)
		}
		if err := m2.Delete(ctx, n.ID); err != nil {
			t.Fatal(err)
		}
	}
	var stoneProjects []string
	for batch, err := range m2.ExportSnapshot(ctx, core.ExportRequest{Filter: core.NoteFilter{Project: "p1"}, IncludeHistory: true}) {
		if err != nil {
			t.Fatal(err)
		}
		for _, stone := range batch.Tombstones {
			stoneProjects = append(stoneProjects, stone.Project)
		}
	}
	if len(stoneProjects) != 1 || stoneProjects[0] != "p1" {
		t.Fatalf("project-filtered stones = %v", stoneProjects)
	}
	// Limit truncation inside the snapshot sequence.
	var count int
	for batch, err := range m2.ExportSnapshot(ctx, core.ExportRequest{Limit: 1, IncludeHistory: true}) {
		if err != nil {
			t.Fatal(err)
		}
		count += len(batch.Notes) + len(batch.Tombstones)
		if count > 1 {
			break
		}
	}
	// Missing maps and a tombstoned exact-ID export branch.
	exportStore := &Memory{}
	if err := exportStore.ReplaceHistory(ctx, "z", []core.Revision{{NoteID: "z", Revision: 1, Op: core.RevisionCreate, Title: "Z", Body: "z"}}, nil); err != nil {
		t.Fatal(err)
	}
	exportStone := &core.Tombstone{NoteID: "z", Title: "Z", Revision: 2}
	if err := exportStore.ReplaceHistory(ctx, "z", []core.Revision{
		{NoteID: "z", Revision: 1, Op: core.RevisionCreate, Title: "Z", Body: "z"},
		{NoteID: "z", Revision: 2, Op: core.RevisionDelete, Title: "Z", Body: "z"},
	}, exportStone); err != nil {
		t.Fatal(err)
	}
	var gotStone bool
	for batch, err := range exportStore.ExportSnapshot(ctx, core.ExportRequest{IDs: []string{"z"}, IncludeHistory: true}) {
		if err != nil {
			t.Fatal(err)
		}
		gotStone = gotStone || len(batch.Tombstones) == 1
	}
	if !gotStone {
		t.Fatal("tombstoned exact-ID export missing tombstone")
	}
}

func TestMemoryMatchesFilterBranches(t *testing.T) {
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	n := core.Note{
		ID: "n", Project: "p", Title: "N", Body: "body",
		Tags: []string{"a", "b"}, Frontmatter: map[string]any{"env": "prod"},
		Created: base, Updated: base,
	}
	after := base.Add(-time.Hour)
	before := base.Add(time.Hour)
	if !MatchesFilter(n, core.NoteFilter{
		Project: "p", Tags: []string{"a"}, Metadata: map[string]any{"env": "prod"},
		CreatedAfter: &after, CreatedBefore: &before, UpdatedAfter: &after, UpdatedBefore: &before,
	}) {
		t.Fatal("fully matching filter rejected note")
	}
	bad := []core.NoteFilter{
		{Project: "other"},
		{Tags: []string{"missing"}},
		{Metadata: map[string]any{"env": "dev"}},
		{Metadata: map[string]any{"missing": 1}},
		{CreatedAfter: &before},
		{CreatedBefore: &after},
		{UpdatedAfter: &before},
		{UpdatedBefore: &after},
	}
	for i, f := range bad {
		if MatchesFilter(n, f) {
			t.Fatalf("non-matching filter %d accepted", i)
		}
	}
}

func TestMemoryExportEarlyTerminationAcrossPhases(t *testing.T) {
	ctx := context.Background()
	m := New()
	for _, n := range []core.Note{
		{ID: "a", Project: "p", Title: "A", Body: "a"},
		{ID: "b", Project: "p", Title: "B", Body: "b"},
		{ID: "c", Project: "p", Title: "C", Body: "c"},
	} {
		if err := m.Upsert(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Delete(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	m.Mu.Lock()
	m.Revisions["ghost"] = []core.Revision{{NoteID: "ghost", Revision: 1, Op: core.RevisionCreate, Title: "Ghost", Body: "ghost"}}
	m.Mu.Unlock()

	// Stop after the first live note.
	for _, iterErr := range m.ExportSnapshot(ctx, core.ExportRequest{IncludeHistory: true}) {
		if iterErr != nil {
			t.Fatal(iterErr)
		}
		break
	}
	// Stop in the tombstone phase after consuming live notes.
	batches := 0
	for _, iterErr := range m.ExportSnapshot(ctx, core.ExportRequest{IncludeHistory: true}) {
		if iterErr != nil {
			t.Fatal(iterErr)
		}
		batches++
		if batches == 3 {
			break
		}
	}
	// Stop in the orphan phase after consuming live notes and tombstones.
	batches = 0
	for _, iterErr := range m.ExportSnapshot(ctx, core.ExportRequest{IDs: []string{"a", "b", "ghost"}, IncludeHistory: true}) {
		if iterErr != nil {
			t.Fatal(iterErr)
		}
		batches++
		if batches == 2 {
			break
		}
	}
	// Limit truncates the live-note list inside the snapshot.
	notes := 0
	for batch, err := range m.ExportSnapshot(ctx, core.ExportRequest{Limit: 1}) {
		if err != nil {
			t.Fatal(err)
		}
		notes += len(batch.Notes)
	}
	if notes != 1 {
		t.Fatalf("limited snapshot notes = %d, want 1", notes)
	}
}

func TestMemoryZeroValueAndMissingMetadata(t *testing.T) {
	ctx := context.Background()
	m := &Memory{}
	if err := m.Upsert(ctx, core.Note{ID: "n", Title: "N", Body: "n", ContentHash: "n"}); err != nil {
		t.Fatal(err)
	}
	if err := m.ReplaceHistory(ctx, "r", []core.Revision{{NoteID: "r", Revision: 1, Op: core.RevisionCreate, Title: "R", Body: "r"}}, nil); err != nil {
		t.Fatal(err)
	}
	// Existing row with no prior revisions gets a baseline before update.
	m.Mu.Lock()
	delete(m.Revisions, "n")
	m.Mu.Unlock()
	updated := core.Note{ID: "n", Title: "N", Body: "changed", ContentHash: "n2"}
	if err := m.Upsert(ctx, updated); err != nil {
		t.Fatal(err)
	}
	revs, err := m.ListRevisions(ctx, "n", 10)
	if err != nil || len(revs) != 2 {
		t.Fatalf("baseline revisions = %+v, %v", revs, err)
	}
	// Missing updated fields in the query are no-match, not errors.
	f := core.NoteFilter{Metadata: map[string]any{"missing": "value"}}
	if MatchesFilter(core.Note{}, f) {
		t.Fatal("missing metadata matched empty note")
	}
}
