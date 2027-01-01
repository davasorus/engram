// Command engram runs the memory service: one process serving MCP, a REST API,
// and a web UI over a Postgres/pgvector-backed store, with embeddings from an
// OpenAI-compatible endpoint (LM Studio by default).
package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/felixge/httpsnoop"

	"github.com/davasorus/engram/internal/complete"
	"github.com/davasorus/engram/internal/config"
	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/embed"
	emcp "github.com/davasorus/engram/internal/mcp"
	"github.com/davasorus/engram/internal/rest"
	"github.com/davasorus/engram/internal/store"
	"github.com/davasorus/engram/internal/web"
)

// version info, stamped by GoReleaser via -ldflags at release build time.
var (
	version = "dev"
	commit  = "none"
)

// closableStore is a core.Store that can be closed (store.Postgres in
// production, a test double under test).
type closableStore interface {
	core.Store
	Close() error
}

// deps are the process-level side effects run() performs. Production wires
// real implementations in defaultDeps; tests inject fakes so the whole
// startup path is exercised without Postgres, a listener, or real sleeps.
type deps struct {
	openStore func(ctx context.Context, dsn string, dims int, pc store.PoolConfig) (closableStore, error)
	sleep     func(time.Duration)
	stdio     func(ctx context.Context, s *mcp.Server) error
	serve     func(srv *http.Server) error
	shutdown  func(ctx context.Context, srv *http.Server) error
	stderr    io.Writer
}

func defaultDeps() deps {
	return deps{
		openStore: func(ctx context.Context, dsn string, dims int, pc store.PoolConfig) (closableStore, error) {
			return store.OpenWithPool(ctx, dsn, dims, pc)
		},
		sleep: time.Sleep,
		stdio: func(ctx context.Context, s *mcp.Server) error {
			return s.Run(ctx, &mcp.StdioTransport{})
		},
		serve: func(srv *http.Server) error { return srv.ListenAndServe() },
		shutdown: func(ctx context.Context, srv *http.Server) error {
			return srv.Shutdown(ctx)
		},
		stderr: os.Stderr,
	}
}

const (
	dbConnectAttempts = 30
	dbConnectDelay    = 2 * time.Second
)

func main() {
	level := slog.LevelInfo
	if v := strings.TrimSpace(os.Getenv("ENGRAM_LOG_LEVEL")); v != "" {
		switch strings.ToLower(v) {
		case "debug":
			level = slog.LevelDebug
		case "warn", "warning":
			level = slog.LevelWarn
		case "error":
			level = slog.LevelError
		}
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)
	// Keep the standard log package on the same handler so package-level
	// log.Printf calls from core/store remain visible and structured.
	log.SetFlags(0)
	log.SetOutput(slog.NewLogLogger(logger.Handler(), level).Writer())
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, defaultDeps()))
}

// run is the testable body of main: it returns the process exit code.
func run(ctx context.Context, args []string, stdout io.Writer, d deps) int {
	stderr := d.stderr
	if stderr == nil {
		// Tests and library callers that provide one output stream keep the
		// historical combined behavior. The real binary always supplies a
		// distinct stderr in defaultDeps.
		stderr = stdout
	}
	// A recognized subcommand as the first argument runs the CLI client
	// against a running server instead of starting one. "serve" is the
	// explicit server form; bare server flags and no arguments retain the
	// old default. An unknown bare word is a typo, not a reason to start a
	// process and wait on Postgres (CLI-1).
	if len(args) > 0 {
		switch {
		case args[0] == "serve":
			args = args[1:]
		case isCLICommand(args[0]):
			return runCLIWriters(ctx, stdout, stderr, args)
		case !strings.HasPrefix(args[0], "-"):
			_, _ = fmt.Fprintf(stderr, "unknown command %q; run %q for a list\n", args[0], "engram help")
			return 1
		}
	}

	fs := flag.NewFlagSet("engram", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := config.DefineFlags(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		log.Printf("engram: %v", err)
		return 2
	}
	cfg.Resolve()

	if cfg.Version {
		_, _ = fmt.Fprintf(stdout, "engram %s (%s)\n", version, commit)
		return 0
	}

	if cfg.Healthcheck {
		return runHealthcheck(cfg.Addr)
	}

	if err := cfg.Validate(); err != nil {
		log.Printf("engram: invalid configuration: %v", err)
		return 2
	}

	// Log the effective config up front (no secrets) so a misconfigured
	// container explains itself instead of just dialing the wrong address.
	log.Printf("engram starting: db=%s embed=%s model=%s dims=%d addr=%s",
		redactDSN(cfg.DSN), strings.Join(cfg.EmbedURLs, ","), cfg.EmbedModel, cfg.Dims, cfg.Addr)

	st, err := openStoreWithRetry(ctx, d, cfg)
	if err != nil {
		log.Printf("open store: %v\n%s", err, deployHint)
		return 1
	}
	defer func() { _ = st.Close() }()

	eng := newEngine(st, cfg)
	mcpAdapter := emcp.NewWithVersion(eng, cfg.MCPTools, version)

	// Retention runs for every server mode and stops when run returns, so a
	// stdio session does not leave a purge goroutine behind.
	if cfg.HistoryRetention > 0 {
		retentionCtx, stopRetention := context.WithCancel(ctx)
		defer stopRetention()
		log.Printf("engram: automatic history retention enabled (older than %s)", cfg.HistoryRetention)
		go runHistoryRetention(retentionCtx, eng, cfg.HistoryRetention)
	}

	// Stdio mode: expose ONLY the MCP server over stdin/stdout (for clients
	// that spawn the process as a subprocess).
	if cfg.Stdio {
		log.Printf("engram: MCP over stdio (dsn=%s)", redactDSN(cfg.DSN))
		if err := d.stdio(ctx, mcpAdapter.Server()); err != nil {
			log.Printf("stdio: %v", err)
			return 1
		}
		return 0
	}

	// HTTP mode: MCP (streamable) + REST + web UI on one listener.
	handler, err := buildHandler(eng, mcpAdapter, cfg)
	if err != nil {
		log.Printf("web: %v", err)
		return 1
	}
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           logRequests(handler),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
		// WriteTimeout stays zero: MCP streamable HTTP holds long-lived SSE
		// streams that a global write deadline would kill. Non-streaming
		// routes are bounded individually in buildHandler.
	}
	log.Printf("engram %s (%s): listening on %s  (dsn set, embed=%s/%s)", version, commit, cfg.Addr, strings.Join(cfg.EmbedURLs, ","), cfg.EmbedModel)
	log.Printf("  UI:   http://%s/", healthcheckHost(cfg.Addr))
	log.Printf("  MCP:  http://%s/mcp/", healthcheckHost(cfg.Addr))
	log.Printf("  REST: http://%s/api/", healthcheckHost(cfg.Addr))
	// Serve in the background so a termination signal can trigger a
	// graceful shutdown instead of cutting in-flight writes and embeddings.
	serveErr := make(chan error, 1)
	go func() { serveErr <- d.serve(srv) }()
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	select {
	case err := <-serveErr:
		if err != nil {
			log.Printf("serve: %v", err)
			return 1
		}
		return 0
	case <-sigCtx.Done():
		stop()
		log.Printf("engram: shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		shutdown := d.shutdown
		if shutdown == nil {
			shutdown = func(context.Context, *http.Server) error { return nil }
		}
		if err := shutdown(shutdownCtx, srv); err != nil {
			log.Printf("shutdown: %v", err)
			return 1
		}
		return 0
	}
}

// historyRetentionInterval keeps the purge cadence proportional to the
// retention window: short windows are checked often, long windows at most
// daily. The startup purge handles downtime that elapsed between runs.
func historyRetentionInterval(retention time.Duration) time.Duration {
	interval := retention / 4
	if interval < time.Minute {
		interval = time.Minute
	}
	if interval > 24*time.Hour {
		interval = 24 * time.Hour
	}
	return interval
}

// runHistoryRetention purges history once at startup and then on a schedule.
// It never changes live notes; the store's purge predicate preserves each
// note's newest revision and any tombstone-referenced revision.
func runHistoryRetention(ctx context.Context, eng *core.Engine, retention time.Duration) {
	purge := func() {
		n, err := eng.PurgeHistory(ctx, time.Now().Add(-retention))
		if err != nil {
			log.Printf("history retention: %v", err)
			return
		}
		if n > 0 {
			log.Printf("history retention: purged %d revisions", n)
		}
	}
	purge()
	ticker := time.NewTicker(historyRetentionInterval(retention))
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			purge()
		case <-ctx.Done():
			return
		}
	}
}

// openStoreWithRetry connects to Postgres, retrying briefly because the
// database may still be starting when engram launches (compose ordering).
// Configuration/authentication errors are permanent and fail immediately;
// retrying them for a minute only hides the real error and delays a health
// failure (OPS-6).
func openStoreWithRetry(ctx context.Context, d deps, cfg *config.Config) (closableStore, error) {
	poolCfg := store.PoolConfig{
		MaxConns:        cfg.MaxConns,
		MinConns:        cfg.MinConns,
		MaxConnLifetime: cfg.ConnMaxLifetime,
		MaxConnIdleTime: cfg.ConnMaxIdleTime,
	}
	if poolCfg.MaxConns > 0 || poolCfg.MinConns > 0 || poolCfg.MaxConnLifetime > 0 || poolCfg.MaxConnIdleTime > 0 {
		log.Printf("engram: db pool tuning: max-conns=%d min-conns=%d conn-max-lifetime=%s conn-max-idle-time=%s",
			poolCfg.MaxConns, poolCfg.MinConns, poolCfg.MaxConnLifetime, poolCfg.MaxConnIdleTime)
	}
	var lastErr error
	for attempt := 1; attempt <= dbConnectAttempts; attempt++ {
		st, err := d.openStore(ctx, cfg.DSN, cfg.Dims, poolCfg)
		if err == nil {
			return st, nil
		}
		lastErr = err
		if !store.RetryableOpen(err) {
			return nil, err
		}
		if attempt == 1 {
			log.Print(deployHint)
		}
		log.Printf("waiting for postgres (attempt %d/%d): %v", attempt, dbConnectAttempts, err)
		d.sleep(dbConnectDelay)
	}
	return nil, lastErr
}

// newEngine builds the core engine, enabling summarization when a
// completion endpoint is configured.
func newEngine(st core.Store, cfg *config.Config) *core.Engine {
	eng := core.NewEngine(st, embed.NewWithFallback(
		cfg.EmbedURLs,
		cfg.EmbedModel,
		embed.WithAPIKey(cfg.EmbedAPIKey),
		embed.WithAPIKeys(cfg.EmbedAPIKeys),
		embed.WithDimensions(cfg.EmbedDimensions),
	))
	if len(cfg.CompleteURLs) > 0 {
		eng = eng.WithSummarizer(complete.NewWithFallback(
			cfg.CompleteURLs,
			cfg.CompleteModel,
			complete.WithAPIKey(cfg.CompleteAPIKey),
			complete.WithAPIKeys(cfg.CompleteAPIKeys),
		))
		log.Printf("engram: summarization enabled (complete=%s model=%s)", strings.Join(cfg.CompleteURLs, ","), cfg.CompleteModel)
	}
	return eng
}

// bulkRequestTimeout bounds whole-vault operations: re-embed, import, export.
const bulkRequestTimeout = 30 * time.Minute

// buildHandler mounts MCP, REST and the web UI on one mux behind one network
// boundary: a Host allowlist stops DNS rebinding and, when configured, a
// bearer token authenticates every surface except health.
func buildHandler(eng *core.Engine, mcpAdapter *emcp.Adapter, cfg *config.Config) (http.Handler, error) {
	webUI, err := web.New(eng)
	if err != nil {
		return nil, err
	}

	// All HTTP surfaces share one browser boundary. CrossOriginProtection
	// rejects cross-site non-safe browser requests (including form posts that
	// evade JSON CORS preflight) while leaving non-browser MCP/REST/CLI clients
	// untouched. MCP already carries its own protection; applying the same
	// policy at the root keeps REST and the web UI consistent.
	csrf := http.NewCrossOriginProtection()

	root := http.NewServeMux()
	mcpHandler := mcpAdapter.HTTPHandler()
	root.Handle("/mcp", mcpHandler)
	root.Handle("/mcp/", mcpHandler)
	// Bound request handling/writes on ordinary request/response routes.
	// MCP is excluded because its SSE streams are intentionally long-lived.
	api := rest.New(eng).Routes()
	root.Handle("/api/", http.TimeoutHandler(api, 60*time.Second, `{"error":"request timeout"}`))
	// These operations scale with the size of the vault and call the
	// embedding provider once per note, so 60 seconds cannot complete them.
	for _, route := range []string{"/api/reembed", "/api/import", "/api/export"} {
		root.Handle(route, http.TimeoutHandler(api, bulkRequestTimeout, `{"error":"request timeout"}`))
	}
	root.Handle("/", http.TimeoutHandler(webUI.Routes(), 60*time.Second, "request timeout"))
	return securityHeaders(hostGuard(cfg, authGuard(cfg, csrf.Handler(root)))), nil
}

// healthPath is the only route reachable without authentication, so
// container/orchestrator probes keep working when a token is configured.
const healthPath = "/api/health"

// hostGuard rejects requests whose Host header is not one this server expects.
// A browser page on an attacker's domain can rebind DNS to 127.0.0.1 and then
// issue same-origin requests; the Host header is the signal that catches it.
func hostGuard(cfg *config.Config, next http.Handler) http.Handler {
	allowed := map[string]bool{}
	add := func(hostport string) {
		host := strings.TrimSpace(hostport)
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if host == "" || host == "0.0.0.0" || host == "::" {
			return
		}
		allowed[strings.ToLower(host)] = true
	}
	add(cfg.Addr)
	add("localhost")
	add("127.0.0.1")
	add("::1")
	for _, h := range cfg.AllowedHosts {
		add(h)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !allowed[strings.ToLower(host)] {
			writeJSONError(w, http.StatusForbidden, "forbidden host")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authGuard requires "Authorization: Bearer <token>" on every route except
// health. An empty token disables the check (local default).
func authGuard(cfg *config.Config, next http.Handler) http.Handler {
	if cfg.AuthToken == "" {
		return next
	}
	want := []byte(cfg.AuthToken)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == healthPath {
			next.ServeHTTP(w, r)
			return
		}
		got, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok || subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="engram"`)
			writeJSONError(w, http.StatusUnauthorized, "missing or invalid bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// bearerToken parses an Authorization header of the form "Bearer <token>".
// The scheme is case-insensitive; surrounding whitespace is ignored.
func bearerToken(header string) (string, bool) {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `{"error":%q}`+"\n", msg)
}

// contentSecurityPolicy is the browser security boundary for the web UI.
// Alpine and htmx compile their expressions with Function(), so 'unsafe-eval'
// is required; injected inline script is still blocked because 'unsafe-inline'
// is absent. Every script, style, and font is served from 'self'.
const contentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self' 'unsafe-eval'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; " +
	"font-src 'self' data:; " +
	"connect-src 'self'; " +
	"object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// securityHeaders hardens every HTTP surface (UI, REST, and MCP) against
// framing, MIME sniffing, and referrer leakage. CSP blocks inline script so a
// rendering regression cannot become stored XSS.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// runHealthcheck probes the local health endpoint; used as the container
// HEALTHCHECK since the distroless image has no shell or curl.
func runHealthcheck(addr string) int {
	host := healthcheckHost(addr)
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + host + "/api/health")
	if err != nil {
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// healthcheckHost turns a listen address into a dependable loopback probe
// target. Wildcard/unspecified hosts (":8088", "0.0.0.0:8088", "[::]:8088")
// are replaced with 127.0.0.1; an explicit host is preserved.
func healthcheckHost(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		// Not host:port (unexpected for -addr); fall back to the old behavior
		// of prepending loopback only when the value is a bare :port.
		if strings.HasPrefix(addr, ":") {
			return "127.0.0.1" + addr
		}
		return addr
	}
	if host == "" {
		host = "127.0.0.1"
	} else if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// logRequests records one structured entry per request with method, path,
// status, and duration. It writes synchronously through slog so entries are
// not dropped under load, and uses httpsnoop so streaming/HTTP interfaces
// (SSE for MCP) keep working.
func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := httpsnoop.CaptureMetrics(next, w, r)
		slog.Info("http request",
			"method", sanitizeLog(r.Method),
			"path", sanitizeLog(r.URL.EscapedPath()),
			"status", m.Code,
			"duration", m.Duration.Round(time.Millisecond),
		)
	})
}

// sanitizeLog neutralizes control characters so a request target cannot forge
// log lines (r.URL.Path is already decoded and may contain newlines).
func sanitizeLog(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, s)
}

// dsnPasswordRe matches password=... in keyword/value and query form,
// including libpq single-quoted values with backslash escapes.
var dsnPasswordRe = regexp.MustCompile(`(?i)(\b(?:ssl)?password\s*=\s*)(?:'(?:[^'\\]|\\.)*'|[^\s&]*)`)

// redactDSN hides the password in a postgres URL for logging.
// word REDACTED rather than a symbol like "****" — url.UserPassword followed
// by .String() percent-encodes reserved userinfo characters (including '*'),
// so a symbol placeholder came out as "%2A%2A%2A%2A" in the log instead of
// "****". A plain word has no characters requiring escaping.
//
// pgx also accepts keyword/value strings ("host=db password=x") and a
// password query parameter; both must be redacted too.
func redactDSN(dsn string) string {
	dsn = dsnPasswordRe.ReplaceAllString(dsn, "${1}REDACTED")
	u, err := url.Parse(dsn)
	if err != nil || u.User == nil {
		return dsn
	}
	if _, has := u.User.Password(); has {
		u.User = url.UserPassword(u.User.Username(), "REDACTED")
	}
	return u.String()
}
