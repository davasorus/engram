package core_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

func TestStoreAccessorAndValidateID(t *testing.T) {
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	if e.Store() != m {
		t.Fatal("Store did not return the configured backend")
	}
	for _, id := range []string{"ok", "project/note", "a.b_c-1"} {
		if err := core.ValidateID(id); err != nil {
			t.Errorf("ValidateID(%q): %v", id, err)
		}
	}
	for _, id := range []string{"", "../escape", "bad id"} {
		if err := core.ValidateID(id); !core.IsInvalidInput(err) {
			t.Errorf("ValidateID(%q) = %v, want invalid input", id, err)
		}
	}
}

func TestFilterHelpersCoverage(t *testing.T) {
	f := core.NoteFilter{Project: "p", Tags: []string{"a", "b"}}
	got, err := core.FilterFromValues(map[string][]string{
		"project": {"p"}, "tags": {"a,b"}, "metadata": {`{"kind":"decision"}`},
	})
	if err != nil || got.Project != "p" || len(got.Tags) != 2 || got.Metadata["kind"] != "decision" {
		t.Fatalf("FilterFromValues = %+v, %v", got, err)
	}
	if s := f.String(); !strings.Contains(s, `"project":"p"`) || !strings.Contains(s, `"a"`) {
		t.Fatalf("NoteFilter.String = %s", s)
	}
	// Invalid timestamps and metadata are rejected while parsing.
	for _, values := range []map[string][]string{
		{"created_after": {"yesterday"}},
		{"metadata": {`null`}},
		{"metadata": {`[]`}},
	} {
		if _, err := core.FilterFromValues(values); !core.IsInvalidInput(err) {
			t.Errorf("FilterFromValues(%v) = %v, want invalid input", values, err)
		}
	}
}

func TestEncodeCursorEmpty(t *testing.T) {
	if got := core.EncodeCursor(core.NoteCursor{}); got != "" {
		t.Fatalf("empty cursor encoded as %q", got)
	}
	if got := core.EncodeCursor(core.NoteCursor{ID: "x"}); got != "" {
		t.Fatalf("cursor without timestamp encoded as %q", got)
	}
}

func TestNormalizeRevisionHistoryValidation(t *testing.T) {
	base := []core.Revision{
		{NoteID: "n", Revision: 1, Op: core.RevisionCreate, Title: "N", Body: "one"},
		{NoteID: "n", Revision: 2, Op: core.RevisionUpdate, Title: "N", Body: "two"},
	}
	if _, err := core.NormalizeRevisionHistory("", base, nil); err == nil {
		t.Fatal("empty note id accepted")
	}
	if _, err := core.NormalizeRevisionHistory("n", nil, nil); err == nil {
		t.Fatal("empty history accepted")
	}

	cases := []struct {
		name  string
		revs  []core.Revision
		stone *core.Tombstone
	}{
		{"wrong note", []core.Revision{{NoteID: "other", Revision: 1, Op: core.RevisionCreate}}, nil},
		{"zero revision", []core.Revision{{NoteID: "n", Revision: 0, Op: core.RevisionCreate}}, nil},
		{"duplicate", []core.Revision{base[0], base[0]}, nil},
		{"bad op", []core.Revision{{NoteID: "n", Revision: 1, Op: "bogus"}}, nil},
		{"missing tombstone", []core.Revision{{NoteID: "n", Revision: 1, Op: core.RevisionDelete}}, nil},
		{"tombstone wrong note", base, &core.Tombstone{NoteID: "other", Revision: 2}},
		{"tombstone on live note", base, &core.Tombstone{NoteID: "n", Revision: 2}},
		{"tombstone revision mismatch", []core.Revision{{NoteID: "n", Revision: 1, Op: core.RevisionDelete}}, &core.Tombstone{NoteID: "n", Revision: 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := core.NormalizeRevisionHistory("n", tc.revs, tc.stone); err == nil {
				t.Fatal("expected invalid history to be rejected")
			}
		})
	}
}

func TestFrontmatterInvalidExplicitMetadata(t *testing.T) {
	e := newEngine(t)
	_, err := e.Write(context.Background(), core.WriteInput{
		Title:       "Bad metadata",
		Body:        "body",
		Frontmatter: map[string]any{"bad": func() {}},
	})
	if !core.IsInvalidInput(err) {
		t.Fatalf("non-JSON metadata error = %v, want invalid input", err)
	}
}

func TestReindexPaths(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	n, err := e.Write(ctx, core.WriteInput{Title: "Reindex", Body: "body [[target]]"})
	if err != nil {
		t.Fatal(err)
	}
	// Discard the derived state, then rebuild it through the exported Reindex.
	m.notes[n.ID] = core.Note{ID: n.ID, Title: n.Title, Body: n.Body}
	if err := e.Reindex(ctx, n.ID); err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	got := m.notes[n.ID]
	if len(got.Vector) == 0 || got.ContentHash == "" || len(got.Links) != 1 {
		t.Fatalf("reindexed note = %+v", got)
	}
	if err := e.Reindex(ctx, "missing"); err != nil {
		t.Fatalf("Reindex missing: %v", err)
	}
	if err := e.Reindex(ctx, "bad id"); !core.IsInvalidInput(err) {
		t.Fatalf("Reindex invalid id = %v", err)
	}

	failing := &reindexFailStore{memStore: *newMem()}
	fe := core.NewEngine(failing, fakeEmbedder{})
	if err := fe.Reindex(ctx, "n"); err == nil {
		t.Fatal("expected store get failure")
	}
}

type reindexFailStore struct{ memStore }

func (s *reindexFailStore) Get(context.Context, string) (*core.Note, error) {
	return nil, fmt.Errorf("get failed")
}

type vectorUpdaterStore struct {
	memStore
	updated int
	fail    bool
	stale   bool
}

func (s *vectorUpdaterStore) UpdateVector(_ context.Context, n core.Note) (bool, error) {
	if s.fail {
		return false, fmt.Errorf("update vector failed")
	}
	if s.stale {
		return false, nil
	}
	s.updated++
	if s.notes == nil {
		s.notes = map[string]core.Note{}
	}
	s.notes[n.ID] = n
	return true, nil
}

func TestReembedUsesVectorUpdater(t *testing.T) {
	ctx := context.Background()
	m := &vectorUpdaterStore{memStore: memStore{notes: map[string]core.Note{}}}
	e := core.NewEngine(m, fakeEmbedder{})
	for _, n := range []core.Note{
		{ID: "a", Title: "A", Body: "one"},
		{ID: "b", Title: "B", Body: "two"},
		{ID: "c", Title: "C", Body: "three"},
	} {
		m.notes[n.ID] = n
	}
	if n, err := e.Reembed(ctx, true); err != nil || n != 3 {
		t.Fatalf("full Reembed = %d, %v; want 3", n, err)
	}
	if m.updated != 3 {
		t.Fatalf("UpdateVector calls = %d, want 3", m.updated)
	}
	m.stale = true
	if n, err := e.Reembed(ctx, true); err != nil || n != 0 {
		t.Fatalf("stale Reembed = %d, %v; want 0", n, err)
	}
	m.fail = true
	if _, err := e.Reembed(ctx, true); err == nil || !strings.Contains(err.Error(), "update vector failed") {
		t.Fatalf("UpdateVector failure = %v", err)
	}
}

func TestEmbeddingStatusAndStateFailures(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, &mutableEmbedder{model: "model-a", vec: []float32{1}})
	if err := e.Reindex(ctx, "missing"); err != nil {
		t.Fatal(err)
	}
	state, changed, err := e.EmbeddingStatus(ctx)
	if err != nil || changed || state.Model != "" {
		t.Fatalf("initial status = %+v changed=%v err=%v", state, changed, err)
	}
	m.state = core.EmbeddingState{Model: "model-old", Generation: 1}
	state, changed, err = e.EmbeddingStatus(ctx)
	if err != nil || !changed || state.Model != "model-old" {
		t.Fatalf("stale status = %+v changed=%v err=%v", state, changed, err)
	}

	failStore := &embeddingStateFailStore{memStore: *newMem()}
	fe := core.NewEngine(failStore, fakeEmbedder{})
	if _, _, err := fe.EmbeddingStatus(ctx); err == nil {
		t.Fatal("expected embedding state error")
	}

	// A model change increments the generation and persists the new identity.
	m2 := newMem()
	m2.state = core.EmbeddingState{Model: "old", Generation: 7}
	e2 := core.NewEngine(m2, &mutableEmbedder{model: "new", vec: []float32{1}})
	if _, err := e2.Write(ctx, core.WriteInput{Title: "T", Body: "B"}); err != nil {
		t.Fatal(err)
	}
	if m2.state.Model != "new" || m2.state.Generation != 8 {
		t.Fatalf("advanced state = %+v", m2.state)
	}
}

type embeddingStateFailStore struct{ memStore }

func (s *embeddingStateFailStore) EmbeddingState(context.Context) (core.EmbeddingState, error) {
	return core.EmbeddingState{}, fmt.Errorf("embedding state failed")
}

func TestReembedMissingContinuesPastDeletedNote(t *testing.T) {
	ctx := context.Background()
	m := &missingVectorFailStore{memStore: *newMem()}
	m.missing = []string{"gone", "a"}
	m.notes["a"] = core.Note{ID: "a", Title: "A", Body: "body"}
	m.state = core.EmbeddingState{Model: "fake", Generation: 1}
	e := core.NewEngine(m, fakeEmbedder{})
	if n, err := e.Reembed(ctx, false); err != nil || n != 1 {
		t.Fatalf("missing reembed = %d, %v; want 1", n, err)
	}
}

func TestReembedMissingStoreErrors(t *testing.T) {
	ctx := context.Background()
	m := &missingVectorFailStore{memStore: *newMem()}
	e := core.NewEngine(m, fakeEmbedder{})
	if _, err := e.Reembed(ctx, false); err == nil || !strings.Contains(err.Error(), "ids failed") {
		t.Fatalf("missing IDs error = %v", err)
	}
	m.getErr = true
	m.notes["a"] = core.Note{ID: "a", Title: "A", Body: "body"}
	m.missing = []string{"a"}
	if _, err := e.Reembed(ctx, false); err == nil || !strings.Contains(err.Error(), "get failed") {
		t.Fatalf("get error = %v", err)
	}
}

type missingVectorFailStore struct {
	memStore
	missing []string
	getErr  bool
}

func (s *missingVectorFailStore) MissingVectorIDs(context.Context) ([]string, error) {
	if s.missing == nil {
		return nil, fmt.Errorf("ids failed")
	}
	return s.missing, nil
}

func (s *missingVectorFailStore) Get(_ context.Context, id string) (*core.Note, error) {
	if s.getErr {
		return nil, fmt.Errorf("get failed")
	}
	n, ok := s.notes[id]
	if !ok {
		return nil, nil
	}
	return &n, nil
}

func TestReindexStoreWithoutVectorUpdater(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	n, err := e.Write(ctx, core.WriteInput{Title: "Plain", Body: "body"})
	if err != nil {
		t.Fatal(err)
	}
	m.notes[n.ID] = core.Note{ID: n.ID, Title: n.Title, Body: n.Body}
	if err := e.Reindex(ctx, n.ID); err != nil {
		t.Fatalf("Reindex fallback: %v", err)
	}
	if len(m.notes[n.ID].Vector) == 0 {
		t.Fatal("Reindex fallback did not persist vector")
	}
}

func TestReindexEmbeddingFailureLeavesNoteSearchable(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, failEmbedder{})
	m.notes["n"] = core.Note{ID: "n", Title: "N", Body: "body"}
	if err := e.Reindex(ctx, "n"); err != nil {
		t.Fatalf("Reindex degraded: %v", err)
	}
	if len(m.notes["n"].Vector) != 0 {
		t.Fatalf("failed embedding produced a vector: %v", m.notes["n"].Vector)
	}
}

func TestEmbeddingStateZeroGeneration(t *testing.T) {
	m := newMem()
	m.state = core.EmbeddingState{Model: "placeholder", Generation: 0}
	e := core.NewEngine(m, &mutableEmbedder{model: "", vec: []float32{1}})
	if _, err := e.Write(context.Background(), core.WriteInput{Title: "T", Body: "B"}); err != nil {
		t.Fatal(err)
	}
	if m.state.Generation != 1 {
		t.Fatalf("generation = %d, want 1", m.state.Generation)
	}
}

func TestReembedAllCancellationWithVectorUpdater(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m := &vectorUpdaterStore{memStore: memStore{notes: map[string]core.Note{
		"a": {ID: "a", Title: "A", Body: "body"},
	}}}
	e := core.NewEngine(m, fakeEmbedder{})
	if _, err := e.Reembed(ctx, true); err == nil {
		t.Fatal("expected canceled context to abort reembed")
	}
}

func TestTruncateRunes(t *testing.T) {
	// This helper is exercised via derived IDs; call it through a title that
	// forces truncation at the rune boundary and one at a zero bound.
	e := newEngine(t)
	n, err := e.Write(context.Background(), core.WriteInput{
		Project: strings.Repeat("p", core.MaxProjectLen),
		Title:   strings.Repeat("界", core.MaxTitleLen),
		Body:    "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len([]rune(n.ID)) > core.MaxIDLen {
		t.Fatalf("truncated id = %d runes", len([]rune(n.ID)))
	}
	_ = time.Now()
}

func TestWriteConditionalExpect(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	n, err := e.Write(ctx, core.WriteInput{Title: "Note", Body: "one"})
	if err != nil {
		t.Fatal(err)
	}
	stale := &core.NoteVersion{ContentHash: "stale", Updated: n.Updated}
	if _, err := e.Write(ctx, core.WriteInput{
		ID: n.ID, Title: n.Title, Body: "two", Expect: stale,
	}); !core.IsConflict(err) {
		t.Fatalf("stale content hash error = %v, want conflict", err)
	}
	if _, err := e.Write(ctx, core.WriteInput{
		ID: n.ID, Title: n.Title, Body: "two",
		Expect: &core.NoteVersion{ContentHash: n.ContentHash},
	}); err != nil {
		t.Fatalf("current content hash write: %v", err)
	}
	if _, err := e.Write(ctx, core.WriteInput{
		ID: n.ID, Title: n.Title, Body: "two", Expect: stale,
	}); !core.IsConflict(err) {
		t.Fatalf("reused stale write error = %v, want conflict", err)
	}
}

func TestWriteRejectsNULAndInvalidUTF8(t *testing.T) {
	ctx := context.Background()
	e := core.NewEngine(newMem(), fakeEmbedder{})
	for _, tc := range []struct {
		name string
		in   core.WriteInput
	}{
		{"title nul", core.WriteInput{Title: "bad\x00title", Body: "body"}},
		{"body nul", core.WriteInput{Title: "ok", Body: "bad\x00body"}},
		{"title utf8", core.WriteInput{Title: string([]byte{0xff, 0xfe}), Body: "body"}},
		{"body utf8", core.WriteInput{Title: "ok", Body: string([]byte{0xff, 0xfe})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := e.Write(ctx, tc.in); !core.IsInvalidInput(err) {
				t.Fatalf("error = %v, want invalid input", err)
			}
		})
	}
}

func TestWriteDerivedIDCollision(t *testing.T) {
	ctx := context.Background()
	e := core.NewEngine(newMem(), fakeEmbedder{})
	first, err := e.Write(ctx, core.WriteInput{Title: "Deploy Notes!", Body: "first"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.Write(ctx, core.WriteInput{Title: "deploy: notes", Body: "second"})
	if !core.IsConflict(err) {
		t.Fatalf("collision error = %v, want conflict", err)
	}
	if second != nil {
		t.Fatalf("colliding write returned a note: %+v", second)
	}
	if got := mustRead(t, e, first.ID); got == nil || got.Body != "first" {
		t.Fatalf("existing note changed: %+v", got)
	}
}

func mustRead(t *testing.T, e *core.Engine, id string) *core.Note {
	t.Helper()
	n, err := e.Read(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestWriteIdenticalDoesNotRefreshUpdated(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	n, err := e.Write(ctx, core.WriteInput{Title: "Same", Body: "body", Tags: []string{"a"}})
	if err != nil {
		t.Fatal(err)
	}
	before := n.Updated
	time.Sleep(2 * time.Millisecond)
	again, err := e.Write(ctx, core.WriteInput{Title: "Same", Body: "body", Tags: []string{"a"}})
	if err != nil {
		t.Fatal(err)
	}
	if !again.Updated.Equal(before) {
		t.Fatalf("identical write refreshed Updated: before=%v after=%v", before, again.Updated)
	}
}

func TestWriteEmbeddingFailureWarns(t *testing.T) {
	ctx := context.Background()
	e := core.NewEngine(newMem(), failingEmbedder{})
	n, err := e.Write(ctx, core.WriteInput{Title: "Warn", Body: "body"})
	if err != nil {
		t.Fatalf("degraded write failed: %v", err)
	}
	if len(n.Warnings) == 0 || !strings.Contains(n.Warnings[0], "embedding failed") {
		t.Fatalf("warnings = %v", n.Warnings)
	}
}

type failingEmbedder struct{}

func (failingEmbedder) Model() string { return "fail" }
func (failingEmbedder) Embed(context.Context, string) ([]float32, error) {
	return nil, fmt.Errorf("provider down")
}

func TestWritePropagatesExpectedEmbeddingModel(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	m.state = core.EmbeddingState{Model: "model-a", Generation: 2}
	e := core.NewEngine(m, &mutableEmbedder{model: "model-b", vec: []float32{1}})
	n, err := e.Write(ctx, core.WriteInput{Title: "Model", Body: "body"})
	if err != nil {
		t.Fatal(err)
	}
	if n.ExpectedEmbeddingModel != "model-b" {
		t.Fatalf("expected model = %q", n.ExpectedEmbeddingModel)
	}
}

type failingVectorUpdater struct{ memStore }

func (s *failingVectorUpdater) UpdateVector(context.Context, core.Note) (bool, error) {
	return false, core.ErrEmbeddingModelConflict
}

func TestReembedVectorChecksModelConflict(t *testing.T) {
	ctx := context.Background()
	m := &failingVectorUpdater{memStore: *newMem()}
	m.notes["n"] = core.Note{ID: "n", Title: "N", Body: "body"}
	e := core.NewEngine(m, fakeEmbedder{})
	if _, err := e.Reembed(ctx, true); !core.IsEmbeddingModelConflict(err) {
		t.Fatalf("reembed error = %v, want model conflict", err)
	}
}
