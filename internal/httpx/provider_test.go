package httpx_test

import (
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
