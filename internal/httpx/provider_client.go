package httpx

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
)

const (
	// MaxResponseBytes bounds successful provider responses; an unbounded
	// ReadAll on a compromised/misconfigured endpoint can OOM the service.
	MaxResponseBytes = 4 << 20 // 4 MiB
	// MaxErrorBytes caps provider error text carried into logs/API errors.
	MaxErrorBytes = 512
	// PrimaryRetryInterval is how long a fallback endpoint stays preferred
	// before the primary is tried again.
	PrimaryRetryInterval = 5 * time.Minute
)

// ReadBounded reads at most MaxResponseBytes from a provider response.
func ReadBounded(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, MaxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxResponseBytes {
		return nil, fmt.Errorf("provider response exceeds %d bytes", MaxResponseBytes)
	}
	return raw, nil
}

// ErrorSnippet bounds untrusted provider error text before it reaches logs
// or API error responses.
func ErrorSnippet(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > MaxErrorBytes {
		s = s[:MaxErrorBytes] + "…"
	}
	return s
}

// Provider is the shared endpoint-selection machinery for outbound
// OpenAI-compatible clients. It normalizes URLs, aligns per-endpoint API
// keys, bounds redirects, and remembers the last healthy endpoint. A
// recovered primary is retried after PrimaryRetryInterval rather than
// being abandoned for the life of the process.
type Provider struct {
	baseURLs []string
	apiKey   string
	apiKeys  []string
	http     *http.Client

	mu                 sync.Mutex
	lastGood           int
	lastPrimaryAttempt time.Time
	now                func() time.Time
	primaryRetry       time.Duration
}

// ProviderOption configures a Provider.
type ProviderOption func(*Provider)

// WithPrimaryRetryInterval overrides the default five-minute primary retry
// interval. It is primarily useful in tests.
func WithPrimaryRetryInterval(d time.Duration) ProviderOption {
	return func(p *Provider) {
		if d > 0 {
			p.primaryRetry = d
		}
	}
}

// NewProvider builds a provider from an ordered endpoint list. Empty URLs
// are ignored; positional keys stay aligned to non-empty URLs.
func NewProvider(baseURLs []string, timeout time.Duration, apiKey string, apiKeys []string, opts ...ProviderOption) *Provider {
	rawURLs := append([]string(nil), baseURLs...)
	cleaned := make([]string, 0, len(rawURLs))
	for _, u := range rawURLs {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		cleaned = append(cleaned, NormalizeBaseURL(u))
	}
	p := &Provider{
		baseURLs:     cleaned,
		apiKey:       strings.TrimSpace(apiKey),
		apiKeys:      AlignKeys(cleaned, rawURLs, apiKeys),
		http:         NewProviderClient(timeout),
		now:          time.Now,
		primaryRetry: PrimaryRetryInterval,
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// AlignKeys maps raw positional keys to the cleaned endpoint list. Empty URL
// entries are skipped and do not consume a key.
func AlignKeys(cleaned, rawURLs, keys []string) []string {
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

// Len reports the number of configured endpoints.
func (p *Provider) Len() int {
	if p == nil {
		return 0
	}
	return len(p.baseURLs)
}

func (p *Provider) keyFor(idx int) string {
	if idx >= 0 && idx < len(p.apiKeys) && p.apiKeys[idx] != "" {
		return p.apiKeys[idx]
	}
	return p.apiKey
}

// order returns the endpoint attempt order. A healthy primary is preferred.
// When running on a fallback, the primary is retried once it has been at
// least primaryRetry since the last attempt.
func (p *Provider) order() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	order := make([]int, 0, len(p.baseURLs))
	if p.lastGood == 0 {
		for i := range p.baseURLs {
			order = append(order, i)
		}
		return order
	}
	if p.lastPrimaryAttempt.IsZero() || p.now().Sub(p.lastPrimaryAttempt) >= p.primaryRetry {
		// Primary retry due: try it first, then the sticky fallback, then
		// any remaining endpoints.
		order = append(order, 0, p.lastGood)
		for i := 1; i < len(p.baseURLs); i++ {
			if i != p.lastGood {
				order = append(order, i)
			}
		}
		return order
	}
	// Stick to the last healthy fallback without re-probing the primary.
	order = append(order, p.lastGood)
	for i := 1; i < len(p.baseURLs); i++ {
		if i != p.lastGood {
			order = append(order, i)
		}
	}
	return order
}

func (p *Provider) markPrimaryAttempt(idx int) {
	if idx == 0 {
		p.mu.Lock()
		p.lastPrimaryAttempt = p.now()
		p.mu.Unlock()
	}
}

func (p *Provider) markSuccess(idx int) {
	p.mu.Lock()
	p.lastGood = idx
	p.mu.Unlock()
}

// Do calls path on each configured endpoint until one succeeds. body is
// JSON-marshaled; decode validates a successful HTTP response and may turn
// provider-level error payloads into an error. label is the operation name
// used in request/read error text.
func (p *Provider) Do(ctx context.Context, path, label string, body any, decode func(raw []byte) error) error {
	if p.Len() == 0 {
		return fmt.Errorf("%s: no base URL configured", label)
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode %s request: %w", label, err)
	}
	order := p.order()
	errs := make([]string, 0, len(order))
	for _, idx := range order {
		p.markPrimaryAttempt(idx)
		err := p.doOne(ctx, idx, path, label, encoded, decode)
		if err == nil {
			p.markSuccess(idx)
			return nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", p.baseURLs[idx], err))
	}
	return fmt.Errorf("%s: all endpoints failed: %s", label, strings.Join(errs, "; "))
}

func (p *Provider) doOne(ctx context.Context, idx int, path, label string, body []byte, decode func(raw []byte) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURLs[idx]+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := p.keyFor(idx); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s request: %w", label, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := ReadBounded(resp.Body)
	if err != nil {
		return fmt.Errorf("read %s response: %w", label, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s HTTP %d: %s", label, resp.StatusCode, ErrorSnippet(raw))
	}
	return decode(raw)
}

// SetClockForTest replaces the provider's clock. Tests must restore it or
// use a fresh provider.
func (p *Provider) SetClockForTest(now func() time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.now = now
}

// SetPrimaryRetryIntervalForTest overrides the primary retry interval.
func (p *Provider) SetPrimaryRetryIntervalForTest(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.primaryRetry = d
}
