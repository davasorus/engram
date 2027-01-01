package storetest

import (
	"context"
	"fmt"
	"iter"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/davasorus/engram/internal/core"
)

// Memory is a concurrency-safe in-memory Store used by unit tests. Exported
// maps let tests seed state directly; callers should use Store methods for
// behavior under test.
type Memory struct {
	Mu        sync.RWMutex
	Notes     map[string]core.Note
	State     core.EmbeddingState
	Revisions map[string][]core.Revision
	Stones    map[string]core.Tombstone
}

var _ core.Store = (*Memory)(nil)

func New() *Memory {
	return &Memory{
		Notes:     map[string]core.Note{},
		Revisions: map[string][]core.Revision{},
		Stones:    map[string]core.Tombstone{},
	}
}

func (m *Memory) init() {
	if m.Notes == nil {
		m.Notes = map[string]core.Note{}
	}
	if m.Revisions == nil {
		m.Revisions = map[string][]core.Revision{}
	}
	if m.Stones == nil {
		m.Stones = map[string]core.Tombstone{}
	}
}

func (m *Memory) Upsert(_ context.Context, n core.Note) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	m.init()
	now := time.Now().UTC()
	if n.Created.IsZero() {
		n.Created = now
	}
	if n.Updated.IsZero() {
		n.Updated = now
	}
	existing, exists := m.Notes[n.ID]
	if n.Expect != nil {
		if !exists || !VersionMatches(existing, *n.Expect) {
			return core.ErrConflict
		}
	}
	if !n.SkipRevision {
		if exists && len(m.Revisions[n.ID]) == 0 {
			m.recordRevision(existing, core.RevisionCreate)
		}
		op := n.RevisionOp
		if op == "" {
			op = core.RevisionUpdate
			if !exists {
				op = core.RevisionCreate
			}
		}
		m.recordRevision(n, op)
	}
	m.Notes[n.ID] = n
	delete(m.Stones, n.ID)
	return nil
}

// recordRevision appends a snapshot. The caller holds m.Mu.
func (m *Memory) recordRevision(n core.Note, op string) {
	rev := core.Revision{
		NoteID: n.ID, Revision: m.nextRevision(n.ID), Op: op,
		Project: n.Project, Title: n.Title, Body: n.Body, Frontmatter: n.Frontmatter,
		Tags: append([]string(nil), n.Tags...), Links: append([]string(nil), n.Links...),
		ContentHash: n.ContentHash, Created: n.Created, Updated: n.Updated,
		RecordedAt: time.Now().UTC(),
	}
	m.Revisions[n.ID] = append(m.Revisions[n.ID], rev)
}

func (m *Memory) Get(_ context.Context, id string) (*core.Note, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	n, ok := m.Notes[id]
	if !ok {
		return nil, nil
	}
	return &n, nil
}

func (m *Memory) Delete(_ context.Context, id string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	m.init()
	n, ok := m.Notes[id]
	if !ok {
		return core.ErrNotFound
	}
	delete(m.Notes, id)
	rev := core.Revision{
		NoteID: id, Revision: m.nextRevision(id), Op: core.RevisionDelete,
		Project: n.Project, Title: n.Title, Body: n.Body, Frontmatter: n.Frontmatter,
		Tags: n.Tags, Links: n.Links, ContentHash: n.ContentHash,
		Created: n.Created, Updated: n.Updated, RecordedAt: time.Now().UTC(),
	}
	m.Revisions[id] = append(m.Revisions[id], rev)
	m.Stones[id] = core.Tombstone{
		NoteID: id, Project: n.Project, Title: n.Title,
		Revision: rev.Revision, DeletedAt: time.Now().UTC(),
	}
	return nil
}

func (m *Memory) nextRevision(id string) int64 {
	var max int64
	for _, rev := range m.Revisions[id] {
		if rev.Revision > max {
			max = rev.Revision
		}
	}
	return max + 1
}

func (m *Memory) List(ctx context.Context, project string, limit, offset int) ([]core.Note, error) {
	return m.ListFiltered(ctx, core.ListQuery{
		Filter: core.NoteFilter{Project: project}, Limit: limit, Offset: offset,
	})
}

func (m *Memory) ListFiltered(_ context.Context, q core.ListQuery) ([]core.Note, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	out := make([]core.Note, 0, len(m.Notes))
	for _, n := range m.Notes {
		if MatchesFilter(n, q.Filter) {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Updated.Equal(out[j].Updated) {
			return out[i].Updated.After(out[j].Updated)
		}
		return out[i].ID > out[j].ID
	})
	if q.After != nil {
		filtered := out[:0]
		for _, n := range out {
			if n.Updated.Before(q.After.Updated) ||
				(n.Updated.Equal(q.After.Updated) && n.ID < q.After.ID) {
				filtered = append(filtered, n)
			}
		}
		out = filtered
	} else if q.Offset > 0 {
		if q.Offset >= len(out) {
			return nil, nil
		}
		out = out[q.Offset:]
	}
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func (m *Memory) ListAfter(_ context.Context, afterID string, limit int) ([]core.Note, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	out := make([]core.Note, 0, len(m.Notes))
	for _, n := range m.Notes {
		if n.ID > afterID {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *Memory) Count(_ context.Context) (int, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	return len(m.Notes), nil
}

func (m *Memory) MissingVectorIDs(_ context.Context) ([]string, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	var ids []string
	for id, n := range m.Notes {
		if len(n.Vector) == 0 || (m.State.Model != "" && n.EmbeddingGeneration != m.State.Generation) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func (m *Memory) SearchSemantic(ctx context.Context, project string, q []float32, limit int) ([]core.SearchHit, error) {
	return m.SearchSemanticFiltered(ctx, core.NoteFilter{Project: project}, q, limit)
}

func (m *Memory) SearchSemanticFiltered(_ context.Context, f core.NoteFilter, q []float32, limit int) ([]core.SearchHit, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	var hits []core.SearchHit
	for _, n := range m.Notes {
		if len(n.Vector) == 0 || !MatchesFilter(n, f) {
			continue
		}
		hits = append(hits, core.SearchHit{Note: n, Score: Cosine(q, n.Vector), Kind: "semantic"})
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Note.ID < hits[j].Note.ID
	})
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func (m *Memory) KeywordSearch(ctx context.Context, project, query string, limit int) ([]core.Note, error) {
	return m.KeywordSearchFiltered(ctx, core.NoteFilter{Project: project}, query, limit)
}

func (m *Memory) KeywordSearchFiltered(_ context.Context, f core.NoteFilter, query string, limit int) ([]core.Note, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	needle := strings.ToLower(query)
	out := make([]core.Note, 0)
	for _, n := range m.Notes {
		if !MatchesFilter(n, f) {
			continue
		}
		if strings.Contains(strings.ToLower(n.Title), needle) || strings.Contains(strings.ToLower(n.Body), needle) {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *Memory) Backlinks(_ context.Context, idOrTitle, title string) ([]core.Backlink, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	key := strings.ToLower(strings.TrimSpace(idOrTitle))
	hint := strings.ToLower(strings.TrimSpace(title))
	resolvedTitle := ""
	if n, ok := m.Notes[idOrTitle]; ok {
		resolvedTitle = strings.ToLower(n.Title)
	}
	var out []core.Backlink
	for _, n := range m.Notes {
		for _, link := range n.Links {
			ll := strings.ToLower(link)
			if ll == key || (resolvedTitle != "" && ll == resolvedTitle) || (hint != "" && ll == hint) {
				out = append(out, core.Backlink{ID: n.ID, Title: n.Title})
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Title < out[j].Title })
	return out, nil
}

func (m *Memory) Stats(_ context.Context) (core.Stats, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	st := core.Stats{TotalNotes: len(m.Notes), NotesByProject: map[string]int{}}
	for _, n := range m.Notes {
		if n.Project != "" {
			st.NotesByProject[n.Project]++
		}
		if len(n.Vector) == 0 || (m.State.Model != "" && n.EmbeddingGeneration != m.State.Generation) {
			st.NotesMissingVector++
		}
		st.TotalLinks += len(n.Links)
	}
	st.TotalProjects = len(st.NotesByProject)
	return st, nil
}

func (m *Memory) EmbeddingState(_ context.Context) (core.EmbeddingState, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	return m.State, nil
}

func (m *Memory) SetEmbeddingState(_ context.Context, model string, generation int64) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	m.State = core.EmbeddingState{Model: model, Generation: generation}
	return nil
}

func (m *Memory) ResolveEmbeddingState(_ context.Context, model string) (core.EmbeddingState, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	state := m.State
	if state.Generation <= 0 {
		state.Generation = 1
	}
	if state.Model != model {
		if state.Model != "" {
			state.Generation++
		}
		state.Model = model
	}
	m.State = state
	return state, nil
}

func (m *Memory) UpdateVector(_ context.Context, n core.Note) (bool, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	current, ok := m.Notes[n.ID]
	if !ok || current.Title != n.Title || current.Body != n.Body {
		return false, nil
	}
	if n.Expect != nil && !VersionMatches(current, *n.Expect) {
		return false, core.ErrConflict
	}
	current.Vector = append([]float32(nil), n.Vector...)
	current.EmbeddingModel = n.EmbeddingModel
	current.EmbeddingGeneration = n.EmbeddingGeneration
	if n.ChunksSet {
		current.Chunks = append([]core.NoteChunk(nil), n.Chunks...)
		current.ChunksSet = true
	}
	current.Links = append([]string(nil), n.Links...)
	m.Notes[n.ID] = current
	return true, nil
}

func (m *Memory) CheckVersion(_ context.Context, id string, version core.NoteVersion) error {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	n, ok := m.Notes[id]
	if !ok || !VersionMatches(n, version) {
		return core.ErrConflict
	}
	return nil
}

func VersionMatches(n core.Note, v core.NoteVersion) bool {
	if n.ContentHash != v.ContentHash {
		return false
	}
	if !v.Updated.IsZero() && !n.Updated.UTC().Truncate(time.Microsecond).Equal(v.Updated.UTC().Truncate(time.Microsecond)) {
		return false
	}
	return true
}

func (m *Memory) ExportSnapshot(ctx context.Context, req core.ExportRequest) iter.Seq2[core.ExportBatch, error] {
	return func(yield func(core.ExportBatch, error) bool) {
		m.Mu.RLock()
		notes := make([]core.Note, 0, len(m.Notes))
		for _, n := range m.Notes {
			if MatchesFilter(n, req.Filter) {
				notes = append(notes, n)
			}
		}
		sort.Slice(notes, func(i, j int) bool { return notes[i].ID < notes[j].ID })
		if len(req.IDs) > 0 {
			want := make(map[string]bool, len(req.IDs))
			for _, id := range req.IDs {
				want[id] = true
			}
			filtered := notes[:0]
			for _, n := range notes {
				if want[n.ID] {
					filtered = append(filtered, n)
				}
			}
			notes = filtered
		}
		if req.Limit > 0 && len(notes) > req.Limit {
			notes = notes[:req.Limit]
		}
		revisions := make(map[string][]core.Revision, len(m.Revisions))
		for id, revs := range m.Revisions {
			revisions[id] = append([]core.Revision(nil), revs...)
		}
		stones := make([]core.Tombstone, 0, len(m.Stones))
		want := make(map[string]bool, len(req.IDs))
		for _, id := range req.IDs {
			want[id] = true
		}
		for _, stone := range m.Stones {
			if len(want) > 0 && !want[stone.NoteID] {
				continue
			}
			if req.Filter.Project == "" || stone.Project == req.Filter.Project {
				stones = append(stones, stone)
			}
		}
		m.Mu.RUnlock()

		sort.Slice(stones, func(i, j int) bool { return stones[i].NoteID < stones[j].NoteID })
		for _, n := range notes {
			batch := core.ExportBatch{Notes: []core.Note{n}}
			if req.IncludeHistory {
				batch.Revisions = revisions[n.ID]
			}
			if !yield(batch, nil) {
				return
			}
		}
		if !req.IncludeHistory {
			return
		}
		for _, stone := range stones {
			if !yield(core.ExportBatch{
				Tombstones: []core.Tombstone{stone},
				Revisions:  revisions[stone.NoteID],
			}, nil) {
				return
			}
		}
		// Exact-ID history exports include streams whose live note and
		// tombstone are both absent (e.g. after retention cleanup).
		if len(req.IDs) > 0 {
			for _, id := range req.IDs {
				found := false
				for _, n := range notes {
					if n.ID == id {
						found = true
						break
					}
				}
				if found {
					continue
				}
				for _, stone := range stones {
					if stone.NoteID == id {
						found = true
						break
					}
				}
				if found || len(revisions[id]) == 0 {
					continue
				}
				if !yield(core.ExportBatch{Revisions: revisions[id]}, nil) {
					return
				}
			}
		}
	}
}

func (m *Memory) SearchTitles(_ context.Context, prefix, project string, limit int) ([]core.TitleEntry, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	needle := strings.ToLower(prefix)
	out := make([]core.TitleEntry, 0, limit)
	for _, n := range m.Notes {
		if project != "" && n.Project != project {
			continue
		}
		if needle != "" && !strings.HasPrefix(strings.ToLower(n.Title), needle) {
			continue
		}
		out = append(out, core.TitleEntry{ID: n.ID, Project: n.Project, Title: n.Title})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Title != out[j].Title {
			return out[i].Title < out[j].Title
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *Memory) Ping(context.Context) error { return nil }

func (m *Memory) Close() error { return nil }

// ListRevisions returns a note's content history newest first.
func (m *Memory) ListRevisions(_ context.Context, noteID string, limit int) ([]core.Revision, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	revs := append([]core.Revision(nil), m.Revisions[noteID]...)
	sort.Slice(revs, func(i, j int) bool { return revs[i].Revision > revs[j].Revision })
	if limit > 0 && len(revs) > limit {
		revs = revs[:limit]
	}
	return revs, nil
}

func (m *Memory) ListRevisionsBefore(_ context.Context, noteID string, before int64, limit int) ([]core.Revision, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	var out []core.Revision
	for _, rev := range m.Revisions[noteID] {
		if before <= 0 || rev.Revision < before {
			out = append(out, rev)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Revision > out[j].Revision })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *Memory) ListRevisionsAfter(_ context.Context, noteID string, after int64, limit int) ([]core.Revision, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	var out []core.Revision
	for _, rev := range m.Revisions[noteID] {
		if rev.Revision > after {
			out = append(out, rev)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Revision < out[j].Revision })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *Memory) GetRevision(_ context.Context, noteID string, revision int64) (*core.Revision, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	var found *core.Revision
	for i := range m.Revisions[noteID] {
		rev := m.Revisions[noteID][i]
		if revision <= 0 || rev.Revision == revision {
			if found == nil || rev.Revision > found.Revision {
				cp := rev
				found = &cp
			}
		}
	}
	return found, nil
}

func (m *Memory) ListTombstones(_ context.Context, limit int) ([]core.Tombstone, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	out := make([]core.Tombstone, 0, len(m.Stones))
	for _, stone := range m.Stones {
		out = append(out, stone)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeletedAt.After(out[j].DeletedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *Memory) ListTombstonesAfter(_ context.Context, afterNoteID string, limit int) ([]core.Tombstone, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	var out []core.Tombstone
	for _, stone := range m.Stones {
		if stone.NoteID > afterNoteID {
			out = append(out, stone)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NoteID < out[j].NoteID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *Memory) GetTombstone(_ context.Context, noteID string) (*core.Tombstone, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	stone, ok := m.Stones[noteID]
	if !ok {
		return nil, nil
	}
	return &stone, nil
}

func (m *Memory) PurgeRevisions(_ context.Context, before time.Time) (int, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	removed := 0
	for id, revs := range m.Revisions {
		latest := int64(0)
		for _, rev := range revs {
			if rev.Revision > latest {
				latest = rev.Revision
			}
		}
		stoneRev := int64(0)
		if stone, ok := m.Stones[id]; ok {
			stoneRev = stone.Revision
		}
		kept := revs[:0]
		for _, rev := range revs {
			if rev.RecordedAt.Before(before) && rev.Revision != latest && rev.Revision != stoneRev {
				removed++
				continue
			}
			kept = append(kept, rev)
		}
		m.Revisions[id] = kept
	}
	return removed, nil
}

func (m *Memory) CountPurgeRevisions(ctx context.Context, before time.Time) (int, error) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	count := 0
	for id, revs := range m.Revisions {
		latest := int64(0)
		for _, rev := range revs {
			if rev.Revision > latest {
				latest = rev.Revision
			}
		}
		stoneRev := int64(0)
		if stone, ok := m.Stones[id]; ok {
			stoneRev = stone.Revision
		}
		for _, rev := range revs {
			if rev.RecordedAt.Before(before) && rev.Revision != latest && rev.Revision != stoneRev {
				count++
			}
		}
	}
	return count, nil
}

func (m *Memory) ReplaceHistory(_ context.Context, noteID string, revisions []core.Revision, tombstone *core.Tombstone) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	m.init()
	ordered, err := core.NormalizeRevisionHistory(noteID, revisions, tombstone)
	if err != nil {
		return err
	}
	delete(m.Notes, noteID)
	delete(m.Stones, noteID)
	m.Revisions[noteID] = append([]core.Revision(nil), ordered...)
	if tombstone != nil {
		m.Stones[noteID] = *tombstone
		return nil
	}
	last := ordered[len(ordered)-1]
	m.Notes[noteID] = core.Note{
		ID: noteID, Project: last.Project, Title: last.Title, Body: last.Body,
		Frontmatter: last.Frontmatter, Tags: last.Tags, Links: last.Links,
		ContentHash: last.ContentHash, Created: last.Created, Updated: last.Updated,
	}
	return nil
}

// MatchesFilter mirrors the store's structured filter semantics for in-memory
// implementations and contract checks.
func MatchesFilter(n core.Note, f core.NoteFilter) bool {
	if f.Project != "" && n.Project != f.Project {
		return false
	}
	for _, want := range f.Tags {
		found := false
		for _, tag := range n.Tags {
			if tag == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if f.CreatedAfter != nil && n.Created.Before(*f.CreatedAfter) {
		return false
	}
	if f.CreatedBefore != nil && n.Created.After(*f.CreatedBefore) {
		return false
	}
	if f.UpdatedAfter != nil && n.Updated.Before(*f.UpdatedAfter) {
		return false
	}
	if f.UpdatedBefore != nil && n.Updated.After(*f.UpdatedBefore) {
		return false
	}
	for key, want := range f.Metadata {
		got, ok := n.Frontmatter[key]
		if !ok || fmt.Sprint(got) != fmt.Sprint(want) {
			return false
		}
	}
	return true
}

func Cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
