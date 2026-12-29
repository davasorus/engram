// Package complete implements an optional text-completion client against an
// OpenAI-compatible /v1/chat/completions endpoint. It is deliberately
// separate from internal/embed: a deployment can run engram with embeddings
// only (the default) and no completion endpoint at all, since summarization
// is an optional capability, not a required one.
package complete

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/davasorus/engram/internal/httpx"
)

// Client calls one or more OpenAI-compatible /v1/chat/completions endpoints.
// Like internal/embed.Client, it tries endpoints in order, starting with the
// most recently successful one, and falls back to the next on failure, so a
// secondary completion provider can stand in when the primary is
// unreachable.
type Client struct {
	provider *httpx.Provider
	model    string
	apiKey   string
	apiKeys  []string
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
	c := &Client{model: model}
	for _, opt := range opts {
		opt(c)
	}
	c.provider = httpx.NewProvider(baseURLs, 120*time.Second, c.apiKey, c.apiKeys)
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

func (c *Client) Model() string { return c.model }

// Configured reports whether at least one endpoint is set up. Callers use
// this to decide whether to offer completion-backed features at all.
func (c *Client) Configured() bool { return c != nil && c.provider.Len() > 0 }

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
	var answer string
	err := c.provider.Do(ctx, "/v1/chat/completions", "completion",
		chatReq{Model: c.model, Messages: []chatMessage{{Role: "user", Content: prompt}}},
		func(raw []byte) error {
			var resp chatResp
			if err := json.Unmarshal(raw, &resp); err != nil {
				return fmt.Errorf("decode completion: %w", err)
			}
			if resp.Error != nil {
				return fmt.Errorf("completion error: %s", resp.Error.Message)
			}
			if len(resp.Choices) == 0 || strings.TrimSpace(resp.Choices[0].Message.Content) == "" {
				return fmt.Errorf("completion: empty response")
			}
			answer = strings.TrimSpace(resp.Choices[0].Message.Content)
			return nil
		})
	if err != nil {
		return "", err
	}
	return answer, nil
}
