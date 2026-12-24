// Package core holds engram's domain model and the interfaces the rest of the
// system depends on. Storage (SQLite today, maybe Postgres later) and
// embeddings (LM Studio today, anything OpenAI-compatible) are both behind
// interfaces so the engine, MCP, REST, and web layers never depend on a
// concrete backend.
package core

import (
	"context"
	"time"
)

// Note is a single memory record. The markdown body is the source of truth;
// everything else (links, vector, hash) is derived from it on write.
type Note struct {
	ID          string         `json:"id"`
	Project     string         `json:"project,omitempty"` // scope: which project this memory belongs to
	Title       string         `json:"title"`
	Body        string         `json:"body"` // markdown text
	Frontmatter map[string]any `json:"frontmatter,omitempty"`
	Links       []string       `json:"links,omitempty"` // outgoing [[wikilinks]]
	Tags        []string       `json:"tags,omitempty"`
	ContentHash string         `json:"content_hash,omitempty"`
	Created     time.Time      `json:"created"`
	Updated     time.Time      `json:"updated"`
	// Warnings reports non-fatal metadata problems from the most recent
	// write (for example, invalid body YAML). It is response-only and is
	// not persisted; a subsequent read will not include it.
	Warnings []string `json:"warnings,omitempty"`
	// Vector is not serialized to JSON by default; it is an internal index.
	Vector []float32 `json:"-"`
}

// SearchHit is a note plus its relevance to a query.
type SearchHit struct {
	Note  Note    `json:"note"`
	Score float64 `json:"score"` // cosine similarity (semantic/suggestion), 1.0 (keyword), or an RRF rank-fusion score (hybrid)
	Kind  string  `json:"kind"`  // "semantic" | "keyword" | "hybrid" | "suggestion"
}

// Backlink is a note that links TO the note being inspected.
type Backlink struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// Stats summarizes the memory store's current size and health. It backs the
// REST /api/stats endpoint, the mem_stats MCP tool, the `engram stats` CLI
// command, and the web UI's stats panel — all four read the same numbers.
type Stats struct {
	TotalNotes         int            `json:"total_notes"`
	TotalProjects      int            `json:"total_projects"`
	NotesByProject     map[string]int `json:"notes_by_project,omitempty"`
	TotalLinks         int            `json:"total_links"`
	NotesMissingVector int            `json:"notes_missing_vector"`
	UpdatedLast7Days   int            `json:"updated_last_7_days"`
}

// Health summarizes store reachability and vector backlog. The optional
// probe reports whether embeddings are currently available.
type Health struct {
	Notes         int    `json:"notes"`
	MissingVector int    `json:"missing_vectors"`
	Embedder      string `json:"embedder,omitempty"` // "ok", "down", or omitted without probe
}

// Store is the persistence contract. The SQLite implementation lives in
// internal/store; a Postgres one could be added without changing callers.
//
// Implementations must be safe for concurrent reads. engram is single-writer
// by design (the service owns its state), so writes need not be internally
// serialized beyond what the backend already guarantees.
type Store interface {
	// Upsert creates or replaces a note (by ID). The caller supplies a fully
	// populated Note including Vector, Links, ContentHash. An empty Vector
	// must be persisted as NULL, not treated as "leave the old vector alone".
	Upsert(ctx context.Context, n Note) error

	// UpsertTx is like Upsert but uses an existing transaction so callers
	// can batch multiple upserts (e.g. reembedAll) into a single DB commit.
	UpsertTx(ctx context.Context, tx Tx, n Note) error

	// BeginTx starts a new transaction that can be passed to UpsertTx.
	// Returns nil for stores that do not support transactions (e.g. memStore).
	BeginTx(ctx context.Context) (Tx, error)

	// Get returns a note by ID, or (nil, nil) if not found.
	Get(ctx context.Context, id string) (*Note, error)

	// Delete removes a note by ID. Missing is not an error.
	Delete(ctx context.Context, id string) error

	// List returns notes ordered by Updated desc, paginated. If project is
	// non-empty, only notes in that project are returned.
	List(ctx context.Context, project string, limit, offset int) ([]Note, error)

	// ListAfter returns up to `limit` notes whose ID is lexicographically
	// greater than `afterID`, ordered by ID asc. It is used for cursor-based
	// pagination in bulk operations (e.g. reembedAll) so that concurrent
	// writes cannot cause records to be skipped or double-processed.
	ListAfter(ctx context.Context, afterID string, limit int) ([]Note, error)

	// Count returns the total number of notes.
	Count(ctx context.Context) (int, error)

	// MissingVectorIDs returns the IDs of notes with no embedding yet (e.g.
	// written while the embedder was down). Reembed's default, cheap mode
	// backfills only these instead of re-embedding every note.
	MissingVectorIDs(ctx context.Context) ([]string, error)

	// SearchSemantic runs vector KNN in the database and returns ranked hits.
	// The backend does the ranking (e.g. pgvector HNSW), so this scales
	// without pulling all vectors into the app. If project is non-empty,
	// results are restricted to that project.
	SearchSemantic(ctx context.Context, project string, query []float32, limit int) ([]SearchHit, error)

	// KeywordSearch does a full-text/substring match over title+body. If
	// project is non-empty, results are restricted to that project.
	KeywordSearch(ctx context.Context, project, q string, limit int) ([]Note, error)

	// Backlinks returns notes whose Links contain the given id/title.
	// When title is non-empty, it is used as an additional search hint for
	// disambiguation (e.g. when multiple notes share the same slug).
	Backlinks(ctx context.Context, idOrTitle, title string) ([]Backlink, error)

	// Stats returns summary counts over the whole store: notes, projects,
	// links, notes missing a vector, and recent-activity volume.
	Stats(ctx context.Context) (Stats, error)

	// Close releases resources.
	Close() error
}

// Tx abstracts a database transaction so the store can be used with both
// pgx transactions and the in-memory test store (which returns nil).
type Tx interface {
	Exec(ctx context.Context, sql string, args ...any) error
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

// Embedder turns text into a vector. The default implementation calls an
// OpenAI-compatible /v1/embeddings endpoint (LM Studio).
type Embedder interface {
	// Embed returns the embedding for a single piece of text.
	Embed(ctx context.Context, text string) ([]float32, error)
	// Model reports the model id, recorded so a model change can trigger
	// re-embedding.
	Model() string
}

// Summarizer turns text into a short natural-language completion. It backs
// optional, LLM-driven features such as note summarization. Unlike Embedder,
// a Summarizer is optional: engram has no built-in requirement for a chat/
// completion endpoint, so a deployment can leave this unset.
type Summarizer interface {
	// Complete returns the model's reply to a single prompt.
	Complete(ctx context.Context, prompt string) (string, error)
	// Configured reports whether a completion endpoint is actually set up.
	// A Summarizer with Configured() == false behaves as "not available":
	// callers should report that clearly rather than attempt the call.
	Configured() bool
}
