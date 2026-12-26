//go:build integration

package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/store"
)

func TestPostgresExportSnapshotOffsetAndErrors(t *testing.T) {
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
	notes, err := st.ExportSnapshot(ctx, core.ListQuery{Limit: 1, Offset: 1})
	if err != nil || len(notes) != 1 || notes[0].ID != "b" {
		t.Fatalf("offset snapshot = %+v, %v", notes, err)
	}
	if _, err := st.ExportSnapshot(ctx, core.ListQuery{
		Filter: core.NoteFilter{Tags: []string{"tag"}},
		Offset: 2,
	}); err != nil {
		t.Fatalf("filtered offset snapshot: %v", err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DROP TABLE links`); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(ctx)
	if _, err := st.ExportSnapshot(ctx, core.ListQuery{}); err == nil ||
		!strings.Contains(err.Error(), "links") {
		t.Fatalf("snapshot with missing links table error = %v", err)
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
	notes, err := st.ExportSnapshot(ctx, core.ListQuery{Filter: core.NoteFilter{Project: "p"}})
	if err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	if len(notes) != 2 || notes[0].ID != "p/a" || notes[1].ID != "p/b" {
		t.Fatalf("snapshot ids = %+v, want p/a then p/b", notes)
	}
	if len(notes[1].Links) != 1 || notes[1].Links[0] != "p/a" {
		t.Fatalf("snapshot links = %v", notes[1].Links)
	}
	limited, err := st.ExportSnapshot(ctx, core.ListQuery{Filter: core.NoteFilter{Project: "p"}, Limit: 1})
	if err != nil || len(limited) != 1 || limited[0].ID != "p/a" {
		t.Fatalf("limited snapshot = %+v, %v", limited, err)
	}
}
