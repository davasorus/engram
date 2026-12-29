package portability

import (
	"context"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/storetest"
)

func TestExportStreamsOrderedRecords(t *testing.T) {
	ctx := context.Background()
	st := storetest.New()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, n := range []core.Note{
		{ID: "b", Title: "B", Body: "two", Created: base, Updated: base.Add(time.Hour)},
		{ID: "a", Title: "A", Body: "one", Created: base, Updated: base},
	} {
		if err := st.Upsert(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Delete(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	records, err := Collect(Export(ctx, st, ExportRequest{IncludeHistory: true}))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, rec := range records {
		ids = append(ids, rec.Kind+":"+rec.ID)
	}
	want := []string{"revision:a", "revision:b", "revision:b", "tombstone:b"}
	if len(ids) != len(want) {
		t.Fatalf("records = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("records = %v, want %v", ids, want)
		}
	}
}

func TestExportByIDWithoutHistory(t *testing.T) {
	ctx := context.Background()
	st := storetest.New()
	if err := st.Upsert(ctx, core.Note{ID: "n", Title: "N", Body: "body"}); err != nil {
		t.Fatal(err)
	}
	records, err := Collect(Export(ctx, st, ExportRequest{IDs: []string{"n"}}))
	if err != nil || len(records) != 1 || records[0].ID != "n" || records[0].Kind != KindNote {
		t.Fatalf("single export = %+v, %v", records, err)
	}
}
