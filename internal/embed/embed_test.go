package embed

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/davasorus/engram/internal/httpx"
)

// TestEmbed_RequestShape is a regression test for the "/v1" duplication bug
// hit this session: someone set ENGRAM_EMBED_URL to LM Studio's displayed
// base ("http://host:1234/v1") instead of the bare host:port New() expects,
// and the client silently called ".../v1/v1/embeddings" — a real 404 that
// looked like a network problem rather than a URL-format mistake. This
// pins down the exact path New() builds and the request body shape.
// maxResponseBytes and maxErrorBytes mirror the httpx bounds so the package
// tests continue to pin the same wire limits.
const (
	maxResponseBytes = httpx.MaxResponseBytes
	maxErrorBytes    = httpx.MaxErrorBytes
)

func TestEmbed_RequestShape(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", r.Header.Get("Content-Type"))
		}
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2,0.3]}]}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "text-embedding-nomic-embed-text-v1.5")
	if _, err := c.Embed(context.Background(), "hello world"); err != nil {
		t.Fatalf("Embed: %v", err)
	}

	if gotPath != "/v1/embeddings" {
		t.Fatalf("request path = %q, want /v1/embeddings", gotPath)
	}
	if gotBody["model"] != "text-embedding-nomic-embed-text-v1.5" {
		t.Fatalf("request model = %v, want the configured model", gotBody["model"])
	}
	if gotBody["input"] != "hello world" {
		t.Fatalf("request input = %v, want %q", gotBody["input"], "hello world")
	}
}

// TestEmbed_TrimsTrailingSlashFromBaseURL guards against a base URL like
// "http://localhost:1234/" (trailing slash) producing a doubled-up path
// ("//v1/embeddings") — a plausible copy-paste mistake, same family as the
// "/v1" duplication bug.
func TestEmbed_TrimsTrailingSlashFromBaseURL(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1]}]}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/", "m")
	if _, err := c.Embed(context.Background(), "x"); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if gotPath != "/v1/embeddings" {
		t.Fatalf("request path = %q, want /v1/embeddings (no doubled slash)", gotPath)
	}
}

func TestEmbed_ReturnsVector(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2,0.3,0.4]}]}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "m")
	got, err := c.Embed(context.Background(), "x")
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	want := []float32{0.1, 0.2, 0.3, 0.4}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

// TestEmbed_HTTPErrorStatus is the case this session's "unreachable" and
// "invalid_json" errors from LM Studio fell into — a non-200 with a JSON
// error body. The error returned to the caller must include the status
// code and body so it is actionable in a log line (health probe, deployHint
// context), not just "something went wrong".
func TestEmbed_HTTPErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid_json"}}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "m")
	_, err := c.Embed(context.Background(), "x")
	if err == nil {
		t.Fatal("expected an error for HTTP 400, got nil")
	}
	if !strings.Contains(err.Error(), "400") {
		t.Fatalf("error %q does not mention the status code", err.Error())
	}
}

// TestEmbed_APIErrorField covers a 200 response that still carries an
// "error" field in the JSON body (some OpenAI-compatible servers do this
// instead of a non-200 status) — must not be silently treated as success.
func TestEmbed_APIErrorField(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":{"message":"model not loaded"}}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "m")
	_, err := c.Embed(context.Background(), "x")
	if err == nil {
		t.Fatal("expected an error when the response body has an error field")
	}
	if !strings.Contains(err.Error(), "model not loaded") {
		t.Fatalf("error %q does not surface the API's error message", err.Error())
	}
}

func TestEmbed_EmptyDataIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "m")
	if _, err := c.Embed(context.Background(), "x"); err == nil {
		t.Fatal("expected an error for an empty data array")
	}
}

func TestEmbed_MalformedJSONIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`not json at all`))
	}))
	defer srv.Close()

	c := New(srv.URL, "m")
	if _, err := c.Embed(context.Background(), "x"); err == nil {
		t.Fatal("expected an error for a malformed JSON body")
	}
}

// TestEmbed_ContextCancellation ensures a cancelled context actually aborts
// the HTTP call rather than the timeout silently swallowing it — relevant
// since the real client has a 60s timeout; a caller-side cancel (e.g. a
// health probe with its own shorter deadline) must take effect.
func TestEmbed_ContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // hang until the client gives up
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	c := New(srv.URL, "m")
	if _, err := c.Embed(ctx, "x"); err == nil {
		t.Fatal("expected an error from an already-cancelled context")
	}
}

func TestModel_ReturnsConfiguredModel(t *testing.T) {
	c := New("http://example.com", "my-model")
	if got := c.Model(); got != "my-model" {
		t.Fatalf("Model() = %q, want %q", got, "my-model")
	}
}

// TestFallback_SecondEndpointUsedWhenFirstFails covers the primary-provider
// outage case: the first configured endpoint is down, so Embed must fall
// back to the second one and still return a usable vector.
func TestFallback_SecondEndpointUsedWhenFirstFails(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"embedding":[1,2,3]}]}`))
	}))
	defer good.Close()

	c := NewWithFallback([]string{bad.URL, good.URL}, "m")
	got, err := c.Embed(context.Background(), "x")
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	want := []float32{1, 2, 3}
	if len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// TestFallback_StickToLastGoodEndpoint ensures that once a fallback
// endpoint has succeeded, subsequent calls try it first rather than
// re-probing the still-down primary on every request.
func TestFallback_StickToLastGoodEndpoint(t *testing.T) {
	var primaryCalls int
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"embedding":[1]}]}`))
	}))
	defer secondary.Close()

	c := NewWithFallback([]string{primary.URL, secondary.URL}, "m")
	for i := 0; i < 3; i++ {
		if _, err := c.Embed(context.Background(), "x"); err != nil {
			t.Fatalf("Embed call %d: %v", i, err)
		}
	}
	if primaryCalls != 1 {
		t.Fatalf("primary called %d times, want 1 (should stick to secondary after first success)", primaryCalls)
	}
}

// TestFallback_AllEndpointsFailReportsEachError checks that when every
// configured endpoint fails, the returned error is actionable: it must
// name each endpoint that was tried, not just the last one.
func TestFallback_AllEndpointsFailReportsEachError(t *testing.T) {
	one := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer one.Close()
	two := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer two.Close()

	c := NewWithFallback([]string{one.URL, two.URL}, "m")
	_, err := c.Embed(context.Background(), "x")
	if err == nil {
		t.Fatal("expected an error when every endpoint fails")
	}
	if !strings.Contains(err.Error(), "502") || !strings.Contains(err.Error(), "503") {
		t.Fatalf("error %q does not mention both failures", err.Error())
	}
}

// TestFallback_EmptyEntriesAreIgnored guards a config split of
// "http://a:1234,," (trailing/duplicate commas) from producing a broken
// empty-string endpoint that always fails.
func TestFallback_EmptyEntriesAreIgnored(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"embedding":[1]}]}`))
	}))
	defer srv.Close()

	c := NewWithFallback([]string{"", srv.URL, ""}, "m")
	if _, err := c.Embed(context.Background(), "x"); err != nil {
		t.Fatalf("Embed: %v", err)
	}
}

// TestFallback_NoEndpointsConfiguredIsAnError guards against a silent no-op
// when ENGRAM_EMBED_URL is unset entirely.
func TestFallback_NoEndpointsConfiguredIsAnError(t *testing.T) {
	c := NewWithFallback(nil, "m")
	if _, err := c.Embed(context.Background(), "x"); err == nil {
		t.Fatal("expected an error with no base URLs configured")
	}
}

func TestEmbed_APIKeyAndDimensions(t *testing.T) {
	var gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1,0.2,0.3]}]}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "m", WithAPIKey("  secret-key  "), WithDimensions(1024))
	if _, err := c.Embed(context.Background(), "x"); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if gotAuth != "Bearer secret-key" {
		t.Fatalf("Authorization = %q, want %q", gotAuth, "Bearer secret-key")
	}
	if gotBody["dimensions"] != float64(1024) {
		t.Fatalf("dimensions = %v, want 1024", gotBody["dimensions"])
	}
}

func TestEmbed_ResponseBodyBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1]}]}`))
		_, _ = w.Write(make([]byte, maxResponseBytes))
	}))
	defer srv.Close()

	c := New(srv.URL, "m")
	_, err := c.Embed(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected oversized-response error, got %v", err)
	}
}

func TestEmbed_ErrorResponseTruncated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(strings.Repeat("A", maxErrorBytes*4)))
	}))
	defer srv.Close()

	c := New(srv.URL, "m")
	_, err := c.Embed(context.Background(), "x")
	if err == nil {
		t.Fatal("expected error")
	}
	if len(err.Error()) > maxErrorBytes+100 {
		t.Fatalf("error text not truncated: %d bytes", len(err.Error()))
	}
	if strings.Contains(err.Error(), strings.Repeat("A", maxErrorBytes+1)) {
		t.Fatal("full provider error body leaked")
	}
}

func TestEmbed_NoAPIKeyOrDimensionsByDefault(t *testing.T) {
	var gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1]}]}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "m")
	if _, err := c.Embed(context.Background(), "x"); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if gotAuth != "" {
		t.Fatalf("Authorization = %q, want no header", gotAuth)
	}
	if _, ok := gotBody["dimensions"]; ok {
		t.Fatalf("dimensions present in request body: %v", gotBody["dimensions"])
	}
}

func TestFallback_PerEndpointAPIKeys(t *testing.T) {
	var primaryAuth, secondaryAuth string
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondaryAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"data":[{"embedding":[1]}]}`))
	}))
	defer secondary.Close()

	c := NewWithFallback(
		[]string{primary.URL, secondary.URL}, "m",
		WithAPIKey("shared-key"),
		WithAPIKeys([]string{"primary-key", "secondary-key"}),
	)
	if _, err := c.Embed(context.Background(), "x"); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if primaryAuth != "Bearer primary-key" {
		t.Errorf("primary Authorization = %q", primaryAuth)
	}
	if secondaryAuth != "Bearer secondary-key" {
		t.Errorf("secondary Authorization = %q", secondaryAuth)
	}
}

func TestEmbed_EmptyPerEndpointKeyUsesSharedKey(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.1]}]}`))
	}))
	defer srv.Close()

	c := NewWithFallback([]string{srv.URL}, "m", WithAPIKey("shared-key"), WithAPIKeys([]string{""}))
	if _, err := c.Embed(context.Background(), "x"); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if gotAuth != "Bearer shared-key" {
		t.Fatalf("Authorization = %q, want shared fallback", gotAuth)
	}
}
