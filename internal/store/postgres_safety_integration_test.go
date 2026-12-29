//go:build integration

package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/store"
)

// hookEmbedder runs a callback inside each embedding call, which is where
// slow providers leave a window for concurrent writers.
type hookEmbedder struct {
	mu   sync.Mutex
	hook func() error
}

func (h *hookEmbedder) Model() string { return "test-model" }

func (h *hookEmbedder) Embed(context.Context, string) ([]float32, error) {
	h.mu.Lock()
	hook := h.hook
	h.mu.Unlock()
	if hook != nil {
		if err := hook(); err != nil {
			return nil, err
		}
	}
	return []float32{1, 0.5, 0.2, 0.1}, nil
}

func (h *hookEmbedder) set(f func() error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hook = f
}

func writeBody(t *testing.T, e *core.Engine, id, body string) {
	t.Helper()
	if _, err := e.Write(context.Background(), core.WriteInput{ID: id, Title: id, Body: body}); err != nil {
		t.Fatalf("write %s: %v", id, err)
	}
}

func TestReembedPreservesConcurrentChanges(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			st, done := startPG(t)
			defer done()
			ctx := context.Background()
			slow := &hookEmbedder{}
			eng := core.NewEngine(st, slow)
			user := core.NewEngine(st, &hookEmbedder{})

			slow.set(func() error { return errors.New("provider down") })
			writeBody(t, eng, "edited", "original")
			writeBody(t, eng, "deleted", "original")

			var once sync.Once
			slow.set(func() error {
				once.Do(func() {
					writeBody(t, user, "edited", "user edit")
					if err := user.Delete(ctx, "deleted"); err != nil {
						t.Errorf("delete: %v", err)
					}
				})
				return nil
			})
			if _, err := eng.Reembed(ctx, full); err != nil {
				t.Fatalf("reembed: %v", err)
			}
			n, err := eng.Read(ctx, "edited")
			if err != nil || n == nil || n.Body != "user edit" {
				t.Fatalf("concurrent edit lost: note=%+v err=%v", n, err)
			}
			if n, err := eng.Read(ctx, "deleted"); err != nil || n != nil {
				t.Fatalf("deleted note came back: note=%+v err=%v", n, err)
			}
			if stones, err := eng.Tombstones(ctx, 10); err != nil || len(stones) != 1 {
				t.Fatalf("tombstones=%v err=%v, want 1", stones, err)
			}
		})
	}
}

func TestFullReembedKeepsProgressOnFailure(t *testing.T) {
	st, done := startPG(t)
	defer done()
	ctx := context.Background()
	emb := &hookEmbedder{hook: func() error { return errors.New("provider down") }}
	eng := core.NewEngine(st, emb)
	for i := range 5 {
		writeBody(t, eng, fmt.Sprintf("n%d", i), "x")
	}
	calls := 0
	emb.set(func() error {
		if calls++; calls == 5 {
			return errors.New("one failure")
		}
		return nil
	})
	if n, err := eng.Reembed(ctx, true); err == nil || n != 4 {
		t.Fatalf("Reembed = %d, %v; want 4 and an error", n, err)
	}
	if s, err := eng.Stats(ctx); err != nil || s.NotesMissingVector != 1 {
		t.Fatalf("missing vectors=%d err=%v, want 1", s.NotesMissingVector, err)
	}
}

func TestConcurrentPatchesAllSurvive(t *testing.T) {
	st, done := startPG(t)
	defer done()
	ctx := context.Background()
	eng := core.NewEngine(st, &hookEmbedder{})
	const writers = 8
	var body strings.Builder
	for i := range writers {
		fmt.Fprintf(&body, "slot%d=empty;\n", i)
	}
	writeBody(t, eng, "p", body.String())
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			if _, err := eng.Patch(ctx, "p", fmt.Sprintf("slot%d=empty", i), fmt.Sprintf("slot%d=full", i)); err != nil {
				t.Errorf("patch %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	n, err := eng.Read(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(n.Body, "full"); got != writers {
		t.Fatalf("%d of %d patches survived:\n%s", got, writers, n.Body)
	}
}

func TestFirstEditOfPreHistoryNoteKeepsOriginal(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, `INSERT INTO notes(id,title,body) VALUES('old','old','original')`); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	eng := core.NewEngine(st, &hookEmbedder{})
	writeBody(t, eng, "old", "replacement")
	writeBody(t, eng, "old", "second replacement")
	revs, err := eng.History(ctx, "old", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(revs) != 3 || revs[2].Body != "original" || revs[2].Op != core.RevisionCreate {
		t.Fatalf("history does not start with the original content: %+v", revs)
	}
}

func TestFilteredSemanticSearchFindsDistantMatches(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	// 30,000 notes near the query belong to "big"; 300 far ones to "small".
	// The corpus is larger than the HNSW scan budget, so a vector-index scan
	// for the small project must keep scanning past 30,000 closer non-matches.
	// Vectors are deterministic so the regression is reproducible.
	if _, err := conn.Exec(ctx, `
INSERT INTO notes(id,title,body,project,embedding,embedding_model,embedding_generation)
SELECT 'n'||i, 'n', repeat('text ',200), CASE WHEN i%101=0 THEN 'small' ELSE 'big' END,
  CASE WHEN i%101=0 THEN ARRAY[((i%7)::real)/100,1,((i%13)::real)/100,0]::real[]::vector
       ELSE ARRAY[1,((i%7)::real)/100,((i%13)::real)/100,0.01]::real[]::vector END, 'm', 1
FROM generate_series(1,30300) i`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `UPDATE embedding_meta SET model='m', generation=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `ANALYZE notes`); err != nil {
		t.Fatal(err)
	}
	// Remove the project index so the planner must use the vector index, as
	// it does on its own for larger vaults.
	if _, err := conn.Exec(ctx, `DROP INDEX idx_notes_project`); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for _, tc := range []struct {
		project string
		limit   int
	}{{"small", 10}, {"", 100}} {
		hits, err := st.SearchSemantic(ctx, tc.project, []float32{1, 0, 0, 0}, tc.limit)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != tc.limit {
			t.Errorf("project=%q: got %d hits, want %d", tc.project, len(hits), tc.limit)
		}
	}
}
