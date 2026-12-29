package core_test

import (
	"context"
	"fmt"
	"iter"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

func TestExportNotesFallbackPagingAndLimits(t *testing.T) {
	ctx := context.Background()
	m := newMem()
	e := core.NewEngine(m, fakeEmbedder{})
	for i := 0; i < core.MaxListLimit+3; i++ {
		id := fmt.Sprintf("n%04d", i)
		m.notes[id] = core.Note{
			ID: id, Title: id, Body: "body",
			Updated: time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC),
		}
	}
	all, err := e.ExportNotes(ctx, core.ListQuery{})
	if err != nil || len(all) != core.MaxListLimit+3 {
		t.Fatalf("full export = %d, %v", len(all), err)
	}
	limited, err := e.ExportNotes(ctx, core.ListQuery{Limit: 2})
	if err != nil || len(limited) != 2 {
		t.Fatalf("limited export = %d, %v", len(limited), err)
	}
	if _, err := e.ExportNotes(ctx, core.ListQuery{Filter: core.NoteFilter{Project: "bad id"}}); !core.IsInvalidInput(err) {
		t.Fatalf("invalid filter error = %v", err)
	}
}

func TestExportNotesStopsOnStoreError(t *testing.T) {
	m := &exportFailStore{memStore: *newMem()}
	e := core.NewEngine(m, fakeEmbedder{})
	if _, err := e.ExportNotes(context.Background(), core.ListQuery{}); err == nil {
		t.Fatal("expected store error")
	}
}

type exportFailStore struct{ memStore }

func (s *exportFailStore) ExportSnapshot(context.Context, core.ExportRequest) iter.Seq2[core.ExportBatch, error] {
	return func(yield func(core.ExportBatch, error) bool) {
		yield(core.ExportBatch{}, fmt.Errorf("export failed"))
	}
}
