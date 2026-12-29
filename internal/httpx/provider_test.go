package httpx_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/httpx"
)

func TestCheckProviderRedirect_RejectsCrossHostAndDowngrade(t *testing.T) {
	cases := []struct {
		name string
		from string
		to   string
		want string
	}{
		{"cross host", "http://127.0.0.1:1234/v1/embeddings", "http://127.0.0.1:9999/v1/embeddings", "different host"},
		{"https downgrade", "https://example.com/v1/embeddings", "http://example.com/v1/embeddings", "downgrades"},
		{"bad scheme", "http://example.com/v1/embeddings", "file:///etc/passwd", "unsupported scheme"},
		{"metadata redirect", "http://example.com/v1/embeddings", "http://169.254.169.254/latest/meta-data", "different host"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := httpx.CheckRedirectForTest(tc.from, tc.to)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("redirect %s -> %s: err = %v, want %q", tc.from, tc.to, err, tc.want)
			}
		})
	}
}

func TestCheckProviderAddress_BlocksLinkLocal(t *testing.T) {
	for _, raw := range []string{"http://169.254.169.254/latest/meta-data", "http://0.0.0.0/x"} {
		if err := httpx.CheckProviderAddressForTest(raw); err == nil {
			t.Errorf("%s was not blocked", raw)
		}
	}
	for _, raw := range []string{"http://127.0.0.1:1234", "http://192.168.1.50:1234"} {
		if err := httpx.CheckProviderAddressForTest(raw); err != nil {
			t.Errorf("%s should be allowed: %v", raw, err)
		}
	}
}

func TestBlockedIP(t *testing.T) {
	if !httpx.BlockedIPForTest(net.ParseIP("169.254.169.254")) {
		t.Fatal("link-local metadata address not blocked")
	}
	if httpx.BlockedIPForTest(net.ParseIP("127.0.0.1")) {
		t.Fatal("loopback must remain allowed for local providers")
	}
}

func TestNewProviderClientConfiguresTimeoutAndRedirectPolicy(t *testing.T) {
	client := httpx.NewProviderClient(5 * time.Second)
	if client.Timeout != 5*time.Second {
		t.Fatalf("Timeout = %v, want 5s", client.Timeout)
	}
	if client.CheckRedirect == nil {
		t.Fatal("CheckRedirect is nil")
	}
}

func TestProviderClientFollowsSameHostRedirects(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/final", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/final", http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := httpx.NewProviderClient(5 * time.Second).Get(srv.URL + "/start")
	if err != nil {
		t.Fatalf("same-host redirect failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestProviderClientRejectsHTTPSDowngrade(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+srv.Listener.Addr().String()+"/final", http.StatusFound)
	}))
	defer srv.Close()

	client := httpx.NewProviderClient(5 * time.Second)
	client.Transport = srv.Client().Transport
	resp, err := client.Get(srv.URL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "downgrades") {
		t.Fatalf("downgrade redirect err = %v, want downgrade rejection", err)
	}
}

func TestProviderRedirectEdgeCases(t *testing.T) {
	// No previous request is allowed through by the redirect callback.
	req := &http.Request{URL: &url.URL{Scheme: "https", Host: "example.com"}}
	if err := httpx.CheckRedirectWithoutHistoryForTest(req); err != nil {
		t.Fatalf("empty redirect history should be allowed: %v", err)
	}

	if err := httpx.CheckRedirectForTest("https://example.com/a", "https://example.com/b"); err != nil {
		t.Fatalf("valid same-host redirect rejected: %v", err)
	}
	if err := httpx.CheckRedirectLimitForTest(req); err == nil {
		t.Fatal("expected redirect limit to be enforced")
	}
}

func TestCheckProviderAddressErrors(t *testing.T) {
	if err := httpx.CheckProviderAddressForTest("http:///missing"); err == nil {
		t.Fatal("missing host was not rejected")
	}
	if err := httpx.CheckProviderAddressForTest("http://does-not-exist.invalid"); err == nil {
		t.Fatal("unresolvable host was not rejected")
	}
}

func TestNormalizeBaseURL(t *testing.T) {
	cases := map[string]string{
		"http://host/v1":      "http://host",
		"http://host/v1/":     "http://host",
		"http://host/v1///":   "http://host",
		"http://host/openai":  "http://host/openai",
		"  http://host/x/v1 ": "http://host/x",
		"":                    "",
	}
	for raw, want := range cases {
		if got := httpx.NormalizeBaseURL(raw); got != want {
			t.Errorf("NormalizeBaseURL(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestReadBoundedAndErrorSnippet(t *testing.T) {
	if raw, err := httpx.ReadBounded(strings.NewReader("small")); err != nil || string(raw) != "small" {
		t.Fatalf("ReadBounded small = %q, %v", raw, err)
	}
	if _, err := httpx.ReadBounded(strings.NewReader(strings.Repeat("x", httpx.MaxResponseBytes+1))); err == nil {
		t.Fatal("oversized provider response was accepted")
	}
	if _, err := httpx.ReadBounded(errReader{}); err == nil {
		t.Fatal("read error was not returned")
	}
	long := httpx.ErrorSnippet([]byte("  " + strings.Repeat("e", httpx.MaxErrorBytes+50) + "  "))
	if len(long) == 0 || !strings.HasSuffix(long, "…") {
		t.Fatalf("long snippet = %q", long)
	}
	if short := httpx.ErrorSnippet([]byte("  boom \n")); short != "boom" {
		t.Fatalf("short snippet = %q", short)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestProviderAlignmentAndEmptyURLs(t *testing.T) {
	empty := httpx.NewProvider([]string{"", "  "}, time.Second, "", nil)
	if empty.Len() != 0 {
		t.Fatalf("empty provider Len = %d", empty.Len())
	}
	if err := empty.Do(context.Background(), "/v1/x", "op", struct{}{}, func([]byte) error { return nil }); err == nil ||
		!strings.Contains(err.Error(), "no base URL configured") {
		t.Fatalf("empty provider Do error = %v", err)
	}

	var primaryAuth, secondaryAuth string
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondaryAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer secondary.Close()

	// Empty URL entries are skipped without consuming positional keys.
	p := httpx.NewProvider([]string{"", primary.URL, secondary.URL}, time.Second, "fallback-key", []string{"", "primary-key"})
	if err := p.Do(context.Background(), "/v1/x", "op", struct{}{}, func([]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if primaryAuth != "Bearer primary-key" || secondaryAuth != "" {
		t.Fatalf("auth headers primary=%q secondary=%q", primaryAuth, secondaryAuth)
	}

	// The primary being down pushes the request to the secondary, which uses
	// the next aligned key.
	bad := httpx.NewProvider([]string{"http://127.0.0.1:1", secondary.URL}, time.Second, "", []string{"", "secondary-key"})
	if err := bad.Do(context.Background(), "/v1/x", "op", struct{}{}, func([]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if secondaryAuth != "Bearer secondary-key" {
		t.Fatalf("secondary auth = %q", secondaryAuth)
	}
}

func TestProviderDoFailuresAndDecodeErrors(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("upstream down"))
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer secondary.Close()

	p := httpx.NewProvider([]string{primary.URL, secondary.URL}, time.Second, "", nil, httpx.WithPrimaryRetryInterval(time.Minute))
	decodeErr := func([]byte) error { return fmt.Errorf("provider error payload") }
	// A provider-level decode error on the fallback is surfaced, not swallowed.
	if err := p.Do(context.Background(), "/v1/x", "op", struct{}{}, decodeErr); err == nil ||
		!strings.Contains(err.Error(), "provider error payload") ||
		!strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("aggregate decode/HTTP error = %v", err)
	}
	// A transport failure on the primary falls through to the secondary.
	fallback := httpx.NewProvider([]string{"http://127.0.0.1:1", secondary.URL}, time.Second, "", nil)
	if err := fallback.Do(context.Background(), "/v1/x", "op", struct{}{}, func([]byte) error { return nil }); err != nil {
		t.Fatalf("fallback after transport error: %v", err)
	}
	// With only the failing primary configured, the error includes its HTTP
	// status and bounded provider body.
	onlyPrimary := httpx.NewProvider([]string{primary.URL}, time.Second, "", nil)
	if err := onlyPrimary.Do(context.Background(), "/v1/x", "op", struct{}{}, decodeErr); err == nil ||
		!strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("all endpoints failed error = %v", err)
	}
	unmarshalable := make(chan int)
	if err := p.Do(context.Background(), "/v1/x", "op", unmarshalable, decodeErr); err == nil ||
		!strings.Contains(err.Error(), "encode op request") {
		t.Fatalf("marshal error = %v", err)
	}
	if err := p.Do(context.Background(), "://bad", "op", struct{}{}, decodeErr); err == nil {
		t.Fatal("bad request path was accepted")
	}
}
