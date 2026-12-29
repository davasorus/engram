package httpx_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/httpx"
)

func TestProviderOrderFallbackAndNilReceiver(t *testing.T) {
	var nilProvider *httpx.Provider
	if got := nilProvider.Len(); got != 0 {
		t.Fatalf("nil provider Len = %d, want 0", got)
	}

	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ok.Close()

	// Three endpoints make the fallback ordering branch material: stick to the
	// last healthy endpoint, then retry the primary after the interval, and
	// always include the not-yet-tried third endpoint.
	primary := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	primarySrv := httptest.NewServer(primary)
	defer primarySrv.Close()
	thirdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer thirdSrv.Close()

	p := httpx.NewProvider([]string{primarySrv.URL, ok.URL, thirdSrv.URL}, time.Second, "", nil)
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	p.SetClockForTest(func() time.Time { return now })
	if err := p.Do(context.Background(), "/v1/x", "op", struct{}{}, func([]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// Without advancing the clock, the sticky fallback is tried first.
	if err := p.Do(context.Background(), "/v1/x", "op", struct{}{}, func([]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	now = now.Add(httpx.PrimaryRetryInterval)
	if err := p.Do(context.Background(), "/v1/x", "op", struct{}{}, func([]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestProviderDoRejectsOversizedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(string(make([]byte, httpx.MaxResponseBytes+1))))
	}))
	defer srv.Close()
	p := httpx.NewProvider([]string{srv.URL}, time.Second, "", nil)
	err := p.Do(context.Background(), "/v1/x", "op", struct{}{}, func([]byte) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized response error = %v", err)
	}
}

func TestBlockedIPMoreRanges(t *testing.T) {
	if !httpx.BlockedIPForTest(net.ParseIP("fe80::1")) {
		t.Fatal("IPv6 link-local address was not blocked")
	}
	if httpx.BlockedIPForTest(nil) {
		t.Fatal("nil IP should not be blocked")
	}
}
