package store

import (
	"context"
	"fmt"
	"iter"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/davasorus/engram/internal/core"
)

// ExportSnapshot streams a consistent export from one REPEATABLE READ
// transaction. Live notes are iterated by ID in bounded pages; revisions
// and tombstones are read through the same transaction so the export cannot
// mix states from different moments.
func (p *Postgres) ExportSnapshot(ctx context.Context, req core.ExportRequest) iter.Seq2[core.ExportBatch, error] {
	return func(yield func(core.ExportBatch, error) bool) {
		tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{
			IsoLevel:   pgx.RepeatableRead,
			AccessMode: pgx.ReadOnly,
		})
		if err != nil {
			yield(core.ExportBatch{}, err)
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()

		if len(req.IDs) > 0 {
			notes, err := exportNotesByIDs(ctx, p, tx, req.Filter, req.IDs)
			if err != nil {
				yield(core.ExportBatch{}, err)
				return
			}
			if len(notes) > 0 {
				batch, err := p.exportBatch(ctx, tx, req, notes)
				if err != nil {
					yield(core.ExportBatch{}, err)
					return
				}
				if !yield(batch, nil) {
					return
				}
			}
		} else {
			afterID := ""
			for {
				pageSize := exportPageSize
				if req.Limit > 0 && req.Limit < pageSize {
					pageSize = req.Limit
				}
				notes, err := exportNotesPage(ctx, p, tx, req.Filter, afterID, pageSize)
				if err != nil {
					yield(core.ExportBatch{}, err)
					return
				}
				if len(notes) == 0 {
					break
				}
				batch, err := p.exportBatch(ctx, tx, req, notes)
				if err != nil {
					yield(core.ExportBatch{}, err)
					return
				}
				if !yield(batch, nil) {
					return
				}
				if req.Limit > 0 || len(notes) < pageSize {
					break
				}
				afterID = notes[len(notes)-1].ID
			}
		}

		if !req.IncludeHistory {
			return
		}
		// Tombstones are exported independently of live-note iteration:
		// a deleted note has no live row. Their revision streams and the
		// tombstone rows come from the same transaction as the notes above.
		afterStone := ""
		for {
			stones, err := exportTombstonesPage(ctx, tx, req.Filter.Project, req.IDs, afterStone, exportPageSize)
			if err != nil {
				yield(core.ExportBatch{}, err)
				return
			}
			if len(stones) == 0 {
				break
			}
			batch := core.ExportBatch{Tombstones: stones}
			ids := make([]string, 0, len(stones))
			for _, stone := range stones {
				ids = append(ids, stone.NoteID)
			}
			batch.Revisions, err = exportRevisionsForNotes(ctx, tx, ids)
			if err != nil {
				yield(core.ExportBatch{}, err)
				return
			}
			if !yield(batch, nil) {
				return
			}
			if len(stones) < exportPageSize {
				break
			}
			afterStone = stones[len(stones)-1].NoteID
		}
		if len(req.IDs) == 0 {
			return
		}
		// Exact-ID history exports also cover revision streams whose live
		// row and tombstone are both gone (for example after retention
		// cleanup). Emit those after live and deleted streams.
		orphans, err := exportOrphanRevisions(ctx, tx, req.IDs)
		if err != nil {
			yield(core.ExportBatch{}, err)
			return
		}
		for _, id := range req.IDs {
			revs := orphans[id]
			if len(revs) == 0 {
				continue
			}
			if !yield(core.ExportBatch{Revisions: revs}, nil) {
				return
			}
		}
	}
}

const exportPageSize = 500

func (p *Postgres) exportBatch(ctx context.Context, tx pgx.Tx, req core.ExportRequest, notes []core.Note) (core.ExportBatch, error) {
	batch := core.ExportBatch{Notes: notes}
	if len(notes) == 0 {
		return batch, nil
	}
	ids := make([]string, 0, len(notes))
	for _, n := range notes {
		ids = append(ids, n.ID)
	}
	if err := hydrateLinksQuery(ctx, tx, batch.Notes); err != nil {
		return core.ExportBatch{}, err
	}
	if !req.IncludeHistory {
		return batch, nil
	}
	revisions, err := exportRevisionsForNotes(ctx, tx, ids)
	if err != nil {
		return core.ExportBatch{}, err
	}
	batch.Revisions = revisions
	return batch, nil
}

func exportNotesPage(ctx context.Context, p *Postgres, tx pgx.Tx, filter core.NoteFilter, afterID string, limit int) ([]core.Note, error) {
	where, args, next := filterSQL(filter, 1)
	var sb strings.Builder
	sb.WriteString(`SELECT ` + noteListColumns + ` FROM notes`)
	conditions := where
	if afterID != "" {
		ph := fmt.Sprintf("$%d", next)
		args = append(args, afterID)
		next++
		if conditions == "" {
			conditions = " WHERE id > " + ph
		} else {
			conditions += " AND id > " + ph
		}
	}
	sb.WriteString(conditions)
	sb.WriteString(` ORDER BY id ASC LIMIT `)
	limitPh := fmt.Sprintf("$%d", next)
	args = append(args, limit)
	sb.WriteString(limitPh)
	return p.scanManyTx(ctx, tx, sb.String(), args...)
}

func exportNotesByIDs(ctx context.Context, p *Postgres, tx pgx.Tx, filter core.NoteFilter, ids []string) ([]core.Note, error) {
	where, args, next := filterSQL(filter, 1)
	idPh := fmt.Sprintf("$%d", next)
	args = append(args, ids)
	if where == "" {
		where = " WHERE id = ANY(" + idPh + ")"
	} else {
		where += " AND id = ANY(" + idPh + ")"
	}
	q := `SELECT ` + noteListColumns + ` FROM notes` + where + ` ORDER BY id ASC`
	return p.scanManyTx(ctx, tx, q, args...)
}

func exportRevisionsForNotes(ctx context.Context, tx pgx.Tx, ids []string) ([]core.Revision, error) {
	rows, err := tx.Query(ctx, `
SELECT `+revisionColumns+`
FROM note_revisions
WHERE note_id = ANY($1)
ORDER BY note_id ASC, revision ASC`, ids)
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

func exportOrphanRevisions(ctx context.Context, tx pgx.Tx, ids []string) (map[string][]core.Revision, error) {
	rows, err := tx.Query(ctx, `
SELECT `+revisionColumns+`
FROM note_revisions r
WHERE r.note_id = ANY($1)
  AND NOT EXISTS (SELECT 1 FROM notes n WHERE n.id = r.note_id)
  AND NOT EXISTS (SELECT 1 FROM note_tombstones t WHERE t.note_id = r.note_id)
ORDER BY r.note_id ASC, r.revision ASC`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string][]core.Revision)
	for rows.Next() {
		rev, err := scanRevision(rows)
		if err != nil {
			return nil, err
		}
		out[rev.NoteID] = append(out[rev.NoteID], *rev)
	}
	return out, rows.Err()
}

func exportTombstonesPage(ctx context.Context, tx pgx.Tx, project string, ids []string, afterID string, limit int) ([]core.Tombstone, error) {
	conds := []string{}
	args := []any{}
	next := 1
	if project != "" {
		conds = append(conds, fmt.Sprintf("project = $%d", next))
		args = append(args, project)
		next++
	}
	if len(ids) > 0 {
		conds = append(conds, fmt.Sprintf("note_id = ANY($%d)", next))
		args = append(args, ids)
		next++
	}
	if afterID != "" {
		conds = append(conds, fmt.Sprintf("note_id > $%d", next))
		args = append(args, afterID)
		next++
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	limitPh := fmt.Sprintf("$%d", next)
	args = append(args, limit)
	rows, err := tx.Query(ctx, `
SELECT note_id,COALESCE(project,''),title,revision,deleted_at
FROM note_tombstones`+where+`
ORDER BY note_id ASC
LIMIT `+limitPh, args...)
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
