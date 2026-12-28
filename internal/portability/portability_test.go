package portability

import (
	"bytes"
	"context"
	"errors"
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

// --- additional deterministic coverage for constructors and validation ---

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, fmt.Errorf("write failed") }

type dataThenErrorReader struct{ data []byte }

func (r *dataThenErrorReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, fmt.Errorf("read failed")
}

// failingYAMLMarshaler exercises Markdown's JSON fallback for metadata that
// cannot be represented as YAML.
type failingYAMLMarshaler struct{}

func (failingYAMLMarshaler) MarshalYAML() (any, error) {
	return nil, fmt.Errorf("yaml marshal failed")
}

type errorStore struct {
	*memStore
	getErr    error
	upsertErr error
}

func (s *errorStore) Get(ctx context.Context, id string) (*core.Note, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.memStore.Get(ctx, id)
}

func (s *errorStore) Upsert(ctx context.Context, n core.Note) error {
	if s.upsertErr != nil {
		return s.upsertErr
	}
	return s.memStore.Upsert(ctx, n)
}

type revisionErrorStore struct {
	*memStore
	err error
}

func (s *revisionErrorStore) ListRevisions(context.Context, string, int) ([]core.Revision, error) {
	return nil, nil
}

func (s *revisionErrorStore) GetRevision(context.Context, string, int64) (*core.Revision, error) {
	return nil, s.err
}

func (s *revisionErrorStore) ListTombstones(context.Context, int) ([]core.Tombstone, error) {
	return nil, nil
}

func (s *revisionErrorStore) PurgeRevisions(context.Context, time.Time) (int, error) {
	return 0, nil
}

type replaceErrorStore struct {
	*historyMem
	err error
}

func (s *replaceErrorStore) ReplaceHistory(context.Context, string, []core.Revision, *core.Tombstone) error {
	return s.err
}

type reindexErrorStore struct{ *historyMem }

func (s *reindexErrorStore) Upsert(context.Context, core.Note) error {
	return fmt.Errorf("reindex upsert failed")
}

func TestRecordConstructors(t *testing.T) {
	created := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
	updated := created.Add(time.Hour)
	recorded := updated.Add(time.Hour)
	deleted := recorded.Add(time.Hour)

	n := core.Note{
		ID: "proj/note", Project: "proj", Title: "Note", Body: "body",
		Frontmatter: map[string]any{"type": "decision"}, Tags: []string{"a"},
		Links: []string{"proj/other"}, ContentHash: "hash",
		Created: created, Updated: updated,
	}
	nr := NoteRecord(n)
	if nr.Version != FormatVersion || nr.Kind != KindNote || nr.ID != n.ID ||
		nr.Project != n.Project || nr.Title != n.Title || nr.Body != n.Body ||
		nr.ContentHash != "hash" || !nr.Created.Equal(created) || !nr.Updated.Equal(updated) {
		t.Fatalf("NoteRecord = %+v", nr)
	}
	if nr.Frontmatter["type"] != "decision" || len(nr.Tags) != 1 || len(nr.Links) != 1 {
		t.Fatalf("NoteRecord metadata = %+v", nr)
	}

	rev := core.Revision{
		NoteID: "proj/note", Revision: 7, Op: core.RevisionUpdate, Project: "proj",
		Title: "Note", Body: "body", Frontmatter: n.Frontmatter, Tags: n.Tags,
		Links: n.Links, ContentHash: "hash", Created: created, Updated: updated,
		RecordedAt: recorded,
	}
	rr := RevisionRecord(rev)
	if rr.Version != FormatVersion || rr.Kind != KindRevision || rr.ID != rev.NoteID ||
		rr.Revision != 7 || rr.Op != core.RevisionUpdate || rr.RecordedAt == nil ||
		!rr.RecordedAt.Equal(recorded) {
		t.Fatalf("RevisionRecord = %+v", rr)
	}
	rev.RecordedAt = time.Time{}
	if zero := RevisionRecord(rev); zero.RecordedAt != nil {
		t.Fatalf("zero RecordedAt should stay nil: %+v", zero.RecordedAt)
	}

	tr := TombstoneRecord(core.Tombstone{
		NoteID: "gone", Project: "proj", Title: "Gone", Revision: 3, DeletedAt: deleted,
	})
	if tr.Version != FormatVersion || tr.Kind != KindTombstone || tr.ID != "gone" ||
		tr.Project != "proj" || tr.Title != "Gone" || tr.Revision != 3 ||
		tr.DeletedAt == nil || !tr.DeletedAt.Equal(deleted) {
		t.Fatalf("TombstoneRecord = %+v", tr)
	}
}

func TestRecordKindAndValidateKind(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name string
		rec  Record
		want string
	}{
		{"explicit note", Record{Kind: KindNote}, KindNote},
		{"explicit revision", Record{Kind: KindRevision}, KindRevision},
		{"explicit tombstone", Record{Kind: KindTombstone}, KindTombstone},
		{"legacy note", Record{}, KindNote},
		{"legacy tombstone", Record{DeletedAt: &now}, KindTombstone},
		{"legacy revision by number", Record{Revision: 2}, KindRevision},
		{"legacy revision by op", Record{Op: core.RevisionPatch}, KindRevision},
		{"unknown", Record{Kind: "mystery"}, "mystery"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RecordKind(tc.rec); got != tc.want {
				t.Fatalf("RecordKind = %q, want %q", got, tc.want)
			}
			err := ValidateKind(tc.rec)
			switch tc.want {
			case KindNote, KindRevision, KindTombstone:
				if err != nil {
					t.Fatalf("ValidateKind: %v", err)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), "unknown record kind") {
					t.Fatalf("ValidateKind = %v, want unknown kind", err)
				}
			}
		})
	}
}

func TestValidateRecordBranches(t *testing.T) {
	now := time.Now().UTC()
	base := func() Record {
		return Record{
			Version: FormatVersion, Kind: KindNote, ID: "proj/note",
			Project: "proj", Title: "Title", Body: "body", Tags: []string{"tag"},
		}
	}
	manyTags := make([]string, core.MaxTags+1)
	for i := range manyTags {
		manyTags[i] = "tag"
	}
	cases := []struct {
		name   string
		mutate func(*Record)
		want   string
	}{
		{"valid", func(*Record) {}, ""},
		{"version zero accepted", func(r *Record) { r.Version = 0 }, ""},
		{"unsupported version", func(r *Record) { r.Version = 2 }, "unsupported export version"},
		{"missing id", func(r *Record) { r.ID = "  " }, "id is required"},
		{"invalid id", func(r *Record) { r.ID = "bad id" }, "invalid id"},
		{"long id", func(r *Record) { r.ID = strings.Repeat("a", core.MaxIDLen+1) }, "invalid id"},
		{"invalid project", func(r *Record) { r.Project = "bad project" }, "invalid project"},
		{"note with revision", func(r *Record) { r.Revision = 1 }, "note record must not carry a revision"},
		{"note with op", func(r *Record) { r.Op = core.RevisionCreate }, "note record must not carry an op"},
		{"note with deleted_at", func(r *Record) { r.DeletedAt = &now }, "note record must not carry deleted_at"},
		{"revision missing number", func(r *Record) { r.Kind = KindRevision; r.Op = core.RevisionCreate }, "revision must be positive"},
		{"revision invalid op", func(r *Record) { r.Kind = KindRevision; r.Revision = 1; r.Op = "bogus" }, "invalid revision op"},
		{"revision with deleted_at", func(r *Record) { r.Kind = KindRevision; r.Revision = 1; r.Op = core.RevisionCreate; r.DeletedAt = &now }, "revision record must not carry deleted_at"},
		{"tombstone missing revision", func(r *Record) { r.Kind = KindTombstone; r.DeletedAt = &now }, "tombstone revision must be positive"},
		{"tombstone missing deleted_at", func(r *Record) { r.Kind = KindTombstone; r.Revision = 1 }, "tombstone deleted_at is required"},
		{"unknown kind", func(r *Record) { r.Kind = "mystery" }, "unknown record kind"},
		{"missing title", func(r *Record) { r.Title = "  " }, "title is required"},
		{"long title", func(r *Record) { r.Title = strings.Repeat("t", core.MaxTitleLen+1) }, "title exceeds"},
		{"long project", func(r *Record) { r.Project = strings.Repeat("p", core.MaxProjectLen+1) }, "project exceeds"},
		{"too many tags", func(r *Record) { r.Tags = manyTags }, "too many tags"},
		{"empty tag", func(r *Record) { r.Tags = []string{" "} }, "tags must not be empty"},
		{"long tag", func(r *Record) { r.Tags = []string{strings.Repeat("t", core.MaxTagLen+1)} }, "exceeds"},
		{"large body", func(r *Record) { r.Body = strings.Repeat("x", core.MaxBodyLen+1) }, "body exceeds"},
		{"invalid utf8 body", func(r *Record) { r.Body = string([]byte{'a', 0xff}) }, "body is not valid UTF-8"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := base()
			tc.mutate(&rec)
			err := ValidateRecord(rec)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("ValidateRecord: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestParsePolicy(t *testing.T) {
	cases := []struct {
		in      string
		want    ConflictPolicy
		wantErr bool
	}{
		{"", PolicySkip, false},
		{"  ", PolicySkip, false},
		{"skip", PolicySkip, false},
		{" OVERWRITE ", PolicyOverwrite, false},
		{"Fail", PolicyFail, false},
		{"bogus", "", true},
	}
	for _, tc := range cases {
		got, err := ParsePolicy(tc.in)
		if tc.wantErr {
			if err == nil || !strings.Contains(err.Error(), "unknown conflict policy") {
				t.Fatalf("ParsePolicy(%q) err = %v", tc.in, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("ParsePolicy(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

func TestWriteJSONLDefaultsVersionAndErrors(t *testing.T) {
	rec := Record{ID: "x", Title: "X", Body: "body"}
	var buf bytes.Buffer
	if err := WriteJSONL(&buf, []Record{rec}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if !strings.Contains(buf.String(), `"version":1`) {
		t.Fatalf("version not defaulted: %q", buf.String())
	}
	got, err := ReadJSONL(strings.NewReader("\n  \n" + strings.TrimSpace(buf.String()) + "\n"))
	if err != nil || len(got) != 1 || got[0].Version != FormatVersion {
		t.Fatalf("read defaulted: %+v, %v", got, err)
	}
	if err := WriteJSONL(failingWriter{}, []Record{rec}); err == nil {
		t.Fatal("expected writer error")
	}
}

func TestReadJSONLTrailingJSONAndScannerError(t *testing.T) {
	rec := Record{Version: FormatVersion, ID: "x", Title: "X", Body: "body"}
	var buf bytes.Buffer
	if err := WriteJSONL(&buf, []Record{rec}); err != nil {
		t.Fatalf("write: %v", err)
	}
	line := strings.TrimSpace(buf.String())
	if _, err := ReadJSONL(strings.NewReader(line + " {}\n")); err == nil ||
		!strings.Contains(err.Error(), "unexpected trailing JSON") {
		t.Fatalf("trailing JSON err = %v", err)
	}
	if _, err := ReadJSONL(&dataThenErrorReader{data: []byte(line + "\n")}); err == nil ||
		!strings.Contains(err.Error(), "read failed") {
		t.Fatalf("scanner err = %v", err)
	}
}

func TestHistoryRecordsErrors(t *testing.T) {
	now := time.Now().UTC()
	tomb := func(rev int64) Record {
		return Record{
			Version: FormatVersion, Kind: KindTombstone, ID: "x",
			Title: "X", Revision: rev, DeletedAt: &now,
		}
	}
	if _, _, err := historyRecords("x", []Record{tomb(1), tomb(2)}); err == nil ||
		!strings.Contains(err.Error(), "multiple tombstones") {
		t.Fatalf("multiple tombstones err = %v", err)
	}
	if _, _, err := historyRecords("x", []Record{NoteRecord(core.Note{
		ID: "x", Title: "X", Body: "body",
	})}); err == nil || !strings.Contains(err.Error(), "mixed note and history") {
		t.Fatalf("mixed record err = %v", err)
	}
	if _, _, err := historyRecords("x", []Record{{
		Version: FormatVersion, Kind: KindRevision, ID: "x",
		Title: "X", Body: "body", Revision: 1, Op: "bogus",
	}}); err == nil || !strings.Contains(err.Error(), "invalid revision op") {
		t.Fatalf("invalid record err = %v", err)
	}
}

func TestImportOneValidationAndStoreErrors(t *testing.T) {
	ctx := context.Background()
	valid := func() Record {
		return Record{Version: FormatVersion, ID: "x", Title: "X", Body: "body"}
	}

	t.Run("validation", func(t *testing.T) {
		eng := core.NewEngine(newMem(), fakeEmbedder{})
		res, err := NewImporter(eng).Import(ctx, []Record{{Version: FormatVersion, ID: "bad", Body: "body"}}, ImportOptions{})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if res.Failed != 1 || !strings.Contains(res.Errors[0].Err, "title is required") {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("read error", func(t *testing.T) {
		st := &errorStore{memStore: newMem(), getErr: fmt.Errorf("get failed")}
		eng := core.NewEngine(st, fakeEmbedder{})
		res, err := NewImporter(eng).Import(ctx, []Record{valid()}, ImportOptions{})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if res.Failed != 1 || !strings.Contains(res.Errors[0].Err, "get failed") {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("revision error", func(t *testing.T) {
		st := &revisionErrorStore{memStore: newMem(), err: fmt.Errorf("revision failed")}
		eng := core.NewEngine(st, fakeEmbedder{})
		res, err := NewImporter(eng).Import(ctx, []Record{valid()}, ImportOptions{})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if res.Failed != 1 || !strings.Contains(res.Errors[0].Err, "revision failed") {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("write error", func(t *testing.T) {
		st := &errorStore{memStore: newMem(), upsertErr: fmt.Errorf("upsert failed")}
		eng := core.NewEngine(st, fakeEmbedder{})
		res, err := NewImporter(eng).Import(ctx, []Record{valid()}, ImportOptions{})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if res.Failed != 1 || !strings.Contains(res.Errors[0].Err, "upsert failed") {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("dry run overwrite", func(t *testing.T) {
		st := newMem()
		st.notes["x"] = core.Note{ID: "x", Title: "Old", Body: "old"}
		eng := core.NewEngine(st, fakeEmbedder{})
		res, err := NewImporter(eng).Import(ctx, []Record{valid()}, ImportOptions{Policy: PolicyOverwrite, DryRun: true})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if res.Would["overwritten"] != 1 || res.Imported != 0 || res.Failed != 0 {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("dry run skip", func(t *testing.T) {
		st := newMem()
		st.notes["x"] = core.Note{ID: "x", Title: "Old", Body: "old"}
		eng := core.NewEngine(st, fakeEmbedder{})
		res, err := NewImporter(eng).Import(ctx, []Record{valid()}, ImportOptions{Policy: PolicySkip, DryRun: true})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if res.Would["skipped"] != 1 || res.Skipped != 1 {
			t.Fatalf("result = %+v", res)
		}
	})
}

func testHistoryRecord(id string, rev int64, op, body string, ts time.Time) Record {
	return Record{
		Version: FormatVersion, Kind: KindRevision, ID: id, Title: "Title",
		Body: body, Revision: rev, Op: op, Created: ts, Updated: ts, RecordedAt: &ts,
	}
}

func TestImportHistoryBranches(t *testing.T) {
	ctx := context.Background()
	ts := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	valid := func(id string) Record { return testHistoryRecord(id, 1, core.RevisionCreate, "one", ts) }

	t.Run("dry run import", func(t *testing.T) {
		eng := core.NewEngine(newHistoryMem(), fakeEmbedder{})
		res, err := NewImporter(eng).Import(ctx, []Record{valid("h")}, ImportOptions{DryRun: true})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if res.Would["imported"] != 1 || res.Imported != 0 {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("dry run overwrite", func(t *testing.T) {
		st := newHistoryMem()
		st.notes["h"] = core.Note{ID: "h", Title: "Old", Body: "old"}
		eng := core.NewEngine(st, fakeEmbedder{})
		res, err := NewImporter(eng).Import(ctx, []Record{valid("h")}, ImportOptions{Policy: PolicyOverwrite, DryRun: true})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if res.Would["overwritten"] != 1 {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("dry run skip", func(t *testing.T) {
		st := newHistoryMem()
		st.notes["h"] = core.Note{ID: "h", Title: "Old", Body: "old"}
		eng := core.NewEngine(st, fakeEmbedder{})
		res, err := NewImporter(eng).Import(ctx, []Record{valid("h")}, ImportOptions{Policy: PolicySkip, DryRun: true})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if res.Would["skipped"] != 1 || res.Skipped != 1 {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("fail policy stops on existing history", func(t *testing.T) {
		st := newHistoryMem()
		st.notes["h"] = core.Note{ID: "h", Title: "Old", Body: "old"}
		eng := core.NewEngine(st, fakeEmbedder{})
		res, err := NewImporter(eng).Import(ctx, []Record{valid("h")}, ImportOptions{Policy: PolicyFail})
		if err == nil || !strings.Contains(err.Error(), "note already exists") {
			t.Fatalf("err = %v, result = %+v", err, res)
		}
		if res.Failed != 1 {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("fallback replay", func(t *testing.T) {
		eng := core.NewEngine(newMem(), fakeEmbedder{})
		second := ts.Add(time.Hour)
		res, err := NewImporter(eng).Import(ctx, []Record{
			valid("legacy"),
			testHistoryRecord("legacy", 2, core.RevisionUpdate, "two", second),
		}, ImportOptions{})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if res.Imported != 2 || res.Failed != 0 {
			t.Fatalf("result = %+v", res)
		}
		n, _ := eng.Read(ctx, "legacy")
		if n == nil || n.Body != "two" {
			t.Fatalf("fallback note = %+v", n)
		}
	})

	t.Run("replace history error", func(t *testing.T) {
		st := &replaceErrorStore{historyMem: newHistoryMem(), err: fmt.Errorf("replace failed")}
		eng := core.NewEngine(st, fakeEmbedder{})
		res, err := NewImporter(eng).Import(ctx, []Record{valid("h")}, ImportOptions{})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if res.Failed != 1 || !strings.Contains(res.Errors[0].Err, "replace failed") {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("reindex error", func(t *testing.T) {
		st := &reindexErrorStore{historyMem: newHistoryMem()}
		eng := core.NewEngine(st, fakeEmbedder{})
		res, err := NewImporter(eng).Import(ctx, []Record{valid("h")}, ImportOptions{})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if res.Failed != 1 || !strings.Contains(res.Errors[0].Err, "reindex upsert failed") {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("noteExists revision error", func(t *testing.T) {
		st := &revisionErrorStore{memStore: newMem(), err: fmt.Errorf("revision lookup failed")}
		eng := core.NewEngine(st, fakeEmbedder{})
		res, err := NewImporter(eng).Import(ctx, []Record{valid("h")}, ImportOptions{})
		if err != nil {
			t.Fatalf("import: %v", err)
		}
		if res.Failed != 1 || !strings.Contains(res.Errors[0].Err, "revision lookup failed") {
			t.Fatalf("result = %+v", res)
		}
	})
}

func TestMarkdownFrontmatterEmissionAndFallback(t *testing.T) {
	created := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	rec := Record{
		Version: FormatVersion, ID: "proj/note", Project: "proj", Title: "Note",
		Body: "# Heading\n", Frontmatter: map[string]any{"type": "decision", "priority": 1},
		Tags: []string{"tag"}, Created: created, Updated: created,
	}
	bundle := Markdown([]Record{rec})
	name := "proj-note.md"
	file, ok := bundle.Files[name]
	if !ok {
		t.Fatalf("files = %v", bundle.Files)
	}
	if !strings.HasPrefix(file, "---\n") || !strings.Contains(file, "type: decision") ||
		!strings.HasSuffix(file, "---\n# Heading\n") {
		t.Fatalf("frontmatter file = %q", file)
	}
	if len(bundle.Manifest) != 1 {
		t.Fatalf("manifest = %+v", bundle.Manifest)
	}
	entry := bundle.Manifest[0]
	if entry.Path != name || entry.BodyFrontmatter || entry.Title != "Note" ||
		entry.Project != "proj" || !entry.Created.Equal(created) {
		t.Fatalf("manifest entry = %+v", entry)
	}

	fallback := Markdown([]Record{{
		ID: "fallback", Title: "Fallback", Body: "body",
		Frontmatter: map[string]any{"bad": failingYAMLMarshaler{}},
	}}).Files["fallback.md"]
	if !strings.HasPrefix(fallback, "---\n") || !strings.Contains(fallback, `{"bad":{}}`) ||
		!strings.HasSuffix(fallback, "---\nbody") {
		t.Fatalf("fallback file = %q", fallback)
	}

	crlfBody := "---\r\ntype: decision\r\n---\r\nbody\r\n"
	crlf := Markdown([]Record{{ID: "crlf", Title: "CRLF", Body: crlfBody, Frontmatter: map[string]any{"x": 1}}})
	if crlf.Files["crlf.md"] != crlfBody {
		t.Fatalf("body frontmatter was rewritten: %q", crlf.Files["crlf.md"])
	}
	if !crlf.Manifest[0].BodyFrontmatter {
		t.Fatal("CRLF body frontmatter not marked")
	}
}

func TestUniqueAndSafeFilenames(t *testing.T) {
	used := map[string]string{}
	first := uniqueFilename("same", 0, used)
	used[first] = ""
	second := uniqueFilename("same", 0, used)
	used[second] = ""
	third := uniqueFilename("same", 0, used)
	if first != "same.md" || second == first || third == second {
		t.Fatalf("names = %q, %q, %q", first, second, third)
	}
	if !strings.HasSuffix(third, "-2.md") {
		t.Fatalf("third collision name = %q", third)
	}

	used = map[string]string{}
	slash := uniqueFilename("a/b", 0, used)
	used[slash] = ""
	dash := uniqueFilename("a-b", 0, used)
	if slash != "a-b.md" || dash == slash || !strings.HasPrefix(dash, "a-b-") {
		t.Fatalf("normalized collision names = %q, %q", slash, dash)
	}

	if got := safeFilename("///"); got != "note" {
		t.Fatalf("safeFilename empty = %q", got)
	}
	if got := safeFilename("a/b c"); got != "a-b-c" {
		t.Fatalf("safeFilename chars = %q", got)
	}
	if got := safeFilename(strings.Repeat("a", 130)); len(got) != 120 {
		t.Fatalf("safeFilename length = %d", len(got))
	}
}

func TestRecordsFromMarkdownBundleErrors(t *testing.T) {
	cases := []struct {
		name   string
		bundle MarkdownBundle
		want   string
	}{
		{
			"missing id",
			MarkdownBundle{
				Manifest: []ManifestEntry{{Path: "a.md"}},
				Files:    map[string]string{"a.md": "body"},
			},
			"id is required",
		},
		{
			"missing file",
			MarkdownBundle{
				Manifest: []ManifestEntry{{ID: "x", Path: "missing.md"}},
				Files:    map[string]string{},
			},
			"missing file",
		},
		{
			"duplicate",
			MarkdownBundle{
				Manifest: []ManifestEntry{{ID: "x", Path: "a.md"}, {ID: "x", Path: "b.md"}},
				Files:    map[string]string{"a.md": "one", "b.md": "two"},
			},
			"duplicate id",
		},
		{
			"invalid frontmatter",
			MarkdownBundle{
				Manifest: []ManifestEntry{{ID: "x", Path: "a.md"}},
				Files:    map[string]string{"a.md": "---\ntags: [oops\n---\nbody"},
			},
			"parse frontmatter",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := RecordsFromMarkdownBundle(tc.bundle)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRecordsFromMarkdownBundleMetadataAndKinds(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	bundle := MarkdownBundle{
		Manifest: []ManifestEntry{
			{
				ID: "p/n", Path: "generated.md", Title: "Generated",
				Tags: []string{"manifest"}, Frontmatter: map[string]any{"keep": "manifest"},
				Created: created, Updated: created,
			},
			{
				ID: "body/fm", Path: "body.md", Title: "Body FM",
				Tags: []string{"manifest"}, Frontmatter: map[string]any{"source": "manifest"},
				BodyFrontmatter: true, Created: created, Updated: created,
			},
			{
				ID: "string/tag", Path: "string.md", Title: "String tag",
				Tags: []string{"manifest"}, Created: created, Updated: created,
			},
			{
				ID: "bad/tag", Path: "bad.md", Title: "Bad tag",
				Tags: []string{"manifest"}, Created: created, Updated: created,
			},
		},
		Files: map[string]string{
			"generated.md": "---\ntype: decision\ntags:\n  - a\n  - b\n---\nBody\n",
			"body.md":      "---\ntags: [x]\n---\nBody\n",
			"string.md":    "---\ntags: solo\n---\nBody\n",
			"bad.md":       "---\ntags: [a, 1]\n---\nBody\n",
		},
	}
	got, err := RecordsFromMarkdownBundle(bundle)
	if err != nil {
		t.Fatalf("from bundle: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("records = %d", len(got))
	}
	if got[0].Body != "Body\n" || got[0].Frontmatter["type"] != "decision" {
		t.Fatalf("generated record = %+v", got[0])
	}
	if len(got[0].Tags) != 2 || got[0].Tags[0] != "a" || got[0].Tags[1] != "b" {
		t.Fatalf("generated tags = %v", got[0].Tags)
	}
	if got[1].Body != "---\ntags: [x]\n---\nBody\n" || got[1].Frontmatter["source"] != "manifest" {
		t.Fatalf("body-frontmatter record = %+v", got[1])
	}
	if len(got[1].Tags) != 1 || got[1].Tags[0] != "manifest" {
		t.Fatalf("body-frontmatter tags = %v", got[1].Tags)
	}
	if len(got[2].Tags) != 1 || got[2].Tags[0] != "solo" {
		t.Fatalf("string tags = %v", got[2].Tags)
	}
	if len(got[3].Tags) != 1 || got[3].Tags[0] != "manifest" {
		t.Fatalf("unparseable tags should retain manifest tags: %v", got[3].Tags)
	}

	deleted := created.Add(2 * time.Hour)
	kinds := MarkdownBundle{
		Manifest: []ManifestEntry{
			{ID: "n", Path: "r1.md", Title: "N", Revision: 1, Op: core.RevisionCreate, Created: created, Updated: created},
			{ID: "n", Path: "r2.md", Title: "N", Revision: 2, Op: core.RevisionDelete, Created: created, Updated: created},
			{ID: "n", Path: "t.md", Title: "N", Revision: 2, DeletedAt: &deleted, Created: created, Updated: created},
		},
		Files: map[string]string{"r1.md": "one", "r2.md": "two", "t.md": ""},
	}
	kindRecords, err := RecordsFromMarkdownBundle(kinds)
	if err != nil {
		t.Fatalf("kinds: %v", err)
	}
	if len(kindRecords) != 3 || RecordKind(kindRecords[0]) != KindRevision ||
		RecordKind(kindRecords[1]) != KindRevision || RecordKind(kindRecords[2]) != KindTombstone {
		t.Fatalf("kind records = %+v", kindRecords)
	}
	if kindRecords[2].DeletedAt == nil || !kindRecords[2].DeletedAt.Equal(deleted) {
		t.Fatalf("tombstone record = %+v", kindRecords[2])
	}
}

func TestSplitFrontmatterBranches(t *testing.T) {
	fm, body, err := splitFrontmatter("---\ntype: decision\n---\n# Heading\n")
	if err != nil || fm["type"] != "decision" || body != "# Heading\n" {
		t.Fatalf("lf: fm=%v body=%q err=%v", fm, body, err)
	}

	crlf := "---\r\ntype: decision\r\ntags: [a, b]\r\n---\r\n# Heading\r\nBody\r\n"
	fm, body, err = splitFrontmatter(crlf)
	if err != nil || fm["type"] != "decision" || body != "# Heading\r\nBody\r\n" {
		t.Fatalf("crlf: fm=%v body=%q err=%v", fm, body, err)
	}

	unclosed := "---\ntype: decision\nno closing marker"
	fm, body, err = splitFrontmatter(unclosed)
	if err != nil || fm != nil || body != unclosed {
		t.Fatalf("unclosed: fm=%v body=%q err=%v", fm, body, err)
	}

	if _, _, err := splitFrontmatter("---\ntype: [oops\n---\nbody"); err == nil ||
		!strings.Contains(err.Error(), "parse frontmatter") {
		t.Fatalf("malformed err = %v", err)
	}

	fm, body, err = splitFrontmatter("---\n---\nbody")
	if err != nil || fm != nil || body != "body" {
		t.Fatalf("empty frontmatter: fm=%v body=%q err=%v", fm, body, err)
	}
}

func TestTagsFromValueForms(t *testing.T) {
	if got, ok := tagsFromValue("solo"); !ok || len(got) != 1 || got[0] != "solo" {
		t.Fatalf("string = %v, %v", got, ok)
	}
	if _, ok := tagsFromValue("   "); ok {
		t.Fatal("blank string should not parse")
	}
	if got, ok := tagsFromValue([]string{"a", "b"}); !ok || len(got) != 2 || got[1] != "b" {
		t.Fatalf("[]string = %v, %v", got, ok)
	}
	if got, ok := tagsFromValue([]any{"a", "b"}); !ok || len(got) != 2 || got[0] != "a" {
		t.Fatalf("[]any = %v, %v", got, ok)
	}
	if _, ok := tagsFromValue([]any{"a", 1}); ok {
		t.Fatal("mixed []any should not parse")
	}
	if _, ok := tagsFromValue(42); ok {
		t.Fatal("integer should not parse")
	}
}

// TestPolicyFailWritesNothingOnLateConflict verifies API-6: a fail-policy
// import must not leave earlier records behind when a later ID conflicts.
func TestPolicyFailWritesNothingOnLateConflict(t *testing.T) {
	eng := core.NewEngine(newMem(), fakeEmbedder{})
	imp := NewImporter(eng)
	existing := Record{Version: FormatVersion, ID: "taken", Title: "Taken", Body: "old"}
	if _, err := imp.Import(context.Background(), []Record{existing}, ImportOptions{Policy: PolicySkip}); err != nil {
		t.Fatal(err)
	}
	fresh := Record{Version: FormatVersion, ID: "fresh", Title: "Fresh", Body: "new"}
	conflict := Record{Version: FormatVersion, ID: "taken", Title: "Taken", Body: "new"}
	res, err := imp.Import(context.Background(), []Record{fresh, conflict}, ImportOptions{Policy: PolicyFail})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict; result = %+v", err, res)
	}
	if n, _ := eng.Read(context.Background(), "fresh"); n != nil {
		t.Fatalf("fresh record was written despite conflict: %+v", n)
	}
	got, _ := eng.Read(context.Background(), "taken")
	if got == nil || got.Body != "old" {
		t.Fatalf("existing note changed: %+v", got)
	}
}
