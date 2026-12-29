package core_test

import (
	"context"
	"fmt"
	"iter"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

// capabilityStore provides the optional interfaces that must take precedence
// over the ordinary aggregate/read paths.
type capabilityStore struct {
	*memStore
	checked  *core.NoteVersion
	snapshot bool
	pinged   bool
	checkErr error
	pingErr  error
}

func (s *capabilityStore) CheckVersion(_ context.Context, _ string, v core.NoteVersion) error {
	s.checked = &v
	return s.checkErr
}

func (s *capabilityStore) ExportSnapshot(context.Context, core.ExportRequest) iter.Seq2[core.ExportBatch, error] {
	s.snapshot = true
	return func(yield func(core.ExportBatch, error) bool) {
		yield(core.ExportBatch{Notes: []core.Note{{ID: "snapshot"}}}, nil)
	}
}

func (s *capabilityStore) Ping(context.Context) error {
	s.pinged = true
	return s.pingErr
}

func TestHealthLiveUsesPinger(t *testing.T) {
	s := &capabilityStore{memStore: newMem()}
	e := core.NewEngine(s, fakeEmbedder{})
	if _, err := e.HealthLive(context.Background()); err != nil {
		t.Fatalf("HealthLive: %v", err)
	}
	if !s.pinged {
		t.Fatal("HealthLive did not use the store's cheap ping capability")
	}
	s.pingErr = fmt.Errorf("down")
	if _, err := e.HealthLive(context.Background()); err == nil {
		t.Fatal("HealthLive ping failure was not returned")
	}
}

func TestExportNotesUsesSnapshotExporter(t *testing.T) {
	s := &capabilityStore{memStore: newMem()}
	e := core.NewEngine(s, fakeEmbedder{})
	notes, err := e.ExportNotes(context.Background(), core.ListQuery{Limit: 1})
	if err != nil || len(notes) != 1 || notes[0].ID != "snapshot" {
		t.Fatalf("ExportNotes = %+v, %v", notes, err)
	}
	if !s.snapshot {
		t.Fatal("ExportNotes did not use the snapshot capability")
	}
}

func TestIdenticalConditionalWriteChecksVersionUnderStoreLock(t *testing.T) {
	ctx := context.Background()
	s := &capabilityStore{memStore: newMem()}
	e := core.NewEngine(s, fakeEmbedder{})
	created, err := e.Write(ctx, core.WriteInput{ID: "same", Title: "Same", Body: "body"})
	if err != nil {
		t.Fatal(err)
	}
	n := created
	expect := &core.NoteVersion{ContentHash: n.ContentHash, Updated: n.Updated}
	if _, err := e.Write(ctx, core.WriteInput{
		ID: n.ID, Title: n.Title, Body: n.Body, Expect: expect,
	}); err != nil {
		t.Fatalf("conditional identical write: %v", err)
	}
	if s.checked == nil || s.checked.ContentHash != n.ContentHash {
		t.Fatalf("store version check = %+v", s.checked)
	}
	s.checkErr = core.ErrConflict
	if _, err := e.Write(ctx, core.WriteInput{
		ID: n.ID, Title: n.Title, Body: n.Body, Expect: expect,
	}); !core.IsConflict(err) {
		t.Fatalf("concurrent identical write error = %v, want conflict", err)
	}
}

func TestETagRoundTripUsesPostgresPrecision(t *testing.T) {
	n := &core.Note{ContentHash: "abc"}
	n.Updated = time.Date(2026, 12, 25, 1, 2, 3, 123456789, time.UTC)
	tag := n.ETagValue()
	version, err := core.ParseETag(tag)
	if err != nil {
		t.Fatalf("ParseETag: %v", err)
	}
	if !version.Updated.Equal(n.Updated.Truncate(time.Microsecond)) {
		t.Fatalf("ETag time = %v, want microsecond precision", version.Updated)
	}
	if version.ContentHash != "abc" {
		t.Fatalf("ETag hash = %q", version.ContentHash)
	}
}
