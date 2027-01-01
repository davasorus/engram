// Package store implements core.Store on Postgres + pgvector. Postgres runs as
// its own container in the compose/kube stack; engram connects over a normal
// connection string. pgvector provides real indexed KNN (HNSW) and cosine
// distance in SQL, so similarity search scales well beyond brute force.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"

	"github.com/davasorus/engram/internal/core"
)

type Postgres struct {
	pool *pgxpool.Pool
	dims int
}

// PoolConfig tunes the underlying pgx connection pool. A zero value for any
// field leaves pgxpool's own default for that setting in place, so callers
// only need to set the knobs they actually want to change.
type PoolConfig struct {
	MaxConns        int32         // pgxpool default: 4 * runtime.NumCPU()
	MinConns        int32         // pgxpool default: 0
	MaxConnLifetime time.Duration // pgxpool default: unlimited
	MaxConnIdleTime time.Duration // pgxpool default: 30m
}

// RetryableOpen reports whether a failed OpenWithPool call represents a
// transient condition worth retrying. PostgreSQL startup ("the database
// system is starting up"), connection resets, and timeouts are transient;
// malformed DSNs and authentication failures will fail identically on every
// attempt and should surface immediately.
func RetryableOpen(err error) bool {
	if err == nil {
		return false
	}
	var parseErr *pgconn.ParseConfigError
	if errors.As(err, &parseErr) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		// 28xxx = invalid authorization specification; retrying a bad
		// password only delays the failure.
		return !strings.HasPrefix(pgErr.Code, "28")
	}
	return true
}

// Open connects to Postgres and returns a Store. dims is the embedding
// dimensionality (e.g. 768 for nomic-embed-text). The vector column is owned
// by Liquibase; changing models with a different width requires a migration.
func Open(ctx context.Context, dsn string, dims int) (*Postgres, error) {
	return OpenWithPool(ctx, dsn, dims, PoolConfig{})
}

// OpenWithPool is like Open but also applies pool tuning. Use this in
// production deployments that need to cap or grow the connection pool to
// match Postgres's own connection limit and expected concurrency.
func OpenWithPool(ctx context.Context, dsn string, dims int, poolCfg PoolConfig) (*Postgres, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}
	if poolCfg.MaxConns > 0 {
		cfg.MaxConns = poolCfg.MaxConns
	}
	if poolCfg.MinConns > 0 {
		cfg.MinConns = poolCfg.MinConns
	}
	if poolCfg.MaxConnLifetime > 0 {
		cfg.MaxConnLifetime = poolCfg.MaxConnLifetime
	}
	if poolCfg.MaxConnIdleTime > 0 {
		cfg.MaxConnIdleTime = poolCfg.MaxConnIdleTime
	}
	cfg.AfterConnect = tuneVectorSearch
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	p := &Postgres{pool: pool, dims: dims}
	// Schema is owned by Liquibase (a separate migration step that runs before
	// engram starts — see db/changelog and compose's `migrate` service).
	// engram does not create or alter tables; it only verifies the schema is
	// present and fails fast with an actionable message if migrations have
	// not run yet, rather than throwing opaque "relation does not exist"
	// errors on the first query.
	if err := p.checkSchema(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return p, nil
}

// tuneVectorSearch configures HNSW scans on each new connection. pgvector
// applies WHERE filters after the index scan and by default examines only 40
// candidates, so a project- or tag-scoped search could return few or no rows
// although matches exist, and no search could return more than 40.
// Iterative scans (pgvector 0.8+) keep scanning until the limit is met; older
// versions still get the larger candidate list.
func tuneVectorSearch(ctx context.Context, conn *pgx.Conn) error {
	if _, err := conn.Exec(ctx, fmt.Sprintf("SET hnsw.ef_search = %d", core.MaxSearchLimit)); err != nil {
		return fmt.Errorf("set hnsw.ef_search: %w", err)
	}
	if _, err := conn.Exec(ctx, "SET hnsw.iterative_scan = relaxed_order"); err != nil {
		log.Printf("store: iterative vector scans unavailable (needs pgvector 0.8+): %v", err)
	}
	return nil
}

// checkSchema verifies the expected schema is present. It does NOT create or
// alter anything — that's Liquibase's job (db/changelog). It checks both that
// the notes table exists AND that it has the columns this version of engram
// requires, so a half-applied or out-of-date migration fails fast at startup
// with a clear message instead of surfacing as opaque "column does not exist"
// errors on every query later.
func (p *Postgres) checkSchema(ctx context.Context) error {
	var hasTable bool
	if err := p.pool.QueryRow(ctx,
		`SELECT to_regclass('public.notes') IS NOT NULL`).Scan(&hasTable); err != nil {
		return fmt.Errorf("schema check query failed: %w", err)
	}
	if !hasTable {
		return fmt.Errorf("schema not initialized: the 'notes' table is missing — " +
			"run database migrations (Liquibase) before starting engram; " +
			"see db/changelog and docs/MIGRATIONS.md")
	}
	// Verify columns this engram version depends on. Add to this list when a
	// migration introduces a column the code requires.
	required := []string{"id", "project", "title", "body", "embedding", "embedding_model", "embedding_generation", "search_tsv"}
	for _, col := range required {
		var exists bool
		if err := p.pool.QueryRow(ctx, `
SELECT EXISTS (
  SELECT 1 FROM information_schema.columns
  WHERE table_schema='public' AND table_name='notes' AND column_name=$1
)`, col).Scan(&exists); err != nil {
			return fmt.Errorf("schema column check failed: %w", err)
		}
		if !exists {
			return fmt.Errorf("schema out of date: notes.%s is missing — "+
				"database migrations have not fully applied; run Liquibase "+
				"(see docs/MIGRATIONS.md) before starting engram", col)
		}
	}
	for _, table := range []string{"note_revisions", "note_tombstones", "embedding_meta", "note_chunks"} {
		var exists bool
		if err := p.pool.QueryRow(ctx, `
SELECT EXISTS (
  SELECT 1 FROM information_schema.tables
  WHERE table_schema='public' AND table_name=$1
)`, table).Scan(&exists); err != nil {
			return fmt.Errorf("schema table check failed: %w", err)
		}
		if !exists {
			return fmt.Errorf("schema out of date: %s is missing — "+
				"database migrations have not fully applied; run Liquibase "+
				"(see docs/MIGRATIONS.md) before starting engram", table)
		}
	}
	return p.checkVectorWidth(ctx)
}

// checkVectorWidth catches a common deployment mistake early: ENGRAM_DIMS was
// changed but the migration did not run. A migrated column with vectors is
// only accepted when the operator explicitly confirms the destructive change.
func (p *Postgres) checkVectorWidth(ctx context.Context) error {
	var width int
	err := p.pool.QueryRow(ctx, `
SELECT atttypmod
FROM pg_attribute
WHERE attrelid = 'notes'::regclass AND attname = 'embedding'`).Scan(&width)
	if err != nil {
		return fmt.Errorf("schema vector-width check failed: %w", err)
	}
	if width != p.dims {
		return fmt.Errorf("ENGRAM_DIMS=%d does not match notes.embedding vector(%d); "+
			"run Liquibase with -Ddims=%d to migrate the schema before starting engram "+
			"(changing width clears vectors)", p.dims, width, p.dims)
	}
	// note_chunks is a derived vector index; a width mismatch is just as
	// fatal as the notes column and needs the same migration.
	var chunkWidth int
	err = p.pool.QueryRow(ctx, `
SELECT atttypmod
FROM pg_attribute
WHERE attrelid = 'note_chunks'::regclass AND attname = 'embedding'`).Scan(&chunkWidth)
	if err != nil {
		return fmt.Errorf("schema chunk vector-width check failed: %w", err)
	}
	if chunkWidth != p.dims {
		return fmt.Errorf("ENGRAM_DIMS=%d does not match note_chunks.embedding vector(%d); "+
			"run Liquibase with -Ddims=%d to migrate the schema before starting engram "+
			"(changing width clears vectors)", p.dims, chunkWidth, p.dims)
	}
	return nil
}

func (p *Postgres) Close() error { p.pool.Close(); return nil }

// Ping is a DB-7 liveness check: it avoids the aggregate query set that
// /api/stats needs.
func (p *Postgres) Ping(ctx context.Context) error {
	return p.pool.Ping(ctx)
}

// --- Store implementation ---------------------------------------------------

func (p *Postgres) Upsert(ctx context.Context, n core.Note) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	if err := p.upsert(ctx, tx, n); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// upsert runs the shared transactional upsert logic. Callers are responsible
// for committing (or rolling back) the transaction.
func (p *Postgres) upsert(ctx context.Context, tx pgx.Tx, n core.Note) error {
	now := time.Now().UTC()
	if n.Created.IsZero() {
		n.Created = now
	}
	// The engine owns update timestamps so list ordering and keyset cursors
	// use the same value that is returned to callers. Keep a safe fallback for
	// direct store users while preserving an explicitly supplied timestamp.
	if n.Updated.IsZero() {
		n.Updated = now
	}
	// Lock the per-note revision stream before touching the notes row. Delete
	// uses the same order, so a concurrent write and delete cannot deadlock by
	// each holding one lock while waiting for the other.
	if err := noteRevisionLock(ctx, tx, n.ID); err != nil {
		return err
	}
	if err := checkExpected(ctx, tx, n); err != nil {
		return err
	}
	if err := checkEmbeddingModel(ctx, tx, n); err != nil {
		return err
	}
	if !n.SkipRevision {
		if err := recordBaseline(ctx, tx, n.ID); err != nil {
			return err
		}
	}
	fm, _ := json.Marshal(orEmptyMap(n.Frontmatter))
	tags, _ := json.Marshal(orEmptySlice(n.Tags))

	var emb any
	if len(n.Vector) > 0 {
		emb = pgvector.NewVector(n.Vector)
	}
	embeddingModel := n.EmbeddingModel
	if embeddingModel == "" {
		embeddingModel = "unknown"
	}
	_, err := tx.Exec(ctx, `
INSERT INTO notes (id,project,title,body,frontmatter,tags,content_hash,embedding,embedding_model,embedding_generation,created,updated)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
ON CONFLICT (id) DO UPDATE SET
  project=EXCLUDED.project, title=EXCLUDED.title, body=EXCLUDED.body, frontmatter=EXCLUDED.frontmatter,
  tags=EXCLUDED.tags, content_hash=EXCLUDED.content_hash, embedding=EXCLUDED.embedding,
  embedding_model=EXCLUDED.embedding_model, embedding_generation=EXCLUDED.embedding_generation,
  updated=EXCLUDED.updated`,
		n.ID, n.Project, n.Title, n.Body, string(fm), string(tags), n.ContentHash, emb,
		embeddingModel, n.EmbeddingGeneration, n.Created, n.Updated)
	if err != nil {
		return err
	}

	if err := replaceLinks(ctx, tx, n); err != nil {
		return err
	}
	if err := replaceChunks(ctx, tx, n); err != nil {
		return err
	}
	if !n.SkipRevision {
		if err := recordRevision(ctx, tx, n); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM note_tombstones WHERE note_id=$1`, n.ID); err != nil {
		return err
	}
	return nil
}

func replaceLinks(ctx context.Context, tx pgx.Tx, n core.Note) error {
	if _, err := tx.Exec(ctx, `DELETE FROM links WHERE src=$1`, n.ID); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, l := range n.Links {
		dst := strings.TrimSpace(l)
		if dst == "" || seen[dst] {
			continue
		}
		seen[dst] = true
		if _, err := tx.Exec(ctx, `INSERT INTO links(src,dst) VALUES($1,$2) ON CONFLICT DO NOTHING`, n.ID, dst); err != nil {
			return err
		}
	}
	return nil
}

// checkExpected enforces Note.Expect. The caller holds noteRevisionLock, so
// the row cannot change between this check and the write.
func checkExpected(ctx context.Context, tx pgx.Tx, n core.Note) error {
	if n.Expect == nil {
		return nil
	}
	var same bool
	var err error
	if n.Expect.Updated.IsZero() {
		err = tx.QueryRow(ctx, `SELECT content_hash=$2 FROM notes WHERE id=$1`,
			n.ID, n.Expect.ContentHash).Scan(&same)
	} else {
		err = tx.QueryRow(ctx, `
SELECT date_trunc('microsecond', updated) = date_trunc('microsecond', $2::timestamptz)
       AND content_hash=$3
FROM notes WHERE id=$1`,
			n.ID, n.Expect.Updated, n.Expect.ContentHash).Scan(&same)
	}
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !same) {
		return core.ErrConflict
	}
	return err
}

// checkEmbeddingModel prevents a process with a different configured model
// from writing over vectors owned by another process. It runs inside the same
// transaction as the upsert, so a concurrent model transition cannot slip
// between the check and the write. The advisory lock is shared with the
// resolver, which serializes model transitions with in-flight writes.
func checkEmbeddingModel(ctx context.Context, tx pgx.Tx, n core.Note) error {
	if n.ExpectedEmbeddingModel == "" {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('embedding_model_generation', 0))`); err != nil {
		return err
	}
	var model string
	err := tx.QueryRow(ctx, `SELECT model FROM embedding_meta WHERE id=TRUE`).Scan(&model)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Empty model means the store has not been initialized by a write yet;
	// this process is allowed to claim it.
	if model == "" {
		return nil
	}
	if model != n.ExpectedEmbeddingModel {
		return &embeddingModelConflict{stored: model, configured: n.ExpectedEmbeddingModel}
	}
	return nil
}

type embeddingModelConflict struct {
	stored     string
	configured string
}

func (e *embeddingModelConflict) Error() string {
	return "embedding model " + strconv.Quote(e.configured) +
		" does not match stored model " + strconv.Quote(e.stored) +
		"; another process is using a different model"
}
func (e *embeddingModelConflict) Is(target error) bool {
	return target == core.ErrEmbeddingModelConflict
}

// recordBaseline snapshots the current row before its first tracked change.
// Notes written before revision history existed have no revisions; without a
// baseline, their first edit would destroy the original content for good.
func recordBaseline(ctx context.Context, tx pgx.Tx, noteID string) error {
	_, err := tx.Exec(ctx, `
INSERT INTO note_revisions
  (note_id, revision, op, project, title, body, frontmatter, tags, links, content_hash, created, updated)
SELECT id, 1, $2, project, title, body, frontmatter, tags,
       COALESCE((SELECT jsonb_agg(dst ORDER BY dst) FROM links WHERE src=notes.id), '[]'::jsonb),
       content_hash, created, updated
FROM notes
WHERE id=$1 AND NOT EXISTS (SELECT 1 FROM note_revisions WHERE note_id=$1)`,
		noteID, core.RevisionCreate)
	return err
}

// UpdateVector stores a rebuilt vector and links if the note still holds the
// title and body they were derived from. It never creates a note, touches
// content columns, or appends a revision.
// CheckVersion verifies a note version under the per-note write lock. It is
// used by conditional no-op writes so a concurrent edit cannot be missed
// just because the submitted content was unchanged.
func (p *Postgres) CheckVersion(ctx context.Context, id string, version core.NoteVersion) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := noteRevisionLock(ctx, tx, id); err != nil {
		return err
	}
	n := core.Note{ID: id, Expect: &version}
	if err := checkExpected(ctx, tx, n); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (p *Postgres) UpdateVector(ctx context.Context, n core.Note) (bool, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := noteRevisionLock(ctx, tx, n.ID); err != nil {
		return false, err
	}
	if err := checkExpected(ctx, tx, n); err != nil {
		return false, err
	}
	if err := checkEmbeddingModel(ctx, tx, n); err != nil {
		return false, err
	}
	var emb any
	if len(n.Vector) > 0 {
		emb = pgvector.NewVector(n.Vector)
	}
	model := n.EmbeddingModel
	if model == "" {
		model = "unknown"
	}
	tag, err := tx.Exec(ctx, `
UPDATE notes SET embedding=$2, embedding_model=$3, embedding_generation=$4
WHERE id=$1 AND title=$5 AND body=$6`,
		n.ID, emb, model, n.EmbeddingGeneration, n.Title, n.Body)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if err := replaceLinks(ctx, tx, n); err != nil {
		return false, err
	}
	if err := replaceChunks(ctx, tx, n); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// noteRevisionLock serializes revisions for one note. The advisory lock is
// transaction-scoped, so concurrent writers cannot assign the same revision
// number or interleave snapshot ordering.
func noteRevisionLock(ctx context.Context, tx pgx.Tx, noteID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, noteID)
	return err
}

// nextRevision returns the next revision number for a note. Callers must hold
// noteRevisionLock.
func nextRevision(ctx context.Context, tx pgx.Tx, noteID string) (int64, error) {
	var revision int64
	err := tx.QueryRow(ctx, `
SELECT COALESCE(MAX(revision), 0) + 1 FROM note_revisions WHERE note_id=$1`, noteID).Scan(&revision)
	return revision, err
}

// recordRevision snapshots note content into note_revisions. The caller
// holds noteRevisionLock and uses it to allocate a gapless per-note revision
// sequence.
func recordRevision(ctx context.Context, tx pgx.Tx, n core.Note) error {
	revision, err := nextRevision(ctx, tx, n.ID)
	if err != nil {
		return err
	}
	op := n.RevisionOp
	if op == "" {
		op = core.RevisionUpdate
		if revision == 1 {
			op = core.RevisionCreate
		}
	}
	fm, _ := json.Marshal(orEmptyMap(n.Frontmatter))
	tags, _ := json.Marshal(orEmptySlice(n.Tags))
	links, _ := json.Marshal(orEmptySlice(n.Links))
	_, err = tx.Exec(ctx, `
INSERT INTO note_revisions
  (note_id, revision, op, project, title, body, frontmatter, tags, links, content_hash, created, updated)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		n.ID, revision, op, nullText(n.Project), n.Title, n.Body, string(fm), string(tags), string(links),
		n.ContentHash, n.Created, n.Updated)
	return err
}

func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (p *Postgres) Delete(ctx context.Context, id string) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := noteRevisionLock(ctx, tx, id); err != nil {
		return err
	}
	n, err := scanOneTx(ctx, tx, `SELECT `+noteColumns+` FROM notes WHERE id=$1 FOR UPDATE`, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("note %q: %w", id, core.ErrNotFound)
	}
	if err != nil {
		return err
	}
	n.Links, err = outgoingLinksTx(ctx, tx, id)
	if err != nil {
		return err
	}
	revision, err := nextRevision(ctx, tx, id)
	if err != nil {
		return err
	}
	n.RevisionOp = core.RevisionDelete
	fm, _ := json.Marshal(orEmptyMap(n.Frontmatter))
	tags, _ := json.Marshal(orEmptySlice(n.Tags))
	links, _ := json.Marshal(orEmptySlice(n.Links))
	if _, err := tx.Exec(ctx, `
INSERT INTO note_revisions
  (note_id, revision, op, project, title, body, frontmatter, tags, links, content_hash, created, updated)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		id, revision, core.RevisionDelete, nullText(n.Project), n.Title, n.Body, string(fm), string(tags), string(links),
		n.ContentHash, n.Created, n.Updated); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO note_tombstones (note_id, project, title, revision, deleted_at)
VALUES ($1,$2,$3,$4,now())
ON CONFLICT (note_id) DO UPDATE SET
  project=EXCLUDED.project, title=EXCLUDED.title, revision=EXCLUDED.revision, deleted_at=now()`,
		id, nullText(n.Project), n.Title, revision); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM notes WHERE id=$1`, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// revisionColumns is the decode order for revision scanners.
const revisionColumns = "id,note_id,revision,op,COALESCE(project,''),title,body,frontmatter,tags,links,content_hash,created,updated,recorded_at"

func (p *Postgres) ListRevisions(ctx context.Context, noteID string, limit int) ([]core.Revision, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := p.pool.Query(ctx, `
SELECT `+revisionColumns+`
FROM note_revisions
WHERE note_id=$1
ORDER BY revision DESC
LIMIT $2`, noteID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Revision
	for rows.Next() {
		rev, err := scanRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rev)
	}
	return out, rows.Err()
}

func (p *Postgres) ListRevisionsBefore(ctx context.Context, noteID string, before int64, limit int) ([]core.Revision, error) {
	if limit <= 0 {
		limit = 50
	}
	if before <= 0 {
		return p.ListRevisions(ctx, noteID, limit)
	}
	rows, err := p.pool.Query(ctx, `
SELECT `+revisionColumns+`
FROM note_revisions
WHERE note_id=$1 AND revision < $2
ORDER BY revision DESC
LIMIT $3`, noteID, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Revision
	for rows.Next() {
		rev, err := scanRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rev)
	}
	return out, rows.Err()
}

func (p *Postgres) ListRevisionsAfter(ctx context.Context, noteID string, after int64, limit int) ([]core.Revision, error) {
	if limit <= 0 {
		limit = core.MaxListLimit
	}
	rows, err := p.pool.Query(ctx, `
SELECT `+revisionColumns+`
FROM note_revisions
WHERE note_id=$1 AND revision > $2
ORDER BY revision ASC
LIMIT $3`, noteID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Revision
	for rows.Next() {
		rev, err := scanRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rev)
	}
	return out, rows.Err()
}

func (p *Postgres) GetRevision(ctx context.Context, noteID string, revision int64) (*core.Revision, error) {
	var (
		rev *core.Revision
		err error
	)
	if revision > 0 {
		rev, err = scanRevision(p.pool.QueryRow(ctx, `
SELECT `+revisionColumns+`
FROM note_revisions WHERE note_id=$1 AND revision=$2`, noteID, revision))
	} else {
		rev, err = scanRevision(p.pool.QueryRow(ctx, `
SELECT `+revisionColumns+`
FROM note_revisions WHERE note_id=$1 ORDER BY revision DESC LIMIT 1`, noteID))
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return rev, nil
}

func scanRevision(row rowScanner) (*core.Revision, error) {
	var (
		rev      core.Revision
		fm, tags []byte
		links    []byte
	)
	if err := row.Scan(&rev.ID, &rev.NoteID, &rev.Revision, &rev.Op, &rev.Project,
		&rev.Title, &rev.Body, &fm, &tags, &links, &rev.ContentHash,
		&rev.Created, &rev.Updated, &rev.RecordedAt); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(fm, &rev.Frontmatter); err != nil {
		return nil, fmt.Errorf("unmarshal revision frontmatter: %w", err)
	}
	if err := json.Unmarshal(tags, &rev.Tags); err != nil {
		return nil, fmt.Errorf("unmarshal revision tags: %w", err)
	}
	if err := json.Unmarshal(links, &rev.Links); err != nil {
		return nil, fmt.Errorf("unmarshal revision links: %w", err)
	}
	return &rev, nil
}

func (p *Postgres) ListTombstones(ctx context.Context, limit int) ([]core.Tombstone, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := p.pool.Query(ctx, `
SELECT note_id,COALESCE(project,''),title,revision,deleted_at
FROM note_tombstones
ORDER BY deleted_at DESC, note_id DESC
LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Tombstone
	for rows.Next() {
		var t core.Tombstone
		if err := rows.Scan(&t.NoteID, &t.Project, &t.Title, &t.Revision, &t.DeletedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (p *Postgres) ListTombstonesAfter(ctx context.Context, afterNoteID string, limit int) ([]core.Tombstone, error) {
	if limit <= 0 {
		limit = core.MaxListLimit
	}
	rows, err := p.pool.Query(ctx, `
SELECT note_id,COALESCE(project,''),title,revision,deleted_at
FROM note_tombstones
WHERE note_id > $1
ORDER BY note_id ASC
LIMIT $2`, afterNoteID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Tombstone
	for rows.Next() {
		var t core.Tombstone
		if err := rows.Scan(&t.NoteID, &t.Project, &t.Title, &t.Revision, &t.DeletedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ReplaceHistory atomically replaces one note's complete revision stream
// and tombstone state. It is the exact-import counterpart to ordinary
// append-only writes. The caller supplies revisions in any order; the store
// validates identity/order and persists them without re-embedding.
func (p *Postgres) ReplaceHistory(ctx context.Context, noteID string, revisions []core.Revision, tombstone *core.Tombstone) error {
	if noteID == "" {
		return fmt.Errorf("note id is required")
	}
	if len(revisions) == 0 {
		return fmt.Errorf("history for %q has no revisions", noteID)
	}
	ordered, err := core.NormalizeRevisionHistory(noteID, revisions, tombstone)
	if err != nil {
		return err
	}
	last := ordered[len(ordered)-1]

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := noteRevisionLock(ctx, tx, noteID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM note_tombstones WHERE note_id=$1`, noteID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM links WHERE src=$1`, noteID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM notes WHERE id=$1`, noteID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM note_revisions WHERE note_id=$1`, noteID); err != nil {
		return err
	}
	for _, rev := range ordered {
		fm, _ := json.Marshal(orEmptyMap(rev.Frontmatter))
		tags, _ := json.Marshal(orEmptySlice(rev.Tags))
		links, _ := json.Marshal(orEmptySlice(rev.Links))
		recordedAt := rev.RecordedAt
		if recordedAt.IsZero() {
			recordedAt = rev.Updated
			if recordedAt.IsZero() {
				recordedAt = time.Now().UTC()
			}
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO note_revisions
  (note_id, revision, op, project, title, body, frontmatter, tags, links, content_hash, created, updated, recorded_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
			noteID, rev.Revision, rev.Op, nullText(rev.Project), rev.Title, rev.Body,
			string(fm), string(tags), string(links), rev.ContentHash, rev.Created, rev.Updated, recordedAt); err != nil {
			return err
		}
	}
	if tombstone != nil {
		deletedAt := tombstone.DeletedAt
		if deletedAt.IsZero() {
			deletedAt = time.Now().UTC()
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO note_tombstones (note_id, project, title, revision, deleted_at)
VALUES ($1,$2,$3,$4,$5)`, noteID, nullText(tombstone.Project), tombstone.Title, tombstone.Revision, deletedAt); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	// Recreate the live row from the newest revision with no vector. The
	// engine re-indexes this row after the exact history is in place.
	n := core.Note{
		ID: noteID, Project: last.Project, Title: last.Title, Body: last.Body,
		Frontmatter: last.Frontmatter, Tags: last.Tags, Links: last.Links,
		ContentHash: last.ContentHash, Created: last.Created, Updated: last.Updated,
		SkipRevision: true,
	}
	if err := p.upsert(ctx, tx, n); err != nil {
		return err
	}
	// upsert also rebuilds the live row's outgoing links from the final
	// snapshot. The engine re-indexes the vector after the exact history
	// is in place.
	return tx.Commit(ctx)
}

func (p *Postgres) GetTombstone(ctx context.Context, noteID string) (*core.Tombstone, error) {
	var t core.Tombstone
	err := p.pool.QueryRow(ctx, `
SELECT note_id,COALESCE(project,''),title,revision,deleted_at
FROM note_tombstones WHERE note_id=$1`, noteID).Scan(
		&t.NoteID, &t.Project, &t.Title, &t.Revision, &t.DeletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

const purgeEligibilitySQL = `
WHERE r.recorded_at < $1
  AND r.revision < (
    SELECT MAX(latest.revision) FROM note_revisions latest
    WHERE latest.note_id = r.note_id
  )
  AND NOT EXISTS (
    SELECT 1 FROM note_tombstones t
    WHERE t.note_id = r.note_id AND t.revision = r.revision
  )`

func (p *Postgres) PurgeRevisions(ctx context.Context, before time.Time) (int, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Multiple engram instances may run automatic retention at once. The
	// transaction-scoped advisory lock makes them take turns instead of
	// scanning and deleting the same history concurrently. It does not block
	// ordinary note writes, which only use per-note locks.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('history_retention', 0))`); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM note_revisions r `+purgeEligibilitySQL, before)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// CountPurgeRevisions returns the number of rows PurgeRevisions would remove
// for the same cutoff. Sharing the predicate keeps dry-run and deletion in
// lockstep.
func (p *Postgres) CountPurgeRevisions(ctx context.Context, before time.Time) (int, error) {
	var n int
	if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM note_revisions r `+purgeEligibilitySQL, before).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func (p *Postgres) Get(ctx context.Context, id string) (*core.Note, error) {
	n, err := p.scanOne(ctx, `SELECT `+noteColumns+` FROM notes WHERE id=$1`, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	n.Links, err = p.outgoingLinks(ctx, id)
	if err != nil {
		return nil, err
	}
	return n, nil
}

// noteColumns is the full row decoded by Get, including the vector rendered
// as text so SQL NULL can be distinguished from an actual value.
const noteColumns = "id,COALESCE(project,'') AS project,title,body,frontmatter,tags,content_hash,created,updated,COALESCE(embedding::text,''),COALESCE(embedding_model,'unknown'),COALESCE(embedding_generation,0)"

// noteListColumns is the DB-1 list/export projection. Vectors are large
// derived values only Get needs; list, keyword, re-embed pagination, and
// export paths deliberately leave them in Postgres instead of reading and
// parsing them just to discard them.
const noteListColumns = "id,COALESCE(project,'') AS project,title,body,frontmatter,tags,content_hash,created,updated,COALESCE(embedding_model,'unknown'),COALESCE(embedding_generation,0)"

func (p *Postgres) scanOne(ctx context.Context, q string, args ...any) (*core.Note, error) {
	return scanOneRow(p.pool.QueryRow(ctx, q, args...))
}

func scanOneTx(ctx context.Context, tx pgx.Tx, q string, args ...any) (*core.Note, error) {
	return scanOneRow(tx.QueryRow(ctx, q, args...))
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanOneRow(row rowScanner) (*core.Note, error) {
	var (
		n        core.Note
		fm, tags []byte
		vector   string
	)
	if err := row.Scan(&n.ID, &n.Project, &n.Title, &n.Body, &fm, &tags, &n.ContentHash, &n.Created, &n.Updated, &vector, &n.EmbeddingModel, &n.EmbeddingGeneration); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(fm, &n.Frontmatter); err != nil {
		return nil, fmt.Errorf("unmarshal frontmatter: %w", err)
	}
	if err := json.Unmarshal(tags, &n.Tags); err != nil {
		return nil, fmt.Errorf("unmarshal tags: %w", err)
	}
	if err := decodeVector(vector, &n); err != nil {
		return nil, err
	}
	return &n, nil
}

// decodeVector turns the database's textual vector representation into the
// internal []float32. Empty text means SQL NULL, which is how notes written
// while the embedding provider was unavailable are represented.
func decodeVector(raw string, n *core.Note) error {
	if raw == "" {
		n.Vector = nil
		return nil
	}
	var v pgvector.Vector
	if err := v.Parse(raw); err != nil {
		return fmt.Errorf("decode vector: %w", err)
	}
	n.Vector = v.Slice()
	return nil
}

func (p *Postgres) outgoingLinks(ctx context.Context, id string) ([]string, error) {
	return outgoingLinksQuery(ctx, p.pool, id)
}

func outgoingLinksTx(ctx context.Context, tx pgx.Tx, id string) ([]string, error) {
	return outgoingLinksQuery(ctx, tx, id)
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func outgoingLinksQuery(ctx context.Context, q queryer, id string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT dst FROM links WHERE src=$1 ORDER BY dst`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (p *Postgres) List(ctx context.Context, project string, limit, offset int) ([]core.Note, error) {
	return p.ListFiltered(ctx, core.ListQuery{
		Filter: core.NoteFilter{Project: project}, Limit: limit, Offset: offset,
	})
}

// SearchTitles returns title-prefix matches without selecting note bodies or
// vectors. It is used by the web editor's [[wikilink]] autocomplete.
func (p *Postgres) SearchTitles(ctx context.Context, prefix, project string, limit int) ([]core.TitleEntry, error) {
	if limit <= 0 {
		limit = 10
	}
	args := make([]any, 0, 3)
	where := ""
	next := 1
	if project != "" {
		where = fmt.Sprintf(" WHERE project = $%d", next)
		args = append(args, project)
		next++
	}
	if prefix != "" {
		cond := "left(lower(title), char_length(" + fmt.Sprintf("$%d", next) + ")) = lower(" + fmt.Sprintf("$%d", next) + ")"
		args = append(args, prefix)
		next++
		if where == "" {
			where = " WHERE " + cond
		} else {
			where += " AND " + cond
		}
	}
	args = append(args, limit)
	q := `SELECT id,COALESCE(project,''),title FROM notes` + where +
		` ORDER BY title, id LIMIT $` + fmt.Sprint(next)
	rows, err := p.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]core.TitleEntry, 0, limit)
	for rows.Next() {
		var entry core.TitleEntry
		if err := rows.Scan(&entry.ID, &entry.Project, &entry.Title); err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// filterSQL builds the shared WHERE clause for list, semantic, and keyword
// queries. The placeholder numbering starts at startAt and returns the next
// free position, so callers can splice in ranking parameters.
func filterSQL(f core.NoteFilter, startAt int) (string, []any, int) {
	var conds []string
	var args []any
	next := startAt
	placeholder := func(v any) string {
		args = append(args, v)
		s := fmt.Sprintf("$%d", next)
		next++
		return s
	}
	if f.Project != "" {
		conds = append(conds, "project = "+placeholder(f.Project))
	}
	if len(f.Tags) > 0 {
		// tags is a JSONB array. JSONB containment (@>) only matches when the
		// right operand has the same array shape, so wrap each tag as a
		// one-element array and AND them: tags @> '["a"]' AND tags @> '["b"]'.
		for _, tag := range f.Tags {
			rawTag, _ := json.Marshal(tag)
			conds = append(conds, "tags @> "+placeholder("["+string(rawTag)+"]")+"::jsonb")
		}
	}
	if f.CreatedAfter != nil {
		conds = append(conds, "created >= "+placeholder(*f.CreatedAfter))
	}
	if f.CreatedBefore != nil {
		conds = append(conds, "created <= "+placeholder(*f.CreatedBefore))
	}
	if f.UpdatedAfter != nil {
		conds = append(conds, "updated >= "+placeholder(*f.UpdatedAfter))
	}
	if f.UpdatedBefore != nil {
		conds = append(conds, "updated <= "+placeholder(*f.UpdatedBefore))
	}
	if len(f.Metadata) > 0 {
		raw, _ := json.Marshal(f.Metadata)
		conds = append(conds, "frontmatter @> "+placeholder(string(raw))+"::jsonb")
	}
	if len(conds) == 0 {
		return "", args, next
	}
	return " WHERE " + strings.Join(conds, " AND "), args, next
}

func (p *Postgres) ListFiltered(ctx context.Context, q core.ListQuery) ([]core.Note, error) {
	if q.Limit <= 0 {
		q.Limit = 50
	}
	where, args, next := filterSQL(q.Filter, 1)
	var sb strings.Builder
	sb.WriteString(`SELECT ` + noteListColumns + ` FROM notes`)
	sb.WriteString(where)
	if q.After != nil {
		// (updated,id) keyset comparison: strictly older, or same instant
		// with a smaller id. This is stable under concurrent inserts.
		cond := ""
		if where == "" {
			cond = " WHERE "
		} else {
			cond = " AND "
		}
		updatedPh := fmt.Sprintf("$%d", next)
		args = append(args, q.After.Updated)
		next++
		idPh := fmt.Sprintf("$%d", next)
		args = append(args, q.After.ID)
		next++
		sb.WriteString(cond + `(updated < ` + updatedPh + ` OR (updated = ` + updatedPh + ` AND id < ` + idPh + `))`)
		sb.WriteString(` ORDER BY updated DESC, id DESC LIMIT `)
	} else {
		sb.WriteString(` ORDER BY updated DESC, id DESC LIMIT `)
	}
	limitPh := fmt.Sprintf("$%d", next)
	args = append(args, q.Limit)
	next++
	sb.WriteString(limitPh)
	if q.After == nil && q.Offset > 0 {
		offPh := fmt.Sprintf("$%d", next)
		args = append(args, q.Offset)
		sb.WriteString(" OFFSET " + offPh)
	}
	rows, err := p.pool.Query(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	notes, err := p.scanMany(rows)
	if err != nil {
		return nil, err
	}
	return notes, nil
}

// ExportSnapshot is implemented in export_snapshot.go.

// ListAfter returns up to `limit` notes whose ID is lexicographically greater
// than `afterID`, ordered by ID asc. It is used for cursor-based pagination
// in bulk operations (e.g. reembedAll) so that concurrent writes cannot cause
// records to be skipped or double-processed.
func (p *Postgres) ListAfter(ctx context.Context, afterID string, limit int) ([]core.Note, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := p.pool.Query(ctx, `
SELECT `+noteListColumns+`
FROM notes
WHERE id > $1
ORDER BY id ASC
LIMIT $2`, afterID, limit)
	if err != nil {
		return nil, err
	}
	return p.scanMany(rows)
}

func (p *Postgres) scanManyTx(ctx context.Context, tx pgx.Tx, query string, args ...any) ([]core.Note, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return p.scanMany(rows)
}

func (p *Postgres) scanMany(rows pgx.Rows) ([]core.Note, error) {
	defer rows.Close()
	var out []core.Note
	for rows.Next() {
		var (
			n        core.Note
			fm, tags []byte
		)
		if err := rows.Scan(&n.ID, &n.Project, &n.Title, &n.Body, &fm, &tags, &n.ContentHash, &n.Created, &n.Updated, &n.EmbeddingModel, &n.EmbeddingGeneration); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(fm, &n.Frontmatter); err != nil {
			return nil, fmt.Errorf("unmarshal frontmatter: %w", err)
		}
		if err := json.Unmarshal(tags, &n.Tags); err != nil {
			return nil, fmt.Errorf("unmarshal tags: %w", err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// hydrateLinks populates outgoing links for a result set in one query.
// Search result rows do not carry links, but callers rely on Note.Links for
// MCP context controls (include_links) and link suggestions.
func (p *Postgres) hydrateLinks(ctx context.Context, notes []core.Note) error {
	return hydrateLinksQuery(ctx, p.pool, notes)
}

func hydrateLinksQuery(ctx context.Context, q queryer, notes []core.Note) error {
	if len(notes) == 0 {
		return nil
	}
	ids := make([]string, 0, len(notes))
	for _, n := range notes {
		ids = append(ids, n.ID)
	}
	rows, err := q.Query(ctx,
		`SELECT src, dst FROM links WHERE src = ANY($1) ORDER BY src, dst`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	byID := make(map[string][]string, len(notes))
	for rows.Next() {
		var src, dst string
		if err := rows.Scan(&src, &dst); err != nil {
			return err
		}
		byID[src] = append(byID[src], dst)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range notes {
		notes[i].Links = byID[notes[i].ID]
	}
	return nil
}

func (p *Postgres) Count(ctx context.Context) (int, error) {
	var n int
	err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM notes`).Scan(&n)
	return n, err
}

// MissingVectorIDs returns the IDs of notes with no embedding yet, e.g.
// written while the embed endpoint was down. Reembed's default mode uses
// this to backfill only what's missing instead of rebuilding every vector.
func (p *Postgres) MissingVectorIDs(ctx context.Context) ([]string, error) {
	rows, err := p.pool.Query(ctx, `
SELECT id FROM notes
WHERE embedding IS NULL
   OR (
     EXISTS (SELECT 1 FROM embedding_meta WHERE id = TRUE AND model <> '')
     AND embedding_generation <> (SELECT generation FROM embedding_meta WHERE id = TRUE)
   )`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Stats gathers summary counts with a handful of aggregate queries. It is
// meant for occasional dashboard/CLI use, not a hot path, so a few round
// trips (rather than one large UNION) keeps each query simple and readable.
func (p *Postgres) EmbeddingState(ctx context.Context) (core.EmbeddingState, error) {
	var st core.EmbeddingState
	err := p.pool.QueryRow(ctx,
		`SELECT model, generation FROM embedding_meta WHERE id = TRUE`).Scan(&st.Model, &st.Generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.EmbeddingState{}, nil
	}
	if err != nil {
		return core.EmbeddingState{}, err
	}
	return st, nil
}

func (p *Postgres) SetEmbeddingState(ctx context.Context, model string, generation int64) error {
	_, err := p.pool.Exec(ctx, `
INSERT INTO embedding_meta (id, model, generation, updated)
VALUES (TRUE, $1, $2, now())
ON CONFLICT (id) DO UPDATE SET
  model = EXCLUDED.model, generation = EXCLUDED.generation, updated = now()`,
		model, generation)
	return err
}

// ResolveEmbeddingState atomically records a non-empty configured model. If
// another process already recorded a different model, its generation is
// advanced, not silently reused. The subsequent write's model check prevents
// the previous process from committing vectors under the new generation.
func (p *Postgres) ResolveEmbeddingState(ctx context.Context, model string) (core.EmbeddingState, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return core.EmbeddingState{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('embedding_model_generation', 0))`); err != nil {
		return core.EmbeddingState{}, err
	}
	var st core.EmbeddingState
	err = tx.QueryRow(ctx, `SELECT model, generation FROM embedding_meta WHERE id=TRUE FOR UPDATE`).
		Scan(&st.Model, &st.Generation)
	if errors.Is(err, pgx.ErrNoRows) {
		st = core.EmbeddingState{Model: model, Generation: 1}
		if _, err := tx.Exec(ctx, `
INSERT INTO embedding_meta (id, model, generation, updated)
VALUES (TRUE, $1, $2, now())`, model, st.Generation); err != nil {
			return core.EmbeddingState{}, err
		}
		return st, tx.Commit(ctx)
	}
	if err != nil {
		return core.EmbeddingState{}, err
	}
	if st.Generation <= 0 {
		st.Generation = 1
	}
	if st.Model != model {
		if st.Model != "" {
			st.Generation++
		}
		st.Model = model
		if _, err := tx.Exec(ctx, `
UPDATE embedding_meta SET model=$1, generation=$2, updated=now() WHERE id=TRUE`,
			st.Model, st.Generation); err != nil {
			return core.EmbeddingState{}, err
		}
	}
	return st, tx.Commit(ctx)
}

func (p *Postgres) Stats(ctx context.Context) (core.Stats, error) {
	var st core.Stats

	if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM notes`).Scan(&st.TotalNotes); err != nil {
		return st, fmt.Errorf("count notes: %w", err)
	}

	rows, err := p.pool.Query(ctx, `
SELECT project, COUNT(*) FROM notes
WHERE project IS NOT NULL AND project <> ''
GROUP BY project ORDER BY project`)
	if err != nil {
		return st, fmt.Errorf("notes by project: %w", err)
	}
	byProject := map[string]int{}
	for rows.Next() {
		var proj string
		var n int
		if err := rows.Scan(&proj, &n); err != nil {
			rows.Close()
			return st, fmt.Errorf("scan notes by project: %w", err)
		}
		byProject[proj] = n
	}
	if err := rows.Err(); err != nil {
		return st, fmt.Errorf("notes by project: %w", err)
	}
	rows.Close()
	st.NotesByProject = byProject
	st.TotalProjects = len(byProject)

	if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM links`).Scan(&st.TotalLinks); err != nil {
		return st, fmt.Errorf("count links: %w", err)
	}

	if err := p.pool.QueryRow(ctx, `SELECT COUNT(*) FROM notes WHERE embedding IS NULL OR (EXISTS (SELECT 1 FROM embedding_meta WHERE id = TRUE AND model <> '') AND embedding_generation <> (SELECT generation FROM embedding_meta WHERE id = TRUE))`).Scan(&st.NotesMissingVector); err != nil {
		return st, fmt.Errorf("count notes missing vector: %w", err)
	}

	if err := p.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM notes WHERE updated >= now() - interval '7 days'`).Scan(&st.UpdatedLast7Days); err != nil {
		return st, fmt.Errorf("count recently updated notes: %w", err)
	}

	return st, nil
}

// SearchSemantic runs pgvector KNN directly in SQL — the DB does the ranking,
// so this scales with the HNSW index instead of pulling all vectors into Go.
func (p *Postgres) SearchSemantic(ctx context.Context, project string, query []float32, limit int) ([]core.SearchHit, error) {
	return p.SearchSemanticFiltered(ctx, core.NoteFilter{Project: project}, query, limit)
}

func (p *Postgres) SearchSemanticFiltered(ctx context.Context, f core.NoteFilter, query []float32, limit int) ([]core.SearchHit, error) {
	if limit <= 0 {
		limit = 10
	}
	// The vector literal is $1; structured filters follow it, then LIMIT.
	filterWhere, filterArgs, next := filterSQL(f, 2)
	hasFilters := len(filterArgs) > 0
	generation := `embedding IS NOT NULL
   AND (
     NOT EXISTS (SELECT 1 FROM embedding_meta WHERE id = TRUE AND model <> '')
     OR embedding_generation = (SELECT generation FROM embedding_meta WHERE id = TRUE)
   )`
	if filterWhere == "" {
		filterWhere = " WHERE " + generation
	} else {
		filterWhere += " AND " + generation
	}
	limitPh := fmt.Sprintf("$%d", next)
	args := append([]any{pgvector.NewVector(query)}, filterArgs...)
	args = append(args, limit)
	q := `
SELECT id,COALESCE(project,'') AS project,title,body,frontmatter,tags,content_hash,created,updated,
       COALESCE(embedding_model,'unknown'),COALESCE(embedding_generation,0),
       1 - (embedding <=> $1) AS score
FROM notes` + filterWhere + `
ORDER BY embedding <=> $1
LIMIT ` + limitPh
	hits, err := p.querySemantic(ctx, q, args)
	if err != nil {
		return nil, err
	}
	// HNSW applies structured filters after the approximate index scan. When
	// a selective filter matches fewer rows than the requested limit, the
	// index can exhaust its scan budget on non-matching rows and return an
	// underfilled or empty page. Retry that case as an exact filtered scan so
	// the result count and ordering do not depend on the index's candidate
	// budget. Unfiltered searches keep the direct index path.
	if hasFilters && len(hits) < limit {
		exact := `
WITH filtered AS MATERIALIZED (
  SELECT id, embedding FROM notes` + filterWhere + `
)
SELECT n.id,COALESCE(n.project,'') AS project,n.title,n.body,n.frontmatter,n.tags,
       n.content_hash,n.created,n.updated,
       COALESCE(n.embedding_model,'unknown'),COALESCE(n.embedding_generation,0),
       1 - (n.embedding <=> $1) AS score
FROM notes n JOIN filtered f ON f.id = n.id
ORDER BY n.embedding <=> $1
LIMIT ` + limitPh
		exactHits, exactErr := p.querySemantic(ctx, exact, args)
		if exactErr != nil {
			return nil, exactErr
		}
		hits = exactHits
	}
	notes := make([]core.Note, len(hits))
	for i := range hits {
		notes[i] = hits[i].Note
	}
	if err := p.hydrateLinks(ctx, notes); err != nil {
		return nil, err
	}
	for i := range hits {
		hits[i].Note.Links = notes[i].Links
	}
	// relaxed_order lets pgvector keep scanning past filtered-out HNSW
	// candidates until it finds enough matches. It may return those matches
	// slightly out of distance order, so restore the ranking contract here.
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	return hits, nil
}

// querySemantic executes one semantic query and decodes its note rows.
func (p *Postgres) querySemantic(ctx context.Context, q string, args []any) ([]core.SearchHit, error) {
	rows, err := p.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []core.SearchHit
	for rows.Next() {
		var (
			n        core.Note
			fm, tags []byte
			score    float64
		)
		if err := rows.Scan(&n.ID, &n.Project, &n.Title, &n.Body, &fm, &tags, &n.ContentHash, &n.Created, &n.Updated, &n.EmbeddingModel, &n.EmbeddingGeneration, &score); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(fm, &n.Frontmatter)
		_ = json.Unmarshal(tags, &n.Tags)
		hits = append(hits, core.SearchHit{Note: n, Score: score, Kind: "semantic"})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return hits, nil
}

func (p *Postgres) KeywordSearch(ctx context.Context, project, q string, limit int) ([]core.Note, error) {
	return p.KeywordSearchFiltered(ctx, core.NoteFilter{Project: project}, q, limit)
}

func (p *Postgres) KeywordSearchFiltered(ctx context.Context, f core.NoteFilter, q string, limit int) ([]core.Note, error) {
	if limit <= 0 {
		limit = 20
	}
	// The query text is $1 and the escaped title pattern is $2; structured
	// filters follow them, then LIMIT. Escaping keeps % and _ literal instead
	// of letting them turn into wildcards that match every note.
	where, args, next := filterSQL(f, 3)
	args = append([]any{strings.ToLower(q), "%" + escapeLikePattern(strings.ToLower(q)) + "%"}, args...)
	limitPh := fmt.Sprintf("$%d", next)
	args = append(args, limit)
	base := `(search_tsv @@ plainto_tsquery('english', $1)
   OR lower(title) LIKE $2 ESCAPE E'\\')`
	if where == "" {
		where = " WHERE " + base
	} else {
		where += " AND " + base
	}
	sql := `
SELECT ` + noteListColumns + `
FROM notes` + where + `
ORDER BY ts_rank(search_tsv, plainto_tsquery('english', $1)) DESC
LIMIT ` + limitPh
	rows, err := p.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	notes, err := p.scanMany(rows)
	if err != nil {
		return nil, err
	}
	if err := p.hydrateLinks(ctx, notes); err != nil {
		return nil, err
	}
	return notes, nil
}

func (p *Postgres) Backlinks(ctx context.Context, idOrTitle, titleHint string) ([]core.Backlink, error) {
	key := strings.ToLower(strings.TrimSpace(idOrTitle))
	hint := strings.ToLower(strings.TrimSpace(titleHint))
	rows, err := p.pool.Query(ctx, `
SELECT DISTINCT n.id, n.title FROM links l
JOIN notes n ON n.id = l.src
WHERE lower(l.dst) = $1
   OR lower(l.dst) = (SELECT lower(title) FROM notes WHERE id=$2 LIMIT 1)
   OR lower(l.dst) = (SELECT lower(id) FROM notes WHERE lower(title)=lower($2) LIMIT 1)
   OR ($3 <> '' AND lower(l.dst) = $3)
ORDER BY n.title`, key, idOrTitle, hint)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Backlink
	for rows.Next() {
		var b core.Backlink
		if err := rows.Scan(&b.ID, &b.Title); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// escapeLikePattern quotes LIKE metacharacters so a user query is matched
// literally. The query is passed through lower() on both sides, and the
// pattern uses a backslash escape, matching the ESCAPE clause above.
func escapeLikePattern(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	return strings.ReplaceAll(s, `_`, `\_`)
}

func orEmptyMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
func orEmptySlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
