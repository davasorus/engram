package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/davasorus/engram/internal/markdown"
)

// Engine is the single source of business logic. MCP, REST, and the web UI are
// all thin adapters over this — so the three interfaces can never drift apart.
type Engine struct {
	store      Store
	embedder   Embedder
	summarizer Summarizer // optional; nil when no completion endpoint is configured

	// embedding state is resolved once per process and cached. Writes and
	// re-embeds tag their vectors with this model/generation so a model swap
	// cannot silently mix incompatible vectors.
	embedMu    sync.Mutex
	embedModel string
	embedGen   int64
	embedReady bool
}

func NewEngine(s Store, e Embedder) *Engine {
	return &Engine{store: s, embedder: e}
}

// Store exposes the persistence backend for optional capability checks by
// adapters such as exact history import. Callers should prefer Engine
// methods; this exists for narrow optional interfaces.
func (e *Engine) Store() Store { return e.store }

// Reindex rebuilds one note's derived vector without appending a content
// revision. It is used by exact history imports after the live row has been
// restored. Embedding failure is non-fatal and leaves the note searchable by
// keyword with a missing vector, matching normal degraded writes.
func (e *Engine) Reindex(ctx context.Context, id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	n, err := e.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if n == nil {
		return nil
	}
	model, gen, err := e.embeddingState(ctx)
	if err != nil {
		return fmt.Errorf("resolve embedding state: %w", err)
	}
	v, err := e.embedder.Embed(ctx, embedText(n.Title, n.Body))
	if err != nil {
		log.Printf("core: reindex %q: %v; leaving without vector", id, err)
		n.Vector = nil
		n.EmbeddingModel = ""
		n.EmbeddingGeneration = 0
	} else {
		n.Vector = v
		n.EmbeddingModel = model
		n.EmbeddingGeneration = gen
	}
	n.Links = parseLinks(n.Body, n.Project)
	n.ContentHash = hashBody(n.Body)
	n.SkipRevision = true
	n.ExpectedEmbeddingModel = model
	if vu, ok := e.store.(VectorUpdater); ok {
		_, err := vu.UpdateVector(ctx, *n)
		return err
	}
	return e.store.Upsert(ctx, *n)
}

// WithSummarizer attaches an optional Summarizer (a completion client) to
// the engine, enabling Summarize. It returns the same *Engine for chaining
// at construction time, e.g. core.NewEngine(st, emb).WithSummarizer(comp).
func (e *Engine) WithSummarizer(sm Summarizer) *Engine {
	e.summarizer = sm
	return e
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

// WriteInput is what callers supply to create/update a note. The engine derives
// links, hash, and vector.
type WriteInput struct {
	ID          string         // optional; derived from title if empty
	Project     string         // optional scope; prefixes the derived ID
	Title       string         // required
	Body        string         // markdown
	Frontmatter map[string]any // optional
	Tags        []string       // optional
	// RevisionOp overrides the default create/update revision label. It is
	// used by Patch and Restore so history shows the operation that occurred.
	RevisionOp string
	// PreserveTags and PreserveFrontmatter keep the stored value for an
	// omitted field on an existing note. Adapters set them when the caller
	// left the field out; an explicit empty value still clears it.
	PreserveTags        bool
	PreserveFrontmatter bool
	// Created and Updated preserve source timestamps during portability
	// imports. Ordinary writes leave them zero and use server time.
	Created time.Time
	Updated time.Time

	// Expect makes the whole write conditional for callers that read a note
	// first (the web editor, mem_write). It is distinct from the private
	// optimistic lock used by Patch.
	Expect *NoteVersion
	// ExpectedEmbeddingModel is checked by the store inside the write
	// transaction so two processes configured with different models cannot
	// silently overwrite each other's vector generations.
	ExpectedEmbeddingModel string
	// expect makes the write conditional on the note being unchanged since
	// it was read. Only read-modify-write engine operations set it.
	expect *NoteVersion
}

// Write creates or updates a note: parses wikilinks, hashes the body, embeds
// it (skipping re-embed when the body is unchanged), and persists.
func (e *Engine) Write(ctx context.Context, in WriteInput) (*Note, error) {
	if err := validateWriteInput(in); err != nil {
		return nil, err
	}
	id := in.ID
	if id == "" {
		id = deriveID(in.Title, in.Project)
	}
	hash := hashBody(in.Body)

	existing, err := e.store.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get existing note: %w", err)
	}
	if existing != nil {
		if in.PreserveTags && in.Tags == nil && !frontmatterHasTags(in.Frontmatter) {
			in.Tags = existing.Tags
		}
		if in.PreserveFrontmatter && in.Frontmatter == nil {
			in.Frontmatter = existing.Frontmatter
		}
	}

	frontmatter, tags, warnings, err := resolveMetadata(in)
	if err != nil {
		return nil, err
	}

	embedModel, embedGen, err := e.embeddingState(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve embedding state: %w", err)
	}
	// value. Silently replacing the other note is data loss, so make the
	// caller choose an explicit ID instead.
	if in.ID == "" && existing != nil && existing.Title != in.Title {
		return nil, &conflictError{msg: fmt.Sprintf(
			"derived id %q already belongs to note titled %q; pass an explicit id to update it",
			id, existing.Title)}
	}
	// The embedding input includes the title, so a title-only edit must not
	// reuse the old vector even though the body hash is unchanged.
	contentUnchanged := existing != nil && existing.Title == in.Title &&
		existing.ContentHash == hash && len(existing.Vector) > 0 &&
		existing.EmbeddingGeneration == embedGen
	// A caller-supplied conditional version must be checked for every write,
	// including one that would otherwise be a no-op. The store repeats this
	// check under its per-note lock to close the race between read and write.
	if in.Expect != nil {
		if existing == nil {
			return nil, ErrConflict
		}
		if existing.ContentHash != in.Expect.ContentHash {
			return nil, ErrConflict
		}
		if !in.Expect.Updated.IsZero() &&
			!existing.Updated.UTC().Truncate(time.Microsecond).Equal(
				in.Expect.Updated.UTC().Truncate(time.Microsecond)) {
			return nil, ErrConflict
		}
	}
	// Identical writes must not append another full revision or change list
	// ordering. An already-current vector is required, otherwise a retry is
	// how callers repair a missing/stale embedding.
	identical := existing != nil && existing.Project == in.Project &&
		existing.Title == in.Title && existing.ContentHash == hash &&
		equalStrings(existing.Tags, tags) && equalJSON(existing.Frontmatter, frontmatter)
	if identical && len(existing.Vector) > 0 && existing.EmbeddingGeneration == embedGen {
		if in.Expect != nil {
			if err := e.checkVersion(ctx, id, *in.Expect); err != nil {
				return nil, err
			}
		}
		existing.Warnings = warnings
		return existing, nil
	}
	if identical {
		// Same content but a missing/stale vector: repair only the derived
		// index state. Content and timestamps stay untouched.
		v, err := e.embedder.Embed(ctx, embedText(in.Title, in.Body))
		if err != nil {
			// The content itself is unchanged, so don't write it again. Still
			// verify a caller-supplied condition under the store's lock; the
			// pre-read above cannot close a concurrent edit race.
			if in.Expect != nil {
				if err := e.checkVersion(ctx, id, *in.Expect); err != nil {
					return nil, err
				}
			}
			log.Printf("core: embed %q: %v; leaving without vector", id, err)
			existing.Warnings = append(warnings,
				"embedding failed; note saved without a vector: "+err.Error())
			return existing, nil
		}
		existing.Vector = v
		existing.EmbeddingModel = embedModel
		existing.EmbeddingGeneration = embedGen
		existing.SkipRevision = true
		existing.Expect = in.Expect
		existing.ExpectedEmbeddingModel = embedModel
		if vu, ok := e.store.(VectorUpdater); ok {
			updated, err := vu.UpdateVector(ctx, *existing)
			if err != nil {
				return nil, err
			}
			if !updated {
				fresh, err := e.store.Get(ctx, id)
				if err != nil {
					return nil, err
				}
				if fresh != nil {
					if in.Expect != nil {
						if err := e.checkVersion(ctx, id, *in.Expect); err != nil {
							return nil, err
						}
					}
					fresh.Warnings = warnings
					return fresh, nil
				}
			}
			existing.Warnings = warnings
			return existing, nil
		}
		if err := e.store.Upsert(ctx, *existing); err != nil {
			return nil, err
		}
		existing.Warnings = warnings
		return existing, nil
	}
	// Vector state is only needed on the write path; identical writes and
	// vector-only repairs return above.
	var vector []float32
	var vectorModel string
	var vectorGen int64
	if contentUnchanged {
		vector = existing.Vector
		vectorModel, vectorGen = existing.EmbeddingModel, existing.EmbeddingGeneration
	} else {
		v, err := e.embedder.Embed(ctx, embedText(in.Title, in.Body))
		if err != nil {
			// Degraded write: the note body is still the source of truth, so
			// persist it with no vector and let keyword search/backlinks keep
			// working. A later reembed backfills the missing vector. Passing
			// nil also invalidates any old vector: leaving it in place would
			// make semantic search return stale content as if it were current.
			log.Printf("core: embed %q: %v; saving without vector", id, err)
			warnings = append(warnings, "embedding failed; note saved without a vector: "+err.Error())
		} else {
			vector = v
			vectorModel, vectorGen = embedModel, embedGen
		}
	}

	n := Note{
		ID:                  id,
		Project:             in.Project,
		Title:               in.Title,
		Body:                in.Body,
		Frontmatter:         frontmatter,
		Tags:                tags,
		Links:               parseLinks(in.Body, in.Project),
		ContentHash:         hash,
		Vector:              vector,
		EmbeddingModel:      vectorModel,
		EmbeddingGeneration: vectorGen,
		Expect:              in.expect,
	}
	if in.Expect != nil {
		n.Expect = in.Expect
	}
	n.ExpectedEmbeddingModel = vectorExpectedModel(in, embedModel)
	switch {
	case in.RevisionOp != "":
		n.RevisionOp = in.RevisionOp
	case existing == nil:
		n.RevisionOp = RevisionCreate
	default:
		n.RevisionOp = RevisionUpdate
	}
	if existing != nil {
		n.Created = existing.Created
		// Preserve the derived-link representation from the stored row so a
		// metadata-only update does not erase values that were intentionally
		// recorded with the previous write.
		if in.Body == existing.Body {
			n.Links = existing.Links
		}
	} else {
		n.Created = time.Now().UTC()
	}
	// Updated is the list ordering and keyset-pagination key. It must be
	// refreshed on every write, including metadata-only edits. Imports may
	// preserve source timestamps explicitly.
	n.Updated = time.Now().UTC()
	if !in.Created.IsZero() {
		n.Created = in.Created.UTC()
	}
	if !in.Updated.IsZero() {
		n.Updated = in.Updated.UTC()
	}
	if err := e.store.Upsert(ctx, n); err != nil {
		return nil, err
	}
	saved, err := e.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if saved != nil {
		saved.Warnings = warnings
	}
	return saved, nil
}

// Patch replaces the first exact occurrence of oldStr with newStr in a note's
// body, then re-derives links/hash/vector. Errors if oldStr is absent or
// ambiguous (appears more than once) — mirroring the agent's file-edit
// semantics so behavior is predictable. If another writer changes the note
// between the read and the write, the patch is re-applied to the new content,
// so concurrent patches to different parts of a note all survive.
// checkVersion performs the conditional-write check for paths that may not
// call Upsert. Postgres checks under the same advisory lock used by writes;
// simple stores fall back to the pre-write comparison above.
func (e *Engine) checkVersion(ctx context.Context, id string, version NoteVersion) error {
	if checker, ok := e.store.(VersionChecker); ok {
		return checker.CheckVersion(ctx, id, version)
	}
	n, err := e.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if n == nil || n.ContentHash != version.ContentHash ||
		(!version.Updated.IsZero() &&
			!n.Updated.UTC().Truncate(time.Microsecond).Equal(
				version.Updated.UTC().Truncate(time.Microsecond))) {
		return ErrConflict
	}
	return nil
}

func (e *Engine) Patch(ctx context.Context, id, oldStr, newStr string) (*Note, error) {
	for attempt := 1; ; attempt++ {
		n, err := e.patchOnce(ctx, id, oldStr, newStr)
		if !IsConflict(err) || attempt >= maxPatchAttempts {
			return n, err
		}
	}
}

func equalStrings(a, b []string) bool { return slices.Equal(a, b) }

func equalJSON(a, b map[string]any) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	return string(aj) == string(bj)
}

// vectorExpectedModel returns the model this write must see in embedding_meta.
func vectorExpectedModel(in WriteInput, resolved string) string {
	if in.ExpectedEmbeddingModel != "" {
		return in.ExpectedEmbeddingModel
	}
	return resolved
}

const maxPatchAttempts = 10

func (e *Engine) patchOnce(ctx context.Context, id, oldStr, newStr string) (*Note, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	if strings.TrimSpace(oldStr) == "" {
		return nil, invalidf("old_str is required")
	}
	if len(newStr) > MaxBodyLen {
		return nil, invalidf("new_str exceeds %d bytes", MaxBodyLen)
	}
	n, err := e.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if n == nil {
		return nil, notFoundf("note %q not found", id)
	}
	count := strings.Count(n.Body, oldStr)
	if count == 0 {
		return nil, invalidf("old_str not found in note %q", id)
	}
	if count > 1 {
		return nil, invalidf("old_str appears %d times in note %q; make it unique", count, id)
	}
	newBody := strings.Replace(n.Body, oldStr, newStr, 1)

	// Body edits must make the new body authoritative. Passing the note's
	// persisted frontmatter back as explicit metadata would resurrect keys
	// the edit just removed. Preserve only metadata that was not derivable
	// from the old body; when the old body declared tags, let the new body
	// determine them rather than carrying the old derived tags forward.
	var discarded []string
	oldBodyFM, oldBodyOK := parseBodyFrontmatter(n.Body, &discarded)
	frontmatter := n.Frontmatter
	tags := n.Tags
	if oldBodyOK && len(oldBodyFM) > 0 {
		frontmatter = make(map[string]any, len(n.Frontmatter))
		for k, v := range n.Frontmatter {
			if _, fromBody := oldBodyFM[k]; !fromBody {
				frontmatter[k] = v
			}
		}
		if _, fromBody := oldBodyFM["tags"]; fromBody {
			tags = nil
		}
	}
	return e.Write(ctx, WriteInput{
		ID: n.ID, Project: n.Project, Title: n.Title, Body: newBody,
		Frontmatter: frontmatter, Tags: tags, RevisionOp: RevisionPatch,
		expect: &NoteVersion{Updated: n.Updated, ContentHash: n.ContentHash},
	})
}

func (e *Engine) Read(ctx context.Context, id string) (*Note, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	return e.store.Get(ctx, id)
}

func (e *Engine) Delete(ctx context.Context, id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	return e.store.Delete(ctx, id)
}

// History returns content revisions for id, newest first. limit is bounded
// by the store; an invalid ID is rejected before reaching storage.
func (e *Engine) History(ctx context.Context, id string, limit int) ([]Revision, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	store, ok := e.store.(RevisionStore)
	if !ok {
		return nil, ErrNotConfigured
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	return store.ListRevisions(ctx, id, limit)
}

// HistoryPage returns one page of history newest first. before is an
// exclusive revision upper bound; zero starts at the latest revision.
func (e *Engine) HistoryPage(ctx context.Context, id string, before int64, limit int) ([]Revision, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	if before < 0 {
		return nil, invalidf("before revision must not be negative")
	}
	store, ok := e.store.(RevisionPager)
	if !ok {
		return nil, ErrNotConfigured
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	return store.ListRevisionsBefore(ctx, id, before, limit)
}

// ExportRevisions returns revisions in ascending order. afterRevision is
// exclusive; zero starts at the first revision.
func (e *Engine) ExportRevisions(ctx context.Context, noteID string, afterRevision int64, limit int) ([]Revision, error) {
	if err := validateID(noteID); err != nil {
		return nil, err
	}
	if afterRevision < 0 {
		return nil, invalidf("after revision must not be negative")
	}
	store, ok := e.store.(RevisionPager)
	if !ok {
		return nil, ErrNotConfigured
	}
	if limit <= 0 {
		limit = MaxListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	revs, err := store.ListRevisionsAfter(ctx, noteID, afterRevision, limit)
	if err != nil {
		return nil, err
	}
	return revs, nil
}

// ExportTombstones returns tombstones in stable note-id order for portable
// exports.
func (e *Engine) ExportTombstones(ctx context.Context, after string, limit int) ([]Tombstone, error) {
	store, ok := e.store.(TombstonePager)
	if !ok {
		return nil, ErrNotConfigured
	}
	if limit <= 0 {
		limit = MaxListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	return store.ListTombstonesAfter(ctx, after, limit)
}

// ExportTombstone returns the current tombstone for one note, if any.
func (e *Engine) ExportTombstone(ctx context.Context, noteID string) (*Tombstone, error) {
	if err := validateID(noteID); err != nil {
		return nil, err
	}
	store, ok := e.store.(TombstonePager)
	if !ok {
		return nil, ErrNotConfigured
	}
	return store.GetTombstone(ctx, noteID)
}

// Revision returns one content snapshot. revision <= 0 selects the latest
// snapshot, which also works for a deleted note.
func (e *Engine) Revision(ctx context.Context, id string, revision int64) (*Revision, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	store, ok := e.store.(RevisionStore)
	if !ok {
		return nil, ErrNotConfigured
	}
	return store.GetRevision(ctx, id, revision)
}

// Tombstones lists deleted notes, most recently deleted first.
func (e *Engine) Tombstones(ctx context.Context, limit int) ([]Tombstone, error) {
	store, ok := e.store.(RevisionStore)
	if !ok {
		return nil, ErrNotConfigured
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	return store.ListTombstones(ctx, limit)
}

// Restore recreates a note from a revision (latest when revision <= 0) as a
// new revision. The original history is never rewritten. The restored note
// is re-embedded from the revision content; if that fails the note remains
// keyword-searchable with a missing vector.
func (e *Engine) Restore(ctx context.Context, id string, revision int64) (*Note, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	if revision < 0 {
		return nil, invalidf("revision must not be negative")
	}
	store, ok := e.store.(RevisionStore)
	if !ok {
		return nil, ErrNotConfigured
	}
	rev, err := store.GetRevision(ctx, id, revision)
	if err != nil {
		return nil, err
	}
	if rev == nil {
		return nil, notFoundf("no revision of note %q found", id)
	}
	n, err := e.Write(ctx, WriteInput{
		ID:          rev.NoteID,
		Project:     rev.Project,
		Title:       rev.Title,
		Body:        rev.Body,
		Frontmatter: rev.Frontmatter,
		Tags:        rev.Tags,
		RevisionOp:  RevisionRestore,
		Created:     rev.Created,
	})
	if err != nil {
		return nil, err
	}
	return n, nil
}

// PurgeHistory removes revisions recorded before the cutoff while retaining
// the latest revision of each note and tombstone-referenced revisions.
func (e *Engine) PurgeHistory(ctx context.Context, before time.Time) (int, error) {
	if before.IsZero() {
		return 0, invalidf("purge cutoff is required")
	}
	store, ok := e.store.(RevisionStore)
	if !ok {
		return 0, ErrNotConfigured
	}
	return store.PurgeRevisions(ctx, before)
}

func (e *Engine) CountPurgeHistory(ctx context.Context, before time.Time) (int, error) {
	if before.IsZero() {
		return 0, invalidf("purge cutoff is required")
	}
	store, ok := e.store.(RevisionPurgeCounter)
	if !ok {
		return 0, ErrNotConfigured
	}
	return store.CountPurgeRevisions(ctx, before)
}

func (e *Engine) List(ctx context.Context, project string, limit, offset int) ([]Note, error) {
	return e.ListFiltered(ctx, ListQuery{
		Filter: NoteFilter{Project: project}, Limit: limit, Offset: offset,
	})
}

// ListFiltered validates and normalizes a structured filter before querying.
// Only keyset paging (q.After != nil) returns a next-page cursor; the plain
// ListFiltered path continues to use legacy limit/offset semantics.
func (e *Engine) ListFiltered(ctx context.Context, q ListQuery) ([]Note, error) {
	if err := validateFilter(q.Filter); err != nil {
		return nil, err
	}
	q.Limit = clampLimit(q.Limit, DefaultSearchLimit, MaxListLimit)
	q.Offset = clampOffset(q.Offset)
	var (
		notes []Note
		err   error
	)
	if q.After == nil && onlyProjectFilter(q.Filter) {
		notes, err = e.store.List(ctx, q.Filter.Project, q.Limit, q.Offset)
	} else {
		notes, err = e.store.ListFiltered(ctx, q)
	}
	if err != nil {
		return nil, err
	}
	if notes == nil {
		notes = []Note{}
	}
	return notes, nil
}

// TitleEntries returns lightweight title-prefix matches for autocomplete and
// other type-ahead surfaces. Stores with a TitleSearcher avoid reading full
// bodies; other stores fall back to a bounded ordinary list.
func (e *Engine) TitleEntries(ctx context.Context, prefix, project string, limit int) ([]TitleEntry, error) {
	prefix = strings.TrimSpace(prefix)
	if project != "" {
		if len([]rune(project)) > MaxProjectLen {
			return nil, invalidf("project exceeds %d characters", MaxProjectLen)
		}
		if err := validateID(project); err != nil {
			return nil, invalidf("invalid project: %s", err.Error())
		}
	}
	limit = clampLimit(limit, 10, 25)
	if ts, ok := e.store.(TitleSearcher); ok {
		entries, err := ts.SearchTitles(ctx, prefix, project, limit)
		if err != nil {
			return nil, err
		}
		if entries == nil {
			entries = []TitleEntry{}
		}
		return entries, nil
	}
	notes, err := e.store.List(ctx, project, MaxListLimit, 0)
	if err != nil {
		return nil, err
	}
	needle := strings.ToLower(prefix)
	out := make([]TitleEntry, 0, limit)
	for _, n := range notes {
		if project != "" && n.Project != project {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(n.Title), needle) {
			continue
		}
		out = append(out, TitleEntry{ID: n.ID, Project: n.Project, Title: n.Title})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// ListPage is the cursor-pagination counterpart to List. It fetches one
// extra row to determine whether a next cursor exists.
func (e *Engine) ListPage(ctx context.Context, q ListQuery) (NotePage, error) {
	if err := validateFilter(q.Filter); err != nil {
		return NotePage{}, err
	}
	q.Limit = clampLimit(q.Limit, DefaultSearchLimit, MaxListLimit)
	q.Offset = clampOffset(q.Offset)
	fetch := q
	fetch.Limit = q.Limit + 1
	notes, err := e.store.ListFiltered(ctx, fetch)
	if err != nil {
		return NotePage{}, err
	}
	page := NotePage{Notes: notes}
	if len(notes) > q.Limit {
		page.Notes = notes[:q.Limit]
		last := page.Notes[len(page.Notes)-1]
		page.NextCursor = EncodeCursor(NoteCursor{Updated: last.Updated, ID: last.ID})
	}
	if page.Notes == nil {
		page.Notes = []Note{}
	}
	return page, nil
}

// onlyProjectFilter reports whether f is representable by the original
// Store list/search methods. Keeping those calls for project-only requests
// preserves their failure and scoping behavior; richer filters take the
// filtered path.
func onlyProjectFilter(f NoteFilter) bool {
	return len(f.Tags) == 0 &&
		f.CreatedAfter == nil && f.CreatedBefore == nil &&
		f.UpdatedAfter == nil && f.UpdatedBefore == nil &&
		len(f.Metadata) == 0
}

// ExportNotes is the consistent bulk-export path. Stores that implement
// SnapshotExporter read every matching note from one REPEATABLE READ
// snapshot, so concurrent edits cannot move rows between pages. Other stores
// use the same keyset-paged ListPage path as the rest of the read API, which
// preserves its filtering, scoping, and error behavior.
func (e *Engine) ExportNotes(ctx context.Context, q ListQuery) ([]Note, error) {
	if err := validateFilter(q.Filter); err != nil {
		return nil, err
	}
	q.After = nil
	q.Offset = 0
	if se, ok := e.store.(SnapshotExporter); ok {
		return se.ExportSnapshot(ctx, q)
	}
	// Keep the caller's limit: an export with limit=N must not read the
	// entire vault first.
	limit := q.Limit
	if limit <= 0 {
		q.Limit = MaxListLimit
	} else {
		q.Limit = min(limit, MaxListLimit)
	}
	var out []Note
	for {
		page, err := e.ListPage(ctx, q)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Notes...)
		if limit > 0 && len(out) >= limit {
			return out[:limit], nil
		}
		if page.NextCursor == "" {
			return out, nil
		}
		cursor, err := DecodeCursor(page.NextCursor)
		if err != nil {
			return nil, err
		}
		q.After = cursor
	}
}

func (e *Engine) Count(ctx context.Context) (int, error) {
	return e.store.Count(ctx)
}

func (e *Engine) Backlinks(ctx context.Context, idOrTitle, title string) ([]Backlink, error) {
	if strings.TrimSpace(idOrTitle) == "" {
		return nil, invalidf("id is required")
	}
	return e.store.Backlinks(ctx, idOrTitle, title)
}

// Stats returns summary counts over the whole memory store, for the
// REST /api/stats endpoint, the mem_stats MCP tool, the CLI, and the web UI.
func (e *Engine) Stats(ctx context.Context) (Stats, error) {
	return e.store.Stats(ctx)
}

// Health reports store reachability and vector backlog. With probe enabled,
// it also checks the embedding provider so operators can distinguish a
// provider outage from a storage outage. A probe failure does not make the
// store itself unhealthy.
func (e *Engine) Health(ctx context.Context, probe bool) (Health, error) {
	// Keep the public signature for callers that still want counts, but the
	// HTTP liveness endpoint must stay cheap. Count and Stats both run full
	// aggregate queries, so they do not belong in a load-balancer probe.
	count, err := e.store.Count(ctx)
	if err != nil {
		return Health{}, err
	}
	stats, err := e.store.Stats(ctx)
	if err != nil {
		return Health{}, err
	}
	h := Health{Notes: count, MissingVector: stats.NotesMissingVector}
	if probe {
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		h.Embedder = "ok"
		if _, err := e.embedder.Embed(probeCtx, "health"); err != nil {
			h.Embedder = "down"
		}
	}
	return h, nil
}

// HealthLive is the DB-7 liveness path: one cheap query, no aggregates.
func (e *Engine) HealthLive(ctx context.Context) (Health, error) {
	if p, ok := e.store.(Pinger); ok {
		if err := p.Ping(ctx); err != nil {
			return Health{}, err
		}
		return Health{}, nil
	}
	// Stores without an explicit ping still need a bounded, non-aggregate
	// probe. List(..., 1, 0) is the closest equivalent to SELECT 1.
	if _, err := e.store.List(ctx, "", 1, 0); err != nil {
		return Health{}, err
	}
	return Health{}, nil
}

// Search runs semantic search by default. When kind=="keyword", it runs
// keyword matching only. When kind=="hybrid", it combines both signals with
// rank fusion. If semantic search is unavailable (embedding failure), the
// default mode degrades to keyword. If project is non-empty, results are
// scoped to that project.
func (e *Engine) Search(ctx context.Context, project, query string, limit int, kind string) ([]SearchHit, error) {
	return e.SearchFiltered(ctx, NoteFilter{Project: project}, query, limit, kind)
}

// SearchFiltered is Search with composable structured filters. Semantic and
// hybrid paths pass the filter into the store's vector query; the keyword
// fallback applies the same filter so behavior stays consistent when the
// embedder is unavailable.
func (e *Engine) SearchFiltered(ctx context.Context, f NoteFilter, query string, limit int, kind string) ([]SearchHit, error) {
	if strings.TrimSpace(query) == "" {
		return nil, invalidf("query is required")
	}
	if err := validateFilter(f); err != nil {
		return nil, err
	}
	limit = clampLimit(limit, DefaultSearchLimit, MaxSearchLimit)
	// Resolve model state before semantic retrieval too. A process that only
	// serves searches after a model swap must advance the generation now;
	// otherwise its new query vector is compared against the old model's
	// vectors until the first write happens to initialize state.
	if kind != "keyword" {
		if _, _, err := e.embeddingState(ctx); err != nil {
			return nil, fmt.Errorf("resolve embedding state: %w", err)
		}
	}
	switch kind {
	case "keyword":
		return e.keyword(ctx, f, query, limit)
	case "hybrid":
		return e.hybrid(ctx, f, query, limit)
	}
	// semantic (default)
	qv, err := e.embedder.Embed(ctx, query)
	if err != nil {
		// Embedding unavailable (e.g. LM Studio down): degrade to keyword.
		return e.keyword(ctx, f, query, limit)
	}
	hits, err := e.semanticSearch(ctx, f, qv, limit)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		// A successful embedding can still yield no semantic hits (for example
		// before any note has a vector). Fall back to keyword search rather
		// than reporting an empty vault when a literal match exists.
		return e.keyword(ctx, f, query, limit)
	}
	return hits, nil
}

// semanticSearch runs vector retrieval. Project-only calls use the original
// store method so scoping and backend-specific behavior stay unchanged;
// richer filters use the filtered variant.
func (e *Engine) semanticSearch(ctx context.Context, f NoteFilter, query []float32, limit int) ([]SearchHit, error) {
	if onlyProjectFilter(f) {
		return e.store.SearchSemantic(ctx, f.Project, query, limit)
	}
	return e.store.SearchSemanticFiltered(ctx, f, query, limit)
}

func (e *Engine) keyword(ctx context.Context, f NoteFilter, query string, limit int) ([]SearchHit, error) {
	notes, err := e.keywordNotes(ctx, f, query, limit)
	if err != nil {
		return nil, err
	}
	hits := make([]SearchHit, 0, len(notes))
	for _, n := range notes {
		hits = append(hits, SearchHit{Note: n, Score: 1.0, Kind: "keyword"})
	}
	return hits, nil
}

func (e *Engine) keywordNotes(ctx context.Context, f NoteFilter, query string, limit int) ([]Note, error) {
	if onlyProjectFilter(f) {
		return e.store.KeywordSearch(ctx, f.Project, query, limit)
	}
	return e.store.KeywordSearchFiltered(ctx, f, query, limit)
}

// hybridRRFK is the rank-fusion constant used by Reciprocal Rank Fusion
// (RRF). A larger k flattens the influence of rank position. 60 is the
// value from the original RRF paper and works well without tuning.
const hybridRRFK = 60

// hybrid combines semantic and keyword search with Reciprocal Rank Fusion:
// each note's fused score is the sum, over every ranked list it appears in,
// of 1/(hybridRRFK+rank). RRF blends the two signals without needing to
// normalize scores that live on different scales (cosine similarity vs.
// text-search relevance), and a note that both searches agree on ranks
// higher than one that only one search finds.
func (e *Engine) hybrid(ctx context.Context, f NoteFilter, query string, limit int) ([]SearchHit, error) {
	// Pull more candidates than limit from each side so fusion has enough to
	// re-rank from; a note strong in one list but weak in the other still
	// needs to be present in both candidate sets to be scored fairly.
	fetchLimit := clampLimit(limit*3, DefaultSearchLimit, MaxSearchLimit)

	var semanticHits []SearchHit
	var semErr error
	qv, embErr := e.embedder.Embed(ctx, query)
	if embErr == nil {
		semanticHits, semErr = e.semanticSearch(ctx, f, qv, fetchLimit)
	}
	keywordNotes, kwErr := e.keywordNotes(ctx, f, query, fetchLimit)

	// Only fail if both signals are unavailable; a single degraded side still
	// yields a usable (if narrower) result set.
	if (embErr != nil || semErr != nil) && kwErr != nil {
		if embErr != nil || semErr != nil {
			return nil, fmt.Errorf("hybrid search failed: semantic: %w; keyword: %w",
				func() error {
					if semErr != nil {
						return semErr
					}
					return embErr
				}(), kwErr)
		}
		return nil, kwErr
	}

	type fused struct {
		note  Note
		score float64
	}
	byID := map[string]*fused{}
	var order []string
	add := func(n Note, rank int) {
		f, ok := byID[n.ID]
		if !ok {
			f = &fused{note: n}
			byID[n.ID] = f
			order = append(order, n.ID)
		}
		f.score += 1.0 / float64(hybridRRFK+rank)
	}
	for i, h := range semanticHits {
		add(h.Note, i+1)
	}
	for i, n := range keywordNotes {
		add(n, i+1)
	}

	hits := make([]SearchHit, 0, len(order))
	for _, id := range order {
		f := byID[id]
		hits = append(hits, SearchHit{Note: f.note, Score: f.score, Kind: "hybrid"})
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

// SuggestLinks proposes notes that are semantically related to an existing
// note but that it does not already link to. This gives agents a proactive
// cross-linking aid: after writing a note, an agent can ask what else in
// memory looks related and add [[wikilinks]] itself, without engram needing
// an LLM completion call of its own — the suggestion is driven entirely by
// the existing vector-similarity search.
func (e *Engine) SuggestLinks(ctx context.Context, id string, limit int) ([]SearchHit, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	n, err := e.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if n == nil {
		return nil, notFoundf("note %q not found", id)
	}
	limit = clampLimit(limit, DefaultSearchLimit, MaxSearchLimit)
	_, generation, err := e.embeddingState(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve embedding state: %w", err)
	}

	vec := n.Vector
	// A vector left by an older model is not a valid query for the current
	// generation, even when the dimensions match.
	if len(vec) == 0 || n.EmbeddingGeneration != generation {
		v, err := e.embedder.Embed(ctx, embedText(n.Title, n.Body))
		if err != nil {
			return nil, fmt.Errorf("embed: %w", err)
		}
		vec = v
	}

	// Fetch extra candidates: the note itself and any note it already links
	// to both get filtered out below, so ask for more than limit up front.
	// Scope to the note's project so suggestions stay within the same scope.
	fetchLimit := clampLimit(limit+len(n.Links)+1, DefaultSearchLimit, MaxSearchLimit)
	hits, err := e.store.SearchSemantic(ctx, n.Project, vec, fetchLimit)
	if err != nil {
		return nil, err
	}

	linked := make(map[string]bool, len(n.Links))
	for _, l := range n.Links {
		linked[strings.ToLower(l)] = true
	}

	out := make([]SearchHit, 0, limit)
	for _, h := range hits {
		if h.Note.ID == n.ID {
			continue
		}
		if linked[strings.ToLower(h.Note.Title)] || linked[strings.ToLower(h.Note.ID)] {
			continue
		}
		h.Kind = "suggestion"
		out = append(out, h)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// maxSummarizeBodyRunes bounds how much of a note's body is sent to the
// completion endpoint. This keeps the prompt inside a small local model's
// context window and keeps a single request cheap and fast.
const maxSummarizeBodyRunes = 8000

// Summarize asks the configured Summarizer for a short summary of a note's
// body. It returns ErrNotConfigured if no completion endpoint is set up, so
// callers (REST, MCP) can report clearly that this feature is optional and
// currently unavailable, rather than a generic failure.
func (e *Engine) Summarize(ctx context.Context, id string) (string, error) {
	if err := validateID(id); err != nil {
		return "", err
	}
	if e.summarizer == nil || !e.summarizer.Configured() {
		return "", ErrNotConfigured
	}
	n, err := e.store.Get(ctx, id)
	if err != nil {
		return "", err
	}
	if n == nil {
		return "", notFoundf("note %q not found", id)
	}
	body := n.Body
	if r := []rune(body); len(r) > maxSummarizeBodyRunes {
		body = string(r[:maxSummarizeBodyRunes])
	}
	prompt := "Summarize the following note in 2-3 sentences. Be factual and concise; " +
		"do not add information that is not in the note.\n\nTitle: " + n.Title + "\n\n" + body
	summary, err := e.summarizer.Complete(ctx, prompt)
	if err != nil {
		return "", fmt.Errorf("summarize: %w", err)
	}
	return summary, nil
}

// Reembed rebuilds vectors. When full is false (the default, cheap mode), it
// backfills notes that have no vector yet (e.g. written while the embedder was
// down) and notes whose vector belongs to an older embedding-model generation
// via the store's MissingVectorIDs. When full is true, it rebuilds every note's
// vector unconditionally, e.g. after an embedding-model change.
// Returns the number re-embedded.
func (e *Engine) Reembed(ctx context.Context, full bool) (int, error) {
	// Re-embedding must observe a model change even when this process has
	// not written or searched since startup; otherwise stale vectors would
	// not be selected for the cheap missing/stale backfill.
	if _, _, err := e.embeddingState(ctx); err != nil {
		return 0, fmt.Errorf("resolve embedding state: %w", err)
	}
	if full {
		return e.reembedAll(ctx)
	}
	return e.reembedMissing(ctx)
}

func (e *Engine) reembedAll(ctx context.Context) (int, error) {
	if _, _, err := e.embeddingState(ctx); err != nil {
		return 0, fmt.Errorf("resolve embedding state: %w", err)
	}
	var n int
	var afterID string

	if vu, ok := e.store.(VectorUpdater); ok {
		return e.reembedAllVectors(ctx, vu)
	}

	// Use an outer transaction so all upserts share a single DB commit,
	// avoiding per-note transaction overhead. Stores that don't support
	// transactions (e.g. the in-memory test store) return nil, in which
	// case we fall through to the unbatched path.
	tx, err := e.store.BeginTx(ctx)
	if err != nil {
		return n, err
	}

	if tx != nil {
		defer func() {
			_ = tx.Rollback(ctx)
		}()
	}

	for {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		batch, err := e.store.ListAfter(ctx, afterID, 100)
		if err != nil {
			return n, err
		}
		if len(batch) == 0 {
			break
		}
		for _, note := range batch {
			if err := e.reembedOneTx(ctx, tx, note); err != nil {
				return n, err
			}
			n++
		}
		afterID = batch[len(batch)-1].ID
	}

	if tx != nil {
		if err := tx.Commit(ctx); err != nil {
			return n, err
		}
	}
	return n, nil
}

// reembedAllVectors commits each vector on its own. Progress therefore
// survives a timeout or provider failure, and no transaction stays open while
// the embedding provider is working.
func (e *Engine) reembedAllVectors(ctx context.Context, vu VectorUpdater) (int, error) {
	if _, _, err := e.embeddingState(ctx); err != nil {
		return 0, fmt.Errorf("resolve embedding state: %w", err)
	}
	var n int
	var afterID string
	for {
		batch, err := e.store.ListAfter(ctx, afterID, 100)
		if err != nil {
			return n, err
		}
		if len(batch) == 0 {
			return n, nil
		}
		for _, note := range batch {
			if err := ctx.Err(); err != nil {
				return n, err
			}
			ok, err := e.reembedVector(ctx, vu, note)
			if err != nil {
				return n, err
			}
			if ok {
				n++
			}
		}
		afterID = batch[len(batch)-1].ID
	}
}

// reembedVector rebuilds one vector. It reports false when the note was
// edited or deleted while the provider was working; an edit embeds itself.
func (e *Engine) reembedVector(ctx context.Context, vu VectorUpdater, note Note) (bool, error) {
	v, err := e.embedder.Embed(ctx, embedText(note.Title, note.Body))
	if err != nil {
		return false, fmt.Errorf("reembed %q: %w", note.ID, err)
	}
	note.Vector = v
	note.EmbeddingModel = e.embedModel
	note.EmbeddingGeneration = e.embedGen
	note.ExpectedEmbeddingModel = e.embedModel
	note.Links = parseLinks(note.Body, note.Project)
	return vu.UpdateVector(ctx, note)
}

func (e *Engine) reembedMissing(ctx context.Context) (int, error) {
	if _, _, err := e.embeddingState(ctx); err != nil {
		return 0, fmt.Errorf("resolve embedding state: %w", err)
	}
	ids, err := e.store.MissingVectorIDs(ctx)
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}

	// Semaphore to bound concurrency (capped to avoid resource exhaustion on
	// large batches). Each goroutine acquires before starting, releases after
	// completing the note.
	sem := make(chan struct{}, 10)
	var mu sync.Mutex
	var n int
	var firstErr error
	var wg sync.WaitGroup

	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		note, err := e.store.Get(ctx, id)
		if err != nil {
			return n, err
		}
		if note == nil {
			continue
		}
		wg.Add(1)
		go func(note Note) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			if err := ctx.Err(); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			updated := true
			var err error
			if vu, ok := e.store.(VectorUpdater); ok {
				updated, err = e.reembedVector(ctx, vu, note)
			} else {
				err = e.reembedOne(ctx, note)
			}
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			if updated {
				mu.Lock()
				n++
				mu.Unlock()
			}
		}(*note)
	}
	wg.Wait()

	if firstErr != nil {
		return n, firstErr
	}
	return n, nil
}

func (e *Engine) reembedOne(ctx context.Context, note Note) error {
	return e.reembedOneTx(ctx, nil, note)
}

// reembedOneTx is the shared re-embedding logic. When tx is non-nil, the
// upsert uses it (batching commits); when nil, Upsert creates its own.
func (e *Engine) reembedOneTx(ctx context.Context, tx Tx, note Note) error {
	v, err := e.embedder.Embed(ctx, embedText(note.Title, note.Body))
	if err != nil {
		return fmt.Errorf("reembed %q: %w", note.ID, err)
	}
	note.Vector = v
	note.EmbeddingModel = e.embedModel
	note.EmbeddingGeneration = e.embedGen
	note.ExpectedEmbeddingModel = e.embedModel
	note.Links = parseLinks(note.Body, note.Project)
	note.ContentHash = hashBody(note.Body)
	// Re-embedding changes only derived index state; it must not append a
	// content revision.
	note.SkipRevision = true
	if tx != nil {
		return e.store.UpsertTx(ctx, tx, note)
	}
	return e.store.Upsert(ctx, note)
}

// embeddingState resolves and caches the configured model identity and
// its generation. The first call records a generation-1 entry; subsequent
// calls with a different model name advance the generation. This runs once
// per process, so a restart with a changed model detects the swap even when
// the vector width is unchanged.
func (e *Engine) embeddingState(ctx context.Context) (string, int64, error) {
	e.embedMu.Lock()
	defer e.embedMu.Unlock()
	if e.embedReady {
		return e.embedModel, e.embedGen, nil
	}
	model := strings.TrimSpace(e.embedder.Model())
	if resolver, ok := e.store.(EmbeddingStateResolver); ok {
		state, err := resolver.ResolveEmbeddingState(ctx, model)
		if err != nil {
			return "", 0, err
		}
		e.embedModel, e.embedGen, e.embedReady = state.Model, state.Generation, true
		return e.embedModel, e.embedGen, nil
	}
	state, err := e.store.EmbeddingState(ctx)
	if err != nil {
		return "", 0, err
	}
	gen := state.Generation
	if gen <= 0 {
		gen = 1
	}
	if state.Model != model {
		if state.Model != "" {
			gen = state.Generation + 1
			if gen <= 0 {
				gen = 1
			}
		}
		if err := e.store.SetEmbeddingState(ctx, model, gen); err != nil {
			return "", 0, err
		}
	}
	e.embedModel, e.embedGen, e.embedReady = model, gen, true
	return model, gen, nil
}

// EmbeddingStatus reports the configured model and the generation recorded
// in the store, including whether a restart observed a model change. It is
// intended for health/stats surfaces.
func (e *Engine) EmbeddingStatus(ctx context.Context) (EmbeddingState, bool, error) {
	state, err := e.store.EmbeddingState(ctx)
	if err != nil {
		return EmbeddingState{}, false, err
	}
	model := strings.TrimSpace(e.embedder.Model())
	return state, state.Model != "" && state.Model != model, nil
}

// --- helpers ----------------------------------------------------------------

func parseLinks(body, project string) []string {
	var out []string
	seen := map[string]bool{}
	for _, target := range markdown.ExtractWikilinks([]byte(body), project) {
		t := LinkID(target, project)
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

func slugPart(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = slugRe.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

func slug(title string) string {
	s := slugPart(title)
	if s == "" {
		s = fmt.Sprintf("note-%d", time.Now().UnixNano())
	}
	return s
}

// LinkID canonicalizes a wikilink target to the note ID a title-only write
// would derive. Targets containing a slash are treated as explicit
// project/slug paths: each segment is normalized to the write slug form and
// the path is preserved. Title-only targets are slugged and, when project is
// supplied, scoped to that project. It returns "" when the target has no
// usable slug.
func LinkID(target, project string) string {
	t := strings.TrimSpace(target)
	if t == "" {
		return ""
	}
	if strings.Contains(t, "/") {
		// Explicit IDs may legitimately contain case, underscores, dots, or
		// hyphens. Preserve an already-valid ID exactly; only slug friendly
		// non-ID text (for example "engram/My Note") into ID form.
		if validateID(t) == nil {
			return t
		}
		parts := strings.Split(t, "/")
		for i, part := range parts {
			parts[i] = slugPart(part)
		}
		id := strings.Join(parts, "/")
		if validateID(id) == nil {
			return id
		}
		return ""
	}
	s := slugPart(t)
	if s == "" {
		return ""
	}
	return deriveID(s, project)
}

// deriveID builds the ID for a write whose ID was left empty. The slug is
// bounded before the project prefix is added so the complete ID satisfies
// MaxIDLen, including the slash separator and multi-byte Unicode characters.
func deriveID(title, project string) string {
	id := slug(title)
	if project == "" {
		return truncateRunes(id, MaxIDLen)
	}
	suffix := truncateRunes(id, MaxIDLen-len([]rune(project))-1)
	return project + "/" + suffix
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func hashBody(body string) string {
	h := sha256.Sum256([]byte(body))
	return hex.EncodeToString(h[:])
}

// embedText combines title and body so the title contributes to the embedding.
func embedText(title, body string) string {
	return title + "\n\n" + body
}
