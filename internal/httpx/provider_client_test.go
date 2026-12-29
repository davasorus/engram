package httpx_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/httpx"
)

func TestProviderRetriesPrimaryAfterInterval(t *testing.T) {
	var primaryCalls atomic.Int32
	var primaryUp atomic.Bool
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		primaryCalls.Add(1)
		if !primaryUp.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer secondary.Close()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := httpx.NewProvider([]string{primary.URL, secondary.URL}, time.Second, "", nil)
	p.SetClockForTest(func() time.Time { return now })
	p.SetPrimaryRetryIntervalForTest(5 * time.Minute)
	decode := func([]byte) error { return nil }

	// The primary is down, so the first successful request sticks to the
	// secondary. A second request should not immediately re-probe it.
	if err := p.Do(context.Background(), "", "test", struct{}{}, decode); err != nil {
		t.Fatal(err)
	}
	if got := primaryCalls.Load(); got != 1 {
		t.Fatalf("primary calls after first request = %d, want 1", got)
	}
	if err := p.Do(context.Background(), "", "test", struct{}{}, decode); err != nil {
		t.Fatal(err)
	}
	if got := primaryCalls.Load(); got != 1 {
		t.Fatalf("primary re-probed before interval: %d calls", got)
	}

	primaryUp.Store(true)
	now = now.Add(4 * time.Minute)
	if err := p.Do(context.Background(), "", "test", struct{}{}, decode); err != nil {
		t.Fatal(err)
	}
	if got := primaryCalls.Load(); got != 1 {
		t.Fatalf("primary retried before interval elapsed: %d calls", got)
	}

	now = now.Add(2 * time.Minute)
	if err := p.Do(context.Background(), "", "test", struct{}{}, decode); err != nil {
		t.Fatal(err)
	}
	if got := primaryCalls.Load(); got != 2 {
		t.Fatalf("primary calls after interval = %d, want 2", got)
	}
}
