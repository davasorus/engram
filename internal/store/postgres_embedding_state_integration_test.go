//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/davasorus/engram/internal/store"
)

func TestResolveEmbeddingStateHandlesMissingAndEmptyRows(t *testing.T) {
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

func TestResolveEmbeddingStateAdvancesGeneration(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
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
