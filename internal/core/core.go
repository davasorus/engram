// Package core holds engram's domain model and the interfaces the rest of the
// system depends on. Storage (Postgres + pgvector) and embeddings (an
// OpenAI-compatible provider) are behind interfaces so the engine, MCP, REST,
// and web layers never depend on a concrete backend.
package core

import (
	"context"
	"fmt"
	"iter"
	"strconv"
	"strings"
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
	// ETag is response-only validator metadata. It changes whenever the
	// persisted content changes and may be supplied back via If-Match.
	ETag string `json:"etag,omitempty"`
	// Excerpt is response-only summary text used when a caller requests
	// summaries instead of full bodies. It is never persisted.
	Excerpt string `json:"excerpt,omitempty"`
	// Chunks is the derived heading-aware embedding index for this note.
	// It is internal and never serialized to API responses.
	Chunks []NoteChunk `json:"-"`
	// ChunksSet tells a ChunkStore that Chunks is authoritative for this
	// write, including when it is empty. When false, a content-unchanged
	// write may preserve the existing chunk index.
	ChunksSet bool `json:"-"`
	// Vector is not serialized to JSON by default; it is an internal index.
	Vector []float32 `json:"-"`
	// EmbeddingModel and EmbeddingGeneration identify the vector generation
	// that produced Vector. They are internal index metadata, not note
	// content, so they are omitted from normal JSON responses.
	EmbeddingModel      string `json:"-"`
	EmbeddingGeneration int64  `json:"-"`
	// RevisionOp and SkipRevision are internal write-path controls used by
	// the engine and store. They never appear in API responses.
	RevisionOp   string `json:"-"`
	SkipRevision bool   `json:"-"`
	// Expect, when set, makes the write conditional: the store must compare
	// it with the persisted row under the per-note lock and return
	// ErrConflict if the note changed or disappeared since it was read.
	Expect *NoteVersion `json:"-"`
	// ExpectedEmbeddingModel is the model this process believes owns the
	// vector generation. The store verifies it inside the write transaction
	// so a second process configured with a different model cannot silently
	// replace another process's vectors.
	ExpectedEmbeddingModel string `json:"-"`
}

// NoteVersion identifies the persisted state a read-modify-write started from.
type NoteVersion struct {
	Updated     time.Time
	ContentHash string
}

func (n *Note) ETagValue() string {
	if n == nil {
		return ""
	}
	return fmt.Sprintf(`W/"%d-%s"`, n.Updated.UTC().Truncate(time.Microsecond).UnixNano(), n.ContentHash)
}

// ParseETag decodes an entity tag produced by Note.ETag. Weak and strong
// forms are accepted because proxies may strip or add the W/ prefix.
func ParseETag(raw string) (*NoteVersion, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "W/")
	s = strings.Trim(s, `"`)
	stamp, hash, ok := strings.Cut(s, "-")
	if !ok || stamp == "" || hash == "" {
		return nil, fmt.Errorf("invalid note ETag")
	}
	nanos, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid note ETag")
	}
	return &NoteVersion{
		Updated:     time.Unix(0, nanos).UTC().Truncate(time.Microsecond),
		ContentHash: hash,
	}, nil
}

// RevisionDelete and RevisionRestore are special operations in a portable
// history stream. Imports preserve them rather than relabeling them.
const (
	RevisionCreate  = "create"
	RevisionUpdate  = "update"
	RevisionPatch   = "patch"
	RevisionDelete  = "delete"
	RevisionRestore = "restore"
)

// Revision is one immutable content snapshot of a note. Revisions outlive
// the note itself so deletes are recoverable. Embeddings are deliberately
// excluded; restoring or importing regenerates them.
type Revision struct {
	ID          int64          `json:"-"`
	NoteID      string         `json:"note_id"`
	Revision    int64          `json:"revision"`
	Op          string         `json:"op"`
	Project     string         `json:"project,omitempty"`
	Title       string         `json:"title"`
	Body        string         `json:"body"`
	Frontmatter map[string]any `json:"frontmatter,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	Links       []string       `json:"links,omitempty"`
	ContentHash string         `json:"content_hash,omitempty"`
	Created     time.Time      `json:"created"`
	Updated     time.Time      `json:"updated"`
	RecordedAt  time.Time      `json:"recorded_at"`
}

// Tombstone records the current deleted state of a note. The final content
// remains in note_revisions and is addressed by Revision.
type Tombstone struct {
	NoteID    string    `json:"note_id"`
	Project   string    `json:"project,omitempty"`
	Title     string    `json:"title"`
	Revision  int64     `json:"revision"`
	DeletedAt time.Time `json:"deleted_at"`
}

// NoteFilter is the shared structured-filter contract for list, semantic,
// keyword, and hybrid retrieval. Zero values are inactive. Tags require all
// listed tags to be present; Metadata requires JSONB containment.
type NoteFilter struct {
	Project       string         `json:"project,omitempty"`
	Tags          []string       `json:"tags,omitempty"`
	CreatedAfter  *time.Time     `json:"created_after,omitempty"`
	CreatedBefore *time.Time     `json:"created_before,omitempty"`
	UpdatedAfter  *time.Time     `json:"updated_after,omitempty"`
	UpdatedBefore *time.Time     `json:"updated_before,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

// NoteCursor is the stable keyset position for note listing. Ordering is
// (updated DESC, id DESC), so the cursor stores both values to avoid skips
// and duplicates when many notes share a timestamp.
type NoteCursor struct {
	Updated time.Time `json:"u"`
	ID      string    `json:"id"`
}

// ListQuery combines structured filters with either legacy offset paging or
// keyset cursor paging. A non-nil After selects cursor mode and takes
// precedence over Offset.
type ListQuery struct {
	Filter NoteFilter
	Limit  int
	Offset int
	After  *NoteCursor
}

// NotePage is a cursor-aware list result. NextCursor is empty when there is
// no subsequent page.
type NotePage struct {
	Notes      []Note `json:"notes"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// ExportRequest describes one consistent export. Limit caps live-note
// iteration only; history and tombstone records for the selected notes are
// complete. IDs is an optional exact-note selection used by single-note
// exports. IncludeHistory requests revision and tombstone rows from the
// same snapshot.
type ExportRequest struct {
	Filter         NoteFilter
	IDs            []string
	Limit          int
	IncludeHistory bool
}

// ExportBatch is one chunk of a consistent export. Revisions belong to the
// Notes and Tombstones in the same batch (or, for tombstone-only batches,
// to the Tombstones). A store must not split one note's revision stream
// across batches.
type ExportBatch struct {
	Notes      []Note
	Revisions  []Revision
	Tombstones []Tombstone
}

// EmbeddingState identifies the vector generation currently used for new
// writes and semantic retrieval. Generation changes when the configured
// embedding model changes, including same-dimension swaps.
type EmbeddingState struct {
	Model      string `json:"embedding_model"`
	Generation int64  `json:"embedding_generation"`
}

// SearchHit is a note plus its relevance to a query.
type SearchHit struct {
	Note  Note    `json:"note"`
	Score float64 `json:"score"` // cosine similarity (semantic/suggestion), 1.0 (keyword), or an RRF rank-fusion score (hybrid)
	Kind  string  `json:"kind"`  // "semantic" | "keyword" | "hybrid" | "suggestion"
}

// TitleEntry is a lightweight note reference for type-ahead/autocomplete
// surfaces. It deliberately excludes bodies and vectors.
type TitleEntry struct {
	ID      string `json:"id"`
	Project string `json:"project,omitempty"`
	Title   string `json:"title"`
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

// ChunkStore is the optional heading-aware semantic-index capability. A
// Store that implements it keeps derived note_chunks rows alongside notes.
// The engine uses it when available and otherwise falls back to the note
// vector, so basic Store implementations (and old deployments) remain
// valid. Production stores should implement it.
type ChunkStore interface {
	// SearchChunks returns the best chunk per note for a query vector.
	SearchChunks(ctx context.Context, f NoteFilter, query []float32, limit int) ([]SearchHit, error)
	// MissingChunkIDs returns notes whose chunk index is absent or stale.
	MissingChunkIDs(ctx context.Context) ([]string, error)
}

// Store is the complete persistence contract. The Postgres implementation
// lives in internal/store; the in-memory implementation used by tests lives
// in internal/storetest. All capabilities are part of one interface so
// callers never discover them through type assertions.
//
// Implementations must be safe for concurrent reads and writes.
type Store interface {
	// Upsert creates or replaces a note (by ID). The caller supplies a fully
	// populated Note including Vector, Links, ContentHash. An empty Vector
	// must be persisted as NULL, not treated as "leave the old vector alone".
	Upsert(ctx context.Context, n Note) error

	// Get returns a note by ID, or (nil, nil) if not found.
	Get(ctx context.Context, id string) (*Note, error)

	// Delete removes a note by ID. A missing note returns an error matching
	// ErrNotFound so adapters can report 404 instead of a false success.
	Delete(ctx context.Context, id string) error

	// List returns notes ordered by Updated desc, paginated. If project is
	// non-empty, only notes in that project are returned.
	List(ctx context.Context, project string, limit, offset int) ([]Note, error)

	// ListFiltered returns notes matching q.Filter ordered by Updated desc,
	// ID desc. A non-nil q.After uses keyset pagination; otherwise q.Offset is
	// used. Implementations should honor Limit for both modes.
	ListFiltered(ctx context.Context, q ListQuery) ([]Note, error)

	// ListAfter returns up to limit notes whose ID is lexicographically
	// greater than afterID, ordered by ID asc. It is used for cursor-based
	// pagination in bulk operations so that concurrent writes cannot cause
	// records to be skipped or double-processed.
	ListAfter(ctx context.Context, afterID string, limit int) ([]Note, error)

	// Count returns the total number of notes.
	Count(ctx context.Context) (int, error)

	// MissingVectorIDs returns the IDs of notes with no embedding yet (e.g.
	// written while the embedder was down), plus notes whose vector belongs
	// to an older embedding-model generation.
	MissingVectorIDs(ctx context.Context) ([]string, error)

	// SearchSemantic runs vector KNN in the database and returns ranked hits.
	// Vectors from older embedding generations are excluded once model state
	// has been initialized.
	SearchSemantic(ctx context.Context, project string, query []float32, limit int) ([]SearchHit, error)

	// SearchSemanticFiltered is SearchSemantic with composable structured
	// filters (tags, time ranges, metadata containment, project).
	SearchSemanticFiltered(ctx context.Context, f NoteFilter, query []float32, limit int) ([]SearchHit, error)

	// KeywordSearch does a full-text/substring match over title+body.
	KeywordSearch(ctx context.Context, project, q string, limit int) ([]Note, error)

	// KeywordSearchFiltered is KeywordSearch with composable structured
	// filters (tags, time ranges, metadata containment, project).
	KeywordSearchFiltered(ctx context.Context, f NoteFilter, q string, limit int) ([]Note, error)

	// Backlinks returns notes whose Links contain the given id/title.
	Backlinks(ctx context.Context, idOrTitle, title string) ([]Backlink, error)

	// Stats returns summary counts over the whole store.
	Stats(ctx context.Context) (Stats, error)

	// EmbeddingState returns the model identity and generation currently
	// associated with stored vectors. Missing state is zero values.
	EmbeddingState(ctx context.Context) (EmbeddingState, error)

	// SetEmbeddingState records the model identity and generation that
	// produced newly written vectors.
	SetEmbeddingState(ctx context.Context, model string, generation int64) error

	// Close releases resources.
	Close() error

	// SearchTitles returns lightweight title-prefix matches.
	SearchTitles(ctx context.Context, prefix, project string, limit int) ([]TitleEntry, error)

	// Ping is a cheap liveness probe.
	Ping(ctx context.Context) error

	// ListRevisions returns a note's content history, newest revision first.
	ListRevisions(ctx context.Context, noteID string, limit int) ([]Revision, error)
	// GetRevision returns one revision. A revision number <= 0 selects the
	// latest revision, including for a deleted note.
	GetRevision(ctx context.Context, noteID string, revision int64) (*Revision, error)
	// ListRevisionsBefore returns revisions strictly below before, newest
	// first; before <= 0 starts at the latest revision.
	ListRevisionsBefore(ctx context.Context, noteID string, before int64, limit int) ([]Revision, error)
	// ListRevisionsAfter returns revisions in ascending order, strictly
	// greater than afterRevision. afterRevision <= 0 starts at the first.
	ListRevisionsAfter(ctx context.Context, noteID string, afterRevision int64, limit int) ([]Revision, error)
	// ListTombstones returns deleted notes ordered by most recent deletion.
	ListTombstones(ctx context.Context, limit int) ([]Tombstone, error)
	// ListTombstonesAfter returns tombstones ordered by note ID, strictly
	// greater than afterNoteID.
	ListTombstonesAfter(ctx context.Context, afterNoteID string, limit int) ([]Tombstone, error)
	// GetTombstone returns the current tombstone for one note, if any.
	GetTombstone(ctx context.Context, noteID string) (*Tombstone, error)
	// PurgeRevisions deletes history older than before while preserving the
	// latest revision of every note and revisions referenced by tombstones.
	PurgeRevisions(ctx context.Context, before time.Time) (int, error)
	// CountPurgeRevisions returns how many rows PurgeRevisions would remove
	// for the same cutoff, without mutating history.
	CountPurgeRevisions(ctx context.Context, before time.Time) (int, error)
	// ReplaceHistory atomically replaces one note's complete revision stream
	// and tombstone state. It is the exact portability import operation.
	ReplaceHistory(ctx context.Context, noteID string, revisions []Revision, tombstone *Tombstone) error

	// ResolveEmbeddingState atomically records the configured model and
	// returns the generation writes must use.
	ResolveEmbeddingState(ctx context.Context, model string) (EmbeddingState, error)

	// UpdateVector updates derived vector state only when the note content
	// still matches; it never recreates a deleted note.
	UpdateVector(ctx context.Context, n Note) (bool, error)

	// ExportSnapshot reads a consistent point-in-time export. The returned
	// sequence keeps one read-only transaction open for the whole iteration.
	ExportSnapshot(ctx context.Context, req ExportRequest) iter.Seq2[ExportBatch, error]

	// CheckVersion verifies a note version under the write lock.
	CheckVersion(ctx context.Context, id string, version NoteVersion) error
}

// SnapshotExporter provides a consistent point-in-time export. The
// returned sequence holds one transaction/snapshot for all pages.
type SnapshotExporter interface {
	ExportSnapshot(ctx context.Context, req ExportRequest) iter.Seq2[ExportBatch, error]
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
