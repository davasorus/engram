package core_test

import (
	"context"
	"testing"

	"github.com/davasorus/engram/internal/core"
)

func TestHealthLiveFallbackAndHealthProbe(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	if _, err := e.HealthLive(ctx); err != nil {
		t.Fatalf("HealthLive fallback: %v", err)
	}
	h, err := e.Health(ctx, true)
	if err != nil || h.Embedder != "ok" {
		t.Fatalf("Health probe = %+v, %v", h, err)
	}
	degraded := core.NewEngine(newMem(), failEmbedder{})
	h, err = degraded.Health(ctx, true)
	if err != nil || h.Embedder != "down" {
		t.Fatalf("degraded Health = %+v, %v", h, err)
	}
}

func TestConflictErrorAndParseErrorValidation(t *testing.T) {
	if _, err := core.ParseETag("not-an-etag"); err == nil {
		t.Fatal("malformed ETag accepted")
	}
	if _, err := core.ParseETag(`W/"123-"`); err == nil {
		t.Fatal("empty ETag hash accepted")
	}
}
