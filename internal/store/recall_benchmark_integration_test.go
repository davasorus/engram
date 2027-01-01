//go:build integration

package store_test

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/embed"
	"github.com/davasorus/engram/internal/store"
)

// TestRecallBenchmark compares note-level retrieval with heading-aware chunk
// retrieval against a real embedding provider and a throwaway 1024-dim
// pgvector container. It is intentionally opt-in: CI has no provider and the
// normal tests use deterministic fake embedders.
//
// Run with the same gateway config as the local stack:
//
//	set -a; . ./compose/.env; set +a
//	ENGRAM_RECALL_BENCH=1 go test -tags=integration \
//	  -run TestRecallBenchmark -v ./internal/store
func TestRecallBenchmark(t *testing.T) {
	if os.Getenv("ENGRAM_RECALL_BENCH") != "1" {
		t.Skip("set ENGRAM_RECALL_BENCH=1 and ENGRAM_EMBED_* to run the provider-backed recall benchmark")
	}
	baseURL := os.Getenv("ENGRAM_EMBED_URL")
	model := os.Getenv("ENGRAM_EMBED_MODEL")
	if baseURL == "" || model == "" {
		t.Fatal("ENGRAM_EMBED_URL and ENGRAM_EMBED_MODEL are required")
	}
	dims := 1024
	if raw := os.Getenv("ENGRAM_EMBED_DIMENSIONS"); raw != "" {
		dims, _ = strconv.Atoi(raw)
	}
	if dims <= 0 {
		t.Fatal("ENGRAM_EMBED_DIMENSIONS must be positive")
	}
	apiKey := os.Getenv("ENGRAM_EMBED_API_KEY")
	if apiKey == "" {
		apiKey = os.Getenv("ENGRAM_API_KEY")
	}
	embedder := embed.New(baseURL, model,
		embed.WithAPIKey(apiKey),
		embed.WithDimensions(dims),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	ctr, err := postgres.Run(ctx, "pgvector/pgvector:pg16",
		postgres.WithDatabase("engram"),
		postgres.WithUsername("engram"),
		postgres.WithPassword("engram"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(60*time.Second)),
	)
	if err != nil {
		t.Fatalf("start pgvector: %v", err)
	}
	defer func() { _ = ctr.Terminate(context.Background()) }()
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}
	applySchema(t, ctx, dsn, dims)
	st, err := store.Open(ctx, dsn, dims)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	eng := core.NewEngine(st, embedder)

	fixtures := recallFixtures()
	for i, fixture := range fixtures {
		id := fmt.Sprintf("recall/note-%02d", i)
		if _, err := eng.Write(ctx, core.WriteInput{
			ID: id, Project: "recall", Title: fixture.Title, Body: fixture.Body,
		}); err != nil {
			t.Fatalf("write fixture %q: %v", id, err)
		}
	}

	const k = 5
	var baselineHits, chunkHits int
	for _, fixture := range fixtures {
		query, err := embedder.Embed(ctx, fixture.Query)
		if err != nil {
			t.Fatalf("embed query %q: %v", fixture.Query, err)
		}
		baseline, err := st.SearchSemantic(ctx, "recall", query, k)
		if err != nil {
			t.Fatalf("baseline search: %v", err)
		}
		chunks, err := st.SearchChunks(ctx, core.NoteFilter{Project: "recall"}, query, k)
		if err != nil {
			t.Fatalf("chunk search: %v", err)
		}
		combined := recallMerge(chunks, baseline, k)

		baseOK := recallAtK(baseline, fixture.WantID, k)
		chunkOK := recallAtK(combined, fixture.WantID, k)
		if baseOK {
			baselineHits++
		}
		if chunkOK {
			chunkHits++
		}
		t.Logf("query=%q want=%s baseline=%v chunk+note=%v", fixture.Query, fixture.WantID, baseOK, chunkOK)
	}
	t.Logf("recall@%d baseline=%d/%d (%.1f%%) chunk+note=%d/%d (%.1f%%)",
		k, baselineHits, len(fixtures), 100*recallRatio(baselineHits, len(fixtures)),
		chunkHits, len(fixtures), 100*recallRatio(chunkHits, len(fixtures)))
}

type recallQuery struct {
	Title  string
	Query  string
	WantID string
	Body   string
}

type recallTopic struct {
	slug, title, subject, detail, query string
}

func recallTopics() []recallTopic {
	return []recallTopic{
		{"postgres-locks", "Database operations", "Postgres advisory locks", "transaction-scoped advisory locks use pg_advisory_xact_lock and release automatically at commit", "Which lock releases automatically at commit?"},
		{"vector-index", "Search internals", "HNSW candidate scans", "iterative vector scans keep scanning until enough filtered neighbors are found", "How do filtered vector searches avoid under-filling?"},
		{"chunking", "Retrieval notes", "heading-aware chunking", "heading boundaries preserve sections and the best matching chunk becomes the excerpt", "What determines the excerpt in chunk retrieval?"},
		{"revisions", "History design", "revision retention", "automatic retention purges old snapshots while preserving the latest state", "How does history retention treat the latest snapshot?"},
		{"auth", "Server security", "bearer authentication", "non-loopback listeners require a token unless there is an explicit unauthenticated opt-out", "What does a non-loopback listener require?"},
		{"etag", "Conditional writes", "ETag validation", "weak entity tags combine the microsecond timestamp with the content hash", "What two values make up the note ETag?"},
		{"pagination", "List API", "keyset pagination", "the stable cursor is ordered by updated descending then id descending", "What is the keyset cursor ordering?"},
		{"filters", "Query filters", "JSONB metadata filters", "metadata containment uses the frontmatter JSONB GIN path-ops index", "Which index serves metadata containment?"},
		{"wildcard", "Keyword search", "literal wildcard handling", "percent and underscore characters are escaped before LIKE matching", "How are percent and underscore treated in keyword search?"},
		{"reembed", "Embedding operations", "model generation", "changing the model advances the generation and selects stale vectors for rebuild", "What happens when the embedding model changes?"},
		{"chunks-stale", "Chunk maintenance", "stale chunk detection", "a chunk is stale when its content hash or embedding generation differs from the note", "When is a chunk considered stale?"},
		{"mcp-excerpts", "MCP search", "matching-section excerpts", "search responses use the winning chunk text before falling back to the body", "Which text becomes the MCP excerpt?"},
		{"rest-excerpts", "REST search", "summary shaping", "the search summary keeps the matching chunk excerpt instead of replacing it with the body prefix", "How does REST preserve chunk excerpts?"},
		{"deleted", "Deleted notes", "tombstone recovery", "the tombstone points at the final revision and the restore page renders that snapshot", "What does the deleted-note page render?"},
		{"history", "Revision views", "line diffs", "the revision page compares the selected snapshot to the preceding revision", "What does the revision page compare?"},
		{"datetime", "Web filters", "datetime-local inputs", "browser filter values are interpreted as UTC before being sent as RFC3339", "How are datetime-local filters interpreted?"},
		{"htmx", "Search interaction", "form-level triggers", "one form-level HTMX trigger handles input changes instead of repeating handlers on every field", "How does search avoid repeated HTMX triggers?"},
		{"retention", "Retention scheduling", "purge advisory lock", "a transaction-scoped advisory lock prevents multiple instances purging the same history", "How do instances coordinate history purges?"},
		{"schema", "Migration checks", "schema contract", "startup checks require the search_tsv column and the note_chunks table", "Which new table does the schema check require?"},
		{"dims", "Embedding dimensions", "dimension confirmation", "changing vector width requires the explicit confirmDimsChange migration parameter", "What is required to change embedding dimensions?"},
		{"fallback", "Provider failover", "ordered endpoints", "the client tries the most recently successful endpoint first and falls back on failure", "Which endpoint is tried first after a success?"},
		{"post-filter", "Vector filtering", "iterative scans", "pgvector relaxed-order scans continue after filters reject candidates", "How does pgvector find neighbors after filters reject candidates?"},
		{"links", "Link maintenance", "derived links", "wikilinks are reparsed from the body when a note or its vector is written", "When are wikilinks reparsed?"},
		{"metadata", "Note writes", "frontmatter precedence", "body YAML wins over explicitly supplied frontmatter on conflicting keys", "Which frontmatter wins on conflicts?"},
		{"summary", "Excerpt behavior", "body fallback", "an empty chunk excerpt falls back to a cleaned prefix of the note body", "What happens if there is no chunk excerpt?"},
		{"import", "Bulk import", "history preservation", "imports preserve revision operations instead of relabeling deletes and restores", "How are delete revisions imported?"},
		{"health", "Health checks", "embedding probe", "the health endpoint reports whether the embedding provider is reachable", "What optional health field reports the embedder?"},
		{"cache", "Operational safety", "embedding caches", "the embedding cache is keyed by model, generation, and content hash", "What identifies an embedding cache entry?"},
		{"merge", "Search merge", "best per note", "chunk and note results are deduplicated by note id and a chunk wins ties", "How are chunk and note results merged?"},
		{"titles", "Title search", "prefix matching", "title autocomplete returns lightweight id project and title entries", "What does title autocomplete return?"},
		{"migrations", "Migration operations", "Liquibase execution", "the migration image runs before engram and applies the changelog at startup", "Which component applies the database changelog?"},
		{"revisions-restore", "Restore behavior", "revision restore", "restoring a snapshot writes a new revision and re-embeds the restored content", "What happens when a revision is restored?"},
		{"filters-wildcard", "Filtered search", "literal wildcard matching", "keyword filters escape backslash, percent, and underscore before building LIKE patterns", "Which characters are escaped in keyword filters?"},
	}
}

func recallFixtures() []recallQuery {
	// All sections stay in the same broad topic area, while the answer is a
	// single short section among many longer ones. The note-level vector is
	// therefore dominated by non-answer text; chunk retrieval has a chance to
	// surface the precise section.
	topics := recallTopics()
	out := make([]recallQuery, 0, len(topics))
	for i, topic := range topics {
		var b strings.Builder
		fmt.Fprintf(&b, "# %s\n\n", topic.title)
		for j := 0; j < 12; j++ {
			if j == i%12 {
				fmt.Fprintf(&b, "## Detailed finding\n\n%s: %s.\n\n", topic.subject, topic.detail)
				continue
			}
			fmt.Fprintf(&b, "## %s operations %d\n\n", topic.subject, j+1)
			for k := 0; k < 5; k++ {
				fmt.Fprintf(&b, "%s runbook note %d.%d: routine %s handling, review, and operational follow-up. ", topic.subject, j+1, k+1, topic.title)
			}
			b.WriteString("\n\n")
		}
		out = append(out, recallQuery{
			Title:  topic.title,
			Query:  topic.query,
			WantID: fmt.Sprintf("recall/note-%02d", i),
			Body:   b.String(),
		})
	}
	return out
}

func recallAtK(hits []core.SearchHit, wantID string, k int) bool {
	for i, hit := range hits {
		if i >= k {
			break
		}
		if hit.Note.ID == wantID {
			return true
		}
	}
	return false
}

func recallRatio(got, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(got) / float64(total)
}

// recallMerge mirrors Engine.semanticSearch's merge without exporting the
// internal helper: note-level hits first, then chunk hits replace on ties.
func recallMerge(chunkHits, noteHits []core.SearchHit, limit int) []core.SearchHit {
	byID := make(map[string]core.SearchHit, len(chunkHits)+len(noteHits))
	for _, h := range noteHits {
		byID[h.Note.ID] = h
	}
	for _, h := range chunkHits {
		if existing, ok := byID[h.Note.ID]; !ok || h.Score >= existing.Score {
			byID[h.Note.ID] = h
		}
	}
	out := make([]core.SearchHit, 0, len(byID))
	for _, h := range byID {
		out = append(out, h)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Keep the benchmark's query set large enough to catch retrieval regressions
// rather than accidentally editing it into a toy sample.
func TestRecallFixtureCount(t *testing.T) {
	fixtures := recallFixtures()
	if len(fixtures) < 30 {
		t.Fatalf("recall fixture count = %d, want at least 30", len(fixtures))
	}
	seen := map[string]bool{}
	for i, f := range fixtures {
		if strings.TrimSpace(f.Query) == "" || strings.TrimSpace(f.WantID) == "" || strings.TrimSpace(f.Body) == "" {
			t.Fatalf("fixture %d is incomplete", i)
		}
		if seen[f.WantID] {
			t.Fatalf("duplicate fixture id %q", f.WantID)
		}
		seen[f.WantID] = true
	}
}
