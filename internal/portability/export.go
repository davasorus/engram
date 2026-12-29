package portability

import (
	"context"
	"iter"
	"sort"

	"github.com/davasorus/engram/internal/core"
)

// ExportRequest selects the records in a portable export. Filter and Limit
// apply to live notes; IncludeHistory adds each selected note's complete
// revision stream and, for full exports, matching tombstones. IDs restricts
// the export to exact note IDs and is used for single-note exports.
type ExportRequest struct {
	Filter         core.NoteFilter
	IDs            []string
	Limit          int
	IncludeHistory bool
}

// Export streams records from one consistent store snapshot. The store owns
// the snapshot transaction; callers must consume the sequence promptly and
// stop iteration when their writer fails.
func Export(ctx context.Context, src core.SnapshotExporter, req ExportRequest) iter.Seq2[Record, error] {
	return func(yield func(Record, error) bool) {
		storeReq := core.ExportRequest{
			Filter:         req.Filter,
			IDs:            req.IDs,
			Limit:          req.Limit,
			IncludeHistory: req.IncludeHistory,
		}
		for batch, err := range src.ExportSnapshot(ctx, storeReq) {
			if err != nil {
				yield(Record{}, err)
				return
			}
			if !emitBatch(yield, batch, req) {
				return
			}
		}
	}
}

// emitBatch converts one store batch into portable records. A batch is
// expected to contain complete revision streams for its notes/tombstones, so
// no read-modify-write state is needed here.
func emitBatch(yield func(Record, error) bool, batch core.ExportBatch, req ExportRequest) bool {
	revisions := make(map[string][]core.Revision, len(batch.Revisions))
	for _, rev := range batch.Revisions {
		revisions[rev.NoteID] = append(revisions[rev.NoteID], rev)
	}
	for id := range revisions {
		sort.Slice(revisions[id], func(i, j int) bool {
			return revisions[id][i].Revision < revisions[id][j].Revision
		})
	}

	emitted := make(map[string]bool, len(batch.Notes)+len(batch.Tombstones))
	notes := append([]core.Note(nil), batch.Notes...)
	sort.Slice(notes, func(i, j int) bool { return notes[i].ID < notes[j].ID })
	for _, n := range notes {
		emitted[n.ID] = true
		revs := revisions[n.ID]
		if !req.IncludeHistory || len(revs) == 0 {
			if !yield(NoteRecord(n), nil) {
				return false
			}
			continue
		}
		for _, rev := range revs {
			if !yield(RevisionRecord(rev), nil) {
				return false
			}
		}
	}
	stones := append([]core.Tombstone(nil), batch.Tombstones...)
	sort.Slice(stones, func(i, j int) bool { return stones[i].NoteID < stones[j].NoteID })
	for _, stone := range stones {
		emitted[stone.NoteID] = true
		for _, rev := range revisions[stone.NoteID] {
			if !yield(RevisionRecord(rev), nil) {
				return false
			}
		}
		if !yield(TombstoneRecord(stone), nil) {
			return false
		}
	}
	// A history export by exact ID also covers a revision stream whose live
	// note and tombstone are both gone (for example after retention cleanup).
	if req.IncludeHistory {
		for _, id := range req.IDs {
			if emitted[id] {
				continue
			}
			for _, rev := range revisions[id] {
				if !yield(RevisionRecord(rev), nil) {
					return false
				}
			}
		}
	}
	return true
}

// Collect drains an export into memory. It is intended for format handlers
// such as Markdown that need the complete bundle; JSONL should stream.
func Collect(seq iter.Seq2[Record, error]) ([]Record, error) {
	var out []Record
	for rec, err := range seq {
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}
