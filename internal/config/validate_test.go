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

func TestValidateAllowsMatchingEmbedDimensions(t *testing.T) {
	c := Config{Dims: 1024, EmbedDimensions: 1024, EmbedURLs: []string{"https://embed.example"}}
	if err := c.Validate(); err != nil {
		t.Fatalf("matching dimensions rejected: %v", err)
	}
}
