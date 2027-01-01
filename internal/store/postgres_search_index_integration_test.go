//go:build integration

package store_test

import (
	"context"
	"testing"

	"github.com/davasorus/engram/internal/core"
)

func TestPostgresSearchIndexesAndKeywordLiterals(t *testing.T) {
	st, done := startPG(t)
	defer done()
	ctx := context.Background()

	fixtures := []core.Note{
		{ID: "percent", Project: "p", Title: "100% coverage", Body: "literal percent", Tags: []string{"ops"}, Frontmatter: map[string]any{"kind": "metric"}, Vector: []float32{1, 0, 0, 0}},
		{ID: "underscore", Project: "p", Title: "under_score", Body: "literal underscore", Vector: []float32{1, 0, 0, 0}},
		{ID: "plain", Project: "p", Title: "ordinary", Body: "literal percent elsewhere", Vector: []float32{1, 0, 0, 0}},
		{ID: "weighted", Project: "p", Title: "deployment", Body: "unrelated body", Vector: []float32{1, 0, 0, 0}},
		{ID: "body-match", Project: "p", Title: "unrelated", Body: "deployment appears only in the body", Vector: []float32{1, 0, 0, 0}},
	}
	for _, n := range fixtures {
		mustUpsert(t, ctx, st, n)
	}

	// % and _ must be literal, not wildcards. Before DB-2, '%' matched every
	// note and '_' matched any single character.
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"%", "percent"},
		{"_", "underscore"},
		{"100%", "percent"},
		{"under_score", "underscore"},
	} {
		got, err := st.KeywordSearch(ctx, "p", tc.query, 10)
		if err != nil {
			t.Fatalf("KeywordSearch(%q): %v", tc.query, err)
		}
		integrationRequireIDs(t, integrationNoteIDs(got), tc.want)
	}

	// Title matches outrank body matches through the weighted generated
	// tsvector, while body-only matches remain discoverable.
	got, err := st.KeywordSearch(ctx, "p", "deployment", 10)
	if err != nil {
		t.Fatalf("weighted keyword search: %v", err)
	}
	integrationRequireIDs(t, integrationNoteIDs(got), "weighted", "body-match")

	// The JSONB containment indexes are present and the existing filter
	// semantics still work.
	filtered, err := st.ListFiltered(ctx, core.ListQuery{Filter: core.NoteFilter{
		Tags:     []string{"ops"},
		Metadata: map[string]any{"kind": "metric"},
	}, Limit: 10})
	if err != nil {
		t.Fatalf("filtered list: %v", err)
	}
	integrationRequireIDs(t, integrationNoteIDs(filtered), "percent")
}

func TestPostgresListAndGetVectorProjection(t *testing.T) {
	st, done := startPG(t)
	defer done()
	ctx := context.Background()
	mustUpsert(t, ctx, st, core.Note{
		ID: "projection", Title: "Projection", Body: "body",
		Vector: []float32{1, 2, 3, 4}, EmbeddingModel: "m", EmbeddingGeneration: 7,
	})

	// List/export paths must not carry the vector back to Go. Only Get needs
	// it, and that path still decodes it correctly.
	list, err := st.ListFiltered(ctx, core.ListQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || len(list[0].Vector) != 0 {
		t.Fatalf("list vector = %v, want omitted", list)
	}
	if list[0].EmbeddingModel != "m" || list[0].EmbeddingGeneration != 7 {
		t.Fatalf("list provenance = %q/%d, want m/7", list[0].EmbeddingModel, list[0].EmbeddingGeneration)
	}

	after, err := st.ListAfter(ctx, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 || len(after[0].Vector) != 0 {
		t.Fatalf("ListAfter vector = %v, want omitted", after)
	}

	keyword, err := st.KeywordSearch(ctx, "", "projection", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(keyword) != 1 || len(keyword[0].Vector) != 0 {
		t.Fatalf("keyword vector = %v, want omitted", keyword)
	}

	for batch, err := range st.ExportSnapshot(ctx, core.ExportRequest{}) {
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range batch.Notes {
			if len(n.Vector) != 0 {
				t.Fatalf("export vector = %v, want omitted", n.Vector)
			}
		}
	}

	got, err := st.Get(ctx, "projection")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Vector) != 4 || got.Vector[3] != 4 {
		t.Fatalf("Get vector = %v, want full vector", got.Vector)
	}
}
