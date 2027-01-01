package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"github.com/davasorus/engram/internal/core"
)

// chunkMatchSQL chooses each note's best-matching chunk before ranking notes.
// The subquery + LIMIT can use the chunk HNSW index; the outer DISTINCT ON
// groups by note. A filtered exact fallback runs over the materialized filter
// when the approximate filtered scan under-fills.
const chunkMatchSQL = `
WITH ranked AS (
  SELECT c.note_id, c.ordinal, c.heading, c.text, c.content_hash,
         1 - (c.embedding <=> $1) AS score
  FROM note_chunks c
  JOIN notes n ON n.id = c.note_id
  %s
  ORDER BY c.embedding <=> $1
  LIMIT %s
), best AS (
  SELECT DISTINCT ON (note_id) note_id, ordinal, heading, text, content_hash, score
  FROM ranked
  ORDER BY note_id, score DESC
)
SELECT n.id,COALESCE(n.project,'') AS project,n.title,n.body,n.frontmatter,n.tags,
       n.content_hash,n.created,n.updated,
       COALESCE(n.embedding_model,'unknown'),COALESCE(n.embedding_generation,0),
       b.score, b.text, b.heading, b.ordinal
FROM best b JOIN notes n ON n.id = b.note_id
ORDER BY b.score DESC
LIMIT %s`

func (p *Postgres) SearchChunks(ctx context.Context, f core.NoteFilter, query []float32, limit int) ([]core.SearchHit, error) {
	if limit <= 0 {
		limit = 10
	}
	// $1 is the query vector; structured filters follow it; candidate and
	// final LIMIT placeholders are computed last. Note predicates and chunk
	// generation predicates stay separate: the exact fallback first
	// materializes matching notes, then applies the generation test to chunks.
	noteWhere, filterArgs, next := chunkFilterSQL(f, 2)
	generation := `(
     NOT EXISTS (SELECT 1 FROM embedding_meta WHERE id = TRUE AND model <> '')
     OR c.embedding_generation = (SELECT generation FROM embedding_meta WHERE id = TRUE)
   )`
	chunkWhere := generation
	filterWhere := noteWhere
	if filterWhere == "" {
		filterWhere = " WHERE c.embedding IS NOT NULL AND " + chunkWhere
	} else {
		filterWhere += " AND c.embedding IS NOT NULL AND " + chunkWhere
	}
	candidatePh := fmt.Sprintf("$%d", next)
	next++
	limitPh := fmt.Sprintf("$%d", next)
	args := append([]any{pgvector.NewVector(query)}, filterArgs...)
	candidateLimit := limit * 20
	if candidateLimit < limit {
		candidateLimit = limit
	}
	args = append(args, candidateLimit, limit)
	q := fmt.Sprintf(chunkMatchSQL, filterWhere, candidatePh, limitPh)

	hits, err := p.queryChunks(ctx, q, args)
	if err != nil {
		return nil, err
	}
	// HNSW can under-fill when filters exclude many candidates. Retry as an
	// exact scan of the filtered notes so the result count doesn't depend on
	// the index candidate budget.
	if len(filterArgs) > 0 && len(hits) < limit {
		filtered := `WITH filtered AS MATERIALIZED (
  SELECT id FROM notes n` + noteWhere + `
), ranked AS (
  SELECT c.note_id, c.ordinal, c.heading, c.text, c.content_hash,
         1 - (c.embedding <=> $1) AS score
  FROM note_chunks c
  JOIN filtered f ON f.id = c.note_id
  WHERE c.embedding IS NOT NULL AND ` + chunkWhere + `
  ORDER BY c.embedding <=> $1
  LIMIT ` + candidatePh + `
), best AS (
  SELECT DISTINCT ON (note_id) note_id, ordinal, heading, text, content_hash, score
  FROM ranked
  ORDER BY note_id, score DESC
)
SELECT n.id,COALESCE(n.project,'') AS project,n.title,n.body,n.frontmatter,n.tags,
       n.content_hash,n.created,n.updated,
       COALESCE(n.embedding_model,'unknown'),COALESCE(n.embedding_generation,0),
       b.score, b.text, b.heading, b.ordinal
FROM best b JOIN notes n ON n.id = b.note_id
ORDER BY b.score DESC
LIMIT ` + limitPh
		exactHits, exactErr := p.queryChunks(ctx, filtered, args)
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
	return hits, nil
}

// chunkFilterSQL mirrors filterSQL but qualifies notes columns with n.
func chunkFilterSQL(f core.NoteFilter, startAt int) (string, []any, int) {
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
		conds = append(conds, "n.project = "+placeholder(f.Project))
	}
	for _, tag := range f.Tags {
		rawTag, _ := json.Marshal(tag)
		conds = append(conds, "n.tags @> "+placeholder("["+string(rawTag)+"]")+"::jsonb")
	}
	if f.CreatedAfter != nil {
		conds = append(conds, "n.created >= "+placeholder(*f.CreatedAfter))
	}
	if f.CreatedBefore != nil {
		conds = append(conds, "n.created <= "+placeholder(*f.CreatedBefore))
	}
	if f.UpdatedAfter != nil {
		conds = append(conds, "n.updated >= "+placeholder(*f.UpdatedAfter))
	}
	if f.UpdatedBefore != nil {
		conds = append(conds, "n.updated <= "+placeholder(*f.UpdatedBefore))
	}
	if len(f.Metadata) > 0 {
		raw, _ := json.Marshal(f.Metadata)
		conds = append(conds, "n.frontmatter @> "+placeholder(string(raw))+"::jsonb")
	}
	if len(conds) == 0 {
		return "", args, next
	}
	return " WHERE " + joinAnd(conds), args, next
}

func joinAnd(conds []string) string {
	out := ""
	for i, c := range conds {
		if i > 0 {
			out += " AND "
		}
		out += c
	}
	return out
}

func (p *Postgres) queryChunks(ctx context.Context, q string, args []any) ([]core.SearchHit, error) {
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
			hit      core.SearchHit
			head     string
			ordinal  int
		)
		if err := rows.Scan(&n.ID, &n.Project, &n.Title, &n.Body, &fm, &tags,
			&n.ContentHash, &n.Created, &n.Updated, &n.EmbeddingModel,
			&n.EmbeddingGeneration, &hit.Score, &n.Excerpt, &head, &ordinal); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(fm, &n.Frontmatter)
		_ = json.Unmarshal(tags, &n.Tags)
		hit.Note = n
		hit.Kind = "semantic"
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return hits, nil
}

func (p *Postgres) MissingChunkIDs(ctx context.Context) ([]string, error) {
	rows, err := p.pool.Query(ctx, `
SELECT n.id
FROM notes n
WHERE (
    NOT EXISTS (
      SELECT 1 FROM note_chunks c WHERE c.note_id = n.id
    )
    AND btrim(n.body) <> ''
  )
  OR EXISTS (
    SELECT 1 FROM note_chunks c
    WHERE c.note_id = n.id
      AND (
        c.embedding IS NULL
        OR c.embedding_generation <> n.embedding_generation
        OR c.embedding_model <> n.embedding_model
        OR c.content_hash <> n.content_hash
      )
  )
ORDER BY n.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// replaceChunks rewrites one note's derived chunk index. ChunksSet means the
// slice is authoritative even when empty. Without ChunksSet, an empty slice
// on a content-unchanged write preserves the existing derived index.
func replaceChunks(ctx context.Context, tx pgx.Tx, n core.Note) error {
	if !n.ChunksSet && len(n.Chunks) == 0 {
		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM note_chunks WHERE note_id=$1)`, n.ID).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return nil
		}
	}
	chunks := n.Chunks
	if len(chunks) == 0 && !n.ChunksSet {
		chunks = core.SplitNoteChunks(n.Body)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM note_chunks WHERE note_id=$1`, n.ID); err != nil {
		return err
	}
	for i := range chunks {
		chunks[i].Ordinal = i
		if chunks[i].Text == "" {
			continue
		}
		var emb any
		if len(chunks[i].Vector) > 0 {
			emb = pgvector.NewVector(chunks[i].Vector)
		}
		model := chunks[i].Model
		if model == "" {
			model = n.EmbeddingModel
		}
		generation := chunks[i].Generation
		if generation == 0 {
			generation = n.EmbeddingGeneration
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO note_chunks
  (note_id, ordinal, heading, text, content_hash, embedding, embedding_model, embedding_generation)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			n.ID, chunks[i].Ordinal, chunks[i].Heading, chunks[i].Text,
			n.ContentHash, emb, model, generation); err != nil {
			return err
		}
	}
	return nil
}
