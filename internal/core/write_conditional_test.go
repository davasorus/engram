package core_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

// staleVectorUpdaterStore reports that the note changed between the read and
// the conditional vector update.
type staleVectorUpdaterStore struct{ memStore }

func (s *staleVectorUpdaterStore) UpdateVector(context.Context, core.Note) (bool, error) {
	return false, nil
}

func TestWriteIdenticalRepairsAndChecksConditionalVector(t *testing.T) {
	ctx := context.Background()
	m := &vectorUpdaterStore{memStore: memStore{notes: map[string]core.Note{}}}
	e := core.NewEngine(m, fakeEmbedder{})
	created, err := e.Write(ctx, core.WriteInput{ID: "n", Title: "N", Body: "body"})
	if err != nil {
		t.Fatal(err)
	}
	// Force the repair path: same content, but no current vector. Keep the
	// original timestamp so the conditional version remains meaningful.
	m.notes["n"] = core.Note{
		ID: "n", Title: "N", Body: "body", ContentHash: created.ContentHash,
		Updated: created.Updated,
	}
	expect := &core.NoteVersion{ContentHash: created.ContentHash, Updated: created.Updated}
	updated, err := e.Write(ctx, core.WriteInput{
		ID: "n", Title: "N", Body: "body", Expect: expect,
	})
	if err != nil {
		t.Fatalf("vector repair: %v", err)
	}
	if len(updated.Vector) == 0 {
		t.Fatal("vector repair did not produce a vector")
	}

	stale := &staleVectorUpdaterStore{memStore: *newMem()}
	se := core.NewEngine(stale, fakeEmbedder{})
	staleNote := core.Note{ID: "n", Title: "N", Body: "body", ContentHash: hashOf(t, "body")}
	stale.notes["n"] = staleNote
	expectStale := &core.NoteVersion{ContentHash: staleNote.ContentHash, Updated: staleNote.Updated}
	got, err := se.Write(ctx, core.WriteInput{ID: "n", Title: "N", Body: "body", Expect: expectStale})
	if err != nil || got == nil {
		t.Fatalf("stale vector repair fallback = %+v, %v", got, err)
	}
}

func hashOf(t *testing.T, body string) string {
	t.Helper()
	n, err := core.NewEngine(newMem(), fakeEmbedder{}).Write(context.Background(), core.WriteInput{ID: "hash", Title: "N", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	return n.ContentHash
}

// noVectorUpdaterStore records writes made by stores without the optional
// VectorUpdater capability.
type noVectorUpdaterStore struct{ memStore }

func (s *noVectorUpdaterStore) Upsert(_ context.Context, n core.Note) error {
	s.notes[n.ID] = n
	return nil
}

func TestWriteIdenticalWithoutVectorUpdater(t *testing.T) {
	ctx := context.Background()
	m := &noVectorUpdaterStore{memStore: *newMem()}
	e := core.NewEngine(m, fakeEmbedder{})
	created, err := e.Write(ctx, core.WriteInput{ID: "n", Title: "N", Body: "body"})
	if err != nil {
		t.Fatal(err)
	}
	m.notes["n"] = core.Note{ID: "n", Title: "N", Body: "body", ContentHash: created.ContentHash}
	if _, err := e.Write(ctx, core.WriteInput{ID: "n", Title: "N", Body: "body"}); err != nil {
		t.Fatalf("identical vector repair fallback: %v", err)
	}
	if len(m.notes["n"].Vector) == 0 {
		t.Fatal("fallback did not persist the repaired vector")
	}
}

type failingFallbackUpsertStore struct{ memStore }

func (s *failingFallbackUpsertStore) Upsert(context.Context, core.Note) error {
	return fmt.Errorf("upsert failed")
}

func TestWriteIdenticalVectorRepairErrors(t *testing.T) {
	ctx := context.Background()
	m := &failingFallbackUpsertStore{memStore: *newMem()}
	e := core.NewEngine(m, fakeEmbedder{})
	m.notes["n"] = core.Note{ID: "n", Title: "N", Body: "body", ContentHash: hashOf(t, "body")}
	if _, err := e.Write(ctx, core.WriteInput{ID: "n", Title: "N", Body: "body"}); err == nil {
		t.Fatal("expected fallback upsert error")
	}
}

type failingVersionStore struct{ memStore }

func (s *failingVersionStore) CheckVersion(context.Context, string, core.NoteVersion) error {
	return fmt.Errorf("version check failed")
}

func TestWriteIdenticalEmbeddingFailurePropagatesVersionError(t *testing.T) {
	ctx := context.Background()
	m := &failingVersionStore{memStore: *newMem()}
	e := core.NewEngine(m, failEmbedder{})
	created := core.Note{
		ID: "n", Title: "N", Body: "body", ContentHash: hashOf(t, "body"),
		Updated: time.Now().UTC(),
	}
	m.notes["n"] = created
	expect := &core.NoteVersion{ContentHash: created.ContentHash, Updated: created.Updated}
	_, err := e.Write(ctx, core.WriteInput{ID: "n", Title: "N", Body: "body", Expect: expect})
	if err == nil {
		t.Fatal("expected version-check error")
	}
}

type fallbackVersionStore struct {
	memStore
	missing bool
}

func (s *fallbackVersionStore) Get(_ context.Context, id string) (*core.Note, error) {
	if s.missing {
		return nil, nil
	}
	return s.memStore.Get(context.Background(), id)
}

func TestCheckVersionFallback(t *testing.T) {
	ctx := context.Background()
	m := &fallbackVersionStore{memStore: *newMem()}
	e := core.NewEngine(m, fakeEmbedder{})
	created, err := e.Write(ctx, core.WriteInput{ID: "n", Title: "N", Body: "body"})
	if err != nil {
		t.Fatal(err)
	}
	version := &core.NoteVersion{ContentHash: created.ContentHash, Updated: created.Updated}
	m.missing = true
	if _, err := e.Write(ctx, core.WriteInput{
		ID: "n", Title: "N", Body: "body", Expect: version,
	}); !core.IsConflict(err) {
		t.Fatalf("missing note error = %v, want conflict", err)
	}
}
