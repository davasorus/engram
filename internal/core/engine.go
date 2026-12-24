package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Engine is the single source of business logic. MCP, REST, and the web UI are
// all thin adapters over this — so the three interfaces can never drift apart.
type Engine struct {
	store      Store
	embedder   Embedder
	summarizer Summarizer // optional; nil when no completion endpoint is configured
}

func NewEngine(s Store, e Embedder) *Engine {
	return &Engine{store: s, embedder: e}
}

// WithSummarizer attaches an optional Summarizer (a completion client) to
// the engine, enabling Summarize. It returns the same *Engine for chaining
// at construction time, e.g. core.NewEngine(st, emb).WithSummarizer(comp).
func (e *Engine) WithSummarizer(sm Summarizer) *Engine {
	e.summarizer = sm
	return e
}

var (
	wikilinkRe = regexp.MustCompile(`\[\[([^\]|]+)(?:\|[^\]]+)?\]\]`)
	slugRe     = regexp.MustCompile(`[^a-z0-9]+`)
)

// WriteInput is what callers supply to create/update a note. The engine derives
// links, hash, and vector.
type WriteInput struct {
	ID          string         // optional; derived from title if empty
	Project     string         // optional scope; prefixes the derived ID
	Title       string         // required
	Body        string         // markdown
	Frontmatter map[string]any // optional
	Tags        []string       // optional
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

	frontmatter, tags, warnings, err := resolveMetadata(in)
	if err != nil {
		return nil, err
	}

	// Reuse the existing vector when the embedding input is unchanged. The
	// hash covers the body and the title check covers title-only edits; this
	// avoids a needless embed round-trip on metadata-only edits.
	var vector []float32
	existing, err := e.store.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get existing note: %w", err)
	}
	// The embedding input includes the title, so a title-only edit must not
	// reuse the old vector even though the body hash is unchanged.
	contentUnchanged := existing != nil && existing.Title == in.Title &&
		existing.ContentHash == hash && len(existing.Vector) > 0
	if contentUnchanged {
		vector = existing.Vector
	} else {
		v, err := e.embedder.Embed(ctx, embedText(in.Title, in.Body))
		if err != nil {
			// Degraded write: the note body is still the source of truth, so
			// persist it with no vector and let keyword search/backlinks keep
			// working. A later reembed backfills the missing vector. Passing
			// nil also invalidates any old vector: leaving it in place would
			// make semantic search return stale content as if it were current.
			log.Printf("core: embed %q: %v; saving without vector", id, err)
		} else {
			vector = v
		}
	}

	n := Note{
		ID:          id,
		Project:     in.Project,
		Title:       in.Title,
		Body:        in.Body,
		Frontmatter: frontmatter,
		Tags:        tags,
		Links:       parseLinks(in.Body, in.Project),
		ContentHash: hash,
		Vector:      vector,
	}
	if existing != nil {
		n.Created = existing.Created
	} else {
		n.Created = time.Now().UTC()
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
// semantics so behavior is predictable.
func (e *Engine) Patch(ctx context.Context, id, oldStr, newStr string) (*Note, error) {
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
		Frontmatter: frontmatter, Tags: tags,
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

func (e *Engine) List(ctx context.Context, project string, limit, offset int) ([]Note, error) {
	if project != "" {
		if err := validateID(project); err != nil {
			return nil, invalidf("invalid project: %s", err.Error())
		}
	}
	limit = clampLimit(limit, DefaultSearchLimit, MaxListLimit)
	offset = clampOffset(offset)
	return e.store.List(ctx, project, limit, offset)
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

// Search runs semantic search by default. When kind=="keyword", it runs
// keyword matching only. When kind=="hybrid", it combines both signals with
// rank fusion. If semantic search is unavailable (embedding failure), the
// default mode degrades to keyword. If project is non-empty, results are
// scoped to that project.
func (e *Engine) Search(ctx context.Context, project, query string, limit int, kind string) ([]SearchHit, error) {
	if strings.TrimSpace(query) == "" {
		return nil, invalidf("query is required")
	}
	if project != "" {
		if err := validateID(project); err != nil {
			return nil, invalidf("invalid project: %s", err.Error())
		}
	}
	limit = clampLimit(limit, DefaultSearchLimit, MaxSearchLimit)
	switch kind {
	case "keyword":
		return e.keyword(ctx, project, query, limit)
	case "hybrid":
		return e.hybrid(ctx, project, query, limit)
	}
	// semantic (default)
	qv, err := e.embedder.Embed(ctx, query)
	if err != nil {
		// Embedding unavailable (e.g. LM Studio down): degrade to keyword.
		return e.keyword(ctx, project, query, limit)
	}
	return e.store.SearchSemantic(ctx, project, qv, limit)
}

func (e *Engine) keyword(ctx context.Context, project, query string, limit int) ([]SearchHit, error) {
	notes, err := e.store.KeywordSearch(ctx, project, query, limit)
	if err != nil {
		return nil, err
	}
	hits := make([]SearchHit, 0, len(notes))
	for _, n := range notes {
		hits = append(hits, SearchHit{Note: n, Score: 1.0, Kind: "keyword"})
	}
	return hits, nil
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
func (e *Engine) hybrid(ctx context.Context, project, query string, limit int) ([]SearchHit, error) {
	// Pull more candidates than limit from each side so fusion has enough to
	// re-rank from; a note strong in one list but weak in the other still
	// needs to be present in both candidate sets to be scored fairly.
	fetchLimit := clampLimit(limit*3, DefaultSearchLimit, MaxSearchLimit)

	var semanticHits []SearchHit
	var semErr error
	qv, embErr := e.embedder.Embed(ctx, query)
	if embErr == nil {
		semanticHits, semErr = e.store.SearchSemantic(ctx, project, qv, fetchLimit)
	}
	keywordNotes, kwErr := e.store.KeywordSearch(ctx, project, query, fetchLimit)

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

	vec := n.Vector
	if len(vec) == 0 {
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
// only backfills notes with no vector yet (e.g. written while the embedder
// was down) via the store's MissingVectorIDs. When full is true, it rebuilds
// every note's vector unconditionally, e.g. after an embedding-model change.
// Returns the number re-embedded.
func (e *Engine) Reembed(ctx context.Context, full bool) (int, error) {
	if full {
		return e.reembedAll(ctx)
	}
	return e.reembedMissing(ctx)
}

func (e *Engine) reembedAll(ctx context.Context) (int, error) {
	var n int
	var afterID string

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

func (e *Engine) reembedMissing(ctx context.Context) (int, error) {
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
			if err := e.reembedOne(ctx, note); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			mu.Lock()
			n++
			mu.Unlock()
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
	note.Links = parseLinks(note.Body, note.Project)
	note.ContentHash = hashBody(note.Body)
	if tx != nil {
		return e.store.UpsertTx(ctx, tx, note)
	}
	return e.store.Upsert(ctx, note)
}

// --- helpers ----------------------------------------------------------------

func parseLinks(body, project string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range wikilinkRe.FindAllStringSubmatch(body, -1) {
		t := LinkID(m[1], project)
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
