//go:build integration

package store_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/davasorus/engram/internal/core"
)

func pr70Exec(t *testing.T, ctx context.Context, dsn, sql string, args ...any) {
	t.Helper()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func pr70ExpectOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func pr70ExpectErr(t *testing.T, err error, contains string) {
	t.Helper()
	if err == nil || (contains != "" && !strings.Contains(err.Error(), contains)) {
		t.Fatalf("error = %v, want substring %q", err, contains)
	}
}

func pr70ArmTrigger(t *testing.T, ctx context.Context, dsn, table, event string) {
	t.Helper()
	pr70Exec(t, ctx, dsn, fmt.Sprintf(
		`CREATE TRIGGER pr70_fail BEFORE %s ON %s FOR EACH ROW EXECUTE FUNCTION pr70_fail()`, event, table))
}

func pr70DropTrigger(t *testing.T, ctx context.Context, dsn, table string) {
	t.Helper()
	pr70Exec(t, ctx, dsn, `DROP TRIGGER IF EXISTS pr70_fail ON `+table)
}

func TestPR70PostgresWriteErrorPaths(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := openPR70Store(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	pr70Exec(t, ctx, dsn, `
CREATE OR REPLACE FUNCTION pr70_fail() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'forced write failure'; END $$`)

	// A pre-history row's baseline insert can fail independently of the
	// revision insert that normally follows it.
	baseline := core.Note{ID: "baseline", Title: "Baseline", Body: "one", SkipRevision: true}
	if err := st.Upsert(ctx, baseline); err != nil {
		t.Fatal(err)
	}
	pr70ArmTrigger(t, ctx, dsn, "note_revisions", "INSERT")
	baseline.Body = "two"
	baseline.SkipRevision = false
	pr70ExpectErr(t, st.Upsert(ctx, baseline), "forced write failure")
	pr70DropTrigger(t, ctx, dsn, "note_revisions")

	// Once a baseline exists, the regular revision insert has its own error
	// path.
	if err := st.Upsert(ctx, baseline); err != nil {
		t.Fatal(err)
	}
	pr70ArmTrigger(t, ctx, dsn, "note_revisions", "INSERT")
	baseline.Body = "three"
	pr70ExpectErr(t, st.Upsert(ctx, baseline), "forced write failure")
	pr70DropTrigger(t, ctx, dsn, "note_revisions")

	pr70ArmTrigger(t, ctx, dsn, "notes", "INSERT")
	pr70ExpectErr(t, st.Upsert(ctx, core.Note{ID: "insert-fail", Title: "Insert", Body: "body"}), "forced write failure")
	pr70DropTrigger(t, ctx, dsn, "notes")

	linked := core.Note{ID: "linked", Title: "Linked", Body: "body", Links: []string{"target"}}
	if err := st.Upsert(ctx, linked); err != nil {
		t.Fatal(err)
	}
	pr70ArmTrigger(t, ctx, dsn, "links", "DELETE")
	pr70ExpectErr(t, st.Upsert(ctx, linked), "forced write failure")
	pr70DropTrigger(t, ctx, dsn, "links")

	pr70ArmTrigger(t, ctx, dsn, "links", "INSERT")
	linked.Links = []string{"other"}
	pr70ExpectErr(t, st.Upsert(ctx, linked), "forced write failure")
	pr70DropTrigger(t, ctx, dsn, "links")

	stone := core.Note{ID: "stone", Title: "Stone", Body: "body"}
	if err := st.Upsert(ctx, stone); err != nil {
		t.Fatal(err)
	}
	if err := st.Delete(ctx, "stone"); err != nil {
		t.Fatal(err)
	}
	pr70ArmTrigger(t, ctx, dsn, "note_tombstones", "DELETE")
	pr70ExpectErr(t, st.Upsert(ctx, stone), "forced write failure")
	pr70DropTrigger(t, ctx, dsn, "note_tombstones")

	// checkEmbeddingModel's query error is distinct from a missing row.
	pr70Exec(t, ctx, dsn, `ALTER TABLE embedding_meta RENAME TO embedding_meta_hidden`)
	withModel := core.Note{ID: "model-error", Title: "Model", Body: "body", ExpectedEmbeddingModel: "m"}
	pr70ExpectErr(t, st.Upsert(ctx, withModel), "embedding_meta")
	pr70Exec(t, ctx, dsn, `ALTER TABLE embedding_meta_hidden RENAME TO embedding_meta`)

	if err := st.SetEmbeddingState(ctx, "model-a", 1); err != nil {
		t.Fatal(err)
	}
	withModel.ExpectedEmbeddingModel = "model-b"
	err = st.Upsert(ctx, withModel)
	if !core.IsEmbeddingModelConflict(err) || !strings.Contains(err.Error(), `"model-b"`) ||
		!strings.Contains(err.Error(), `"model-a"`) {
		t.Fatalf("embedding model conflict = %v", err)
	}

	uv := core.Note{ID: "uv", Title: "UV", Body: "body", Vector: []float32{1, 0, 0, 0}}
	if err := st.Upsert(ctx, uv); err != nil {
		t.Fatal(err)
	}
	pr70ArmTrigger(t, ctx, dsn, "notes", "UPDATE")
	_, err = st.UpdateVector(ctx, uv)
	pr70ExpectErr(t, err, "forced write failure")
	pr70DropTrigger(t, ctx, dsn, "notes")

	pr70ArmTrigger(t, ctx, dsn, "links", "INSERT")
	uv.Links = []string{"target"}
	_, err = st.UpdateVector(ctx, uv)
	pr70ExpectErr(t, err, "forced write failure")
	pr70DropTrigger(t, ctx, dsn, "links")

	pr70Exec(t, ctx, dsn, `ALTER TABLE links RENAME TO links_hidden`)
	pr70ExpectErr(t, st.Delete(ctx, "linked"), "links")
	pr70Exec(t, ctx, dsn, `ALTER TABLE links_hidden RENAME TO links`)

	pr70ArmTrigger(t, ctx, dsn, "note_revisions", "INSERT")
	pr70ExpectErr(t, st.Delete(ctx, "linked"), "forced write failure")
	pr70DropTrigger(t, ctx, dsn, "note_revisions")

	pr70ArmTrigger(t, ctx, dsn, "note_tombstones", "INSERT")
	pr70ExpectErr(t, st.Delete(ctx, "linked"), "forced write failure")
	pr70DropTrigger(t, ctx, dsn, "note_tombstones")

	pr70ArmTrigger(t, ctx, dsn, "notes", "DELETE")
	pr70ExpectErr(t, st.Delete(ctx, "linked"), "forced write failure")
	pr70DropTrigger(t, ctx, dsn, "notes")
}

func openPR70Store(ctx context.Context, dsn string) (*storeHandle, error) {
	return openStoreForPR70(ctx, dsn)
}

func TestPR70PostgresExportHistoryAndStatsErrorPaths(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := openPR70Store(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// scanRevision reports malformed JSON in each of its three columns.
	bad := core.Note{ID: "badrev", Title: "Bad Revision", Body: "body", Vector: []float32{1, 0, 0, 0}}
	if err := st.Upsert(ctx, bad); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ column, value string }{
		{"frontmatter", `[]`},
		{"tags", `{}`},
		{"links", `{}`},
	} {
		pr70Exec(t, ctx, dsn, `UPDATE note_revisions SET `+tc.column+`=$2 WHERE note_id=$1`, "badrev", tc.value)
		_, err = st.ListRevisions(ctx, "badrev", 10)
		pr70ExpectErr(t, err, "unmarshal revision")
		_, err = st.ListRevisionsBefore(ctx, "badrev", 0, 10)
		pr70ExpectErr(t, err, "unmarshal revision")
		_, err = st.ListRevisionsAfter(ctx, "badrev", 0, 10)
		pr70ExpectErr(t, err, "unmarshal revision")
		_, err = st.GetRevision(ctx, "badrev", 1)
		pr70ExpectErr(t, err, "unmarshal revision")
		// Restore valid data before corrupting the next column.
		valid := `[]`
		if tc.column == "frontmatter" {
			valid = `{}`
		}
		pr70Exec(t, ctx, dsn, `UPDATE note_revisions SET `+tc.column+`=$2 WHERE note_id=$1`, "badrev", valid)
	}

	// Live export surfaces revision scan failures while assembling a batch.
	pr70Exec(t, ctx, dsn, `UPDATE note_revisions SET frontmatter='[]' WHERE note_id='badrev'`)
	historyReq := coreExportRequestIDs("badrev")
	historyReq.IncludeHistory = true
	_, err = collectPR70Export(st.ExportSnapshot(ctx, historyReq))
	pr70ExpectErr(t, err, "unmarshal revision")

	// Orphan export also scans revisions through exportOrphanRevisions.
	pr70Exec(t, ctx, dsn, `DELETE FROM notes WHERE id='badrev'; DELETE FROM note_tombstones WHERE note_id='badrev'`)
	_, err = collectPR70Export(st.ExportSnapshot(ctx, historyReq))
	pr70ExpectErr(t, err, "unmarshal revision")

	// Populate more than one export page without paying for 500 separate
	// transactions. This exercises live-note and tombstone keyset loops.
	pr70Exec(t, ctx, dsn, `
INSERT INTO notes (id,project,title,body,frontmatter,tags,content_hash,embedding,created,updated)
SELECT 'bulk-'||lpad(g::text,3,'0'), 'bulk', 'Bulk '||g, 'body', '{}', '[]', '',
       '[1,0,0,0]'::vector, now(), now()
FROM generate_series(1,505) AS g`)
	pr70Exec(t, ctx, dsn, `
INSERT INTO note_tombstones (note_id,project,title,revision,deleted_at)
SELECT 'stone-'||lpad(g::text,3,'0'), 'bulk', 'Stone '||g, 1, now()
FROM generate_series(1,505) AS g`)

	bulkReq := coreExportRequestProject("bulk")
	bulkReq.IncludeHistory = true
	notes, stones, err := collectPR70FullExport(st.ExportSnapshot(ctx, bulkReq))
	pr70ExpectOK(t, err)
	if notes != 505 || stones != 505 {
		t.Fatalf("paged export notes=%d stones=%d, want 505 each", notes, stones)
	}

	// Exact-ID export covers both with-filter and without-filter forms.
	notes, _, err = collectPR70FullExport(st.ExportSnapshot(ctx, coreExportRequestIDs("bulk-001", "bulk-505", "absent")))
	pr70ExpectOK(t, err)
	if notes != 2 {
		t.Fatalf("exact-id export notes=%d, want 2", notes)
	}
	req := coreExportRequestIDs("bulk-001", "bulk-505")
	req.Filter.Project = "bulk"
	notes, _, err = collectPR70FullExport(st.ExportSnapshot(ctx, req))
	pr70ExpectOK(t, err)
	if notes != 2 {
		t.Fatalf("filtered exact-id export notes=%d, want 2", notes)
	}

	// A consumer stopping early must stop each phase's producer.
	for _, iterErr := range st.ExportSnapshot(ctx, coreExportRequestIDs("bulk-001")) {
		pr70ExpectOK(t, iterErr)
		break
	}
	limitOne := coreExportRequestProject("bulk")
	limitOne.Limit = 1
	for _, iterErr := range st.ExportSnapshot(ctx, limitOne) {
		pr70ExpectOK(t, iterErr)
		break
	}
	limitOne.IncludeHistory = true
	for _, iterErr := range st.ExportSnapshot(ctx, limitOne) {
		pr70ExpectOK(t, iterErr)
		break
	}

	// Create an orphan stream for the final exact-ID export phase.
	now := time.Now().UTC()
	orphanRev := core.Revision{
		NoteID: "ghost", Revision: 1, Op: core.RevisionCreate,
		Title: "Ghost", Body: "body", Created: now, Updated: now, RecordedAt: now,
	}
	if err := st.ReplaceHistory(ctx, "ghost", []core.Revision{orphanRev}, nil); err != nil {
		t.Fatal(err)
	}
	pr70Exec(t, ctx, dsn, `DELETE FROM notes WHERE id='ghost'; DELETE FROM note_tombstones WHERE note_id='ghost'`)
	for _, iterErr := range st.ExportSnapshot(ctx, coreExportRequestIDs("ghost")) {
		pr70ExpectOK(t, iterErr)
		break
	}
	// No live row, tombstone, or revision: the orphan loop skips the ID.
	notes, stones, err = collectPR70FullExport(st.ExportSnapshot(ctx, coreExportRequestIDs("missing-no-revisions")))
	pr70ExpectOK(t, err)
	if notes != 0 || stones != 0 {
		t.Fatalf("empty exact-id export notes=%d stones=%d", notes, stones)
	}

	// Live-note query failures for both export iteration modes.
	pr70Exec(t, ctx, dsn, `ALTER TABLE notes RENAME TO notes_hidden`)
	_, err = collectPR70Export(st.ExportSnapshot(ctx, coreExportRequestProject("bulk")))
	pr70ExpectErr(t, err, "notes")
	_, err = collectPR70Export(st.ExportSnapshot(ctx, coreExportRequestIDs("bulk-001")))
	pr70ExpectErr(t, err, "notes")
	pr70Exec(t, ctx, dsn, `ALTER TABLE notes_hidden RENAME TO notes`)

	// Link hydration failure.
	pr70Exec(t, ctx, dsn, `ALTER TABLE links RENAME TO links_hidden`)
	_, err = collectPR70Export(st.ExportSnapshot(ctx, coreExportRequestIDs("bulk-001")))
	pr70ExpectErr(t, err, "links")
	pr70Exec(t, ctx, dsn, `ALTER TABLE links_hidden RENAME TO links`)

	// A revision-free export does not issue revision queries.
	pr70Exec(t, ctx, dsn, `ALTER TABLE note_revisions RENAME TO note_revisions_hidden`)
	notes, _, err = collectPR70FullExport(st.ExportSnapshot(ctx, coreExportRequestIDs("bulk-001")))
	pr70ExpectOK(t, err)
	if notes != 1 {
		t.Fatalf("revision-free exact export notes=%d", notes)
	}
	pr70Exec(t, ctx, dsn, `ALTER TABLE note_revisions_hidden RENAME TO note_revisions`)

	// A tombstone export with missing revision history surfaces the revision
	// query error after the tombstone page has been read.
	pr70Exec(t, ctx, dsn, `ALTER TABLE note_revisions RENAME TO note_revisions_hidden`)
	hist := coreExportRequestProject("bulk")
	hist.IncludeHistory = true
	_, err = collectPR70Export(st.ExportSnapshot(ctx, hist))
	pr70ExpectErr(t, err, "note_revisions")
	pr70Exec(t, ctx, dsn, `ALTER TABLE note_revisions_hidden RENAME TO note_revisions`)

	// Revision query failures in the live batch and orphan phases.
	pr70Exec(t, ctx, dsn, `ALTER TABLE note_revisions RENAME TO note_revisions_hidden`)
	revisionFailureReq := coreExportRequestIDs("bulk-001")
	revisionFailureReq.IncludeHistory = true
	_, err = collectPR70Export(st.ExportSnapshot(ctx, revisionFailureReq))
	pr70ExpectErr(t, err, "note_revisions")
	_, err = st.PurgeRevisions(ctx, time.Now())
	pr70ExpectErr(t, err, "note_revisions")
	_, err = st.CountPurgeRevisions(ctx, time.Now())
	pr70ExpectErr(t, err, "note_revisions")
	pr70Exec(t, ctx, dsn, `ALTER TABLE note_revisions_hidden RENAME TO note_revisions`)

	// Orphan history lookup fails through exportOrphanRevisions.
	pr70Exec(t, ctx, dsn, `ALTER TABLE note_revisions RENAME TO note_revisions_hidden`)
	missingHistoryReq := coreExportRequestIDs("missing-no-revisions")
	missingHistoryReq.IncludeHistory = true
	_, err = collectPR70Export(st.ExportSnapshot(ctx, missingHistoryReq))
	pr70ExpectErr(t, err, "note_revisions")
	pr70Exec(t, ctx, dsn, `ALTER TABLE note_revisions_hidden RENAME TO note_revisions`)

	// Tombstone query failure after the live phase.
	pr70Exec(t, ctx, dsn, `ALTER TABLE note_tombstones RENAME TO note_tombstones_hidden`)
	hist = coreExportRequestProject("bulk")
	hist.IncludeHistory = true
	_, err = collectPR70Export(st.ExportSnapshot(ctx, hist))
	pr70ExpectErr(t, err, "note_tombstones")
	_, err = st.GetTombstone(ctx, "stone-001")
	pr70ExpectErr(t, err, "note_tombstones")
	pr70Exec(t, ctx, dsn, `ALTER TABLE note_tombstones_hidden RENAME TO note_tombstones`)

	// A scan failure in the tombstone page.
	pr70Exec(t, ctx, dsn, `ALTER TABLE note_tombstones ALTER COLUMN revision TYPE TEXT`)
	pr70Exec(t, ctx, dsn, `
INSERT INTO note_tombstones (note_id,project,title,revision,deleted_at)
VALUES ('bad-stone','bad-scan','Bad','not-an-int',now() + interval '1 day')`)
	_, err = st.ListTombstones(ctx, 10)
	pr70ExpectErr(t, err, "")
	badStone := coreExportRequestProject("bad-scan")
	badStone.IncludeHistory = true
	_, err = collectPR70Export(st.ExportSnapshot(ctx, badStone))
	pr70ExpectErr(t, err, "")

	// Aggregate query failures after the initial count succeeds.
	pr70Exec(t, ctx, dsn, `ALTER TABLE notes RENAME COLUMN project TO project_hidden`)
	_, err = st.Stats(ctx)
	pr70ExpectErr(t, err, "project")
	pr70Exec(t, ctx, dsn, `ALTER TABLE notes RENAME COLUMN project_hidden TO project`)

	pr70Exec(t, ctx, dsn, `ALTER TABLE links RENAME TO links_hidden`)
	_, err = st.Stats(ctx)
	pr70ExpectErr(t, err, "links")
	pr70Exec(t, ctx, dsn, `ALTER TABLE links_hidden RENAME TO links`)

	pr70Exec(t, ctx, dsn, `ALTER TABLE embedding_meta RENAME TO embedding_meta_hidden`)
	_, err = st.Stats(ctx)
	pr70ExpectErr(t, err, "embedding_meta")
	if _, err := st.ResolveEmbeddingState(ctx, "m"); err == nil {
		t.Fatal("ResolveEmbeddingState succeeded with missing embedding_meta")
	}
	pr70Exec(t, ctx, dsn, `ALTER TABLE embedding_meta_hidden RENAME TO embedding_meta`)

	pr70Exec(t, ctx, dsn, `ALTER TABLE notes RENAME COLUMN updated TO updated_hidden`)
	_, err = st.Stats(ctx)
	pr70ExpectErr(t, err, "updated")
	pr70Exec(t, ctx, dsn, `ALTER TABLE notes RENAME COLUMN updated_hidden TO updated`)

	pr70Exec(t, ctx, dsn, `ALTER TABLE notes RENAME TO notes_hidden`)
	_, err = st.Stats(ctx)
	pr70ExpectErr(t, err, "notes")
	pr70Exec(t, ctx, dsn, `ALTER TABLE notes_hidden RENAME TO notes`)

	_ = st.Close()
	if _, err := st.ResolveEmbeddingState(ctx, "m"); err == nil {
		t.Fatal("ResolveEmbeddingState succeeded on a closed store")
	}
}

func TestPR70PostgresDecodeAndOpenErrorPaths(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := openPR70Store(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	n := core.Note{ID: "decode", Title: "Decode", Body: "body", Vector: []float32{1, 0, 0, 0}}
	if err := st.Upsert(ctx, n); err != nil {
		t.Fatal(err)
	}
	pr70Exec(t, ctx, dsn, `DROP INDEX IF EXISTS idx_notes_embedding`)
	pr70Exec(t, ctx, dsn, `ALTER TABLE notes ALTER COLUMN embedding TYPE TEXT USING embedding::text`)
	pr70Exec(t, ctx, dsn, `UPDATE notes SET embedding='not-a-vector' WHERE id='decode'`)
	_, err = st.Get(ctx, "decode")
	pr70ExpectErr(t, err, "decode vector")
	_, err = st.List(ctx, "", 10, 0)
	pr70ExpectErr(t, err, "decode vector")
	_, err = st.ListAfter(ctx, "", 10)
	pr70ExpectErr(t, err, "decode vector")
	_, err = st.KeywordSearch(ctx, "", "decode", 10)
	pr70ExpectErr(t, err, "decode vector")
	_, err = collectPR70Export(st.ExportSnapshot(ctx, coreExportRequestIDs("decode")))
	pr70ExpectErr(t, err, "decode vector")
	_, err = st.SearchSemantic(ctx, "", []float32{1, 0, 0, 0}, 10)
	pr70ExpectErr(t, err, "")

	_ = st.Close()
	_, err = collectPR70Export(st.ExportSnapshot(ctx, coreExportRequestIDs("decode")))
	pr70ExpectErr(t, err, "")
	_, err = st.ResolveEmbeddingState(ctx, "m")
	pr70ExpectErr(t, err, "")

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = openPR70Store(cancelCtx, dsn)
	pr70ExpectErr(t, err, "")
}
