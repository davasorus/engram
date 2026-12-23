// Package complete implements an optional text-completion client against an
// OpenAI-compatible /v1/chat/completions endpoint. It is deliberately
// separate from internal/embed: a deployment can run engram with embeddings
// only (the default) and no completion endpoint at all, since summarization
// is an optional capability, not a required one.
package complete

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

// Client calls one or more OpenAI-compatible /v1/chat/completions endpoints.
// Like internal/embed.Client, it tries endpoints in order, starting with the
// most recently successful one, and falls back to the next on failure, so a
// secondary completion provider can stand in when the primary is
// unreachable.
type Client struct {
	baseURLs []string
	model    string
	apiKey   string
	apiKeys  []string // positional per baseURLs entry; empty falls back to apiKey
	http     *http.Client

	mu       sync.Mutex
	lastGood int
}

// Option configures optional client behavior.
type Option func(*Client)

const (
	// maxResponseBytes bounds successful provider responses.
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
// API error responses.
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

// New builds a completion client for a single endpoint.
func New(baseURL, model string, opts ...Option) *Client {
	return NewWithFallback([]string{baseURL}, model, opts...)
}

// NewWithFallback builds a completion client backed by an ordered list of
// base URLs, with the same semantics as embed.NewWithFallback. Empty entries
// are ignored, so callers can pass a raw split of a comma-separated config
// value. A nil/empty list is valid; Complete then always reports an error,
// since a Client instance without any endpoint carries no capability.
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
		http:     httpx.NewProviderClient(120 * time.Second),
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

// Configured reports whether at least one endpoint is set up. Callers use
// this to decide whether to offer completion-backed features at all.
func (c *Client) Configured() bool { return c != nil && len(c.baseURLs) > 0 }

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatReq struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
}

type chatResp struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Complete sends a single user prompt and returns the model's reply text. It
// tries the configured base URLs in order, starting with the one that most
// recently succeeded, and falls back to the next one when a call fails. It
// reports the last error only if every endpoint fails.
func (c *Client) Complete(ctx context.Context, prompt string) (string, error) {
	if len(c.baseURLs) == 0 {
		return "", fmt.Errorf("completion: no base URL configured")
	}

	c.mu.Lock()
	start := c.lastGood
	c.mu.Unlock()

	var errs []string
	for i := 0; i < len(c.baseURLs); i++ {
		idx := (start + i) % len(c.baseURLs)
		v, err := c.completeOne(ctx, c.baseURLs[idx], c.keyFor(idx), prompt)
		if err == nil {
			c.mu.Lock()
			c.lastGood = idx
			c.mu.Unlock()
			return v, nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", c.baseURLs[idx], err))
	}
	return "", fmt.Errorf("completion: all endpoints failed: %s", strings.Join(errs, "; "))
}

func (c *Client) completeOne(ctx context.Context, baseURL, apiKey, prompt string) (string, error) {
	body, _ := json.Marshal(chatReq{
		Model:    c.model,
		Messages: []chatMessage{{Role: "user", Content: prompt}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("completion request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := readBounded(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read completion response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("completion HTTP %d: %s", resp.StatusCode, errorSnippet(raw))
	}
	var cr chatResp
	if err := json.Unmarshal(raw, &cr); err != nil {
		return "", fmt.Errorf("decode completion: %w", err)
	}
	if cr.Error != nil {
		return "", fmt.Errorf("completion error: %s", cr.Error.Message)
	}
	if len(cr.Choices) == 0 || strings.TrimSpace(cr.Choices[0].Message.Content) == "" {
		return "", fmt.Errorf("completion: empty response")
	}
	return strings.TrimSpace(cr.Choices[0].Message.Content), nil
}
