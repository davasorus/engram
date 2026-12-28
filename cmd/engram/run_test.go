package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/davasorus/engram/internal/config"
	"github.com/davasorus/engram/internal/store"
)

// closeMem adds Close to the package's in-memory store so it satisfies
// closableStore.
type closeMem struct {
	*memStore
	closed *bool
}

func (c closeMem) Close() error { *c.closed = true; return nil }

// testDeps returns deps whose side effects are all fakes. opens counts
// openStore calls; sleeps counts retry sleeps.
type testDeps struct {
	deps
	opens, sleeps *int
	closed        *bool
	servedSrv     **http.Server
}

func newTestDeps(failOpens int) testDeps {
	opens, sleeps, closed := new(int), new(int), new(bool)
	var served *http.Server
	td := testDeps{opens: opens, sleeps: sleeps, closed: closed, servedSrv: &served}
	td.deps = deps{
		openStore: func(_ context.Context, _ string, _ int, _ store.PoolConfig) (closableStore, error) {
			*opens++
			if *opens <= failOpens {
				return nil, errors.New("db not ready")
			}
			return closeMem{newMem(), closed}, nil
		},
		sleep: func(time.Duration) { *sleeps++ },
		stdio: func(context.Context, *mcp.Server) error { return nil },
		serve: func(srv *http.Server) error { served = srv; return nil },
		shutdown: func(context.Context, *http.Server) error {
			return nil
		},
	}
	return td
}

func TestRun_CLISubcommandDispatch(t *testing.T) {
	var out bytes.Buffer
	if code := run(context.Background(), []string{"help"}, &out, newTestDeps(0).deps); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if out.Len() == 0 {
		t.Fatal("expected CLI help output")
	}
}

func TestRun_UnknownCommandDoesNotStartServer(t *testing.T) {
	td := newTestDeps(0)
	var stdout, stderr bytes.Buffer
	td.stderr = &stderr
	if code := run(context.Background(), []string{"serach", "foo"}, &stdout, td.deps); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if *td.opens != 0 {
		t.Fatal("unknown command must not open the store")
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "unknown command") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestRun_ExplicitServeStartsServer(t *testing.T) {
	td := newTestDeps(0)
	if code := run(context.Background(), []string{"serve", "-addr", "127.0.0.1:0"}, &bytes.Buffer{}, td.deps); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if *td.opens != 1 {
		t.Fatalf("opens = %d, want 1", *td.opens)
	}
}

func TestRun_VersionFlag(t *testing.T) {
	oldVersion, oldCommit := version, commit
	version, commit = "1.2.3", "abc123"
	t.Cleanup(func() { version, commit = oldVersion, oldCommit })
	td := newTestDeps(0)
	var out bytes.Buffer
	if code := run(context.Background(), []string{"-version"}, &out, td.deps); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if *td.opens != 0 || !strings.Contains(out.String(), "engram 1.2.3 (abc123)") {
		t.Fatalf("opens=%d out=%q", *td.opens, out.String())
	}
}

func TestRun_BadFlagExits2(t *testing.T) {
	td := newTestDeps(0)
	if code := run(context.Background(), []string{"-bogus"}, &bytes.Buffer{}, td.deps); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	if *td.opens != 0 {
		t.Fatal("store must not be opened on a flag error")
	}
}

func TestRun_HelpFlagExits0(t *testing.T) {
	if code := run(context.Background(), []string{"-h"}, &bytes.Buffer{}, newTestDeps(0).deps); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
}

func TestRun_Healthcheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	td := newTestDeps(0)
	if code := run(context.Background(), []string{"-healthcheck", "-addr", addr}, &bytes.Buffer{}, td.deps); code != 0 {
		t.Fatalf("healthy exit = %d, want 0", code)
	}
	if *td.opens != 0 {
		t.Fatal("healthcheck must not open the store")
	}

	// A port with nothing listening fails the probe.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	_ = l.Close()
	if code := run(context.Background(), []string{"-healthcheck", "-addr", dead}, &bytes.Buffer{}, td.deps); code != 1 {
		t.Fatalf("unhealthy exit = %d, want 1", code)
	}
}

func TestRun_GracefulShutdown(t *testing.T) {
	td := newTestDeps(0)
	td.serve = func(*http.Server) error { return nil }
	done := make(chan int, 1)
	go func() { done <- run(context.Background(), nil, &bytes.Buffer{}, td.deps) }()
	if code := <-done; code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}

	// A cancelable context takes the shutdown path and must not return until
	// the injected Shutdown completes.
	td2 := newTestDeps(0)
	shutdownCalled := make(chan struct{}, 1)
	td2.serve = func(*http.Server) error {
		<-shutdownCalled
		return nil
	}
	td2.shutdown = func(context.Context, *http.Server) error {
		shutdownCalled <- struct{}{}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done2 := make(chan int, 1)
	go func() { done2 <- run(ctx, nil, &bytes.Buffer{}, td2.deps) }()
	cancel()
	select {
	case code := <-done2:
		if code != 0 {
			t.Fatalf("shutdown exit = %d, want 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run did not shut down after context cancellation")
	}
}

func TestOpenStoreWithRetry_PermanentFailureDoesNotRetry(t *testing.T) {
	td := newTestDeps(0)
	opens := 0
	td.openStore = func(context.Context, string, int, store.PoolConfig) (closableStore, error) {
		opens++
		_, err := pgxpool.ParseConfig("postgres://%zz")
		return nil, err
	}
	_, err := openStoreWithRetry(context.Background(), td.deps, &config.Config{})
	if err == nil {
		t.Fatal("expected permanent open error")
	}
	if opens != 1 {
		t.Fatalf("opens = %d, want 1", opens)
	}
}

func TestRun_StoreRetriesThenGivesUp(t *testing.T) {
	td := newTestDeps(1 << 30)
	if code := run(context.Background(), nil, &bytes.Buffer{}, td.deps); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if *td.opens != dbConnectAttempts {
		t.Fatalf("opens = %d, want %d", *td.opens, dbConnectAttempts)
	}
	if *td.sleeps != dbConnectAttempts {
		t.Fatalf("sleeps = %d, want %d", *td.sleeps, dbConnectAttempts)
	}
	if *td.servedSrv != nil {
		t.Fatal("server must not start without a store")
	}
}

func TestRun_StoreRecoversAfterRetries(t *testing.T) {
	td := newTestDeps(2)
	t.Setenv("ENGRAM_DB_MAX_CONNS", "7") // also exercises the pool-tuning log path
	if code := run(context.Background(), nil, &bytes.Buffer{}, td.deps); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if *td.opens != 3 || *td.sleeps != 2 {
		t.Fatalf("opens=%d sleeps=%d, want 3 and 2", *td.opens, *td.sleeps)
	}
	if !*td.closed {
		t.Fatal("store must be closed on exit")
	}
}

func TestRun_StdioMode(t *testing.T) {
	td := newTestDeps(0)
	called := false
	td.stdio = func(context.Context, *mcp.Server) error { called = true; return nil }
	if code := run(context.Background(), []string{"-stdio"}, &bytes.Buffer{}, td.deps); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !called {
		t.Fatal("stdio transport was not started")
	}
	if *td.servedSrv != nil {
		t.Fatal("stdio mode must not start the HTTP server")
	}
}

func TestRun_StdioError(t *testing.T) {
	td := newTestDeps(0)
	td.stdio = func(context.Context, *mcp.Server) error { return errors.New("pipe closed") }
	if code := run(context.Background(), []string{"-stdio"}, &bytes.Buffer{}, td.deps); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
}

func TestRun_ServeError(t *testing.T) {
	td := newTestDeps(0)
	td.serve = func(*http.Server) error { return errors.New("address in use") }
	if code := run(context.Background(), nil, &bytes.Buffer{}, td.deps); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
}

func TestRun_HTTPRoutesWired(t *testing.T) {
	t.Setenv("ENGRAM_COMPLETE_URL", "http://127.0.0.1:1") // enables the summarizer branch
	t.Setenv("ENGRAM_COMPLETE_MODEL", "m")
	t.Setenv("ENGRAM_MCP_TOOLS", "memory_search")
	td := newTestDeps(0)
	if code := run(context.Background(), []string{"-addr", "127.0.0.1:0"}, &bytes.Buffer{}, td.deps); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	srv := *td.servedSrv
	if srv == nil {
		t.Fatal("serve was not called")
	}
	if srv.ReadHeaderTimeout == 0 {
		t.Fatal("server must set ReadHeaderTimeout")
	}
	if srv.ReadTimeout == 0 {
		t.Fatal("server must set ReadTimeout")
	}
	if srv.IdleTimeout == 0 {
		t.Fatal("server must set IdleTimeout")
	}
	if srv.MaxHeaderBytes == 0 {
		t.Fatal("server must set MaxHeaderBytes")
	}

	for _, tc := range []struct {
		path string
		want int
	}{
		{"/api/health", http.StatusOK}, // REST
		{"/", http.StatusOK},           // web UI
		{"/stats", http.StatusOK},      // web UI
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Host = "127.0.0.1"
		srv.Handler.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("GET %s = %d, want %d", tc.path, rec.Code, tc.want)
		}
	}

	// MCP is mounted: a plain GET without the streamable-HTTP headers is
	// rejected by the MCP handler rather than falling through to the web UI's 404.
	for _, p := range []string{"/mcp", "/mcp/"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Host = "127.0.0.1"
		srv.Handler.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK || rec.Code == http.StatusNotFound {
			t.Errorf("GET %s = %d, want an MCP-handler rejection", p, rec.Code)
		}
	}
}

func TestRun_RejectsCrossOriginBrowserWrites(t *testing.T) {
	td := newTestDeps(0)
	if code := run(context.Background(), []string{"-addr", "127.0.0.1:0"}, &bytes.Buffer{}, td.deps); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	h := (*td.servedSrv).Handler

	// A cross-site form/fetch POST must not reach REST, web preview, or MCP.
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/api/notes", `{"title":"x"}`},
		{"/preview", `{"body":"x"}`},
		{"/mcp", `{}`},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("cross-site POST %s = %d, want %d", tc.path, rec.Code, http.StatusForbidden)
		}
	}

	// Same-origin browser requests and non-browser API clients remain allowed.
	for _, tc := range []struct {
		name   string
		origin string
		fetch  string
	}{
		{"same-origin", "http://127.0.0.1", "same-origin"},
		{"non-browser", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/notes", strings.NewReader(`{"title":"`+tc.name+`"}`))
			req.Host = "127.0.0.1"
			req.Header.Set("Content-Type", "application/json")
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.fetch != "" {
				req.Header.Set("Sec-Fetch-Site", tc.fetch)
			}
			h.ServeHTTP(rec, req)
			if rec.Code == http.StatusForbidden {
				t.Fatalf("POST /api/notes = %d, want not forbidden", rec.Code)
			}
		})
	}
}

func TestRun_HTTPRoutesSetSecurityHeaders(t *testing.T) {
	td := newTestDeps(0)
	if code := run(context.Background(), []string{"-addr", "127.0.0.1:0"}, &bytes.Buffer{}, td.deps); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	for _, p := range []string{"/", "/api/health", "/static/app.js"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Host = "127.0.0.1"
		(*td.servedSrv).Handler.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Security-Policy"); !strings.Contains(got, "frame-ancestors 'none'") || !strings.Contains(got, "object-src 'none'") {
			t.Errorf("GET %s CSP = %q", p, got)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("GET %s missing X-Content-Type-Options", p)
		}
		if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("GET %s missing X-Frame-Options", p)
		}
	}
}

func TestRun_RejectsUnapprovedHost(t *testing.T) {
	td := newTestDeps(0)
	if code := run(context.Background(), []string{"-addr", "127.0.0.1:0"}, &bytes.Buffer{}, td.deps); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	h := (*td.servedSrv).Handler
	for _, path := range []string{"/", "/api/notes", "/mcp"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "evil.example"
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("GET %s with rebound Host = %d, want %d", path, rec.Code, http.StatusForbidden)
		}
	}

	// An explicitly configured proxy hostname is accepted.
	t.Setenv("ENGRAM_ALLOWED_HOSTS", "engram.example")
	td2 := newTestDeps(0)
	if code := run(context.Background(), []string{"-addr", "127.0.0.1:0"}, &bytes.Buffer{}, td2.deps); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.Host = "engram.example"
	(*td2.servedSrv).Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("allowed host = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestRun_RequiresAuthOutsideLoopback(t *testing.T) {
	t.Run("non-loopback without token is rejected", func(t *testing.T) {
		td := newTestDeps(0)
		if code := run(context.Background(), []string{"-addr", "0.0.0.0:8088"}, &bytes.Buffer{}, td.deps); code != 2 {
			t.Fatalf("exit = %d, want 2", code)
		}
		if *td.opens != 0 {
			t.Fatal("store must not be opened when the listen guard rejects the config")
		}
	})
	t.Run("non-loopback with token starts", func(t *testing.T) {
		t.Setenv("ENGRAM_AUTH_TOKEN", "secret")
		td := newTestDeps(0)
		if code := run(context.Background(), []string{"-addr", "0.0.0.0:8088"}, &bytes.Buffer{}, td.deps); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
	})
}

func TestRun_AuthTokenProtectsSurfacesButNotHealth(t *testing.T) {
	t.Setenv("ENGRAM_AUTH_TOKEN", "secret")
	td := newTestDeps(0)
	if code := run(context.Background(), []string{"-addr", "127.0.0.1:0"}, &bytes.Buffer{}, td.deps); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	h := (*td.servedSrv).Handler

	for _, tc := range []struct {
		path string
		want int
	}{
		{"/api/health", http.StatusOK},
		{"/api/stats", http.StatusUnauthorized},
		{"/", http.StatusUnauthorized},
		{"/mcp", http.StatusUnauthorized},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Host = "127.0.0.1"
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("GET %s without token = %d, want %d", tc.path, rec.Code, tc.want)
		}
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
	req.Host = "127.0.0.1"
	req.Header.Set("Authorization", "Bearer secret")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("GET /api/stats with token = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestDefaultDeps_Wired(t *testing.T) {
	d := defaultDeps()
	if d.openStore == nil || d.sleep == nil || d.stdio == nil || d.serve == nil {
		t.Fatal("defaultDeps left a dependency nil")
	}
	// A bad DSN must surface as an error, not a panic or a nil store.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if st, err := d.openStore(ctx, "postgres://u:p@127.0.0.1:1/x?sslmode=disable&connect_timeout=1", 4, store.PoolConfig{}); err == nil {
		_ = st.Close()
		t.Fatal("expected an error opening a store at a dead address")
	}
	// Serving on an invalid address returns an error immediately.
	if err := d.serve(&http.Server{Addr: "bad::addr"}); err == nil {
		t.Fatal("expected ListenAndServe to fail on an invalid address")
	}
}
