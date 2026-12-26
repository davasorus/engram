//go:build integration

package store_test

import (
	"context"
	"testing"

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
	defer func() { _ = st.Close() }()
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
