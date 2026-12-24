package config

import (
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	valid := Config{DSN: "postgres://u:p@localhost/db", Dims: 768, EmbedURLs: []string{"http://127.0.0.1:1234"}}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	cases := []struct {
		name string
		mut  func(*Config)
		want string
	}{
		{"complete url without model", func(c *Config) {
			c.CompleteURLs = []string{"http://127.0.0.1:1234"}
		}, "ENGRAM_COMPLETE_MODEL"},
		{"dims zero", func(c *Config) { c.Dims = 0 }, "must be positive"},
		{"embed dimensions negative", func(c *Config) { c.EmbedDimensions = -1 }, "must not be negative"},
		{"embed dimensions mismatch", func(c *Config) { c.EmbedDimensions = 1024 }, "must equal ENGRAM_DIMS"},
		{"embed url bad scheme", func(c *Config) { c.EmbedURLs = []string{"file:///etc/passwd"} }, "scheme must be http or https"},
		{"embed url missing host", func(c *Config) { c.EmbedURLs = []string{"http://"} }, "missing host"},
		{"embed key count mismatch", func(c *Config) {
			c.EmbedURLs = []string{"http://a", "http://b"}
			c.EmbedAPIKeys = []string{"only-one"}
		}, "ENGRAM_EMBED_API_KEYS"},
		{"complete key count mismatch", func(c *Config) {
			c.CompleteURLs = []string{"http://a", "http://b"}
			c.CompleteModel = "m"
			c.CompleteAPIKeys = []string{"a", "b", "c"}
		}, "ENGRAM_COMPLETE_API_KEYS"},
		{"complete url malformed", func(c *Config) {
			c.CompleteURLs = []string{"http://127.0.0.1:1234"}
			c.CompleteModel = "m"
			c.EmbedURLs = []string{"http://[::1"}
		}, "invalid provider URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := valid
			tc.mut(&c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestValidateDBSSLMode(t *testing.T) {
	for _, mode := range []string{"disable", "allow", "prefer", "require", "verify-ca", "verify-full"} {
		t.Run(mode, func(t *testing.T) {
			c := Config{Dims: 768, DBSSLMode: mode, dsnFromParts: true}
			if err := c.Validate(); err != nil {
				t.Fatalf("sslmode %q rejected: %v", mode, err)
			}
		})
	}
	c := Config{Dims: 768, DBSSLMode: "bogus", dsnFromParts: true}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "ENGRAM_DB_SSLMODE") {
		t.Fatalf("invalid sslmode: Validate() = %v", err)
	}
}

func TestValidateAllowsMatchingEmbedDimensions(t *testing.T) {
	c := Config{Dims: 1024, EmbedDimensions: 1024, EmbedURLs: []string{"https://embed.example"}}
	if err := c.Validate(); err != nil {
		t.Fatalf("matching dimensions rejected: %v", err)
	}
}

func TestSplitKeyListPreservesEmptyPositions(t *testing.T) {
	got := splitKeyList(" first , , third ")
	want := []string{"first", "", "third"}
	if len(got) != len(want) {
		t.Fatalf("splitKeyList = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("splitKeyList = %q, want %q", got, want)
		}
	}
	if splitKeyList("") != nil {
		t.Fatal("empty key list should be nil")
	}
}

func TestValidateAllowsPerEndpointKeys(t *testing.T) {
	c := Config{
		Dims:            768,
		EmbedURLs:       []string{"http://a", "http://b"},
		EmbedAPIKeys:    []string{"a-key", ""},
		CompleteURLs:    []string{"http://c", "http://d"},
		CompleteModel:   "m",
		CompleteAPIKeys: []string{"", "d-key"},
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("per-endpoint keys rejected: %v", err)
	}
}
