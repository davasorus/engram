//go:build integration

// Integration coverage for revision history, tombstones, restore, and
// retention purge. Like the other store integration tests, these exercise
// the real Postgres schema and the core.Engine write path end to end.
package store_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

func mustWrite(t *testing.T, ctx context.Context, eng *core.Engine, in core.WriteInput) *core.Note {
	t.Helper()
	n, err := eng.Write(ctx, in)
	if err != nil {
		t.Fatalf("write %q: %v", in.Title, err)
	}
	return n
}

func mustHistory(t *testing.T, ctx context.Context, eng *core.Engine, id string) []core.Revision {
	t.Helper()
	revs, err := eng.History(ctx, id, 0)
	if err != nil {
		t.Fatalf("history %q: %v", id, err)
	}
	return revs
}

// TestPostgresRevisionHistoryCreateUpdatePatch verifies that ordinary engine
// writes snapshot content and that history is returned newest-first.
func TestPostgresRevisionHistoryCreateUpdatePatch(t *testing.T) {
	st, done := startPG(t)
	defer done()
	ctx := context.Background()
	eng := core.NewEngine(st, roundTripEmbedder{})

	created := mustWrite(t, ctx, eng, core.WriteInput{
		Project:     "engram",
		Title:       "Revision Note",
		Body:        "first body with [[target-note]]",
		Frontmatter: map[string]any{"owner": "agent"},
		Tags:        []string{"alpha"},
	})
	updated := mustWrite(t, ctx, eng, core.WriteInput{
		ID:          created.ID,
		Project:     "engram",
		Title:       "Revision Note",
		Body:        "second body with [[target-note]]",
		Frontmatter: map[string]any{"owner": "agent", "status": "reviewed"},
		Tags:        []string{"alpha", "beta"},
	})
	patched, err := eng.Patch(ctx, created.ID, "second body", "patched body")
	if err != nil {
		t.Fatalf("patch: %v", err)
	}

	revs := mustHistory(t, ctx, eng, created.ID)
	if len(revs) != 3 {
		t.Fatalf("history length = %d, want 3", len(revs))
	}
	wantOps := []string{core.RevisionPatch, core.RevisionUpdate, core.RevisionCreate}
	for i, want := range wantOps {
		if revs[i].Op != want {
			t.Errorf("revision %d op = %q, want %q", revs[i].Revision, revs[i].Op, want)
		}
		if revs[i].Revision != int64(3-i) {
			t.Errorf("history[%d] revision = %d, want %d", i, revs[i].Revision, 3-i)
		}
		if revs[i].NoteID != created.ID {
			t.Errorf("history[%d] note id = %q, want %q", i, revs[i].NoteID, created.ID)
		}
	}

	// Snapshot content and derived metadata must match each write.
	if revs[0].Body != "patched body with [[target-note]]" {
		t.Errorf("patch body = %q", revs[0].Body)
	}
	if revs[0].ContentHash != patched.ContentHash {
		t.Errorf("patch hash = %q, want %q", revs[0].ContentHash, patched.ContentHash)
	}
	if len(revs[0].Links) != 1 || revs[0].Links[0] != "engram/target-note" {
		t.Errorf("patch links = %v", revs[0].Links)
	}
	if revs[1].Body != updated.Body || revs[1].ContentHash != updated.ContentHash {
		t.Errorf("update snapshot does not match update: %+v", revs[1])
	}
	if revs[1].Frontmatter["status"] != "reviewed" {
		t.Errorf("update frontmatter = %#v", revs[1].Frontmatter)
	}
	if len(revs[1].Tags) != 2 {
		t.Errorf("update tags = %v", revs[1].Tags)
	}
	if revs[2].Body != created.Body || revs[2].Title != created.Title {
		t.Errorf("create snapshot does not match create: %+v", revs[2])
	}
	// Created is preserved from the first write across later revisions.
	for i := range revs {
		if !revs[i].Created.Equal(revs[2].Created) {
			t.Errorf("revision %d created = %s, want %s", revs[i].Revision, revs[i].Created, revs[2].Created)
		}
	}

	// Specific and latest revision lookups.
	latest, err := eng.Revision(ctx, created.ID, 0)
	if err != nil || latest == nil {
		t.Fatalf("latest revision: %v", err)
	}
	if latest.Revision != 3 || latest.Op != core.RevisionPatch {
		t.Errorf("latest = %+v, want revision 3 patch", latest)
	}
	rev2, err := eng.Revision(ctx, created.ID, 2)
	if err != nil || rev2 == nil {
		t.Fatalf("revision 2: %v", err)
	}
	if rev2.Revision != 2 || rev2.Body != updated.Body {
		t.Errorf("revision 2 = %+v", rev2)
	}
	missing, err := eng.Revision(ctx, created.ID, 999)
	if err != nil {
		t.Fatalf("missing revision: %v", err)
	}
	if missing != nil {
		t.Fatalf("missing revision = %+v, want nil", missing)
	}

	// Invalid/zero limits are normalized rather than rejected.
	for _, limit := range []int{0, -10} {
		got, err := eng.History(ctx, created.ID, limit)
		if err != nil {
			t.Fatalf("history limit %d: %v", limit, err)
		}
		if len(got) != 3 {
			t.Errorf("history limit %d returned %d revisions, want 3", limit, len(got))
		}
	}
	one, err := eng.History(ctx, created.ID, 1)
	if err != nil || len(one) != 1 || one[0].Revision != 3 {
		t.Fatalf("history limit 1 = %+v, %v", one, err)
	}
}

// TestPostgresDeleteCreatesFinalRevisionAndTombstone verifies delete keeps a
// recoverable snapshot and removes the live row.
func TestPostgresDeleteCreatesFinalRevisionAndTombstone(t *testing.T) {
	st, done := startPG(t)
	defer done()
	ctx := context.Background()
	eng := core.NewEngine(st, roundTripEmbedder{})

	n := mustWrite(t, ctx, eng, core.WriteInput{
		Project: "engram",
		Title:   "Delete Me",
		Body:    "content to recover",
		Tags:    []string{"disposable"},
	})
	if err := eng.Delete(ctx, n.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}

	live, err := eng.Read(ctx, n.ID)
	if err != nil {
		t.Fatalf("read deleted: %v", err)
	}
	if live != nil {
		t.Fatalf("deleted note still live: %+v", live)
	}

	revs := mustHistory(t, ctx, eng, n.ID)
	if len(revs) != 2 {
		t.Fatalf("history length = %d, want create + delete", len(revs))
	}
	if revs[0].Revision != 2 || revs[0].Op != core.RevisionDelete {
		t.Fatalf("latest revision = %+v, want revision 2 delete", revs[0])
	}
	if revs[0].Body != n.Body || revs[0].Title != n.Title {
		t.Errorf("delete snapshot lost content: %+v", revs[0])
	}
	if revs[1].Revision != 1 || revs[1].Op != core.RevisionCreate {
		t.Errorf("original revision = %+v", revs[1])
	}

	stones, err := eng.Tombstones(ctx, 0)
	if err != nil {
		t.Fatalf("tombstones: %v", err)
	}
	if len(stones) != 1 {
		t.Fatalf("tombstones = %+v, want 1", stones)
	}
	if stones[0].NoteID != n.ID || stones[0].Revision != 2 || stones[0].Title != n.Title {
		t.Errorf("tombstone = %+v", stones[0])
	}
	if stones[0].Project != "engram" || stones[0].DeletedAt.IsZero() {
		t.Errorf("tombstone metadata = %+v", stones[0])
	}

	// GetRevision with revision <= 0 selects the delete snapshot.
	latest, err := eng.Revision(ctx, n.ID, 0)
	if err != nil || latest == nil || latest.Op != core.RevisionDelete {
		t.Fatalf("latest deleted revision = %+v, %v", latest, err)
	}

	// Re-deleting a missing note reports not-found and must not grow history.
	if err := eng.Delete(ctx, n.ID); !core.IsNotFound(err) {
		t.Fatalf("second delete = %v, want not found", err)
	}
	if got := mustHistory(t, ctx, eng, n.ID); len(got) != 2 {
		t.Fatalf("second delete changed history: %d revisions", len(got))
	}
}

// TestPostgresRestoreRecreatesContentAndRevision verifies restore creates a
// new revision, clears the tombstone, and preserves the source timestamps.
func TestPostgresRestoreRecreatesContentAndRevision(t *testing.T) {
	st, done := startPG(t)
	defer done()
	ctx := context.Background()
	eng := core.NewEngine(st, roundTripEmbedder{})

	n := mustWrite(t, ctx, eng, core.WriteInput{
		Project:     "engram",
		Title:       "Restore Me",
		Body:        "version one",
		Frontmatter: map[string]any{"owner": "agent"},
		Tags:        []string{"keep"},
	})
	updated := mustWrite(t, ctx, eng, core.WriteInput{
		ID:          n.ID,
		Project:     "engram",
		Title:       "Restore Me",
		Body:        "version two",
		Frontmatter: map[string]any{"owner": "agent", "state": "final"},
		Tags:        []string{"keep", "latest"},
	})
	if err := eng.Delete(ctx, n.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	before, err := eng.Revision(ctx, n.ID, 2)
	if err != nil || before == nil {
		t.Fatalf("pre-restore revision: %v", err)
	}

	restored, err := eng.Restore(ctx, n.ID, 0)
	if err != nil {
		t.Fatalf("restore latest: %v", err)
	}
	if restored.Body != "version two" || restored.Title != updated.Title {
		t.Errorf("restored content = %q / %q", restored.Body, restored.Title)
	}
	if restored.Frontmatter["state"] != "final" || len(restored.Tags) != 2 {
		t.Errorf("restored metadata = %#v, tags=%v", restored.Frontmatter, restored.Tags)
	}
	if !restored.Created.Equal(before.Created) {
		t.Errorf("restored created = %s, want %s", restored.Created, before.Created)
	}

	revs := mustHistory(t, ctx, eng, n.ID)
	if len(revs) != 4 {
		t.Fatalf("history length = %d, want 4", len(revs))
	}
	if revs[0].Revision != 4 || revs[0].Op != core.RevisionRestore {
		t.Fatalf("restore revision = %+v", revs[0])
	}
	if revs[0].Body != "version two" || revs[0].ContentHash != restored.ContentHash {
		t.Errorf("restore snapshot = %+v", revs[0])
	}
	if !revs[0].Created.Equal(before.Created) {
		t.Errorf("restore revision created = %s, want %s", revs[0].Created, before.Created)
	}

	// Restore clears the deleted marker.
	stones, err := eng.Tombstones(ctx, 0)
	if err != nil {
		t.Fatalf("tombstones after restore: %v", err)
	}
	if len(stones) != 0 {
		t.Fatalf("tombstones after restore = %+v, want none", stones)
	}

	// Restoring an explicit older revision appends history rather than
	// rewriting it.
	older, err := eng.Revision(ctx, n.ID, 1)
	if err != nil || older == nil {
		t.Fatalf("revision 1: %v", err)
	}
	restoredOlder, err := eng.Restore(ctx, n.ID, 1)
	if err != nil {
		t.Fatalf("restore revision 1: %v", err)
	}
	if restoredOlder.Body != "version one" {
		t.Errorf("restored older body = %q", restoredOlder.Body)
	}
	if !restoredOlder.Created.Equal(older.Created) {
		t.Errorf("restored older created = %s, want %s", restoredOlder.Created, older.Created)
	}
	revs = mustHistory(t, ctx, eng, n.ID)
	if len(revs) != 5 || revs[0].Revision != 5 || revs[0].Op != core.RevisionRestore {
		t.Fatalf("history after second restore = %+v", revs)
	}
	if revs[0].Body != "version one" {
		t.Errorf("second restore snapshot body = %q", revs[0].Body)
	}
}

// TestPostgresReembedDoesNotCreateRevisions verifies vector-only maintenance
// leaves the content history untouched.
func TestPostgresReembedDoesNotCreateRevisions(t *testing.T) {
	st, dsn, done := startPGWithDSN(t)
	defer done()
	ctx := context.Background()
	eng := core.NewEngine(st, roundTripEmbedder{})

	n := mustWrite(t, ctx, eng, core.WriteInput{Title: "Reembed Me", Body: "same body"})
	if got := mustHistory(t, ctx, eng, n.ID); len(got) != 1 {
		t.Fatalf("initial history = %d, want 1", len(got))
	}

	// Full re-embed path (UpdateVector with SkipRevision).
	count, err := eng.Reembed(ctx, true)
	if err != nil {
		t.Fatalf("full reembed: %v", err)
	}
	if count != 1 {
		t.Fatalf("full reembed count = %d, want 1", count)
	}
	if got := mustHistory(t, ctx, eng, n.ID); len(got) != 1 {
		t.Fatalf("full reembed added revisions: %+v", got)
	}

	// Missing-vector path (UpdateVector). Clear the vector and mark it stale
	// so reembedMissing selects it. Setup uses direct SQL because the store
	// intentionally owns its write transactions.
	integrationExec(t, ctx, dsn,
		`UPDATE notes SET embedding = NULL, embedding_generation = 0 WHERE id = $1`, n.ID)

	count, err = eng.Reembed(ctx, false)
	if err != nil {
		t.Fatalf("missing reembed: %v", err)
	}
	if count != 1 {
		t.Fatalf("missing reembed count = %d, want 1", count)
	}
	revs := mustHistory(t, ctx, eng, n.ID)
	if len(revs) != 1 || revs[0].Op != core.RevisionCreate {
		t.Fatalf("reembed changed history: %+v", revs)
	}
}

func TestPostgresReplaceHistoryRoundTripAndPaging(t *testing.T) {
	st, done := startPG(t)
	defer done()
	ctx := context.Background()
	eng := core.NewEngine(st, roundTripEmbedder{})

	n := mustWrite(t, ctx, eng, core.WriteInput{Project: "engram", Title: "Exact", Body: "one"})
	mustWrite(t, ctx, eng, core.WriteInput{ID: n.ID, Project: "engram", Title: "Exact", Body: "two"})
	if err := eng.Delete(ctx, n.ID); err != nil {
		t.Fatalf("delete source: %v", err)
	}

	revs, err := eng.ExportRevisions(ctx, n.ID, 0, 100)
	if err != nil {
		t.Fatalf("export revisions: %v", err)
	}
	if len(revs) != 3 || revs[0].Revision != 1 || revs[1].Revision != 2 || revs[2].Revision != 3 {
		t.Fatalf("ascending revisions = %+v", revs)
	}
	if revs[2].Op != core.RevisionDelete {
		t.Fatalf("last op = %q, want delete", revs[2].Op)
	}
	stone, err := eng.ExportTombstone(ctx, n.ID)
	if err != nil || stone == nil {
		t.Fatalf("export tombstone = %+v, %v", stone, err)
	}

	// Restore the exact stream under a new ID, including its deleted state.
	const restoredID = "engram/restored"
	for i := range revs {
		revs[i].NoteID = restoredID
	}
	stoneCopy := *stone
	stoneCopy.NoteID = restoredID
	if err := st.ReplaceHistory(ctx, restoredID, revs, &stoneCopy); err != nil {
		t.Fatalf("replace history: %v", err)
	}
	restored, err := eng.Read(ctx, restoredID)
	if err != nil {
		t.Fatalf("read restored: %v", err)
	}
	if restored != nil {
		t.Fatalf("deleted history restored a live note: %+v", restored)
	}
	gotRevs, err := eng.History(ctx, restoredID, 0)
	if err != nil || len(gotRevs) != 3 {
		t.Fatalf("restored history = %+v, %v", gotRevs, err)
	}
	for i, want := range []int64{3, 2, 1} {
		if gotRevs[i].Revision != want {
			t.Errorf("history[%d] revision = %d, want %d", i, gotRevs[i].Revision, want)
		}
	}
	gotStone, err := eng.ExportTombstone(ctx, restoredID)
	if err != nil || gotStone == nil || gotStone.Revision != 3 {
		t.Fatalf("restored tombstone = %+v, %v", gotStone, err)
	}

	// Paging by revision must not skip or repeat snapshots.
	page, err := eng.HistoryPage(ctx, restoredID, 3, 1)
	if err != nil || len(page) != 1 || page[0].Revision != 2 {
		t.Fatalf("history page before 3 = %+v, %v", page, err)
	}
	page, err = eng.HistoryPage(ctx, restoredID, 2, 1)
	if err != nil || len(page) != 1 || page[0].Revision != 1 {
		t.Fatalf("history page before 2 = %+v, %v", page, err)
	}
	forward, err := eng.ExportRevisions(ctx, restoredID, 1, 1)
	if err != nil || len(forward) != 1 || forward[0].Revision != 2 {
		t.Fatalf("revisions after 1 = %+v, %v", forward, err)
	}

	// Tombstone keyset paging uses stable note-ID order.
	other := mustWrite(t, ctx, eng, core.WriteInput{Title: "Other", Body: "x"})
	if err := eng.Delete(ctx, other.ID); err != nil {
		t.Fatalf("delete other: %v", err)
	}
	firstStones, err := eng.ExportTombstones(ctx, "", 1)
	if err != nil || len(firstStones) != 1 {
		t.Fatalf("first tombstone page = %+v, %v", firstStones, err)
	}
	secondStones, err := eng.ExportTombstones(ctx, firstStones[0].NoteID, 10)
	if err != nil {
		t.Fatalf("second tombstone page: %v", err)
	}
	seen := map[string]bool{firstStones[0].NoteID: true}
	for _, s := range secondStones {
		if seen[s.NoteID] {
			t.Fatalf("tombstone %q repeated across pages", s.NoteID)
		}
		seen[s.NoteID] = true
	}
	if !seen[restoredID] || !seen[other.ID] {
		t.Fatalf("tombstone pages missed IDs: %v", seen)
	}

	// A live exact restore must not require or leave a tombstone.
	live := mustWrite(t, ctx, eng, core.WriteInput{Title: "Live Source", Body: "v1"})
	mustWrite(t, ctx, eng, core.WriteInput{ID: live.ID, Title: "Live Source", Body: "v2"})
	liveRevs, err := eng.ExportRevisions(ctx, live.ID, 0, 100)
	if err != nil {
		t.Fatalf("live revisions: %v", err)
	}
	const liveTarget = "live-target"
	for i := range liveRevs {
		liveRevs[i].NoteID = liveTarget
	}
	if err := st.ReplaceHistory(ctx, liveTarget, liveRevs, nil); err != nil {
		t.Fatalf("replace live history: %v", err)
	}
	gotLive, err := eng.Read(ctx, liveTarget)
	if err != nil || gotLive == nil {
		t.Fatalf("read live target = %+v, %v", gotLive, err)
	}
	if gotLive.Body != "v2" {
		t.Fatalf("live target body = %q, want v2", gotLive.Body)
	}
	if s, err := eng.ExportTombstone(ctx, liveTarget); err != nil || s != nil {
		t.Fatalf("live target tombstone = %+v, %v", s, err)
	}

	// Exact restore must reject a tombstone that disagrees with the final
	// revision instead of producing an unrecoverable state.
	badStone := stoneCopy
	badStone.Revision = 2
	if err := st.ReplaceHistory(ctx, restoredID, revs, &badStone); err == nil {
		t.Fatal("expected mismatched tombstone to be rejected")
	}
}

// rule: old revisions go away, while each note's latest revision and the
// revision referenced by a tombstone survive.
func TestPostgresPurgeRevisionsRetainsLatestAndTombstoned(t *testing.T) {
	st, dsn, done := startPGWithDSN(t)
	defer done()
	ctx := context.Background()
	eng := core.NewEngine(st, roundTripEmbedder{})

	live := mustWrite(t, ctx, eng, core.WriteInput{Title: "Purge Live", Body: "one"})
	mustWrite(t, ctx, eng, core.WriteInput{ID: live.ID, Title: "Purge Live", Body: "two"})
	mustWrite(t, ctx, eng, core.WriteInput{ID: live.ID, Title: "Purge Live", Body: "three"})

	gone := mustWrite(t, ctx, eng, core.WriteInput{Title: "Purge Gone", Body: "deleted content"})
	if err := eng.Delete(ctx, gone.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}

	// Backdate all revisions so they are eligible for the cutoff. Purge uses
	// recorded_at, which is server-assigned at write time.
	old := time.Now().UTC().Add(-48 * time.Hour)
	integrationExec(t, ctx, dsn, `UPDATE note_revisions SET recorded_at = $1`, old)

	// The dry-run count must match what the purge then removes, and must
	// not delete anything itself.
	for range 2 {
		count, err := eng.CountPurgeHistory(ctx, time.Now().UTC().Add(-24*time.Hour))
		if err != nil || count != 3 {
			t.Fatalf("purge count = %d, %v; want 3", count, err)
		}
	}
	if _, err := eng.CountPurgeHistory(ctx, time.Time{}); err == nil {
		t.Fatal("expected zero cutoff to be rejected by count")
	}

	purged, err := eng.PurgeHistory(ctx, time.Now().UTC().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	// live revisions 1-2 and deleted revision 1 are removed. live revision 3
	// is the latest; deleted revision 2 is the latest and tombstone-referenced.
	if purged != 3 {
		t.Fatalf("purged = %d, want 3", purged)
	}

	liveRevs := mustHistory(t, ctx, eng, live.ID)
	if len(liveRevs) != 1 || liveRevs[0].Revision != 3 || liveRevs[0].Body != "three" {
		t.Fatalf("live revisions after purge = %+v", liveRevs)
	}
	goneRevs := mustHistory(t, ctx, eng, gone.ID)
	if len(goneRevs) != 1 || goneRevs[0].Revision != 2 || goneRevs[0].Op != core.RevisionDelete {
		t.Fatalf("deleted revisions after purge = %+v", goneRevs)
	}
	removedRev, err := eng.Revision(ctx, gone.ID, 1)
	if err != nil {
		t.Fatalf("get purged revision: %v", err)
	}
	if removedRev != nil {
		t.Fatalf("purged revision still present: %+v", removedRev)
	}

	// A second identical purge has nothing eligible left.
	again, err := eng.PurgeHistory(ctx, time.Now().UTC().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("second purge: %v", err)
	}
	if again != 0 {
		t.Fatalf("second purge removed %d, want 0", again)
	}

	if _, err := eng.PurgeHistory(ctx, time.Time{}); err == nil {
		t.Fatal("expected zero cutoff to be rejected")
	}

	// Concurrent automatic retention runs serialize on the store's advisory
	// lock. Exactly one caller may remove a given eligible row.
	var wg sync.WaitGroup
	removed := make(chan int, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := eng.PurgeHistory(ctx, time.Now().UTC().Add(-24*time.Hour))
			if err != nil {
				t.Errorf("concurrent purge: %v", err)
			}
			removed <- n
		}()
	}
	wg.Wait()
	close(removed)
	total := 0
	for n := range removed {
		total += n
	}
	if total != 0 {
		t.Fatalf("concurrent purge removed %d rows after prior purge, want 0", total)
	}
}
