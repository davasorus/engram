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

func TestPostgresCheckVersion(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := core.NewEngine(st, roundTripEmbedder{})
	created, err := eng.Write(ctx, core.WriteInput{Title: "Version", Body: "one"})
	if err != nil {
		t.Fatal(err)
	}
	version, err := core.ParseETag(created.ETagValue())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CheckVersion(ctx, created.ID, *version); err != nil {
		t.Fatalf("current version: %v", err)
	}
	if err := st.CheckVersion(ctx, "missing", *version); !core.IsConflict(err) {
		t.Fatalf("missing note version error = %v", err)
	}
	stale := *version
	stale.ContentHash = "stale"
	if err := st.CheckVersion(ctx, created.ID, stale); !core.IsConflict(err) {
		t.Fatalf("stale version error = %v", err)
	}
	if err := st.CheckVersion(ctx, created.ID, core.NoteVersion{
		ContentHash: version.ContentHash,
	}); err != nil {
		t.Fatalf("content-hash-only version: %v", err)
	}
	if _, err := eng.Write(ctx, core.WriteInput{
		ID: created.ID, Title: created.Title, Body: "two", Expect: version,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CheckVersion(ctx, created.ID, *version); !core.IsConflict(err) {
		t.Fatalf("replayed version error = %v", err)
	}
}

func TestResolveEmbeddingStateHandlesMissingAndEmptyRows(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DELETE FROM embedding_meta`); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(ctx)
	state, err := st.ResolveEmbeddingState(ctx, "model-a")
	if err != nil || state.Model != "model-a" || state.Generation != 1 {
		t.Fatalf("missing-row state = %+v, %v", state, err)
	}
	if err := st.SetEmbeddingState(ctx, "", 0); err != nil {
		t.Fatal(err)
	}
	state, err = st.ResolveEmbeddingState(ctx, "model-b")
	if err != nil || state.Model != "model-b" || state.Generation != 1 {
		t.Fatalf("empty-model state = %+v, %v", state, err)
	}
}

func TestPostgresExportSnapshotOffsetAndErrors(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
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

func TestPostgresCheckEmbeddingModelMissingAndEmptyMeta(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DELETE FROM embedding_meta`); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(ctx)
	if err := st.Upsert(ctx, core.Note{
		ID: "missing-meta", Title: "Missing meta", Body: "body",
		ExpectedEmbeddingModel: "model-a",
	}); err != nil {
		t.Fatalf("missing embedding_meta row should be allowed: %v", err)
	}
	if err := st.SetEmbeddingState(ctx, "", 1); err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(ctx, core.Note{
		ID: "empty-meta", Title: "Empty meta", Body: "body",
		ExpectedEmbeddingModel: "model-a",
	}); err != nil {
		t.Fatalf("empty stored model should be allowed: %v", err)
	}
}

func TestPostgresPingClosedStore(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	if err := st.Ping(ctx); err == nil {
		t.Fatal("ping on closed store succeeded")
	}
}
