// Package core holds engram's domain model and the interfaces the rest of the
// system depends on. Storage (SQLite today, maybe Postgres later) and
// embeddings (LM Studio today, anything OpenAI-compatible) are both behind
// interfaces so the engine, MCP, REST, and web layers never depend on a
// concrete backend.
package core

import (
	"context"
	"fmt"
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

// TitleSearcher is implemented by stores that can return title-prefix
// matches without reading full note bodies or vectors.
type TitleSearcher interface {
	SearchTitles(ctx context.Context, prefix, project string, limit int) ([]TitleEntry, error)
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

// Pinger is an optional cheap liveness capability. Stores that cannot ping
// still support the ordinary API; health falls back to a real query.
type Pinger interface {
	Ping(ctx context.Context) error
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

	// ListAfter returns up to `limit` notes whose ID is lexicographically
	// greater than `afterID`, ordered by ID asc. It is used for cursor-based
	// pagination in bulk operations (e.g. reembedAll) so that concurrent
	// writes cannot cause records to be skipped or double-processed.
	ListAfter(ctx context.Context, afterID string, limit int) ([]Note, error)

	// Count returns the total number of notes.
	Count(ctx context.Context) (int, error)

	// MissingVectorIDs returns the IDs of notes with no embedding yet (e.g.
	// written while the embedder was down), plus notes whose vector belongs
	// to an older embedding-model generation. Reembed's default, cheap mode
	// backfills these instead of re-embedding every note.
	MissingVectorIDs(ctx context.Context) ([]string, error)

	// SearchSemantic runs vector KNN in the database and returns ranked hits.
	// The backend does the ranking (e.g. pgvector HNSW), so this scales
	// without pulling all vectors into the app. If project is non-empty,
	// results are restricted to that project. Vectors from older embedding
	// generations are excluded once model state has been initialized.
	SearchSemantic(ctx context.Context, project string, query []float32, limit int) ([]SearchHit, error)

	// SearchSemanticFiltered is SearchSemantic with composable structured
	// filters (tags, time ranges, metadata containment, project).
	SearchSemanticFiltered(ctx context.Context, f NoteFilter, query []float32, limit int) ([]SearchHit, error)

	// KeywordSearch does a full-text/substring match over title+body. If
	// project is non-empty, results are restricted to that project.
	KeywordSearch(ctx context.Context, project, q string, limit int) ([]Note, error)

	// KeywordSearchFiltered is KeywordSearch with composable structured
	// filters (tags, time ranges, metadata containment, project).
	KeywordSearchFiltered(ctx context.Context, f NoteFilter, q string, limit int) ([]Note, error)

	// Backlinks returns notes whose Links contain the given id/title.
	// When title is non-empty, it is used as an additional search hint for
	// disambiguation (e.g. when multiple notes share the same slug).
	Backlinks(ctx context.Context, idOrTitle, title string) ([]Backlink, error)

	// Stats returns summary counts over the whole store: notes, projects,
	// links, notes missing a vector, and recent-activity volume.
	Stats(ctx context.Context) (Stats, error)

	// EmbeddingState returns the model identity and generation currently
	// associated with stored vectors. Missing state is reported as zero
	// values rather than an error.
	EmbeddingState(ctx context.Context) (EmbeddingState, error)

	// SetEmbeddingState records the model identity and generation that
	// produced newly written vectors.
	SetEmbeddingState(ctx context.Context, model string, generation int64) error

	// Close releases resources.
	Close() error
}

// RevisionStore is the optional history/tombstone capability. Stores that do
// not retain revision history (for example, small test doubles) omit it; the
// engine reports history as unavailable rather than failing ordinary writes.
type RevisionStore interface {
	// ListRevisions returns a note's content history, newest revision first.
	// limit is bounded by the implementation.
	ListRevisions(ctx context.Context, noteID string, limit int) ([]Revision, error)

	// GetRevision returns one revision. A revision number <= 0 selects the
	// latest revision, including for a deleted note.
	GetRevision(ctx context.Context, noteID string, revision int64) (*Revision, error)

	// ListTombstones returns deleted notes ordered by most recent deletion.
	ListTombstones(ctx context.Context, limit int) ([]Tombstone, error)

	// PurgeRevisions deletes history older than before while preserving the
	// latest revision of every note and revisions referenced by tombstones.
	// It returns the number of revision rows removed.
	PurgeRevisions(ctx context.Context, before time.Time) (int, error)
}

// RevisionPager is an optional extension for paging a long per-note history
// backwards. It is separate from RevisionStore so existing stores remain
// compatible.
type RevisionPager interface {
	ListRevisionsBefore(ctx context.Context, noteID string, before int64, limit int) ([]Revision, error)
	// ListRevisionsAfter returns revisions in ascending order, strictly
	// greater than afterRevision. afterRevision <= 0 starts at the first.
	ListRevisionsAfter(ctx context.Context, noteID string, afterRevision int64, limit int) ([]Revision, error)
}

// RevisionPurgeCounter is an optional extension used by purge dry-runs.
// Implementations must apply the same retention rules as PurgeRevisions.
type RevisionPurgeCounter interface {
	// CountPurgeRevisions returns how many rows PurgeRevisions would remove
	// for the same cutoff, without mutating history.
	CountPurgeRevisions(ctx context.Context, before time.Time) (int, error)
}

// TombstonePager is an optional extension for reading deleted-note state
// beyond the bounded "most recent tombstones" list.
type TombstonePager interface {
	// ListTombstonesAfter returns tombstones ordered by note ID, strictly
	// greater than afterNoteID.
	ListTombstonesAfter(ctx context.Context, afterNoteID string, limit int) ([]Tombstone, error)
	// GetTombstone returns the current tombstone for one note, if any.
	GetTombstone(ctx context.Context, noteID string) (*Tombstone, error)
}

// HistoryImporter is an optional extension for exact portability imports.
// Ordinary writes append history; this operation atomically replaces one
// note's complete revision stream and tombstone state.
type HistoryImporter interface {
	ReplaceHistory(ctx context.Context, noteID string, revisions []Revision, tombstone *Tombstone) error
}

// EmbeddingStateResolver atomically records the configured model and returns
// the generation that writes must use. Implementations should serialize this
// with other resolvers so two processes cannot both advance the generation.
type EmbeddingStateResolver interface {
	ResolveEmbeddingState(ctx context.Context, model string) (EmbeddingState, error)
}

// only derived index columns, and only if the note still holds the content the
// vector was computed from. It reports false when the note was edited or
// deleted in the meantime, so slow embedding calls can never overwrite a
// concurrent edit or bring back a deleted note.
type VectorUpdater interface {
	UpdateVector(ctx context.Context, n Note) (bool, error)
}

// SnapshotExporter is an optional capability for a consistent point-in-time
// export. Implementations must hold one transaction/snapshot for all pages so
// concurrent edits cannot move a note out of the result set.
type SnapshotExporter interface {
	ExportSnapshot(ctx context.Context, q ListQuery) ([]Note, error)
}

// VersionChecker verifies a caller-supplied note version while holding the
// same lock used for writes. Stores that support conditional writes should
// implement it so a no-op response cannot hide a concurrent content change.
type VersionChecker interface {
	CheckVersion(ctx context.Context, id string, version NoteVersion) error
}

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
