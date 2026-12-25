package core_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

// revisionMem extends memStore with the optional history capabilities so the
// engine's history/export/restore methods can be exercised without Postgres.
type revisionMem struct {
	*memStore
	revisions map[string][]core.Revision
	stones    map[string]core.Tombstone
	fail      map[string]bool
}

func newRevisionMem() *revisionMem {
	return &revisionMem{
		memStore:  newMem(),
		revisions: map[string][]core.Revision{},
		stones:    map[string]core.Tombstone{},
		fail:      map[string]bool{},
	}
}

func (m *revisionMem) ListRevisions(_ context.Context, noteID string, limit int) ([]core.Revision, error) {
	if m.fail["ListRevisions"] {
		return nil, errors.New("list revisions failed")
	}
	revs := m.revisions[noteID]
	out := make([]core.Revision, 0, len(revs))
	for i := len(revs) - 1; i >= 0; i-- {
		out = append(out, revs[i])
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, nil
}

func (m *revisionMem) ListRevisionsBefore(_ context.Context, noteID string, before int64, limit int) ([]core.Revision, error) {
	if m.fail["ListRevisionsBefore"] {
		return nil, errors.New("list before failed")
	}
	revs := m.revisions[noteID]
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

func (m *revisionMem) ListRevisionsAfter(_ context.Context, noteID string, after int64, limit int) ([]core.Revision, error) {
	if m.fail["ListRevisionsAfter"] {
		return nil, errors.New("list after failed")
	}
	revs := m.revisions[noteID]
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

func (m *revisionMem) GetRevision(_ context.Context, noteID string, revision int64) (*core.Revision, error) {
	if m.fail["GetRevision"] {
		return nil, errors.New("get revision failed")
	}
	revs := m.revisions[noteID]
	for i := len(revs) - 1; i >= 0; i-- {
		if revision <= 0 || revs[i].Revision == revision {
			rev := revs[i]
			return &rev, nil
		}
	}
	return nil, nil
}

func (m *revisionMem) ListTombstones(_ context.Context, limit int) ([]core.Tombstone, error) {
	if m.fail["ListTombstones"] {
		return nil, errors.New("list tombstones failed")
	}
	out := make([]core.Tombstone, 0, len(m.stones))
	for _, stone := range m.stones {
		out = append(out, stone)
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *revisionMem) ListTombstonesAfter(_ context.Context, after string, limit int) ([]core.Tombstone, error) {
	if m.fail["ListTombstonesAfter"] {
		return nil, errors.New("list tombstones after failed")
	}
	out := make([]core.Tombstone, 0, len(m.stones))
	for _, stone := range m.stones {
		if stone.NoteID > after {
			out = append(out, stone)
		}
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].NoteID < out[i].NoteID {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *revisionMem) GetTombstone(_ context.Context, noteID string) (*core.Tombstone, error) {
	if m.fail["GetTombstone"] {
		return nil, errors.New("get tombstone failed")
	}
	stone, ok := m.stones[noteID]
	if !ok {
		return nil, nil
	}
	return &stone, nil
}

func (m *revisionMem) PurgeRevisions(_ context.Context, before time.Time) (int, error) {
	if m.fail["PurgeRevisions"] {
		return 0, errors.New("purge failed")
	}
	removed := 0
	for id, revs := range m.revisions {
		kept := revs[:0]
		for _, rev := range revs {
			if !rev.RecordedAt.IsZero() && rev.RecordedAt.Before(before) {
				removed++
				continue
			}
			kept = append(kept, rev)
		}
		m.revisions[id] = kept
	}
	return removed, nil
}

func historyTestEngine() (*core.Engine, *revisionMem) {
	st := newRevisionMem()
	return core.NewEngine(st, fakeEmbedder{}), st
}

func seedRevision(st *revisionMem, noteID string, rev int64, op, body string, recorded time.Time) {
	st.revisions[noteID] = append(st.revisions[noteID], core.Revision{
		NoteID: noteID, Revision: rev, Op: op, Title: "T" + body,
		Body: body, Created: recorded, Updated: recorded, RecordedAt: recorded,
	})
}

func TestHistoryAndRevision(t *testing.T) {
	ctx := context.Background()
	eng, st := historyTestEngine()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	seedRevision(st, "n", 1, core.RevisionCreate, "one", base)
	seedRevision(st, "n", 2, core.RevisionUpdate, "two", base.Add(time.Hour))

	revs, err := eng.History(ctx, "n", 0)
	if err != nil || len(revs) != 2 || revs[0].Revision != 2 {
		t.Fatalf("history = %+v, %v", revs, err)
	}
	revs, err = eng.History(ctx, "n", 1)
	if err != nil || len(revs) != 1 {
		t.Fatalf("limited history = %+v, %v", revs, err)
	}
	if _, err := eng.History(ctx, "bad id!", 0); !core.IsInvalidInput(err) {
		t.Fatalf("invalid id err = %v", err)
	}

	rev, err := eng.Revision(ctx, "n", 1)
	if err != nil || rev == nil || rev.Body != "one" {
		t.Fatalf("revision = %+v, %v", rev, err)
	}
	rev, err = eng.Revision(ctx, "n", 0)
	if err != nil || rev == nil || rev.Revision != 2 {
		t.Fatalf("latest revision = %+v, %v", rev, err)
	}
	if rev, err := eng.Revision(ctx, "n", 99); err != nil || rev != nil {
		t.Fatalf("missing revision = %+v, %v", rev, err)
	}
	if _, err := eng.Revision(ctx, "bad id!", 1); !core.IsInvalidInput(err) {
		t.Fatalf("invalid id err = %v", err)
	}
}

func TestHistoryUnconfiguredStore(t *testing.T) {
	ctx := context.Background()
	eng := core.NewEngine(newMem(), fakeEmbedder{})
	if _, err := eng.History(ctx, "n", 0); !core.IsNotConfigured(err) {
		t.Fatalf("history err = %v", err)
	}
	if _, err := eng.HistoryPage(ctx, "n", 0, 0); !core.IsNotConfigured(err) {
		t.Fatalf("history page err = %v", err)
	}
	if _, err := eng.Revision(ctx, "n", 0); !core.IsNotConfigured(err) {
		t.Fatalf("revision err = %v", err)
	}
	if _, err := eng.Tombstones(ctx, 0); !core.IsNotConfigured(err) {
		t.Fatalf("tombstones err = %v", err)
	}
	if _, err := eng.ExportRevisions(ctx, "n", 0, 0); !core.IsNotConfigured(err) {
		t.Fatalf("export revisions err = %v", err)
	}
	if _, err := eng.ExportTombstones(ctx, "", 0); !core.IsNotConfigured(err) {
		t.Fatalf("export tombstones err = %v", err)
	}
	if _, err := eng.ExportTombstone(ctx, "n"); !core.IsNotConfigured(err) {
		t.Fatalf("export tombstone err = %v", err)
	}
	if _, err := eng.Restore(ctx, "n", 0); !core.IsNotConfigured(err) {
		t.Fatalf("restore err = %v", err)
	}
	if _, err := eng.PurgeHistory(ctx, time.Now()); !core.IsNotConfigured(err) {
		t.Fatalf("purge err = %v", err)
	}
}

func TestHistoryPagingAndExportStreams(t *testing.T) {
	ctx := context.Background()
	eng, st := historyTestEngine()
	base := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	for i := int64(1); i <= 5; i++ {
		seedRevision(st, "n", i, core.RevisionUpdate, "v", base.Add(time.Duration(i)*time.Minute))
	}

	page, err := eng.HistoryPage(ctx, "n", 4, 2)
	if err != nil || len(page) != 2 || page[0].Revision != 3 || page[1].Revision != 2 {
		t.Fatalf("page = %+v, %v", page, err)
	}
	if _, err := eng.HistoryPage(ctx, "n", -1, 0); !core.IsInvalidInput(err) {
		t.Fatalf("negative before err = %v", err)
	}
	if _, err := eng.HistoryPage(ctx, "bad id!", 0, 0); !core.IsInvalidInput(err) {
		t.Fatalf("invalid id err = %v", err)
	}

	revs, err := eng.ExportRevisions(ctx, "n", 2, 2)
	if err != nil || len(revs) != 2 || revs[0].Revision != 3 || revs[1].Revision != 4 {
		t.Fatalf("export revisions = %+v, %v", revs, err)
	}
	if _, err := eng.ExportRevisions(ctx, "n", -1, 0); !core.IsInvalidInput(err) {
		t.Fatalf("negative after err = %v", err)
	}
	if _, err := eng.ExportRevisions(ctx, "bad id!", 0, 0); !core.IsInvalidInput(err) {
		t.Fatalf("invalid id err = %v", err)
	}

	deleted := base.Add(24 * time.Hour)
	st.stones["a"] = core.Tombstone{NoteID: "a", Revision: 1, DeletedAt: deleted}
	st.stones["b"] = core.Tombstone{NoteID: "b", Revision: 2, DeletedAt: deleted.Add(time.Hour)}
	stones, err := eng.ExportTombstones(ctx, "", 1)
	if err != nil || len(stones) != 1 || stones[0].NoteID != "a" {
		t.Fatalf("export tombstones = %+v, %v", stones, err)
	}
	stones, err = eng.ExportTombstones(ctx, "a", 0)
	if err != nil || len(stones) != 1 || stones[0].NoteID != "b" {
		t.Fatalf("export tombstones after = %+v, %v", stones, err)
	}
	stone, err := eng.ExportTombstone(ctx, "b")
	if err != nil || stone == nil || stone.Revision != 2 {
		t.Fatalf("export tombstone = %+v, %v", stone, err)
	}
	if _, err := eng.ExportTombstone(ctx, "bad id!"); !core.IsInvalidInput(err) {
		t.Fatalf("invalid id err = %v", err)
	}
}

func TestHistoryStoreErrorsPropagate(t *testing.T) {
	ctx := context.Background()
	eng, st := historyTestEngine()
	base := time.Now().UTC()
	st.fail["ListRevisions"] = true
	if _, err := eng.History(ctx, "n", 0); err == nil {
		t.Fatal("expected list revisions error")
	}
	st.fail["ListRevisionsBefore"] = true
	if _, err := eng.HistoryPage(ctx, "n", 0, 0); err == nil {
		t.Fatal("expected list before error")
	}
	st.fail["ListRevisionsAfter"] = true
	if _, err := eng.ExportRevisions(ctx, "n", 0, 0); err == nil {
		t.Fatal("expected list after error")
	}
	st.fail["ListTombstonesAfter"] = true
	if _, err := eng.ExportTombstones(ctx, "", 0); err == nil {
		t.Fatal("expected list tombstones after error")
	}
	st.fail["GetTombstone"] = true
	if _, err := eng.ExportTombstone(ctx, "n"); err == nil {
		t.Fatal("expected get tombstone error")
	}
	st.fail["GetRevision"] = true
	if _, err := eng.Revision(ctx, "n", 0); err == nil {
		t.Fatal("expected get revision error")
	}
	seedRevision(st, "n", 1, core.RevisionCreate, "body", base)
	if _, err := eng.Restore(ctx, "n", 0); err == nil {
		t.Fatal("expected restore error")
	}
	st.fail["ListTombstones"] = true
	if _, err := eng.Tombstones(ctx, 0); err == nil {
		t.Fatal("expected list tombstones error")
	}
	st.fail["PurgeRevisions"] = true
	if _, err := eng.PurgeHistory(ctx, base); err == nil {
		t.Fatal("expected purge error")
	}
}

func TestRestore(t *testing.T) {
	ctx := context.Background()
	eng, st := historyTestEngine()
	created := time.Date(2025, 5, 6, 7, 8, 9, 0, time.UTC)
	seedRevision(st, "n", 1, core.RevisionCreate, "one", created)
	st.revisions["n"][0].Title = "Recovered"
	st.revisions["n"][0].Project = "proj"
	st.revisions["n"][0].Frontmatter = map[string]any{"type": "decision"}
	st.revisions["n"][0].Tags = []string{"tag"}

	n, err := eng.Restore(ctx, "n", 1)
	if err != nil || n == nil {
		t.Fatalf("restore = %+v, %v", n, err)
	}
	if n.ID != "n" || n.Project != "proj" || n.Title != "Recovered" || n.Body != "one" {
		t.Fatalf("restored note = %+v", n)
	}
	if !n.Created.Equal(created) {
		t.Fatalf("created = %v", n.Created)
	}
	if _, err := eng.Restore(ctx, "n", 99); !core.IsNotFound(err) {
		t.Fatalf("missing revision restore err = %v", err)
	}
	if _, err := eng.Restore(ctx, "bad id!", 0); !core.IsInvalidInput(err) {
		t.Fatalf("invalid id err = %v", err)
	}
	if _, err := eng.Restore(ctx, "n", -1); !core.IsInvalidInput(err) {
		t.Fatalf("negative revision err = %v", err)
	}
}

func TestTombstonesAndPurge(t *testing.T) {
	ctx := context.Background()
	eng, st := historyTestEngine()
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	seedRevision(st, "a", 1, core.RevisionCreate, "old", base)
	seedRevision(st, "a", 2, core.RevisionUpdate, "new", base.Add(time.Hour))
	seedRevision(st, "b", 1, core.RevisionCreate, "old", base)
	st.stones["b"] = core.Tombstone{NoteID: "b", Revision: 1, DeletedAt: base}

	stones, err := eng.Tombstones(ctx, 0)
	if err != nil || len(stones) != 1 || stones[0].NoteID != "b" {
		t.Fatalf("tombstones = %+v, %v", stones, err)
	}
	stones, err = eng.Tombstones(ctx, 1)
	if err != nil || len(stones) != 1 {
		t.Fatalf("limited tombstones = %+v, %v", stones, err)
	}

	n, err := eng.PurgeHistory(ctx, base.Add(30*time.Minute))
	if err != nil || n != 2 {
		t.Fatalf("purged = %d, %v", n, err)
	}
	if len(st.revisions["a"]) != 1 || st.revisions["a"][0].Revision != 2 {
		t.Fatalf("retained revisions = %+v", st.revisions["a"])
	}
	if _, err := eng.PurgeHistory(ctx, time.Time{}); !core.IsInvalidInput(err) {
		t.Fatalf("zero cutoff err = %v", err)
	}
}

func TestHistoryLimitClamping(t *testing.T) {
	ctx := context.Background()
	eng, st := historyTestEngine()
	base := time.Now().UTC()
	for i := int64(1); i <= 3; i++ {
		seedRevision(st, "n", i, core.RevisionUpdate, "v", base)
	}
	if revs, err := eng.History(ctx, "n", -5); err != nil || len(revs) != 3 {
		t.Fatalf("default limit = %d, %v", len(revs), err)
	}
	if revs, err := eng.History(ctx, "n", core.MaxListLimit+100); err != nil || len(revs) != 3 {
		t.Fatalf("clamped limit = %d, %v", len(revs), err)
	}
	if revs, err := eng.HistoryPage(ctx, "n", 0, -1); err != nil || len(revs) != 3 {
		t.Fatalf("page default limit = %d, %v", len(revs), err)
	}
	if revs, err := eng.ExportRevisions(ctx, "n", 0, -1); err != nil || len(revs) != 3 {
		t.Fatalf("export default limit = %d, %v", len(revs), err)
	}
	if stones, err := eng.ExportTombstones(ctx, "", -1); err != nil || len(stones) != 0 {
		t.Fatalf("export stones default = %d, %v", len(stones), err)
	}
	if stones, err := eng.Tombstones(ctx, -1); err != nil || len(stones) != 0 {
		t.Fatalf("tombstones default = %d, %v", len(stones), err)
	}
}
