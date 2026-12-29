// Package embed implements core.Embedder against an OpenAI-compatible
// /v1/embeddings endpoint — by default the user's local LM Studio, so the whole
// memory system stays local and offline-capable.
package embed

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/davasorus/engram/internal/httpx"
)

// Client calls one or more OpenAI-compatible /v1/embeddings endpoints. When
// more than one base URL is configured, Embed tries them in order and falls
// back to the next one on failure, so a secondary embedding provider can
// stand in when the primary is unreachable (for example, LM Studio
// restarting). All configured endpoints must serve the same model.
type Client struct {
	provider   *httpx.Provider
	model      string
	apiKey     string
	apiKeys    []string
	dimensions int
}

// Option configures optional client behavior.
type Option func(*Client)

// WithAPIKey sets a Bearer token for providers that require authentication.
// An empty token leaves requests unauthenticated.
func WithAPIKey(apiKey string) Option {
	return func(c *Client) {
		c.apiKey = apiKey
	}
}

// WithDimensions requests a provider-side embedding width. Values less than
// one omit the dimensions field so providers that do not support it keep
// their default behavior.
func WithDimensions(dimensions int) Option {
	return func(c *Client) {
		if dimensions > 0 {
			c.dimensions = dimensions
		}
	}
}

// WithAPIKeys sets positional Bearer tokens for multiple endpoints. Keys are
// aligned to the non-empty URLs passed to NewWithFallback; an empty key means
// "use the shared WithAPIKey value". If fewer keys than URLs are supplied,
// the remaining endpoints use the shared key.
func WithAPIKeys(apiKeys []string) Option {
	return func(c *Client) {
		c.apiKeys = append([]string(nil), apiKeys...)
	}
}

// apiKey and apiKeys are retained on Client so options can be applied before
// the shared provider is built.
func (c *Client) providerConfig(baseURLs []string) {
	c.provider = httpx.NewProvider(baseURLs, 60*time.Second, c.apiKey, c.apiKeys)
}

// New builds an embeddings client for a single endpoint. baseURL is e.g.
// "http://172.22.208.1:1235" (LM Studio); the /v1/embeddings path is appended.
func New(baseURL, model string, opts ...Option) *Client {
	return NewWithFallback([]string{baseURL}, model, opts...)
}

// NewWithFallback builds an embeddings client backed by an ordered list of
// base URLs. Embed tries the most recently successful endpoint first, then
// the rest in the given order, and returns the first successful result.
// Empty entries are ignored, so callers can pass a raw split of a
// comma-separated config value.
func NewWithFallback(baseURLs []string, model string, opts ...Option) *Client {
	c := &Client{model: model}
	for _, opt := range opts {
		opt(c)
	}
	c.providerConfig(baseURLs)
	return c
}

func (c *Client) Model() string { return c.model }

type embedReq struct {
	Model      string `json:"model"`
	Input      string `json:"input"`
	Dimensions int    `json:"dimensions,omitempty"`
}

type embedResp struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Embed returns the embedding for a single piece of text. It tries the
// configured base URLs in order, starting with the one that most recently
// succeeded, and falls back to the next one when a call fails. It reports
// the last error only if every endpoint fails, so a transient outage on the
// primary provider does not block writes or search as long as a fallback
// answers.
func (c *Client) Embed(ctx context.Context, text string) ([]float32, error) {
	var vector []float32
	err := c.provider.Do(ctx, "/v1/embeddings", "embeddings",
		embedReq{Model: c.model, Input: text, Dimensions: c.dimensions},
		func(raw []byte) error {
			var resp embedResp
			if err := json.Unmarshal(raw, &resp); err != nil {
				return fmt.Errorf("decode embeddings: %w", err)
			}
			if resp.Error != nil {
				return fmt.Errorf("embeddings error: %s", resp.Error.Message)
			}
			if len(resp.Data) == 0 || len(resp.Data[0].Embedding) == 0 {
				return fmt.Errorf("embeddings: empty response")
			}
			vector = resp.Data[0].Embedding
			return nil
		})
	if err != nil {
		return nil, err
	}
	return vector, nil
}
