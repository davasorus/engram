package config

import (
	"flag"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestEnv(t *testing.T) {
	const key = "TEST_CONFIG_ENV_KEY"

	t.Run("returns env var when set", func(t *testing.T) {
		_ = os.Setenv(key, "from-env")
		defer func() { _ = os.Unsetenv(key) }()

		got := env(key, "default")
		if got != "from-env" {
			t.Errorf("env(%q, %q) = %q; want %q", key, "default", got, "from-env")
		}
	})

	t.Run("returns default when unset", func(t *testing.T) {
		_ = os.Unsetenv(key)
		got := env(key, "default")
		if got != "default" {
			t.Errorf("env(%q, %q) = %q; want %q", key, "default", got, "default")
		}
	})

	t.Run("returns default when empty", func(t *testing.T) {
		_ = os.Setenv(key, "")
		defer func() { _ = os.Unsetenv(key) }()
		got := env(key, "default")
		if got != "default" {
			t.Errorf("env(%q, %q) = %q; want %q", key, "default", got, "default")
		}
	})
}

func TestEnvInt(t *testing.T) {
	const key = "TEST_CONFIG_ENVINT_KEY"

	t.Run("returns parsed int when set", func(t *testing.T) {
		_ = os.Setenv(key, "42")
		defer func() { _ = os.Unsetenv(key) }()

		got := envInt(key, 0)
		if got != 42 {
			t.Errorf("envInt(%q, 0) = %d; want 42", key, got)
		}
	})

	t.Run("returns default when unset", func(t *testing.T) {
		_ = os.Unsetenv(key)
		got := envInt(key, 100)
		if got != 100 {
			t.Errorf("envInt(%q, 100) = %d; want 100", key, got)
		}
	})

	t.Run("returns default when invalid", func(t *testing.T) {
		_ = os.Setenv(key, "not-a-number")
		defer func() { _ = os.Unsetenv(key) }()
		got := envInt(key, 7)
		if got != 7 {
			t.Errorf("envInt(%q, 7) = %d; want 7", key, got)
		}
	})

	t.Run("returns default when empty", func(t *testing.T) {
		_ = os.Setenv(key, "")
		defer func() { _ = os.Unsetenv(key) }()
		got := envInt(key, 5)
		if got != 5 {
			t.Errorf("envInt(%q, 5) = %d; want 5", key, got)
		}
	})
}

func TestEnvDuration(t *testing.T) {
	const key = "TEST_CONFIG_ENVDUR_KEY"

	t.Run("returns parsed duration when set", func(t *testing.T) {
		_ = os.Setenv(key, "5m30s")
		defer func() { _ = os.Unsetenv(key) }()

		got := envDuration(key, 0)
		want := 5*time.Minute + 30*time.Second
		if got != want {
			t.Errorf("envDuration(%q, 0) = %v; want %v", key, got, want)
		}
	})

	t.Run("returns default when unset", func(t *testing.T) {
		_ = os.Unsetenv(key)
		got := envDuration(key, time.Hour)
		if got != time.Hour {
			t.Errorf("envDuration(%q, 1h) = %v; want 1h", key, got)
		}
	})

	t.Run("returns default when invalid", func(t *testing.T) {
		_ = os.Setenv(key, "invalid")
		defer func() { _ = os.Unsetenv(key) }()
		got := envDuration(key, time.Minute)
		if got != time.Minute {
			t.Errorf("envDuration(%q, 1m) = %v; want 1m", key, got)
		}
	})

	t.Run("returns default when empty", func(t *testing.T) {
		_ = os.Setenv(key, "")
		defer func() { _ = os.Unsetenv(key) }()
		got := envDuration(key, 10*time.Second)
		if got != 10*time.Second {
			t.Errorf("envDuration(%q, 10s) = %v; want 10s", key, got)
		}
	})
}

func TestSplitCSV(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "empty string",
			input: "",
			want:  nil,
		},
		{
			name:  "single value",
			input: "one",
			want:  []string{"one"},
		},
		{
			name:  "multiple values",
			input: "one,two,three",
			want:  []string{"one", "two", "three"},
		},
		{
			name:  "values with spaces",
			input: " one , two , three ",
			want:  []string{"one", "two", "three"},
		},
		{
			name:  "empty values skipped",
			input: "one,,two",
			want:  []string{"one", "two"},
		},
		{
			name:  "all empty",
			input: ",,,",
			want:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitCSV(tt.input)
			if len(got) != len(tt.want) {
				t.Errorf("splitCSV(%q) length = %d; want %d", tt.input, len(got), len(tt.want))
				return
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("splitCSV(%q)[%d] = %q; want %q", tt.input, i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestDefineFlags(t *testing.T) {
	_ = os.Unsetenv("ENGRAM_DSN")
	_ = os.Unsetenv("ENGRAM_DIMS")
	_ = os.Unsetenv("ENGRAM_ADDR")
	_ = os.Unsetenv("ENGRAM_AUTH_TOKEN")
	_ = os.Unsetenv("ENGRAM_ALLOW_UNAUTHENTICATED")
	_ = os.Unsetenv("ENGRAM_ALLOWED_HOSTS")
	_ = os.Unsetenv("ENGRAM_EMBED_MODEL")
	_ = os.Unsetenv("ENGRAM_COMPLETE_MODEL")
	_ = os.Unsetenv("ENGRAM_EMBED_URL")
	_ = os.Unsetenv("ENGRAM_COMPLETE_URL")
	_ = os.Unsetenv("ENGRAM_MCP_TOOLS")
	_ = os.Unsetenv("ENGRAM_DB_MAX_CONNS")
	_ = os.Unsetenv("ENGRAM_DB_MIN_CONNS")
	_ = os.Unsetenv("ENGRAM_DB_CONN_MAX_LIFETIME")
	_ = os.Unsetenv("ENGRAM_DB_CONN_MAX_IDLE_TIME")
	_ = os.Unsetenv("ENGRAM_HISTORY_RETENTION")

	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	c := DefineFlags(fs)

	// Verify defaults before parsing
	if c.DSN != "" {
		t.Errorf("DSN default = %q; want empty", c.DSN)
	}
	if c.Dims != 768 {
		t.Errorf("Dims default = %d; want 768", c.Dims)
	}
	if c.Addr != "127.0.0.1:8088" {
		t.Errorf("Addr default = %q; want %q", c.Addr, "127.0.0.1:8088")
	}
	if c.EmbedModel != "text-embedding-nomic-embed-text-v1.5" {
		t.Errorf("EmbedModel default = %q; want %q", c.EmbedModel, "text-embedding-nomic-embed-text-v1.5")
	}
	if c.CompleteModel != "" {
		t.Errorf("CompleteModel default = %q; want empty", c.CompleteModel)
	}
	if c.MaxConns != 0 {
		t.Errorf("MaxConns default = %d; want 0", c.MaxConns)
	}
	if c.MinConns != 0 {
		t.Errorf("MinConns default = %d; want 0", c.MinConns)
	}
	if c.ConnMaxLifetime != 0 {
		t.Errorf("ConnMaxLifetime default = %v; want 0", c.ConnMaxLifetime)
	}
	if c.ConnMaxIdleTime != 0 {
		t.Errorf("ConnMaxIdleTime default = %v; want 0", c.ConnMaxIdleTime)
	}

	// Verify flags are registered
	err := fs.Parse([]string{
		"-dsn", "postgres://test:pass@localhost:5432/testdb",
		"-dims", "1536",
		"-addr", "localhost:9090",
		"-embed-model", "custom-embed-model",
		"-complete-model", "gpt-4",
		"-db-max-conns", "100",
		"-db-min-conns", "10",
		"-db-conn-max-lifetime", "30m",
		"-db-conn-max-idle-time", "10m",
		"-history-retention", "72h",
	})
	if err != nil {
		t.Fatalf("flag.Parse() error: %v", err)
	}

	// Resolve must be called after flag.Parse() to finalize config
	c.Resolve()

	if c.DSN != "postgres://test:pass@localhost:5432/testdb" {
		t.Errorf("DSN = %q; want %q", c.DSN, "postgres://test:pass@localhost:5432/testdb")
	}
	if c.Dims != 1536 {
		t.Errorf("Dims = %d; want 1536", c.Dims)
	}
	if c.Addr != "localhost:9090" {
		t.Errorf("Addr = %q; want %q", c.Addr, "localhost:9090")
	}
	if c.EmbedModel != "custom-embed-model" {
		t.Errorf("EmbedModel = %q; want %q", c.EmbedModel, "custom-embed-model")
	}
	if c.CompleteModel != "gpt-4" {
		t.Errorf("CompleteModel = %q; want %q", c.CompleteModel, "gpt-4")
	}
	if c.MaxConns != 100 {
		t.Errorf("MaxConns = %d; want 100", c.MaxConns)
	}
	if c.MinConns != 10 {
		t.Errorf("MinConns = %d; want 10", c.MinConns)
	}
	if c.ConnMaxLifetime != 30*time.Minute {
		t.Errorf("ConnMaxLifetime = %v; want 30m", c.ConnMaxLifetime)
	}
	if c.ConnMaxIdleTime != 10*time.Minute {
		t.Errorf("ConnMaxIdleTime = %v; want 10m", c.ConnMaxIdleTime)
	}
	if c.HistoryRetention != 72*time.Hour {
		t.Errorf("HistoryRetention = %v; want 72h", c.HistoryRetention)
	}
}

func TestResolve(t *testing.T) {
	// Clear all engram env vars
	for _, k := range []string{
		"ENGRAM_DSN", "ENGRAM_DIMS", "ENGRAM_ADDR",
		"ENGRAM_EMBED_MODEL", "ENGRAM_COMPLETE_MODEL",
		"ENGRAM_EMBED_URL", "ENGRAM_COMPLETE_URL",
		"ENGRAM_MCP_TOOLS",
		"ENGRAM_DB_USER", "ENGRAM_DB_PASSWORD",
		"ENGRAM_DB_HOST", "ENGRAM_DB_PORT", "ENGRAM_DB_NAME",
		"ENGRAM_DB_SSLMODE",
		"ENGRAM_AUTH_TOKEN", "ENGRAM_ALLOW_UNAUTHENTICATED", "ENGRAM_ALLOWED_HOSTS",
	} {
		_ = os.Unsetenv(k)
	}

	c := &Config{
		DSN:           "",
		EmbedModel:    "",
		CompleteModel: "",
	}

	c.Resolve()

	// DSN should be resolved from defaults
	wantDSN := "postgres://engram:engram@localhost:5432/engram?sslmode=disable"
	if c.DSN != wantDSN {
		t.Errorf("DSN = %q; want %q", c.DSN, wantDSN)
	}

	// EmbedModel should be the default
	if c.EmbedModel != "text-embedding-nomic-embed-text-v1.5" {
		t.Errorf("EmbedModel = %q; want %q", c.EmbedModel, "text-embedding-nomic-embed-text-v1.5")
	}

	// CompleteModel should be empty (no default)
	if c.CompleteModel != "" {
		t.Errorf("CompleteModel = %q; want empty", c.CompleteModel)
	}

	// EmbedURLs should default to http://127.0.0.1:1234
	if len(c.EmbedURLs) != 1 || c.EmbedURLs[0] != "http://127.0.0.1:1234" {
		t.Errorf("EmbedURLs = %v; want [http://127.0.0.1:1234]", c.EmbedURLs)
	}

	// CompleteURLs should be nil (empty default)
	if c.CompleteURLs != nil {
		t.Errorf("CompleteURLs = %v; want nil", c.CompleteURLs)
	}

	// MCPTools should be nil (empty default)
	if c.MCPTools != nil {
		t.Errorf("MCPTools = %v; want nil", c.MCPTools)
	}
}

func TestResolveWithEnv(t *testing.T) {
	// Set all env vars
	_ = os.Setenv("ENGRAM_DSN", "postgres://envuser:envpass@envhost:5433/envdb?sslmode=enable")
	_ = os.Setenv("ENGRAM_EMBED_MODEL", "env-embed-model")
	_ = os.Setenv("ENGRAM_COMPLETE_MODEL", "env-complete-model")
	_ = os.Setenv("ENGRAM_EMBED_URL", "http://embed1:1234,http://embed2:1234")
	_ = os.Setenv("ENGRAM_COMPLETE_URL", "http://complete:8000")
	_ = os.Setenv("ENGRAM_MCP_TOOLS", "tool1,tool2,tool3")
	_ = os.Setenv("ENGRAM_DB_USER", "dbuser")
	_ = os.Setenv("ENGRAM_DB_PASSWORD", "dbpass")
	_ = os.Setenv("ENGRAM_DB_HOST", "dbhost")
	_ = os.Setenv("ENGRAM_DB_PORT", "5433")
	_ = os.Setenv("ENGRAM_DB_NAME", "dbname")
	defer func() {
		for _, k := range []string{
			"ENGRAM_DSN", "ENGRAM_EMBED_MODEL", "ENGRAM_COMPLETE_MODEL",
			"ENGRAM_EMBED_URL", "ENGRAM_COMPLETE_URL",
			"ENGRAM_MCP_TOOLS",
			"ENGRAM_DB_USER", "ENGRAM_DB_PASSWORD",
			"ENGRAM_DB_HOST", "ENGRAM_DB_PORT", "ENGRAM_DB_NAME",
		} {
			_ = os.Unsetenv(k)
		}
	}()

	c := &Config{
		DSN:           "",
		EmbedModel:    "",
		CompleteModel: "",
	}

	c.Resolve()

	if c.DSN != "postgres://envuser:envpass@envhost:5433/envdb?sslmode=enable" {
		t.Errorf("DSN = %q; want postgres://envuser:envpass@envhost:5433/envdb?sslmode=enable", c.DSN)
	}
	if c.EmbedModel != "env-embed-model" {
		t.Errorf("EmbedModel = %q; want env-embed-model", c.EmbedModel)
	}
	if c.CompleteModel != "env-complete-model" {
		t.Errorf("CompleteModel = %q; want env-complete-model", c.CompleteModel)
	}
	if len(c.EmbedURLs) != 2 || c.EmbedURLs[0] != "http://embed1:1234" || c.EmbedURLs[1] != "http://embed2:1234" {
		t.Errorf("EmbedURLs = %v; want [http://embed1:1234 http://embed2:1234]", c.EmbedURLs)
	}
	if len(c.CompleteURLs) != 1 || c.CompleteURLs[0] != "http://complete:8000" {
		t.Errorf("CompleteURLs = %v; want [http://complete:8000]", c.CompleteURLs)
	}
	if len(c.MCPTools) != 3 || c.MCPTools[0] != "tool1" || c.MCPTools[1] != "tool2" || c.MCPTools[2] != "tool3" {
		t.Errorf("MCPTools = %v; want [tool1 tool2 tool3]", c.MCPTools)
	}
}

func TestResolveDSN(t *testing.T) {
	// Clear env vars
	for _, k := range []string{
		"ENGRAM_DB_USER", "ENGRAM_DB_PASSWORD",
		"ENGRAM_DB_HOST", "ENGRAM_DB_PORT", "ENGRAM_DB_NAME",
	} {
		_ = os.Unsetenv(k)
	}

	got := resolveDSN()
	want := "postgres://engram:engram@localhost:5432/engram?sslmode=disable"
	if got != want {
		t.Errorf("resolveDSN() = %q; want %q", got, want)
	}
}

func TestResolveDSNWithEnv(t *testing.T) {
	_ = os.Setenv("ENGRAM_DB_USER", "myuser")
	_ = os.Setenv("ENGRAM_DB_PASSWORD", "mypass")
	_ = os.Setenv("ENGRAM_DB_HOST", "myhost")
	_ = os.Setenv("ENGRAM_DB_PORT", "5433")
	_ = os.Setenv("ENGRAM_DB_NAME", "mydb")
	_ = os.Setenv("ENGRAM_DB_SSLMODE", "require")
	defer func() {
		for _, k := range []string{
			"ENGRAM_DB_USER", "ENGRAM_DB_PASSWORD",
			"ENGRAM_DB_HOST", "ENGRAM_DB_PORT", "ENGRAM_DB_NAME",
			"ENGRAM_DB_SSLMODE",
		} {
			_ = os.Unsetenv(k)
		}
	}()

	got := resolveDSN()
	want := "postgres://myuser:mypass@myhost:5433/mydb?sslmode=require"
	if got != want {
		t.Errorf("resolveDSN() = %q; want %q", got, want)
	}
}

func TestResolveDSNWithSpecialChars(t *testing.T) {
	t.Setenv("ENGRAM_DB_SSLMODE", "")
	_ = os.Setenv("ENGRAM_DB_USER", "user@domain")
	_ = os.Setenv("ENGRAM_DB_PASSWORD", "p@ss:w0rd")
	defer func() {
		_ = os.Unsetenv("ENGRAM_DB_USER")
		_ = os.Unsetenv("ENGRAM_DB_PASSWORD")
	}()

	got := resolveDSN()
	// Userinfo must be percent-encoded, not query-escaped.
	if got != "postgres://user%40domain:p%40ss%3Aw0rd@localhost:5432/engram?sslmode=disable" {
		t.Errorf("resolveDSN() = %q; want postgres://user%%40domain:p%%40ss%%3Aw0rd@localhost:5432/engram?sslmode=disable", got)
	}
}

func TestResolveDSN_RoundTripsArbitraryCredentials(t *testing.T) {
	// QueryEscape encodes space as '+', which is a literal plus in URL
	// userinfo. Build the DSN through net/url so credentials round-trip.
	t.Setenv("ENGRAM_DB_SSLMODE", "require")
	cases := []struct{ user, pass string }{
		{"user", "p ss"},
		{"user", "p+ss"},
		{"user@domain", "p@ss:w0rd"},
		{"u/s?r#x%y", "p/a?t#h%20"},
	}
	for _, tc := range cases {
		t.Setenv("ENGRAM_DB_USER", tc.user)
		t.Setenv("ENGRAM_DB_PASSWORD", tc.pass)
		dsn := resolveDSN()
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			t.Fatalf("ParseConfig(%q): %v", dsn, err)
		}
		if cfg.User != tc.user || cfg.Password != tc.pass {
			t.Errorf("round-trip for user=%q pass=%q via %q gave user=%q pass=%q",
				tc.user, tc.pass, dsn, cfg.User, cfg.Password)
		}
		if cfg.Host != "localhost" || cfg.Database != "engram" {
			t.Errorf("host/db corrupted in %q: host=%q db=%q", dsn, cfg.Host, cfg.Database)
		}
		if cfg.TLSConfig == nil {
			t.Errorf("sslmode=require should enable TLS in %q", dsn)
		}
	}
}

func TestResolveDBSSLMode(t *testing.T) {
	t.Setenv("ENGRAM_DSN", "")
	t.Setenv("ENGRAM_DB_SSLMODE", "verify-full")
	c := &Config{Dims: 768}
	c.Resolve()
	if c.DBSSLMode != "verify-full" {
		t.Fatalf("DBSSLMode = %q, want verify-full", c.DBSSLMode)
	}
	if !strings.Contains(c.DSN, "sslmode=verify-full") {
		t.Fatalf("DSN = %q, want sslmode=verify-full", c.DSN)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("validate resolved config: %v", err)
	}
}

func TestResolveExplicitDSNControlsTLS(t *testing.T) {
	t.Setenv("ENGRAM_DSN", "postgres://u:p@remote/db?sslmode=require")
	t.Setenv("ENGRAM_DB_SSLMODE", "not-a-mode")
	c := &Config{Dims: 768}
	c.Resolve()
	if err := c.Validate(); err != nil {
		t.Fatalf("explicit DSN should own TLS settings: %v", err)
	}
}

func TestDefineFlagsWithEnvDefaults(t *testing.T) {
	_ = os.Setenv("ENGRAM_DIMS", "1536")
	_ = os.Setenv("ENGRAM_ADDR", "0.0.0.0:9999")
	_ = os.Setenv("ENGRAM_EMBED_MODEL", "env-embed")
	_ = os.Setenv("ENGRAM_COMPLETE_MODEL", "env-complete")
	_ = os.Setenv("ENGRAM_DB_MAX_CONNS", "50")
	_ = os.Setenv("ENGRAM_DB_MIN_CONNS", "5")
	_ = os.Setenv("ENGRAM_DB_CONN_MAX_LIFETIME", "1h")
	_ = os.Setenv("ENGRAM_DB_CONN_MAX_IDLE_TIME", "30m")
	_ = os.Setenv("ENGRAM_HISTORY_RETENTION", "48h")
	defer func() {
		for _, k := range []string{
			"ENGRAM_DIMS", "ENGRAM_ADDR", "ENGRAM_EMBED_MODEL",
			"ENGRAM_COMPLETE_MODEL", "ENGRAM_DB_MAX_CONNS",
			"ENGRAM_DB_MIN_CONNS", "ENGRAM_DB_CONN_MAX_LIFETIME",
			"ENGRAM_DB_CONN_MAX_IDLE_TIME", "ENGRAM_HISTORY_RETENTION",
			"ENGRAM_AUTH_TOKEN", "ENGRAM_ALLOW_UNAUTHENTICATED",
			"ENGRAM_ALLOWED_HOSTS",
		} {
			_ = os.Unsetenv(k)
		}
	}()

	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	c := DefineFlags(fs)
	err := fs.Parse([]string{})
	if err != nil {
		t.Fatalf("flag.Parse() error: %v", err)
	}

	// Resolve must be called after flag.Parse() to finalize config
	c.Resolve()

	if c.Dims != 1536 {
		t.Errorf("Dims = %d; want 1536", c.Dims)
	}
	if c.Addr != "0.0.0.0:9999" {
		t.Errorf("Addr = %q; want 0.0.0.0:9999", c.Addr)
	}
	if c.EmbedModel != "env-embed" {
		t.Errorf("EmbedModel = %q; want env-embed", c.EmbedModel)
	}
	if c.CompleteModel != "env-complete" {
		t.Errorf("CompleteModel = %q; want env-complete", c.CompleteModel)
	}
	if c.MaxConns != 50 {
		t.Errorf("MaxConns = %d; want 50", c.MaxConns)
	}
	if c.MinConns != 5 {
		t.Errorf("MinConns = %d; want 5", c.MinConns)
	}
	if c.ConnMaxLifetime != time.Hour {
		t.Errorf("ConnMaxLifetime = %v; want 1h", c.ConnMaxLifetime)
	}
	if c.ConnMaxIdleTime != 30*time.Minute {
		t.Errorf("ConnMaxIdleTime = %v; want 30m", c.ConnMaxIdleTime)
	}
	if c.HistoryRetention != 48*time.Hour {
		t.Errorf("HistoryRetention = %v; want 48h", c.HistoryRetention)
	}
}

func TestHistoryRetentionValidation(t *testing.T) {
	t.Run("negative is rejected", func(t *testing.T) {
		c := &Config{Addr: "127.0.0.1:8088", Dims: 768, HistoryRetention: -time.Hour}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "ENGRAM_HISTORY_RETENTION") {
			t.Fatalf("Validate() = %v, want retention error", err)
		}
	})
	t.Run("malformed env is reported", func(t *testing.T) {
		t.Setenv("ENGRAM_HISTORY_RETENTION", "soon")
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		c := DefineFlags(fs)
		if err := fs.Parse(nil); err != nil {
			t.Fatal(err)
		}
		c.Resolve()
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "ENGRAM_HISTORY_RETENTION") {
			t.Fatalf("Validate() = %v, want malformed duration error", err)
		}
	})
	t.Run("explicit flag overrides malformed env", func(t *testing.T) {
		t.Setenv("ENGRAM_HISTORY_RETENTION", "soon")
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		c := DefineFlags(fs)
		if err := fs.Parse([]string{"-history-retention", "24h"}); err != nil {
			t.Fatal(err)
		}
		c.Resolve()
		if err := c.Validate(); err != nil {
			t.Fatalf("Validate() = %v", err)
		}
		if c.HistoryRetention != 24*time.Hour {
			t.Fatalf("HistoryRetention = %v, want 24h", c.HistoryRetention)
		}
	})
}

func TestResolveProviderAuthAndDimensions(t *testing.T) {
	t.Setenv("ENGRAM_API_KEY", "shared-key")
	t.Setenv("ENGRAM_EMBED_API_KEY", "embed-key")
	t.Setenv("ENGRAM_COMPLETE_API_KEY", "")
	t.Setenv("ENGRAM_EMBED_API_KEYS", "embed-1,,embed-3")
	t.Setenv("ENGRAM_COMPLETE_API_KEYS", "complete-1, complete-2 ")
	t.Setenv("ENGRAM_EMBED_DIMENSIONS", "1024")

	c := &Config{}
	c.Resolve()

	if c.APIKey != "shared-key" {
		t.Errorf("APIKey = %q, want shared-key", c.APIKey)
	}
	if c.EmbedAPIKey != "embed-key" {
		t.Errorf("EmbedAPIKey = %q, want provider override", c.EmbedAPIKey)
	}
	if c.CompleteAPIKey != "shared-key" {
		t.Errorf("CompleteAPIKey = %q, want shared fallback", c.CompleteAPIKey)
	}
	if c.EmbedDimensions != 1024 {
		t.Errorf("EmbedDimensions = %d, want 1024", c.EmbedDimensions)
	}
	if len(c.EmbedAPIKeys) != 3 || c.EmbedAPIKeys[0] != "embed-1" || c.EmbedAPIKeys[1] != "" || c.EmbedAPIKeys[2] != "embed-3" {
		t.Errorf("EmbedAPIKeys = %q, want positional keys with empty fallback", c.EmbedAPIKeys)
	}
	if len(c.CompleteAPIKeys) != 2 || c.CompleteAPIKeys[0] != "complete-1" || c.CompleteAPIKeys[1] != "complete-2" {
		t.Errorf("CompleteAPIKeys = %q, want trimmed positional keys", c.CompleteAPIKeys)
	}
}

func TestResolveProviderAuthDefaults(t *testing.T) {
	t.Setenv("ENGRAM_API_KEY", "")
	t.Setenv("ENGRAM_EMBED_API_KEY", "")
	t.Setenv("ENGRAM_COMPLETE_API_KEY", "")
	t.Setenv("ENGRAM_EMBED_DIMENSIONS", "")

	c := &Config{}
	c.Resolve()

	if c.APIKey != "" || c.EmbedAPIKey != "" || c.CompleteAPIKey != "" {
		t.Errorf("provider keys = %q/%q/%q, want all empty", c.APIKey, c.EmbedAPIKey, c.CompleteAPIKey)
	}
	if c.EmbedDimensions != 0 {
		t.Errorf("EmbedDimensions = %d, want 0", c.EmbedDimensions)
	}
}
