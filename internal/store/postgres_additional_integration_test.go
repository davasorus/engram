//go:build integration

package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/store"
)

func startRawPG(t *testing.T) (string, func()) {
	t.Helper()
	ctx := context.Background()
	ctr, err := postgres.Run(ctx,
		"pgvector/pgvector:pg16",
		postgres.WithDatabase("engram"),
		postgres.WithUsername("engram"),
		postgres.WithPassword("engram"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(60*time.Second)),
	)
	if err != nil {
		t.Fatalf("start pgvector container: %v", err)
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		_ = ctr.Terminate(ctx)
		t.Fatalf("connection string: %v", err)
	}
	return dsn, func() { _ = ctr.Terminate(context.Background()) }
}

func TestPostgresOpenWithPoolAndInvalidDSN(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)

	st, err := store.OpenWithPool(ctx, dsn, 4, store.PoolConfig{
		MaxConns:        4,
		MinConns:        1,
		MaxConnLifetime: time.Minute,
		MaxConnIdleTime: time.Minute,
	})
	if err != nil {
		t.Fatalf("OpenWithPool: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := store.Open(ctx, "not a valid dsn", 4); err == nil {
		t.Fatal("expected malformed DSN to be rejected")
	}
}

func TestPostgresSchemaValidationFailures(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()

	// A reachable database without the notes table must fail fast.
	if _, err := store.Open(ctx, dsn, 4); err == nil || !strings.Contains(err.Error(), "schema not initialized") {
		t.Fatalf("missing schema error = %v", err)
	}

	// A partially migrated notes table must also fail fast.
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, `CREATE TABLE notes (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatalf("create partial notes table: %v", err)
	}
	if _, err := store.Open(ctx, dsn, 4); err == nil || !strings.Contains(err.Error(), "schema out of date") {
		t.Fatalf("missing columns error = %v", err)
	}
}

func TestPostgresErrorPaths(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	// Closed-pool calls exercise query/exec/begin error returns.
	_ = st.Close()
	note := core.Note{ID: "x", Title: "X", Body: "body", Vector: []float32{1, 0, 0, 0}}
	if err := st.Upsert(ctx, note); err == nil {
		t.Fatal("expected Upsert error on closed pool")
	}
	if _, err := st.BeginTx(ctx); err == nil {
		t.Fatal("expected BeginTx error on closed pool")
	}
	if _, err := st.Get(ctx, "x"); err == nil {
		t.Fatal("expected Get error on closed pool")
	}
	if _, err := st.List(ctx, "", 10, 0); err == nil {
		t.Fatal("expected List error on closed pool")
	}
	if _, err := st.ListAfter(ctx, "", 10); err == nil {
		t.Fatal("expected ListAfter error on closed pool")
	}
	if _, err := st.Count(ctx); err == nil {
		t.Fatal("expected Count error on closed pool")
	}
	if _, err := st.MissingVectorIDs(ctx); err == nil {
		t.Fatal("expected MissingVectorIDs error on closed pool")
	}
	if _, err := st.Stats(ctx); err == nil {
		t.Fatal("expected Stats error on closed pool")
	}
	if _, err := st.SearchSemantic(ctx, "", []float32{1, 0, 0, 0}, 10); err == nil {
		t.Fatal("expected SearchSemantic error on closed pool")
	}
	if _, err := st.KeywordSearch(ctx, "", "x", 10); err == nil {
		t.Fatal("expected KeywordSearch error on closed pool")
	}
	if _, err := st.Backlinks(ctx, "x", ""); err == nil {
		t.Fatal("expected Backlinks error on closed pool")
	}
	if err := st.Delete(ctx, "x"); err == nil {
		t.Fatal("expected Delete error on closed pool")
	}
}

func TestPostgresMalformedJSONAndTransactions(t *testing.T) {
	ctx := context.Background()
	dsn, done := startRawPG(t)
	defer done()
	applySchema(t, ctx, dsn, 4)
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.UpsertTx(ctx, nil, core.Note{ID: "nil-tx"}); err == nil {
		t.Fatal("expected nil transaction to be rejected")
	}
	if err := st.UpsertTx(ctx, fakeTx{}, core.Note{ID: "bad-tx"}); err == nil {
		t.Fatal("expected unsupported transaction type to be rejected")
	}

	// Insert syntactically valid JSON with the wrong shapes so the scan paths
	// exercise their unmarshal error branches.
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, `INSERT INTO notes (id,title,body,frontmatter,tags,content_hash,embedding,created,updated)
		VALUES ('bad-fm','Bad','body','[]','[]','','[1,0,0,0]',now(),now())`); err != nil {
		t.Fatalf("insert bad frontmatter: %v", err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO notes (id,title,body,frontmatter,tags,content_hash,embedding,created,updated)
		VALUES ('bad-tags','Bad','body','{}','{}','','[1,0,0,0]',now(),now())`); err != nil {
		t.Fatalf("insert bad tags: %v", err)
	}
	if _, err := st.Get(ctx, "bad-fm"); err == nil {
		t.Fatal("expected Get to report malformed frontmatter")
	}
	if _, err := st.Get(ctx, "bad-tags"); err == nil {
		t.Fatal("expected Get to report malformed tags")
	}
	if _, err := st.List(ctx, "", 10, 0); err == nil {
		t.Fatal("expected List to report malformed JSON")
	}
	if _, err := st.KeywordSearch(ctx, "", "bad", 10); err == nil {
		t.Fatal("expected KeywordSearch to report malformed JSON")
	}
	if _, err := st.SearchSemantic(ctx, "", []float32{1, 0, 0, 0}, 10); err != nil {
		t.Fatalf("semantic search should tolerate malformed JSON: %v", err)
	}
	if _, err := st.ListAfter(ctx, "", 10); err == nil {
		t.Fatal("expected ListAfter to report malformed JSON")
	}

	tx, err := st.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := tx.Exec(ctx, "this is not valid sql"); err == nil {
		t.Fatal("expected invalid SQL to return an error")
	}
}

type fakeTx struct{}

func (fakeTx) Exec(context.Context, string, ...any) error { return nil }
func (fakeTx) Commit(context.Context) error               { return nil }
func (fakeTx) Rollback(context.Context) error             { return nil }
