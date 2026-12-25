package portability

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

func TestJSONLRoundTrip(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	recs := []Record{
		{
			Version: FormatVersion, ID: "alpha", Title: "Alpha", Body: "hello [[Beta]]",
			Frontmatter: map[string]any{"type": "decision"}, Tags: []string{"x"},
			Created: created, Updated: created,
		},
		{
			Version: FormatVersion, ID: "beta", Title: "Beta", Body: "line one\nline two",
			Created: created, Updated: created,
		},
	}
	var buf bytes.Buffer
	if err := WriteJSONL(&buf, recs); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := ReadJSONL(&buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(got) != 2 || got[0].ID != "alpha" || got[1].Body != "line one\nline two" {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	if got[0].Frontmatter["type"] != "decision" || got[0].Tags[0] != "x" {
		t.Fatalf("metadata lost: %+v", got[0])
	}
}

func TestReadJSONLRejectsBadRecords(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"malformed", "{not json}\n", "line 1"},
		{"unknown field", `{"version":1,"id":"x","title":"t","body":"b","created":"2026-01-01T00:00:00Z","updated":"2026-01-01T00:00:00Z","surprise":1}` + "\n", "unknown field"},
		{"missing id", `{"version":1,"title":"t","body":"b"}` + "\n", "id is required"},
		{"bad version", `{"version":99,"id":"x","title":"t","body":"b"}` + "\n", "unsupported export version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ReadJSONL(strings.NewReader(tc.in))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestMarkdownRoundTripPreservesBody(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	body := "---\ntype: decision\ntags: [a, b]\n---\n# Heading\n\nText.\n"
	recs := []Record{{
		Version: FormatVersion, ID: "proj/note", Project: "proj", Title: "Note",
		Body: body, Frontmatter: map[string]any{"type": "decision", "tags": []any{"a", "b"}},
		Tags: []string{"a", "b"}, Created: created, Updated: created,
	}}
	bundle := Markdown(recs)
	got, err := RecordsFromMarkdownBundle(bundle)
	if err != nil {
		t.Fatalf("from bundle: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d records", len(got))
	}
	// Markdown emits frontmatter when present; for a body that already
	// carries YAML, the exported file is not double-wrapped.
	if got[0].Body != body {
		t.Fatalf("body changed:\n got %q\nwant %q", got[0].Body, body)
	}
	if got[0].Project != "proj" || got[0].Title != "Note" {
		t.Fatalf("manifest metadata lost: %+v", got[0])
	}
	if len(got[0].Tags) != 2 || got[0].Tags[0] != "a" {
		t.Fatalf("tags = %v", got[0].Tags)
	}
}

type fakeEmbedder struct{}

func (fakeEmbedder) Model() string { return "fake" }
func (fakeEmbedder) Embed(context.Context, string) ([]float32, error) {
	return []float32{1, 0}, nil
}

type memStore struct {
	notes map[string]core.Note
}

func newMem() *memStore { return &memStore{notes: map[string]core.Note{}} }

func (m *memStore) Upsert(_ context.Context, n core.Note) error { m.notes[n.ID] = n; return nil }
func (m *memStore) UpsertTx(_ context.Context, _ core.Tx, n core.Note) error {
	m.notes[n.ID] = n
	return nil
}
func (m *memStore) BeginTx(context.Context) (core.Tx, error) { return nil, nil }
func (m *memStore) Get(_ context.Context, id string) (*core.Note, error) {
	n, ok := m.notes[id]
	if !ok {
		return nil, nil
	}
	return &n, nil
}
func (m *memStore) Delete(_ context.Context, id string) error { delete(m.notes, id); return nil }
func (m *memStore) List(context.Context, string, int, int) ([]core.Note, error) {
	return nil, nil
}
func (m *memStore) ListFiltered(context.Context, core.ListQuery) ([]core.Note, error) {
	return nil, nil
}
func (m *memStore) ListAfter(context.Context, string, int) ([]core.Note, error) {
	return nil, nil
}
func (m *memStore) Count(context.Context) (int, error) { return len(m.notes), nil }
func (m *memStore) MissingVectorIDs(context.Context) ([]string, error) {
	return nil, nil
}
func (m *memStore) EmbeddingState(context.Context) (core.EmbeddingState, error) {
	return core.EmbeddingState{}, nil
}
func (m *memStore) SetEmbeddingState(context.Context, string, int64) error { return nil }
func (m *memStore) Stats(context.Context) (core.Stats, error)              { return core.Stats{}, nil }
func (m *memStore) SearchSemantic(context.Context, string, []float32, int) ([]core.SearchHit, error) {
	return nil, nil
}
func (m *memStore) KeywordSearch(context.Context, string, string, int) ([]core.Note, error) {
	return nil, nil
}
func (m *memStore) SearchSemanticFiltered(context.Context, core.NoteFilter, []float32, int) ([]core.SearchHit, error) {
	return nil, nil
}
func (m *memStore) KeywordSearchFiltered(context.Context, core.NoteFilter, string, int) ([]core.Note, error) {
	return nil, nil
}
func (m *memStore) Backlinks(context.Context, string, string) ([]core.Backlink, error) {
	return nil, nil
}
func (m *memStore) Close() error { return nil }

func TestImporterPoliciesAndTimestamps(t *testing.T) {
	created := time.Date(2020, 5, 6, 7, 8, 9, 0, time.UTC)
	rec := Record{
		Version: FormatVersion, ID: "same", Title: "Imported", Body: "body",
		Created: created, Updated: created,
	}
	eng := core.NewEngine(newMem(), fakeEmbedder{})
	imp := NewImporter(eng)

	res, err := imp.Import(context.Background(), []Record{rec}, ImportOptions{Policy: PolicySkip})
	if err != nil || res.Imported != 1 {
		t.Fatalf("first import: %+v, %v", res, err)
	}
	got, _ := eng.Read(context.Background(), "same")
	if !got.Created.Equal(created) || !got.Updated.Equal(created) {
		t.Fatalf("timestamps not preserved: created=%v updated=%v", got.Created, got.Updated)
	}

	res, err = imp.Import(context.Background(), []Record{rec}, ImportOptions{Policy: PolicySkip})
	if err != nil || res.Skipped != 1 {
		t.Fatalf("skip: %+v, %v", res, err)
	}

	res, err = imp.Import(context.Background(), []Record{rec}, ImportOptions{Policy: PolicyFail})
	if err == nil || res.Failed != 1 {
		t.Fatalf("fail: %+v, %v", res, err)
	}

	res, err = imp.Import(context.Background(), []Record{rec}, ImportOptions{Policy: PolicyOverwrite})
	if err != nil || res.Imported != 1 {
		t.Fatalf("overwrite: %+v, %v", res, err)
	}
}

func TestImporterDryRun(t *testing.T) {
	eng := core.NewEngine(newMem(), fakeEmbedder{})
	res, err := NewImporter(eng).Import(context.Background(), []Record{{
		Version: FormatVersion, ID: "new", Title: "New", Body: "b",
	}}, ImportOptions{Policy: PolicySkip, DryRun: true})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !res.DryRun || res.Would["imported"] != 1 {
		t.Fatalf("dry run result: %+v", res)
	}
	if n, _ := eng.Read(context.Background(), "new"); n != nil {
		t.Fatal("dry run wrote a note")
	}
}

// historyMem implements the optional history capability so portability's
// exact-restore path can be exercised without Postgres.
type historyMem struct {
	*memStore
	revisions map[string][]core.Revision
	stones    map[string]core.Tombstone
}

func newHistoryMem() *historyMem {
	return &historyMem{
		memStore:  newMem(),
		revisions: map[string][]core.Revision{},
		stones:    map[string]core.Tombstone{},
	}
}

func (s *historyMem) ListRevisions(_ context.Context, noteID string, limit int) ([]core.Revision, error) {
	revs := s.revisions[noteID]
	out := make([]core.Revision, 0, len(revs))
	for i := len(revs) - 1; i >= 0; i-- {
		out = append(out, revs[i])
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, nil
}

func (s *historyMem) ListRevisionsBefore(_ context.Context, noteID string, before int64, limit int) ([]core.Revision, error) {
	revs := s.revisions[noteID]
	out := make([]core.Revision, 0, len(revs))
	for i := len(revs) - 1; i >= 0; i-- {
		if before > 0 && revs[i].Revision >= before {
			continue
		}
		out = append(out, revs[i])
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, nil
}

func (s *historyMem) ListRevisionsAfter(_ context.Context, noteID string, after int64, limit int) ([]core.Revision, error) {
	revs := s.revisions[noteID]
	out := make([]core.Revision, 0, len(revs))
	for _, rev := range revs {
		if rev.Revision <= after {
			continue
		}
		out = append(out, rev)
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, nil
}

func (s *historyMem) GetRevision(_ context.Context, noteID string, revision int64) (*core.Revision, error) {
	revs := s.revisions[noteID]
	for i := len(revs) - 1; i >= 0; i-- {
		if revision <= 0 || revs[i].Revision == revision {
			rev := revs[i]
			return &rev, nil
		}
	}
	return nil, nil
}

func (s *historyMem) ListTombstones(_ context.Context, limit int) ([]core.Tombstone, error) {
	out := make([]core.Tombstone, 0, len(s.stones))
	for _, stone := range s.stones {
		out = append(out, stone)
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *historyMem) ListTombstonesAfter(_ context.Context, after string, limit int) ([]core.Tombstone, error) {
	out := make([]core.Tombstone, 0, len(s.stones))
	for _, stone := range s.stones {
		if stone.NoteID > after {
			out = append(out, stone)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NoteID < out[j].NoteID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *historyMem) GetTombstone(_ context.Context, noteID string) (*core.Tombstone, error) {
	stone, ok := s.stones[noteID]
	if !ok {
		return nil, nil
	}
	return &stone, nil
}

func (s *historyMem) PurgeRevisions(context.Context, time.Time) (int, error) { return 0, nil }

func (s *historyMem) ReplaceHistory(_ context.Context, noteID string, revisions []core.Revision, tombstone *core.Tombstone) error {
	ordered := append([]core.Revision(nil), revisions...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Revision < ordered[j].Revision })
	for i, rev := range ordered {
		if rev.NoteID != noteID || rev.Revision <= 0 {
			return fmt.Errorf("invalid revision for %q", noteID)
		}
		if i > 0 && ordered[i-1].Revision == rev.Revision {
			return fmt.Errorf("duplicate revision %d", rev.Revision)
		}
	}
	if tombstone != nil {
		if ordered[len(ordered)-1].Revision != tombstone.Revision {
			return fmt.Errorf("tombstone revision mismatch")
		}
		delete(s.notes, noteID)
		s.stones[noteID] = *tombstone
	} else {
		last := ordered[len(ordered)-1]
		s.notes[noteID] = core.Note{
			ID: noteID, Project: last.Project, Title: last.Title, Body: last.Body,
			Frontmatter: last.Frontmatter, Tags: last.Tags, Links: last.Links,
			ContentHash: last.ContentHash, Created: last.Created, Updated: last.Updated,
		}
		delete(s.stones, noteID)
	}
	s.revisions[noteID] = ordered
	return nil
}

func TestImporterRestoresExactHistoryAndTombstone(t *testing.T) {
	created := time.Date(2025, 2, 3, 4, 5, 6, 0, time.UTC)
	updated := created.Add(time.Hour)
	deleted := created.Add(2 * time.Hour)
	records := []Record{
		{
			Version: FormatVersion, Kind: KindRevision, ID: "proj/live", Project: "proj",
			Title: "Live", Body: "one", Created: created, Updated: created,
			Revision: 1, Op: core.RevisionCreate, RecordedAt: &created,
		},
		{
			Version: FormatVersion, Kind: KindRevision, ID: "proj/live", Project: "proj",
			Title: "Live", Body: "two", Created: created, Updated: updated,
			Revision: 2, Op: core.RevisionUpdate, RecordedAt: &updated,
		},
		{
			Version: FormatVersion, Kind: KindRevision, ID: "gone", Project: "proj",
			Title: "Gone", Body: "recoverable", Created: created, Updated: created,
			Revision: 1, Op: core.RevisionCreate, RecordedAt: &created,
		},
		{
			Version: FormatVersion, Kind: KindRevision, ID: "gone", Project: "proj",
			Title: "Gone", Body: "recoverable", Created: created, Updated: deleted,
			Revision: 2, Op: core.RevisionDelete, RecordedAt: &deleted,
		},
		{
			Version: FormatVersion, Kind: KindTombstone, ID: "gone", Project: "proj",
			Title: "Gone", Revision: 2, DeletedAt: &deleted,
		},
	}

	eng := core.NewEngine(newHistoryMem(), fakeEmbedder{})
	res, err := NewImporter(eng).Import(context.Background(), records, ImportOptions{})
	if err != nil {
		t.Fatalf("import history: %v", err)
	}
	if res.Imported != 2 || res.Failed != 0 || res.Skipped != 0 {
		t.Fatalf("result = %+v", res)
	}

	live, err := eng.Read(context.Background(), "proj/live")
	if err != nil || live == nil {
		t.Fatalf("read live: %+v, %v", live, err)
	}
	if live.Body != "two" || !live.Created.Equal(created) || !live.Updated.Equal(updated) {
		t.Fatalf("restored live = %+v", live)
	}
	revs, err := eng.History(context.Background(), "proj/live", 0)
	if err != nil || len(revs) != 2 {
		t.Fatalf("live history = %+v, %v", revs, err)
	}
	if revs[0].Revision != 2 || revs[1].Revision != 1 {
		t.Fatalf("revision numbers not preserved: %+v", revs)
	}

	stones, err := eng.Tombstones(context.Background(), 0)
	if err != nil || len(stones) != 1 {
		t.Fatalf("tombstones = %+v, %v", stones, err)
	}
	if stones[0].NoteID != "gone" || stones[0].Revision != 2 || !stones[0].DeletedAt.Equal(deleted) {
		t.Fatalf("tombstone = %+v", stones[0])
	}
	if n, _ := eng.Read(context.Background(), "gone"); n != nil {
		t.Fatalf("deleted note was resurrected: %+v", n)
	}
	last, err := eng.Revision(context.Background(), "gone", 0)
	if err != nil || last == nil || last.Revision != 2 || last.Op != core.RevisionDelete {
		t.Fatalf("deleted revision = %+v, %v", last, err)
	}
}

func TestMarkdownHistoryRoundTrip(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	records := []Record{
		{
			Version: FormatVersion, Kind: KindRevision, ID: "p/n", Project: "p",
			Title: "One", Body: "first", Revision: 1, Op: core.RevisionCreate,
			Created: created, Updated: created, RecordedAt: &created,
		},
		{
			Version: FormatVersion, Kind: KindRevision, ID: "p/n", Project: "p",
			Title: "Two", Body: "second", Revision: 2, Op: core.RevisionUpdate,
			Created: created, Updated: created.Add(time.Hour), RecordedAt: timePtr(created.Add(time.Hour)),
		},
	}
	bundle := Markdown(records)
	got, err := RecordsFromMarkdownBundle(bundle)
	if err != nil {
		t.Fatalf("from bundle: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("records = %d, want 2", len(got))
	}
	for i, want := range records {
		if got[i].ID != want.ID || got[i].Revision != want.Revision || got[i].Op != want.Op {
			t.Errorf("record %d = %+v", i, got[i])
		}
		if RecordKind(got[i]) != KindRevision {
			t.Errorf("record %d kind = %q, want revision", i, RecordKind(got[i]))
		}
		if got[i].Body != want.Body || got[i].Title != want.Title {
			t.Errorf("record %d content changed: %+v", i, got[i])
		}
	}
}

func timePtr(t time.Time) *time.Time { return &t }

func TestImporterSkipsOrdinaryNoteOverDeletedTarget(t *testing.T) {
	st := newHistoryMem()
	st.revisions["gone"] = []core.Revision{{
		NoteID: "gone", Revision: 1, Op: core.RevisionDelete, Title: "Gone", Body: "deleted",
	}}
	st.stones["gone"] = core.Tombstone{NoteID: "gone", Revision: 1, Title: "Gone"}
	eng := core.NewEngine(st, fakeEmbedder{})

	res, err := NewImporter(eng).Import(context.Background(), []Record{{
		Version: FormatVersion, ID: "gone", Title: "Gone", Body: "resurrected",
	}}, ImportOptions{Policy: PolicySkip})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if res.Imported != 0 || res.Skipped != 1 {
		t.Fatalf("result = %+v, want one skipped record", res)
	}
	if n, _ := eng.Read(context.Background(), "gone"); n != nil {
		t.Fatalf("skip resurrected deleted note: %+v", n)
	}
}

func TestImporterValidatesHistoryBeforeDryRun(t *testing.T) {
	eng := core.NewEngine(newHistoryMem(), fakeEmbedder{})
	res, err := NewImporter(eng).Import(context.Background(), []Record{
		{
			Version: FormatVersion, Kind: KindRevision, ID: "broken",
			Title: "Broken", Body: "deleted", Revision: 1, Op: core.RevisionDelete,
		},
	}, ImportOptions{DryRun: true})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if res.Failed != 1 || len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Err, "requires a tombstone") {
		t.Fatalf("result = %+v, want tombstone validation error", res)
	}
	if res.Would["imported"] != 0 {
		t.Fatalf("dry run counted malformed history as importable: %+v", res.Would)
	}
}

func TestImporterRejectsMixedNoteAndHistoryRecords(t *testing.T) {
	eng := core.NewEngine(newHistoryMem(), fakeEmbedder{})
	res, err := NewImporter(eng).Import(context.Background(), []Record{
		{Version: FormatVersion, Kind: KindNote, ID: "same", Title: "Same", Body: "note"},
		{
			Version: FormatVersion, Kind: KindRevision, ID: "same",
			Title: "Same", Body: "revision", Revision: 1, Op: core.RevisionCreate,
		},
	}, ImportOptions{})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if res.Failed != 1 || len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Err, "mixed note and history") {
		t.Fatalf("result = %+v, want mixed-record error", res)
	}
	if n, _ := eng.Read(context.Background(), "same"); n != nil {
		t.Fatalf("mixed import wrote note: %+v", n)
	}
}

func TestImporterFallbackRejectsDeletedHistory(t *testing.T) {
	// memStore has no history support. A deleted stream must not be replayed
	// as live content there.
	eng := core.NewEngine(newMem(), fakeEmbedder{})
	deleted := time.Now().UTC()
	res, err := NewImporter(eng).Import(context.Background(), []Record{
		{
			Version: FormatVersion, Kind: KindRevision, ID: "gone",
			Title: "Gone", Body: "deleted", Revision: 1, Op: core.RevisionDelete,
		},
		{
			Version: FormatVersion, Kind: KindTombstone, ID: "gone",
			Title: "Gone", Revision: 1, DeletedAt: &deleted,
		},
	}, ImportOptions{})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if res.Failed != 1 || !strings.Contains(res.Errors[0].Err, "history-capable store") {
		t.Fatalf("result = %+v, want history capability error", res)
	}
	if n, _ := eng.Read(context.Background(), "gone"); n != nil {
		t.Fatalf("fallback resurrected deleted note: %+v", n)
	}
}
