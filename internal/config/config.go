// Package config loads engram's configuration from flags and environment
// variables. It centralizes the env→flag resolution logic so it can be
// tested independently of the server bootstrap path.
package config

import (
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds the resolved settings for an engram server instance.
type Config struct {
	DSN                  string
	DBSSLMode            string // sslmode used when DSN is assembled from ENGRAM_DB_*
	Dims                 int
	ConfirmDimsChange    bool // required when changing an existing vector width
	Version              bool // print build version and exit
	Addr                 string
	AuthToken            string   // bearer token required on /mcp, /api, and the UI when set
	AllowUnauthenticated bool     // explicit opt-out of the non-loopback auth requirement
	AllowedHosts         []string // extra Host header values accepted by the DNS-rebinding guard
	EmbedURLs            []string
	EmbedModel           string
	EmbedDimensions      int
	CompleteURLs         []string
	CompleteModel        string
	APIKey               string
	EmbedAPIKey          string
	CompleteAPIKey       string
	EmbedAPIKeys         []string // positional per EmbedURLs entry; empty = shared fallback
	CompleteAPIKeys      []string // positional per CompleteURLs entry; empty = shared fallback
	MCPTools             []string // MCP tool allowlist (empty = all)
	Stdio                bool
	Healthcheck          bool
	MaxConns             int32
	MinConns             int32
	_maxConns            int // internal, used for flag binding
	_minConns            int // internal, used for flag binding
	ConnMaxLifetime      time.Duration
	ConnMaxIdleTime      time.Duration
	HistoryRetention     time.Duration // automatic revision purge age; 0 disables
	dsnFromParts         bool          // DSN was assembled from ENGRAM_DB_* and needs sslmode validation
	fs                   *flag.FlagSet // parsed flags, used to know which env defaults were overridden
	envBindings          []envBinding  // env-derived defaults that must not be silently ignored
}

type envBinding struct {
	flag string
	key  string
	raw  string
	kind string
}

// DefineFlags registers all engram server flags on fs and returns a Config
// placeholder for callers to read after flag.Parse().
func DefineFlags(fs *flag.FlagSet) *Config {
	c := &Config{fs: fs}
	fs.StringVar(&c.DSN, "dsn", "", "Postgres connection string")
	c.bindEnvInt(fs, "dims", "ENGRAM_DIMS", 768, "embedding vector dimensionality", &c.Dims)
	fs.StringVar(&c.Addr, "addr", env("ENGRAM_ADDR", "127.0.0.1:8088"), "HTTP listen address")
	fs.StringVar(&c.EmbedModel, "embed-model", env("ENGRAM_EMBED_MODEL", "text-embedding-nomic-embed-text-v1.5"), "embedding model id")
	c.bindEnvInt(fs, "embed-dimensions", "ENGRAM_EMBED_DIMENSIONS", 0, "optional provider-side embedding width", &c.EmbedDimensions)
	fs.StringVar(&c.CompleteModel, "complete-model", env("ENGRAM_COMPLETE_MODEL", ""), "chat-completion model id")
	fs.BoolVar(&c.Stdio, "stdio", false, "run MCP over stdio")
	fs.BoolVar(&c.Healthcheck, "healthcheck", false, "probe /api/health and exit")
	fs.BoolVar(&c.Version, "version", false, "print version and exit")
	// flag.FlagSet has no Int32Var; use int then cast.
	// We defer setting MaxConns/MinConns to Resolve() because the flag
	// values are only available after flag.Parse().
	c.bindEnvInt(fs, "db-max-conns", "ENGRAM_DB_MAX_CONNS", 0, "max Postgres pool connections", &c._maxConns)
	c.bindEnvInt(fs, "db-min-conns", "ENGRAM_DB_MIN_CONNS", 0, "min idle Postgres pool connections", &c._minConns)
	c.bindEnvDuration(fs, "db-conn-max-lifetime", "ENGRAM_DB_CONN_MAX_LIFETIME", 0, "max lifetime of a pooled connection", &c.ConnMaxLifetime)
	c.bindEnvDuration(fs, "db-conn-max-idle-time", "ENGRAM_DB_CONN_MAX_IDLE_TIME", 0, "max idle time of a pooled connection", &c.ConnMaxIdleTime)
	c.bindEnvDuration(fs, "history-retention", "ENGRAM_HISTORY_RETENTION", 0, "purge history older than this duration (0 disables)", &c.HistoryRetention)
	return c
}

// bindEnvInt binds an integer flag whose default comes from an env var. The
// env value is validated later by Validate so a typo such as ENGRAM_DIMS=abc
// fails at startup instead of silently becoming 768.
func (c *Config) bindEnvInt(fs *flag.FlagSet, name, key string, def int, usage string, dst *int) {
	raw := strings.TrimSpace(os.Getenv(key))
	fs.IntVar(dst, name, envInt(key, def), usage)
	c.envBindings = append(c.envBindings, envBinding{flag: name, key: key, raw: raw, kind: "int"})
}

// bindEnvDuration is bindEnvInt for time.Duration flags.
func (c *Config) bindEnvDuration(fs *flag.FlagSet, name, key string, def time.Duration, usage string, dst *time.Duration) {
	raw := strings.TrimSpace(os.Getenv(key))
	fs.DurationVar(dst, name, envDuration(key, def), usage)
	c.envBindings = append(c.envBindings, envBinding{flag: name, key: key, raw: raw, kind: "duration"})
}

// Resolve applies environment-variable fallbacks and returns the final config.
// Call this after flag.Parse().
func (c *Config) Resolve() {
	c.DBSSLMode = strings.ToLower(strings.TrimSpace(env("ENGRAM_DB_SSLMODE", "disable")))
	if c.DSN == "" {
		if dsn := env("ENGRAM_DSN", ""); dsn != "" {
			c.DSN = dsn
		} else {
			c.DSN = resolveDSNWithSSLMode(c.DBSSLMode)
			c.dsnFromParts = true
		}
	}
	if c.EmbedModel == "" {
		c.EmbedModel = env("ENGRAM_EMBED_MODEL", "text-embedding-nomic-embed-text-v1.5")
	}
	if c.CompleteModel == "" {
		c.CompleteModel = env("ENGRAM_COMPLETE_MODEL", "")
	}
	// embed-dimensions can come from env even if its flag was set to 0.
	// Validate the raw env value unless the flag was explicitly supplied.
	c.envBindings = append(c.envBindings, envBinding{
		flag: "embed-dimensions", key: "ENGRAM_EMBED_DIMENSIONS",
		raw: strings.TrimSpace(os.Getenv("ENGRAM_EMBED_DIMENSIONS")), kind: "int",
	})
	if c.EmbedDimensions == 0 {
		c.EmbedDimensions = envInt("ENGRAM_EMBED_DIMENSIONS", 0)
	}
	c.EmbedURLs = splitCSV(env("ENGRAM_EMBED_URL", "http://127.0.0.1:1234"))
	c.ConfirmDimsChange = envBool("ENGRAM_CONFIRM_DIMS_CHANGE", false)
	c.CompleteURLs = splitCSV(env("ENGRAM_COMPLETE_URL", ""))
	c.APIKey = env("ENGRAM_API_KEY", "")
	c.EmbedAPIKey = env("ENGRAM_EMBED_API_KEY", c.APIKey)
	c.CompleteAPIKey = env("ENGRAM_COMPLETE_API_KEY", c.APIKey)
	c.EmbedAPIKeys = splitKeyList(env("ENGRAM_EMBED_API_KEYS", ""))
	c.CompleteAPIKeys = splitKeyList(env("ENGRAM_COMPLETE_API_KEYS", ""))
	c.MCPTools = splitCSV(env("ENGRAM_MCP_TOOLS", ""))
	c.AuthToken = strings.TrimSpace(env("ENGRAM_AUTH_TOKEN", ""))
	c.AllowUnauthenticated = envBool("ENGRAM_ALLOW_UNAUTHENTICATED", false)
	c.AllowedHosts = splitCSV(env("ENGRAM_ALLOWED_HOSTS", ""))
	// Apply pool settings from parsed flags (env fallback already in defaults)
	c.MaxConns = int32(c._maxConns)
	c.MinConns = int32(c._minConns)
}

// resolveDSN assembles a DSN from discrete ENGRAM_DB_* env vars.
func resolveDSN() string {
	return resolveDSNWithSSLMode(env("ENGRAM_DB_SSLMODE", "disable"))
}

// resolveDSNWithSSLMode is resolveDSN with an explicit TLS mode. The value is
// still validated by Config.Validate before the server opens a connection.
func resolveDSNWithSSLMode(mode string) string {
	u := &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(env("ENGRAM_DB_USER", "engram"), env("ENGRAM_DB_PASSWORD", "engram")),
		Host:     net.JoinHostPort(env("ENGRAM_DB_HOST", "localhost"), env("ENGRAM_DB_PORT", "5432")),
		Path:     env("ENGRAM_DB_NAME", "engram"),
		RawQuery: url.Values{"sslmode": []string{mode}}.Encode(),
	}
	return u.String()
}

// Validate checks for configuration combinations that are guaranteed to fail
// at runtime, so the server fails fast with a clear message instead of
// appearing healthy and erroring on every write/summarize call.
func (c *Config) Validate() error {
	// A malformed env value silently falls back to the flag default in
	// envInt/envDuration. Report it before the resulting config misleads the
	// operator. An explicit -flag overrides an invalid env default.
	if err := c.firstInvalidEnv(); err != nil {
		return err
	}
	// A non-loopback listener without authentication hands the vault to
	// anyone who can route to the host. Require an explicit opt-out.
	if !c.Loopback() && c.AuthToken == "" && !c.AllowUnauthenticated {
		return fmt.Errorf("refusing to listen on %s without authentication: set ENGRAM_AUTH_TOKEN, or set ENGRAM_ALLOW_UNAUTHENTICATED=1 to accept the risk", c.Addr)
	}
	if len(c.CompleteURLs) > 0 && strings.TrimSpace(c.CompleteModel) == "" {
		return fmt.Errorf("completion URL is set but ENGRAM_COMPLETE_MODEL/-complete-model is empty")
	}
	if c.dsnFromParts && !validDBSSLMode(c.DBSSLMode) {
		return fmt.Errorf("ENGRAM_DB_SSLMODE must be one of disable, allow, prefer, require, verify-ca, verify-full; got %q", c.DBSSLMode)
	}
	if c.Dims <= 0 {
		return fmt.Errorf("ENGRAM_DIMS/-dims must be positive, got %d", c.Dims)
	}
	if c.Dims > 2000 {
		return fmt.Errorf("ENGRAM_DIMS/-dims must be at most 2000: the pgvector HNSW index cannot index more than 2000 dimensions; set the provider-side ENGRAM_EMBED_DIMENSIONS to 2000 or fewer, or use halfvec for larger models")
	}
	if c.EmbedDimensions < 0 {
		return fmt.Errorf("ENGRAM_EMBED_DIMENSIONS/-embed-dimensions must not be negative, got %d", c.EmbedDimensions)
	}
	if c.EmbedDimensions > 0 && c.EmbedDimensions != c.Dims {
		return fmt.Errorf("ENGRAM_EMBED_DIMENSIONS (%d) must equal ENGRAM_DIMS (%d) or be 0; otherwise writes fail with a vector-width mismatch", c.EmbedDimensions, c.Dims)
	}
	if c.HistoryRetention < 0 {
		return fmt.Errorf("ENGRAM_HISTORY_RETENTION must not be negative, got %s", c.HistoryRetention)
	}
	for _, u := range append(append([]string{}, c.EmbedURLs...), c.CompleteURLs...) {
		if strings.TrimSpace(u) == "" {
			continue
		}
		if err := validateProviderURL(u); err != nil {
			return err
		}
	}
	if err := validateKeyList("ENGRAM_EMBED_API_KEYS", c.EmbedAPIKeys, len(c.EmbedURLs)); err != nil {
		return err
	}
	if err := validateKeyList("ENGRAM_COMPLETE_API_KEYS", c.CompleteAPIKeys, len(c.CompleteURLs)); err != nil {
		return err
	}
	return nil
}

// firstInvalidEnv checks each env-derived flag default. If the flag was set
// explicitly, the env value was ignored anyway and must not cause a failure.
// Bindings without a real flag (env-only fallbacks) use flag "-".
func (c *Config) firstInvalidEnv() error {
	for _, b := range c.envBindings {
		if b.raw == "" || c.flagWasSet(b.flag) {
			continue
		}
		switch b.kind {
		case "int":
			if _, err := strconv.Atoi(b.raw); err != nil {
				return fmt.Errorf("%s must be an integer, got %q", b.key, b.raw)
			}
		case "duration":
			if _, err := time.ParseDuration(b.raw); err != nil {
				return fmt.Errorf("%s must be a Go duration such as 5m or 1h, got %q", b.key, b.raw)
			}
		}
	}
	return nil
}

func (c *Config) flagWasSet(name string) bool {
	if name == "" || name == "-" || c.fs == nil {
		return false
	}
	set := false
	c.fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

// validateKeyList ensures per-endpoint credentials stay aligned with the
// positional URL list. An empty list means "use the shared/provider key".
func validateKeyList(name string, keys []string, urlCount int) error {
	if len(keys) == 0 || len(keys) == urlCount {
		return nil
	}
	return fmt.Errorf("%s has %d entries but %d provider URLs are configured; use one key per URL (empty entries use the shared key)", name, len(keys), urlCount)
}

// validateProviderURL requires an absolute http(s) URL. The HTTP transport
// cannot use other schemes, and rejecting them early gives a clearer error
// than a runtime request failure.
func validateProviderURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid provider URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("invalid provider URL %q: scheme must be http or https", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("invalid provider URL %q: missing host", raw)
	}
	return nil
}

// validDBSSLMode reports whether mode is a libpq/pgx sslmode value.
func validDBSSLMode(mode string) bool {
	switch mode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
		return true
	default:
		return false
	}
}

// Loopback reports whether Addr binds only a loopback interface. Wildcard
// and empty hosts are reachable from the network and therefore do not count.
// An empty Addr is treated as loopback because Resolve always fills the
// default before validation runs.
func (c *Config) Loopback() bool {
	host, _, err := net.SplitHostPort(c.Addr)
	if err != nil {
		return c.Addr == ""
	}
	if host == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// env returns the value of env key k, or def if empty.
func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envBool(k string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(k))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func envDuration(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// splitKeyList preserves empty positions so a per-endpoint key list can use
// "key1,,key3" to mean "endpoint 2 uses the shared fallback". The split is
// only used for secrets, never logged.
func splitKeyList(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, len(parts))
	for i, v := range parts {
		out[i] = strings.TrimSpace(v)
	}
	return out
}
