//go:build integration

package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/store"
)

func TestPostgresRevisionDefaultLimitsAndValidation(t *testing.T) {
	st, done := startPG(t)
	defer done()
	ctx := context.Background()
	eng := core.NewEngine(st, roundTripEmbedder{})

	n := mustWrite(t, ctx, eng, core.WriteInput{Title: "Limit History", Body: "one"})
	mustWrite(t, ctx, eng, core.WriteInput{ID: n.ID, Title: "Limit History", Body: "two"})
	mustWrite(t, ctx, eng, core.WriteInput{ID: n.ID, Title: "Limit History", Body: "three"})

	// limit <= 0 must fall back to the store's default instead of returning
	// an empty page.
	for _, limit := range []int{0, -1} {
		revs, err := st.ListRevisions(ctx, n.ID, limit)
		if err != nil || len(revs) != 3 {
			t.Fatalf("ListRevisions limit %d = %d, %v", limit, len(revs), err)
		}
		revs, err = st.ListRevisionsBefore(ctx, n.ID, 0, limit)
		if err != nil || len(revs) != 3 {
			t.Fatalf("ListRevisionsBefore default limit %d = %d, %v", limit, len(revs), err)
		}
		revs, err = st.ListRevisionsAfter(ctx, n.ID, 0, limit)
		if err != nil || len(revs) != 3 || revs[0].Revision != 1 {
			t.Fatalf("ListRevisionsAfter default limit %d = %+v, %v", limit, revs, err)
		}
		stones, err := st.ListTombstones(ctx, limit)
		if err != nil || len(stones) != 0 {
			t.Fatalf("ListTombstones default limit %d = %+v, %v", limit, stones, err)
		}
		stones, err = st.ListTombstonesAfter(ctx, "", limit)
		if err != nil || len(stones) != 0 {
			t.Fatalf("ListTombstonesAfter default limit %d = %+v, %v", limit, stones, err)
		}
	}

	// before <= 0 delegates to the normal newest-first listing.
	before, err := st.ListRevisionsBefore(ctx, n.ID, -1, 2)
	if err != nil || len(before) != 2 || before[0].Revision != 3 {
		t.Fatalf("ListRevisionsBefore(-1) = %+v, %v", before, err)
	}

	// Empty history replacement is rejected before a transaction starts.
	if err := st.ReplaceHistory(ctx, "", nil, nil); err == nil {
		t.Fatal("empty note id accepted")
	}
	if err := st.ReplaceHistory(ctx, n.ID, nil, nil); err == nil {
		t.Fatal("empty revision list accepted")
	}
}

func TestPostgresHistoryImportTimestampFallbacksAndTombstoneLookup(t *testing.T) {
	st, done := startPG(t)
	defer done()
	ctx := context.Background()

	old := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	revs := []core.Revision{
		{NoteID: "imported", Revision: 1, Op: core.RevisionCreate, Title: "Imported", Body: "old", Updated: old},
		{NoteID: "imported", Revision: 2, Op: core.RevisionUpdate, Title: "Imported", Body: "new", Updated: old.Add(time.Hour)},
	}
	if err := st.ReplaceHistory(ctx, "imported", revs, nil); err != nil {
		t.Fatalf("ReplaceHistory: %v", err)
	}
	got, err := st.ListRevisions(ctx, "imported", 10)
	if err != nil || len(got) != 2 {
		t.Fatalf("imported revisions = %+v, %v", got, err)
	}
	// RecordedAt was zero and Updated was set, so the first fallback is used.
	if !got[1].RecordedAt.Equal(old) {
		t.Errorf("recorded_at = %s, want %s", got[1].RecordedAt, old)
	}

	// Tombstone with no DeletedAt gets a server timestamp, and direct lookup
	// finds it; a missing note returns (nil, nil).
	stone := &core.Tombstone{NoteID: "deleted-import", Title: "Deleted", Revision: 1}
	deleted := []core.Revision{{NoteID: "deleted-import", Revision: 1, Op: core.RevisionDelete, Title: "Deleted", Body: "x"}}
	if err := st.ReplaceHistory(ctx, "deleted-import", deleted, stone); err != nil {
		t.Fatalf("ReplaceHistory tombstone: %v", err)
	}
	gotStone, err := st.GetTombstone(ctx, "deleted-import")
	if err != nil || gotStone == nil || gotStone.DeletedAt.IsZero() {
		t.Fatalf("GetTombstone = %+v, %v", gotStone, err)
	}
	missing, err := st.GetTombstone(ctx, "no-such-note")
	if err != nil || missing != nil {
		t.Fatalf("missing tombstone = %+v, %v", missing, err)
	}

	// Zero recorded_at and zero updated exercises the wall-clock fallback.
	zeroTime := []core.Revision{{NoteID: "zero-time", Revision: 1, Op: core.RevisionCreate, Title: "Zero", Body: "body"}}
	if err := st.ReplaceHistory(ctx, "zero-time", zeroTime, nil); err != nil {
		t.Fatalf("ReplaceHistory zero timestamps: %v", err)
	}
	zeroRev, err := st.GetRevision(ctx, "zero-time", 1)
	if err != nil || zeroRev == nil || zeroRev.RecordedAt.IsZero() {
		t.Fatalf("zero-time revision = %+v, %v", zeroRev, err)
	}
}

func TestPostgresClosedStoreHistoryAndAggregateErrors(t *testing.T) {
	st, done := startPG(t)
	defer done()
	ctx := context.Background()
	_ = st.Close()

	if _, err := st.ListRevisions(ctx, "n", 0); err == nil {
		t.Fatal("ListRevisions on closed store succeeded")
	}
	if _, err := st.ListRevisionsBefore(ctx, "n", 2, 0); err == nil {
		t.Fatal("ListRevisionsBefore on closed store succeeded")
	}
	if _, err := st.ListRevisionsAfter(ctx, "n", 0, 0); err == nil {
		t.Fatal("ListRevisionsAfter on closed store succeeded")
	}
	if _, err := st.GetRevision(ctx, "n", 1); err == nil {
		t.Fatal("GetRevision on closed store succeeded")
	}
	if _, err := st.ListTombstones(ctx, 0); err == nil {
		t.Fatal("ListTombstones on closed store succeeded")
	}
	if _, err := st.ListTombstonesAfter(ctx, "", 0); err == nil {
		t.Fatal("ListTombstonesAfter on closed store succeeded")
	}
	if err := st.ReplaceHistory(ctx, "n", []core.Revision{{NoteID: "n", Revision: 1, Op: core.RevisionCreate}}, nil); err == nil {
		t.Fatal("ReplaceHistory on closed store succeeded")
	}
	if _, err := st.GetTombstone(ctx, "n"); err == nil {
		t.Fatal("GetTombstone on closed store succeeded")
	}
	if _, err := st.PurgeRevisions(ctx, time.Now()); err == nil {
		t.Fatal("PurgeRevisions on closed store succeeded")
	}
	if _, err := st.EmbeddingState(ctx); err == nil {
		t.Fatal("EmbeddingState on closed store succeeded")
	}
	if err := st.SetEmbeddingState(ctx, "m", 1); err == nil {
		t.Fatal("SetEmbeddingState on closed store succeeded")
	}
	if _, err := st.Stats(ctx); err == nil {
		t.Fatal("Stats on closed store succeeded")
	}
	if _, err := st.UpdateVector(ctx, core.Note{ID: "n", Title: "N", Body: "body"}); err == nil {
		t.Fatal("UpdateVector on closed store succeeded")
	}
}

func TestPostgresSchemaValidationMoreFailures(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)

	// Drop an object required by checkSchema and verify the startup message is
	// specific and actionable.
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DROP TABLE note_tombstones`); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(ctx)
	_, err = store.Open(ctx, dsn, 4)
	if err == nil || !strings.Contains(err.Error(), "note_tombstones") || !strings.Contains(err.Error(), "schema out of date") {
		t.Fatalf("missing table error = %v", err)
	}
}

func TestPostgresVectorHelpersAndFilterDefaults(t *testing.T) {
	st, done := startPG(t)
	defer done()
	ctx := context.Background()

	// Search limits <= 0 use their defaults.
	notes := []core.Note{
		{ID: "vec-a", Title: "Vector A", Body: "vector body", Vector: []float32{1, 0, 0, 0}},
		{ID: "vec-b", Title: "Vector B", Body: "vector body", Vector: []float32{0, 1, 0, 0}},
	}
	for _, n := range notes {
		if err := st.Upsert(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if hits, err := st.SearchSemantic(ctx, "", []float32{1, 0, 0, 0}, 0); err != nil || len(hits) != 2 {
		t.Fatalf("semantic default limit = %d, %v", len(hits), err)
	}
	if hits, err := st.KeywordSearch(ctx, "", "vector", 0); err != nil || len(hits) != 2 {
		t.Fatalf("keyword default limit = %d, %v", len(hits), err)
	}
	if hits, err := st.SearchSemanticFiltered(ctx, core.NoteFilter{Project: "none"}, []float32{1, 0, 0, 0}, 0); err != nil || len(hits) != 0 {
		t.Fatalf("filtered semantic = %d, %v", len(hits), err)
	}
	if got, err := st.ListAfter(ctx, "", 0); err != nil || len(got) != 2 {
		t.Fatalf("ListAfter default limit = %d, %v", len(got), err)
	}
	if got, err := st.List(ctx, "", 0, 0); err != nil || len(got) != 2 {
		t.Fatalf("List default limit = %d, %v", len(got), err)
	}

	// A non-empty vector is decoded into floats.
	got, err := st.Get(ctx, "vec-a")
	if err != nil || got == nil || len(got.Vector) != 4 {
		t.Fatalf("Get vector = %+v, %v", got, err)
	}
}
