//go:build integration

package store_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/store"
)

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

func TestPostgresPingAndLinkErrors(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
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
