// Package embed implements core.Embedder against an OpenAI-compatible
// /v1/embeddings endpoint — by default the user's local LM Studio, so the whole
// memory system stays local and offline-capable.
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/davasorus/engram/internal/httpx"
)

// Client calls one or more OpenAI-compatible /v1/embeddings endpoints. When
// more than one base URL is configured, Embed tries them in order and falls
// back to the next one on failure, so a secondary embedding provider can
// stand in when the primary is unreachable (for example, LM Studio
// restarting). All configured endpoints must serve the same model.
type Client struct {
	baseURLs   []string
	model      string
	apiKey     string
	apiKeys    []string // positional per baseURLs entry; empty falls back to apiKey
	dimensions int
	http       *http.Client

	mu       sync.Mutex
	lastGood int // index into baseURLs most recently used with success
}

// Option configures optional client behavior.
type Option func(*Client)

const (
	// maxResponseBytes bounds successful provider responses; an unbounded
	// ReadAll on a compromised/misconfigured endpoint can OOM the service.
	maxResponseBytes = 4 << 20 // 4 MiB
	// maxErrorBytes caps provider error text carried into logs/API errors.
	maxErrorBytes = 512
)

// readBounded reads at most maxResponseBytes from a provider response.
func readBounded(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxResponseBytes {
		return nil, fmt.Errorf("provider response exceeds %d bytes", maxResponseBytes)
	}
	return raw, nil
}

// errorSnippet bounds untrusted provider error text before it reaches logs or
// API error responses (it may contain echoed credentials or huge payloads).
func errorSnippet(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > maxErrorBytes {
		s = s[:maxErrorBytes] + "…"
	}
	return s
}

// WithAPIKey sets a Bearer token for providers that require authentication.
// An empty token leaves requests unauthenticated.
func WithAPIKey(apiKey string) Option {
	return func(c *Client) {
		c.apiKey = strings.TrimSpace(apiKey)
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
	cleaned := make([]string, 0, len(baseURLs))
	for _, u := range baseURLs {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		cleaned = append(cleaned, strings.TrimRight(u, "/"))
	}
	c := &Client{
		baseURLs: cleaned,
		model:    model,
		http:     httpx.NewProviderClient(60 * time.Second),
	}
	for _, opt := range opts {
		opt(c)
	}
	c.apiKeys = alignKeys(cleaned, baseURLs, c.apiKeys)
	return c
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

// alignKeys maps raw positional keys to the cleaned endpoint list. Empty URL
// entries are skipped and do not consume a key.
func alignKeys(cleaned, rawURLs, keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	out := make([]string, 0, len(cleaned))
	for i, raw := range rawURLs {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		key := ""
		if i < len(keys) {
			key = strings.TrimSpace(keys[i])
		}
		out = append(out, key)
	}
	return out
}

func (c *Client) keyFor(idx int) string {
	if idx >= 0 && idx < len(c.apiKeys) && c.apiKeys[idx] != "" {
		return c.apiKeys[idx]
	}
	return c.apiKey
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
	if len(c.baseURLs) == 0 {
		return nil, fmt.Errorf("embeddings: no base URL configured")
	}

	c.mu.Lock()
	start := c.lastGood
	c.mu.Unlock()

	var errs []string
	for i := 0; i < len(c.baseURLs); i++ {
		idx := (start + i) % len(c.baseURLs)
		v, err := c.embedOne(ctx, c.baseURLs[idx], c.keyFor(idx), text)
		if err == nil {
			c.mu.Lock()
			c.lastGood = idx
			c.mu.Unlock()
			return v, nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", c.baseURLs[idx], err))
	}
	return nil, fmt.Errorf("embeddings: all endpoints failed: %s", strings.Join(errs, "; "))
}

func (c *Client) embedOne(ctx context.Context, baseURL, apiKey, text string) ([]float32, error) {
	body, _ := json.Marshal(embedReq{Model: c.model, Input: text, Dimensions: c.dimensions})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embeddings request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := readBounded(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read embeddings response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embeddings HTTP %d: %s", resp.StatusCode, errorSnippet(raw))
	}
	var er embedResp
	if err := json.Unmarshal(raw, &er); err != nil {
		return nil, fmt.Errorf("decode embeddings: %w", err)
	}
	if er.Error != nil {
		return nil, fmt.Errorf("embeddings error: %s", er.Error.Message)
	}
	if len(er.Data) == 0 || len(er.Data[0].Embedding) == 0 {
		return nil, fmt.Errorf("embeddings: empty response")
	}
	return er.Data[0].Embedding, nil
}
