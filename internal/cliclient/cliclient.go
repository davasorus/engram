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
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/davasorus/engram/internal/core"
)

// Client talks to one engram server's REST API.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	token   string
}

// New returns a Client for the given server base URL (e.g.
// "http://localhost:8088"). A trailing slash is trimmed. When
// ENGRAM_AUTH_TOKEN is set it is sent as a bearer token on every request.
func New(baseURL string) *Client {
	return &Client{
		BaseURL: strings.TrimSuffix(baseURL, "/"),
		HTTP:    &http.Client{Timeout: 30 * time.Second},
		token:   strings.TrimSpace(os.Getenv("ENGRAM_AUTH_TOKEN")),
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
		token:   c.token,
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
func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return req, nil
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, out any) error {
	req, err := c.newRequest(ctx, method, path, body)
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
// Zero values are omitted. Summary asks for a short excerpt instead of the
// full body; ExcerptChars controls that excerpt (0 uses the server default).
type SearchOptions struct {
	Filter       core.NoteFilter
	Query        string
	Limit        int
	Kind         string
	Summary      bool
	ExcerptChars int
}

// ListOptions carries list filters and an optional keyset page request.
// Paginate asks for the first cursor page; Cursor continues a prior page.
type ListOptions struct {
	Filter       core.NoteFilter
	Limit        int
	Offset       int
	Cursor       string
	Paginate     bool
	Summary      bool
	ExcerptChars int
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
	if opts.Summary {
		q.Set("include_body", "false")
	}
	if opts.ExcerptChars > 0 {
		q.Set("excerpt_chars", strconv.Itoa(opts.ExcerptChars))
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
	if opts.Summary {
		q.Set("include_body", "false")
	}
	if opts.ExcerptChars > 0 {
		q.Set("excerpt_chars", strconv.Itoa(opts.ExcerptChars))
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

// History calls GET /api/notes/{id}/history.
func (c *Client) History(ctx context.Context, id string, limit int) ([]core.Revision, error) {
	path := "/api/notes/" + url.PathEscape(id) + "/history"
	if limit > 0 {
		path += "?limit=" + strconv.Itoa(limit)
	}
	var out []core.Revision
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// Revision calls GET /api/notes/{id}/history/{revision}.
func (c *Client) Revision(ctx context.Context, id string, revision int64) (*core.Revision, error) {
	var out core.Revision
	path := "/api/notes/" + url.PathEscape(id) + "/history/" + strconv.FormatInt(revision, 10)
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Restore calls POST /api/notes/{id}/restore. revision < 0 is rejected;
// revision == 0 restores the latest revision.
func (c *Client) Restore(ctx context.Context, id string, revision int64) (*core.Note, error) {
	if revision < 0 {
		return nil, fmt.Errorf("revision must not be negative")
	}
	payload, err := json.Marshal(map[string]int64{"revision": revision})
	if err != nil {
		return nil, err
	}
	var out core.Note
	if err := c.do(ctx, http.MethodPost, "/api/notes/"+url.PathEscape(id)+"/restore", bytes.NewReader(payload), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Tombstones calls GET /api/tombstones.
func (c *Client) Tombstones(ctx context.Context, limit int) ([]core.Tombstone, error) {
	path := "/api/tombstones"
	if limit > 0 {
		path += "?limit=" + strconv.Itoa(limit)
	}
	var out []core.Tombstone
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// ExportOptions selects export content. Empty ID exports all matching notes;
// a non-empty ID exports one note or, when Revision > 0, one historical
// revision. Project/Tags/Limit apply only to full exports.
type ExportOptions struct {
	Format   string
	ID       string
	Revision int64
	Project  string
	Tags     string
	Limit    int
	// IncludeHistory exports revision streams and tombstones in addition
	// to live notes. Empty means the server default ("notes").
	IncludeHistory bool
}

// Export calls GET /api/export and streams JSONL or a markdown bundle to w.
func (c *Client) Export(ctx context.Context, opts ExportOptions, w io.Writer) error {
	q := url.Values{}
	if opts.Format != "" {
		q.Set("format", opts.Format)
	}
	if opts.ID != "" {
		q.Set("id", opts.ID)
	}
	if opts.Revision > 0 {
		q.Set("revision", strconv.FormatInt(opts.Revision, 10))
	}
	if opts.Project != "" {
		q.Set("project", opts.Project)
	}
	if opts.Tags != "" {
		q.Set("tags", opts.Tags)
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	if opts.IncludeHistory {
		q.Set("include", "history")
	}
	path := "/api/export"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	req, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("request to %s: %w", c.BaseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes+1))
		var ae apiError
		if json.Unmarshal(raw, &ae) == nil && ae.Error != "" {
			return fmt.Errorf("%s: %s", resp.Status, truncate(ae.Error, maxErrorBytes))
		}
		return fmt.Errorf("%s: %s", resp.Status, truncate(strings.TrimSpace(string(raw)), maxErrorBytes))
	}
	if maxExportBytes > 0 {
		lw := &limitedWriter{w: w, remaining: maxExportBytes}
		if _, err := io.Copy(lw, resp.Body); err != nil {
			return err
		}
		return nil
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

// maxExportBytes is a test hook for the optional client-side export bound.
// Zero (the production default) means the CLI streams an export of any size.
var maxExportBytes int

type limitedWriter struct {
	w         io.Writer
	remaining int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		if w.remaining > 0 {
			n, err := w.w.Write(p[:w.remaining])
			w.remaining -= n
			if err != nil {
				return n, err
			}
		}
		return 0, fmt.Errorf("export exceeds %d bytes", maxExportBytes)
	}
	n, err := w.w.Write(p)
	w.remaining -= n
	return n, err
}

// Import sends a JSONL export (or a markdown bundle when format is
// "markdown") to POST /api/import.
func (c *Client) Import(ctx context.Context, format, policy string, dryRun bool, body io.Reader) (json.RawMessage, error) {
	q := url.Values{}
	if format != "" {
		q.Set("format", format)
	}
	if policy != "" {
		q.Set("policy", policy)
	}
	if dryRun {
		q.Set("dry_run", "1")
	}
	path := "/api/import"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	req, err := c.newRequest(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	if format == "markdown" {
		req.Header.Set("Content-Type", "application/json")
	} else {
		req.Header.Set("Content-Type", "application/x-ndjson")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request to %s: %w", c.BaseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if len(raw) > maxResponseBytes {
		return nil, fmt.Errorf("response exceeds %d bytes", maxResponseBytes)
	}
	if resp.StatusCode >= 300 {
		// Import failures (notably policy=fail) return a structured result;
		// preserve that body for the CLI while still surfacing an error.
		var ae apiError
		if json.Unmarshal(raw, &ae) == nil && ae.Error != "" {
			return raw, fmt.Errorf("%s: %s", resp.Status, truncate(ae.Error, maxErrorBytes))
		}
		return raw, fmt.Errorf("%s: %s", resp.Status, truncate(strings.TrimSpace(string(raw)), maxErrorBytes))
	}
	return json.RawMessage(raw), nil
}

// PurgeHistory calls POST /api/revisions/purge.
func (c *Client) PurgeHistory(ctx context.Context, before time.Time) (int, error) {
	return c.PurgeHistoryWithOptions(ctx, before, false)
}

// PurgeHistoryWithOptions is PurgeHistory with a dry-run mode. The response
// always reports the number of revisions that were (or would be) removed.
func (c *Client) PurgeHistoryWithOptions(ctx context.Context, before time.Time, dryRun bool) (int, error) {
	payload := map[string]string{"before": before.UTC().Format(time.RFC3339)}
	if dryRun {
		raw, err := json.Marshal(struct {
			Before string `json:"before"`
			DryRun bool   `json:"dry_run"`
		}{Before: payload["before"], DryRun: true})
		if err != nil {
			return 0, err
		}
		var out struct {
			Purged int `json:"purged"`
		}
		if err := c.do(ctx, http.MethodPost, "/api/revisions/purge", bytes.NewReader(raw), &out); err != nil {
			return 0, err
		}
		return out.Purged, nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	var out struct {
		Purged int `json:"purged"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/revisions/purge", bytes.NewReader(raw), &out); err != nil {
		return 0, err
	}
	return out.Purged, nil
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
