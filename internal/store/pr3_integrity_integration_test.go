//go:build integration

package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/store"
)

func TestPostgresETagSurvivesMicrosecondRoundTrip(t *testing.T) {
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

	created, err := eng.Write(ctx, core.WriteInput{Title: "ETag", Body: "one"})
	if err != nil {
		t.Fatal(err)
	}
	etag := created.ETagValue()
	version, err := core.ParseETag(etag)
	if err != nil {
		t.Fatalf("ParseETag(%q): %v", etag, err)
	}
	updated, err := eng.Write(ctx, core.WriteInput{
		ID: created.ID, Title: created.Title, Body: "two", Expect: version,
	})
	if err != nil {
		t.Fatalf("ETag from Postgres timestamp was rejected: %v", err)
	}
	// Replaying the original validator must not overwrite the newer row.
	if _, err := eng.Write(ctx, core.WriteInput{
		ID: created.ID, Title: created.Title, Body: "three", Expect: version,
	}); !core.IsConflict(err) {
		t.Fatalf("stale ETag error = %v, want conflict", err)
	}
	stored, err := st.Get(ctx, created.ID)
	if err != nil || stored == nil || stored.Body != "two" {
		t.Fatalf("stored note = %+v, %v", stored, err)
	}
	if updated.ETagValue() == etag {
		t.Fatal("ETag did not change after the update")
	}
}

func TestPostgresRejectsDifferentEmbeddingModel(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetEmbeddingState(ctx, "model-a", 1); err != nil {
		t.Fatal(err)
	}
	n := core.Note{
		ID: "model-check", Title: "Model check", Body: "body",
		ExpectedEmbeddingModel: "model-b",
	}
	if err := st.Upsert(ctx, n); !core.IsEmbeddingModelConflict(err) {
		t.Fatalf("mismatched model write error = %v, want model conflict", err)
	}
	n.ExpectedEmbeddingModel = "model-a"
	n.Vector = []float32{1, 0, 0, 0}
	n.EmbeddingModel = "model-a"
	n.EmbeddingGeneration = 1
	if err := st.Upsert(ctx, n); err != nil {
		t.Fatalf("matching model write: %v", err)
	}
}

func TestPostgresStartupRequiresEmbeddingMeta(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DROP TABLE embedding_meta`); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(ctx)
	_, err = store.Open(ctx, dsn, 4)
	if err == nil || !strings.Contains(err.Error(), "embedding_meta") {
		t.Fatalf("missing embedding_meta error = %v", err)
	}
}

func TestPostgresStartupRejectsVectorWidthMismatch(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	_, err := store.Open(ctx, dsn, 8)
	if err == nil || !strings.Contains(err.Error(), "ENGRAM_DIMS=8") ||
		!strings.Contains(err.Error(), "vector(4)") {
		t.Fatalf("width mismatch error = %v", err)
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
	defer st.Close()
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

func TestPostgresPingAndLinkErrors(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if err := st.Upsert(ctx, core.Note{
		ID: "linked", Title: "Linked", Body: "[[target]]",
		Links: []string{"target"}, Vector: []float32{1, 0, 0, 0},
	}); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DROP TABLE links`); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(ctx)
	got, err := st.Get(ctx, "linked")
	if err == nil {
		t.Fatalf("Get after link failure = %+v, nil; want error", got)
	}
}

func TestResolveEmbeddingStateAdvancesGeneration(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	state, err := st.ResolveEmbeddingState(ctx, "model-a")
	if err != nil || state.Model != "model-a" || state.Generation != 1 {
		t.Fatalf("first state = %+v, %v", state, err)
	}
	state, err = st.ResolveEmbeddingState(ctx, "model-b")
	if err != nil || state.Model != "model-b" || state.Generation != 2 {
		t.Fatalf("changed state = %+v, %v", state, err)
	}
	if _, err := st.ResolveEmbeddingState(ctx, "model-b"); !errors.Is(err, nil) {
		t.Fatalf("idempotent resolve: %v", err)
	}
}
