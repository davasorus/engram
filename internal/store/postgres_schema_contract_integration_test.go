//go:build integration

package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/davasorus/engram/internal/store"
)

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
