package core_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

// blockingReembedStore implements the full Store through the embedded test
// fake and blocks vector updates so concurrency can be measured.
type blockingReembedStore struct {
	memStore
	active atomic.Int32
	peak   atomic.Int32
	delay  time.Duration
}

func (s *blockingReembedStore) MissingVectorIDs(context.Context) ([]string, error) {
	s.rlock()
	defer s.runlock()
	ids := make([]string, 0, len(s.notes))
	for id, n := range s.notes {
		if len(n.Vector) == 0 {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (s *blockingReembedStore) UpdateVector(context.Context, core.Note) (bool, error) {
	cur := s.active.Add(1)
	for {
		peak := s.peak.Load()
		if cur <= peak || s.peak.CompareAndSwap(peak, cur) {
			break
		}
	}
	time.Sleep(s.delay)
	s.active.Add(-1)
	return true, nil
}

func TestReembedMissingBoundsConcurrencyAndWaits(t *testing.T) {
	m := &blockingReembedStore{
		memStore: memStore{mu: &sync.RWMutex{}, notes: map[string]core.Note{}},
		delay:    10 * time.Millisecond,
	}
	for i := 0; i < 80; i++ {
		id := string(rune('a' + i%26))
		m.notes[id+string(rune('A'+i/26))] = core.Note{ID: id, Title: id, Body: "body"}
	}
	e := core.NewEngine(m, fakeEmbedder{})
	n, err := e.Reembed(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if n != len(m.notes) {
		t.Fatalf("reembedded = %d, want %d", n, len(m.notes))
	}
	if peak := m.peak.Load(); peak < 2 || peak > 10 {
		t.Fatalf("peak concurrent updates = %d, want between 2 and 10", peak)
	}
	if active := m.active.Load(); active != 0 {
		t.Fatalf("reembed returned with %d updates still running", active)
	}
}
