//go:build integration

package store_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/davasorus/engram/internal/core"
)

func TestPostgresChunksGroupBestPerNoteAndExcerpt(t *testing.T) {
	st, done := startPG(t)
	defer done()
	ctx := context.Background()

	// Two notes, three chunks total. The second chunk of alpha is the best
	// match, so alpha must appear once with that chunk's excerpt.
	alpha := core.Note{
		ID: "alpha", Project: "p", Title: "Alpha", Body: "# Intro\nintro\n# Needle\nneedle body",
		ContentHash: "ha", Vector: []float32{0, 1, 0, 0},
		Chunks: []core.NoteChunk{
			{Ordinal: 0, Heading: "Intro", Text: "intro", Vector: []float32{0, 1, 0, 0}, Model: "m", Generation: 1},
			{Ordinal: 1, Heading: "Needle", Text: "needle body", Vector: []float32{1, 0, 0, 0}, Model: "m", Generation: 1},
		},
		ChunksSet: true, EmbeddingModel: "m", EmbeddingGeneration: 1,
	}
	beta := core.Note{
		ID: "beta", Project: "p", Title: "Beta", Body: "other body",
		ContentHash: "hb", Vector: []float32{0, 0, 1, 0},
		Chunks: []core.NoteChunk{
			{Ordinal: 0, Text: "other body", Vector: []float32{0, 0, 1, 0}, Model: "m", Generation: 1},
		},
		ChunksSet: true, EmbeddingModel: "m", EmbeddingGeneration: 1,
	}
	mustUpsert(t, ctx, st, alpha)
	mustUpsert(t, ctx, st, beta)

	hits, err := st.SearchChunks(ctx, core.NoteFilter{Project: "p"}, []float32{1, 0, 0, 0}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("hits = %d, want 2", len(hits))
	}
	if hits[0].Note.ID != "alpha" || hits[0].Note.Excerpt != "needle body" {
		t.Fatalf("best hit = %+v", hits[0])
	}
	if hits[1].Note.ID != "beta" {
		t.Fatalf("second hit = %+v", hits[1])
	}

	// Filters apply to note metadata and still return one row per note.
	filtered, err := st.SearchChunks(ctx, core.NoteFilter{Project: "p", Tags: []string{"nope"}}, []float32{1, 0, 0, 0}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 0 {
		t.Fatalf("filtered hits = %+v", filtered)
	}
}

func TestPostgresChunksCascadeOnDeleteAndMissing(t *testing.T) {
	st, dsn, done := startPGWithDSN(t)
	defer done()
	ctx := context.Background()

	n := core.Note{
		ID: "n", Title: "N", Body: "# A\na\n# B\nb",
		ContentHash: "h", Vector: []float32{1, 0, 0, 0}, EmbeddingModel: "m", EmbeddingGeneration: 1,
		Chunks: []core.NoteChunk{
			{Ordinal: 0, Heading: "A", Text: "a", Vector: []float32{1, 0, 0, 0}, Model: "m", Generation: 1},
			{Ordinal: 1, Heading: "B", Text: "b", Vector: []float32{0, 1, 0, 0}, Model: "m", Generation: 1},
		},
		ChunksSet: true,
	}
	mustUpsert(t, ctx, st, n)
	ids, err := st.MissingChunkIDs(ctx)
	if err != nil || len(ids) != 0 {
		t.Fatalf("missing after upsert = %v, %v", ids, err)
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var count int
	if err := conn.QueryRow(ctx, `SELECT COUNT(*) FROM note_chunks WHERE note_id='n'`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("chunks = %d, %v", count, err)
	}
	if err := st.Delete(ctx, "n"); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(ctx, `SELECT COUNT(*) FROM note_chunks WHERE note_id='n'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("chunks after delete = %d, %v", count, err)
	}
}

func TestPostgresChunkReembedAndStaleDetection(t *testing.T) {
	st, dsn, done := startPGWithDSN(t)
	defer done()
	ctx := context.Background()

	eng := core.NewEngine(st, testEmbedder{})
	n, err := eng.Write(ctx, core.WriteInput{Title: "Long", Body: "# One\nbody one\n# Two\nbody two"})
	if err != nil {
		t.Fatal(err)
	}
	// Write returns the note read back from storage; chunks are derived
	// index state and are asserted through MissingChunkIDs below.
	ids, err := st.MissingChunkIDs(ctx)
	if err != nil || len(ids) != 0 {
		t.Fatalf("missing chunks = %v, %v", ids, err)
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, `UPDATE note_chunks SET content_hash='stale' WHERE note_id=$1`, n.ID); err != nil {
		t.Fatal(err)
	}
	ids, err = st.MissingChunkIDs(ctx)
	if err != nil || len(ids) != 1 || ids[0] != n.ID {
		t.Fatalf("stale chunks = %v, %v", ids, err)
	}

	// Empty notes have no chunk index and must not be selected forever.
	if err := st.Upsert(ctx, core.Note{
		ID: "empty", Title: "Empty", Body: "   ", ContentHash: "he",
		Vector: []float32{1, 0, 0, 0}, ChunksSet: true,
		EmbeddingModel: "m", EmbeddingGeneration: 1,
	}); err != nil {
		t.Fatal(err)
	}
	ids, err = st.MissingChunkIDs(ctx)
	if err != nil || len(ids) != 1 || ids[0] != n.ID {
		t.Fatalf("missing with empty note = %v, %v", ids, err)
	}

	// Re-embedding must repair the chunk index through UpdateVector too.
	eng = core.NewEngine(st, testEmbedder{})
	if _, err := eng.Reembed(ctx, false); err != nil {
		t.Fatalf("cheap reembed: %v", err)
	}
	ids, err = st.MissingChunkIDs(ctx)
	if err != nil || len(ids) != 0 {
		t.Fatalf("chunks after cheap reembed = %v, %v", ids, err)
	}
}

type testEmbedder struct{}

func (testEmbedder) Model() string { return "test" }
func (testEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	// Deterministic 4-dimensional vector keyed by simple content markers.
	v := []float32{0.1, 0.1, 0.1, 0.1}
	if len(text) > 0 {
		v[0] = float32(len(text)%7+1) / 7
	}
	return v, nil
}
