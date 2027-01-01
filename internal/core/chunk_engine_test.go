package core_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/davasorus/engram/internal/core"
)

type recordingEmbedder struct {
	texts []string
	vec   []float32
	fail  bool
}

func (e *recordingEmbedder) Model() string { return "recording" }
func (e *recordingEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	e.texts = append(e.texts, text)
	if e.fail {
		return nil, fmt.Errorf("embed failed")
	}
	return append([]float32(nil), e.vec...), nil
}

type chunkStore struct {
	memStore
	chunks map[string][]core.NoteChunk
	hits   []core.SearchHit
}

func newChunkStore() *chunkStore {
	return &chunkStore{memStore: *newMem(), chunks: map[string][]core.NoteChunk{}}
}

func (s *chunkStore) SearchChunks(_ context.Context, f core.NoteFilter, _ []float32, limit int) ([]core.SearchHit, error) {
	var out []core.SearchHit
	for _, h := range s.hits {
		if f.Project != "" && h.Note.Project != f.Project {
			continue
		}
		out = append(out, h)
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (s *chunkStore) MissingChunkIDs(context.Context) ([]string, error) { return nil, nil }

func TestWriteGeneratesHeadingAwareChunks(t *testing.T) {
	ctx := context.Background()
	m := newChunkStore()
	rec := &recordingEmbedder{vec: []float32{1, 0}}
	e := core.NewEngine(m, rec)

	n, err := e.Write(ctx, core.WriteInput{
		Title: "Deploy Guide",
		Body:  "intro\n# First\nfirst body\n# Second\nsecond body",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Chunks) != 3 {
		t.Fatalf("chunks = %d, want 3: %+v", len(n.Chunks), n.Chunks)
	}
	if !n.ChunksSet {
		t.Fatal("chunks must be marked authoritative")
	}
	for i, c := range n.Chunks {
		if c.Ordinal != i {
			t.Fatalf("chunk ordinal = %d, want %d", c.Ordinal, i)
		}
		if len(c.Vector) == 0 {
			t.Fatalf("chunk %d has no vector: %+v", i, c)
		}
		if c.Generation != n.EmbeddingGeneration {
			t.Fatalf("chunk generation = %d, note = %d", c.Generation, n.EmbeddingGeneration)
		}
	}
	var sawHeading bool
	for _, text := range rec.texts {
		if strings.Contains(text, "First") {
			sawHeading = true
		}
	}
	if !sawHeading {
		t.Fatalf("embedding calls did not include chunk heading: %q", rec.texts)
	}
}

func TestWriteChunksDiscardedWhenChunkEmbeddingFails(t *testing.T) {
	ctx := context.Background()
	m := newChunkStore()
	rec := &recordingEmbedder{vec: []float32{1}, fail: false}
	e := core.NewEngine(m, rec)
	n, err := e.Write(ctx, core.WriteInput{Title: "T", Body: "# A\na\n# B\nb"})
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Chunks) < 2 {
		t.Fatalf("need multi-chunk fixture, got %+v", n.Chunks)
	}

	failing := &selectiveEmbedder{model: "recording", failOn: "B"}
	e2 := core.NewEngine(m, failing)
	n2, err := e2.Write(ctx, core.WriteInput{ID: n.ID, Title: "T", Body: "# A\na changed\n# B\nb"})
	if err != nil {
		t.Fatal(err)
	}
	if len(n2.Chunks) != 0 {
		t.Fatalf("partial chunk index persisted: %+v", n2.Chunks)
	}
	if !n2.ChunksSet {
		t.Fatal("failed chunk rebuild must clear the old index, not preserve it")
	}
}

type selectiveEmbedder struct {
	model  string
	failOn string
}

func (e *selectiveEmbedder) Model() string { return e.model }
func (e *selectiveEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	if strings.Contains(text, e.failOn) {
		return nil, fmt.Errorf("embed failed")
	}
	return []float32{1, 0}, nil
}

func TestSemanticSearchUsesChunkExcerpt(t *testing.T) {
	ctx := context.Background()
	m := newChunkStore()
	m.notes["n"] = core.Note{ID: "n", Title: "Long note", Body: "full body"}
	m.hits = []core.SearchHit{{
		Note:  core.Note{ID: "n", Title: "Long note", Body: "full body", Excerpt: "matching section text"},
		Score: 0.9,
		Kind:  "semantic",
	}}
	e := core.NewEngine(m, &mutableEmbedder{model: "m", vec: []float32{1}})
	hits, err := e.Search(ctx, "", "anything", 5, "semantic")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Note.Excerpt != "matching section text" {
		t.Fatalf("hits = %+v", hits)
	}
}

func TestMergeKeepsChunkExcerptWhenNoteScoreHigher(t *testing.T) {
	ctx := context.Background()
	m := newChunkStore()
	m.notes["n"] = core.Note{ID: "n", Title: "Long note", Body: "full body", Vector: []float32{1}}
	m.hits = []core.SearchHit{{
		Note:  core.Note{ID: "n", Title: "Long note", Body: "full body", Excerpt: "matching section text"},
		Score: 0.5,
		Kind:  "semantic",
	}}
	e := core.NewEngine(m, &mutableEmbedder{model: "m", vec: []float32{1}})
	hits, err := e.Search(ctx, "", "anything", 5, "semantic")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Note.Excerpt != "matching section text" {
		t.Fatalf("hits = %+v", hits)
	}
	if hits[0].Score != 1 {
		t.Fatalf("score = %v, want whole-note score 1", hits[0].Score)
	}
}
func TestSearchFallsBackWhenChunksEmpty(t *testing.T) {
	ctx := context.Background()
	m := newChunkStore()
	m.notes["n"] = core.Note{ID: "n", Title: "N", Body: "body", Vector: []float32{1}}
	e := core.NewEngine(m, &mutableEmbedder{model: "m", vec: []float32{1}})
	hits, err := e.Search(ctx, "", "body", 5, "semantic")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Note.ID != "n" {
		t.Fatalf("fallback hits = %+v", hits)
	}
}

func TestReembedEmptyBodyHasNoMissingChunk(t *testing.T) {
	ctx := context.Background()
	m := newChunkStore()
	e := core.NewEngine(m, &recordingEmbedder{vec: []float32{1}})
	m.notes["empty"] = core.Note{ID: "empty", Title: "Empty", Body: "   "}
	if _, err := e.Reembed(ctx, true); err != nil {
		t.Fatal(err)
	}
	if len(m.notes["empty"].Chunks) != 0 {
		t.Fatalf("empty body produced chunks: %+v", m.notes["empty"].Chunks)
	}
}
func TestReembedGeneratesChunks(t *testing.T) {
	ctx := context.Background()
	m := newChunkStore()
	e := core.NewEngine(m, &recordingEmbedder{vec: []float32{1}})
	m.notes["n"] = core.Note{ID: "n", Title: "N", Body: "# One\nbody one"}
	n, err := e.Reembed(ctx, true)
	if err != nil || n != 1 {
		t.Fatalf("Reembed = %d, %v", n, err)
	}
	if len(m.notes["n"].Chunks) == 0 {
		t.Fatal("reembed did not rebuild chunks")
	}
}
