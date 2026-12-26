//go:build integration

package store_test

import (
	"context"
	"testing"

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
	defer func() { _ = st.Close() }()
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
