//go:build integration

package store_test

import (
	"context"
	"iter"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/store"
)

type storeHandle = store.Postgres

func openStoreForPR70(ctx context.Context, dsn string) (*store.Postgres, error) {
	return store.Open(ctx, dsn, 4)
}

func coreExportRequestIDs(ids ...string) core.ExportRequest {
	return core.ExportRequest{IDs: ids}
}

func coreExportRequestProject(project string) core.ExportRequest {
	return core.ExportRequest{Filter: core.NoteFilter{Project: project}}
}

func collectPR70Export(seq iter.Seq2[core.ExportBatch, error]) ([]core.ExportBatch, error) {
	var out []core.ExportBatch
	for batch, err := range seq {
		if err != nil {
			return out, err
		}
		out = append(out, batch)
	}
	return out, nil
}

func collectPR70FullExport(seq iter.Seq2[core.ExportBatch, error]) (int, int, error) {
	notes, stones := 0, 0
	for batch, err := range seq {
		if err != nil {
			return notes, stones, err
		}
		notes += len(batch.Notes)
		stones += len(batch.Tombstones)
	}
	return notes, stones, nil
}
