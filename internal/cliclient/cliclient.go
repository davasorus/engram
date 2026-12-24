// Package cliclient is a thin HTTP client for engram's REST API. It backs
// the `engram` command-line subcommands, so a human can manage, inspect, or
// debug notes from a terminal without hand-writing curl calls or opening
// the web UI. It talks to a running engram server; it holds no business
// logic of its own — every operation maps to one REST call, keeping the
// CLI, REST, and MCP interfaces in lockstep with internal/core.
package cliclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/davasorus/engram/internal/core"
)

// Client talks to one engram server's REST API.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

// New returns a Client for the given server base URL (e.g.
// "http://localhost:8088"). A trailing slash is trimmed.
func New(baseURL string) *Client {
	return &Client{
		BaseURL: strings.TrimSuffix(baseURL, "/"),
		HTTP:    &http.Client{Timeout: 30 * time.Second},
	}
}

// NewChecked is New with validation that baseURL is an absolute http(s) URL.
// It exists so CLI/operator-provided server values fail fast rather than
// surfacing as an opaque transport error on the first request.
func NewChecked(baseURL string) (*Client, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return nil, fmt.Errorf("invalid server URL %q: %w", baseURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("invalid server URL %q: scheme must be http or https", baseURL)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("invalid server URL %q: missing host", baseURL)
	}
	return New(u.String()), nil
}

// WithTimeout returns a copy of the client with a custom HTTP timeout.
// Use it for long-running operations like Reembed that may exceed the
// default 30-second timeout.
func (c *Client) WithTimeout(d time.Duration) *Client {
	return &Client{
		BaseURL: c.BaseURL,
		HTTP:    &http.Client{Timeout: d},
	}
}

// apiError is the shape of an error response from internal/rest.
type apiError struct {
	Error string `json:"error"`
}

const (
	// maxResponseBytes bounds REST response bodies read by the CLI.
	maxResponseBytes = 4 << 20 // 4 MiB
	// maxErrorBytes caps server error text carried into CLI errors.
	maxErrorBytes = 512
)

// do sends a request and decodes a JSON response into out (if non-nil). A
// non-2xx status is turned into a Go error carrying the server's message.
func (c *Client) do(ctx context.Context, method, path string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("request to %s: %w", c.BaseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if len(raw) > maxResponseBytes {
		return fmt.Errorf("response exceeds %d bytes", maxResponseBytes)
	}
	if resp.StatusCode >= 300 {
		var ae apiError
		if json.Unmarshal(raw, &ae) == nil && ae.Error != "" {
			return fmt.Errorf("%s: %s", resp.Status, truncate(ae.Error, maxErrorBytes))
		}
		return fmt.Errorf("%s: %s", resp.Status, truncate(strings.TrimSpace(string(raw)), maxErrorBytes))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// Health calls GET /api/health.
func (c *Client) Health(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.do(ctx, http.MethodGet, "/api/health", nil, &out)
	return out, err
}

// Search calls GET /api/search.
func (c *Client) Search(ctx context.Context, project, query string, limit int, kind string) ([]core.SearchHit, error) {
	return c.SearchFiltered(ctx, SearchOptions{
		Filter: core.NoteFilter{Project: project}, Query: query, Limit: limit, Kind: kind,
	})
}

// List calls GET /api/notes.
func (c *Client) List(ctx context.Context, project string, limit, offset int) ([]core.Note, error) {
	page, err := c.ListFiltered(ctx, ListOptions{
		Filter: core.NoteFilter{Project: project}, Limit: limit, Offset: offset,
	})
	return page.Notes, err
}

// SearchOptions carries the structured search filters supported by REST.
// Zero values are omitted.
type SearchOptions struct {
	Filter core.NoteFilter
	Query  string
	Limit  int
	Kind   string
}

// ListOptions carries list filters and an optional keyset page request.
// Paginate asks for the first cursor page; Cursor continues a prior page.
type ListOptions struct {
	Filter   core.NoteFilter
	Limit    int
	Offset   int
	Cursor   string
	Paginate bool
}

// addFilterParams encodes the shared filter contract into query parameters.
func addFilterParams(q url.Values, f core.NoteFilter) error {
	if f.Project != "" {
		q.Set("project", f.Project)
	}
	if len(f.Tags) > 0 {
		q.Set("tags", strings.Join(f.Tags, ","))
	}
	for _, p := range []struct {
		key string
		t   *time.Time
	}{
		{"created_after", f.CreatedAfter},
		{"created_before", f.CreatedBefore},
		{"updated_after", f.UpdatedAfter},
		{"updated_before", f.UpdatedBefore},
	} {
		if p.t != nil {
			q.Set(p.key, p.t.UTC().Format(time.RFC3339Nano))
		}
	}
	if len(f.Metadata) > 0 {
		raw, err := json.Marshal(f.Metadata)
		if err != nil {
			return fmt.Errorf("metadata filter: %w", err)
		}
		q.Set("metadata", string(raw))
	}
	return nil
}

// SearchFiltered calls GET /api/search with structured filters.
func (c *Client) SearchFiltered(ctx context.Context, opts SearchOptions) ([]core.SearchHit, error) {
	q := url.Values{}
	q.Set("q", opts.Query)
	if err := addFilterParams(q, opts.Filter); err != nil {
		return nil, err
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	if opts.Kind != "" {
		q.Set("kind", opts.Kind)
	}
	var out []core.SearchHit
	err := c.do(ctx, http.MethodGet, "/api/search?"+q.Encode(), nil, &out)
	return out, err
}

// ListFiltered calls GET /api/notes with structured filters. Without
// pagination it decodes the legacy array response; with pagination it
// decodes the {notes,next_cursor} envelope.
func (c *Client) ListFiltered(ctx context.Context, opts ListOptions) (core.NotePage, error) {
	q := url.Values{}
	if err := addFilterParams(q, opts.Filter); err != nil {
		return core.NotePage{}, err
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	if opts.Offset > 0 {
		q.Set("offset", strconv.Itoa(opts.Offset))
	}
	paginate := opts.Paginate || opts.Cursor != ""
	if paginate {
		// Presence of cursor (even empty) selects keyset mode server-side.
		q.Set("cursor", opts.Cursor)
		var page core.NotePage
		err := c.do(ctx, http.MethodGet, "/api/notes?"+q.Encode(), nil, &page)
		return page, err
	}
	var notes []core.Note
	err := c.do(ctx, http.MethodGet, "/api/notes?"+q.Encode(), nil, &notes)
	return core.NotePage{Notes: notes}, err
}

// Get calls GET /api/notes/{id}.
func (c *Client) Get(ctx context.Context, id string) (*core.Note, error) {
	var out core.Note
	err := c.do(ctx, http.MethodGet, "/api/notes/"+url.PathEscape(id), nil, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// writeBody mirrors internal/rest's request shape.
type writeBody struct {
	ID          string         `json:"id,omitempty"`
	Project     string         `json:"project,omitempty"`
	Title       string         `json:"title"`
	Body        string         `json:"body"`
	Frontmatter map[string]any `json:"frontmatter,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
}

// Write calls POST /api/notes.
func (c *Client) Write(ctx context.Context, in core.WriteInput) (*core.Note, error) {
	payload, err := json.Marshal(writeBody{
		ID: in.ID, Project: in.Project, Title: in.Title, Body: in.Body,
		Frontmatter: in.Frontmatter, Tags: in.Tags,
	})
	if err != nil {
		return nil, err
	}
	var out core.Note
	err = c.do(ctx, http.MethodPost, "/api/notes", bytes.NewReader(payload), &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// patchBody mirrors internal/rest's request shape.
type patchBody struct {
	OldStr string `json:"old_str"`
	NewStr string `json:"new_str"`
}

// Patch calls PATCH /api/notes/{id}.
func (c *Client) Patch(ctx context.Context, id, oldStr, newStr string) (*core.Note, error) {
	payload, err := json.Marshal(patchBody{OldStr: oldStr, NewStr: newStr})
	if err != nil {
		return nil, err
	}
	var out core.Note
	err = c.do(ctx, http.MethodPatch, "/api/notes/"+url.PathEscape(id), bytes.NewReader(payload), &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Delete calls DELETE /api/notes/{id}.
func (c *Client) Delete(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/api/notes/"+url.PathEscape(id), nil, nil)
}

// Links calls GET /api/notes/{id}/links (backlinks).
func (c *Client) Links(ctx context.Context, id string) ([]core.Backlink, error) {
	var out []core.Backlink
	err := c.do(ctx, http.MethodGet, "/api/notes/"+url.PathEscape(id)+"/links", nil, &out)
	return out, err
}

// Suggestions calls GET /api/notes/{id}/suggestions.
func (c *Client) Suggestions(ctx context.Context, id string, limit int) ([]core.SearchHit, error) {
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out []core.SearchHit
	err := c.do(ctx, http.MethodGet, "/api/notes/"+url.PathEscape(id)+"/suggestions?"+q.Encode(), nil, &out)
	return out, err
}

// summaryResponse mirrors internal/rest's response shape.
type summaryResponse struct {
	Summary string `json:"summary"`
}

// Summary calls GET /api/notes/{id}/summary.
func (c *Client) Summary(ctx context.Context, id string) (string, error) {
	var out summaryResponse
	err := c.do(ctx, http.MethodGet, "/api/notes/"+url.PathEscape(id)+"/summary", nil, &out)
	return out.Summary, err
}

// reembedResponse mirrors internal/rest's response shape.
type reembedResponse struct {
	Reembedded int `json:"reembedded"`
}

// Reembed calls POST /api/reembed. When full is true, it rebuilds every
// note's vector (?full=1); otherwise it backfills notes that are missing a
// vector or whose vector belongs to an older embedding generation.
func (c *Client) Reembed(ctx context.Context, full bool) (int, error) {
	path := "/api/reembed"
	if full {
		path += "?full=1"
	}
	var out reembedResponse
	err := c.do(ctx, http.MethodPost, path, nil, &out)
	return out.Reembedded, err
}

// Stats calls GET /api/stats.
func (c *Client) Stats(ctx context.Context) (core.Stats, error) {
	var out core.Stats
	err := c.do(ctx, http.MethodGet, "/api/stats", nil, &out)
	return out, err
}
