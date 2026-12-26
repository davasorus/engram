//go:build integration

package store_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/store"
)

func TestPostgresCheckEmbeddingModelMissingAndEmptyMeta(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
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

func TestPostgresRejectsDifferentEmbeddingModel(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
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
