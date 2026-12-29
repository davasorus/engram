//go:build integration

package store_test

import (
	"context"
	"iter"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/store"
)

func collectExport(t *testing.T, st *store.Postgres, req core.ExportRequest) []core.Note {
	t.Helper()
	var out []core.Note
	for batch, err := range st.ExportSnapshot(context.Background(), req) {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, batch.Notes...)
	}
	return out
}

func TestPostgresExportSnapshotLimitAndErrors(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for _, id := range []string{"a", "b", "c"} {
		if err := st.Upsert(ctx, core.Note{ID: id, Title: id, Body: id, Vector: []float32{1, 0, 0, 0}}); err != nil {
			t.Fatal(err)
		}
	}
	notes := collectExport(t, st, core.ExportRequest{Limit: 1})
	if len(notes) != 1 || notes[0].ID != "a" {
		t.Fatalf("limited snapshot = %+v, want first id a", notes)
	}
	filtered := collectExport(t, st, core.ExportRequest{
		Filter: core.NoteFilter{Tags: []string{"tag"}},
	})
	if len(filtered) != 0 {
		t.Fatalf("filtered snapshot = %+v, want none", filtered)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DROP TABLE links`); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(ctx)
	var exportErr error
	for _, err := range st.ExportSnapshot(ctx, core.ExportRequest{}) {
		if err != nil {
			exportErr = err
			break
		}
	}
	if exportErr == nil || !strings.Contains(exportErr.Error(), "links") {
		t.Fatalf("snapshot with missing links table error = %v", exportErr)
	}
}

func TestPostgresExportSnapshotOrderAndLinks(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for _, n := range []core.Note{
		{ID: "p/b", Project: "p", Title: "B", Body: "see [[A]]", Links: []string{"p/a"}, Vector: []float32{0, 1, 0, 0}},
		{ID: "p/a", Project: "p", Title: "A", Body: "a", Vector: []float32{1, 0, 0, 0}},
		{ID: "other/c", Project: "other", Title: "C", Body: "c", Vector: []float32{0, 0, 1, 0}},
	} {
		if err := st.Upsert(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	notes := collectExport(t, st, core.ExportRequest{Filter: core.NoteFilter{Project: "p"}})
	if len(notes) != 2 || notes[0].ID != "p/a" || notes[1].ID != "p/b" {
		t.Fatalf("snapshot ids = %+v, want p/a then p/b", notes)
	}
	if len(notes[1].Links) != 1 || notes[1].Links[0] != "p/a" {
		t.Fatalf("snapshot links = %v", notes[1].Links)
	}
	limited := collectExport(t, st, core.ExportRequest{Filter: core.NoteFilter{Project: "p"}, Limit: 1})
	if len(limited) != 1 || limited[0].ID != "p/a" {
		t.Fatalf("limited snapshot = %+v, want p/a", limited)
	}
}

// TestPostgresExportSnapshotHoldsAcrossWrites starts an export, reads a
// live-note batch, then deletes a note. The tombstone phase runs afterward,
// but must not see the delete: all batches come from the one snapshot.
func TestPostgresExportSnapshotHoldsAcrossWrites(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for _, id := range []string{"a", "b", "c"} {
		if err := st.Upsert(ctx, core.Note{ID: id, Title: id, Body: id, Vector: []float32{1, 0, 0, 0}}); err != nil {
			t.Fatal(err)
		}
	}
	next, stop := iter.Pull2(st.ExportSnapshot(ctx, core.ExportRequest{IncludeHistory: true}))
	defer stop()
	first, err, ok := next()
	if !ok || err != nil || len(first.Notes) != 3 {
		t.Fatalf("first batch = %d notes, %v, %v", len(first.Notes), err, ok)
	}
	if err := st.Delete(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	var notes, stones int
	for {
		batch, err, ok := next()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		notes += len(batch.Notes)
		stones += len(batch.Tombstones)
	}
	if notes != 0 || stones != 0 {
		t.Fatalf("snapshot saw later delete: notes=%d tombstones=%d", notes, stones)
	}
}

func TestPostgresExportSnapshotOrphanHistoryByID(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.Upsert(ctx, core.Note{ID: "ghost", Title: "Ghost", Body: "body", Vector: []float32{1, 0, 0, 0}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Delete(ctx, "ghost"); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DELETE FROM note_tombstones WHERE note_id='ghost'`); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(ctx)
	var revs int
	for batch, err := range st.ExportSnapshot(ctx, core.ExportRequest{IDs: []string{"ghost"}, IncludeHistory: true}) {
		if err != nil {
			t.Fatal(err)
		}
		revs += len(batch.Revisions)
	}
	if revs != 2 {
		t.Fatalf("orphan revision records = %d, want 2", revs)
	}
}
