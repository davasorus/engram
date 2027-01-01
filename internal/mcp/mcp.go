// Package mcp exposes the engram engine as MCP tools. It's a thin adapter:
// every handler just calls the shared engine, so MCP and REST behave
// identically. The server is served over streamable HTTP (and can also run
// over stdio).
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/davasorus/engram/internal/core"
)

// Adapter wires a core.Engine to an MCP server.
type Adapter struct {
	eng    *core.Engine
	server *mcp.Server
	allow  map[string]bool // nil/empty => expose all tools
}

// New builds the adapter. allow is an optional allowlist of tool names
// (e.g. from ENGRAM_MCP_TOOLS). When empty, all tools are
// exposed. Entries are matched case-insensitively and trimmed, so a
// human-edited "mem_search, MEM_READ " behaves as expected. Unknown entries
// are ignored (they simply match no tool). The server version defaults to
// "dev"; use NewWithVersion to report a release version.
func New(eng *core.Engine, allow []string) *Adapter {
	return NewWithVersion(eng, allow, "dev")
}

// NewWithVersion is New with an explicit version reported to MCP clients.
// The running server stamps its build version here so an agent can tell
// which engram it is talking to (OPS-7).
func NewWithVersion(eng *core.Engine, allow []string, version string) *Adapter {
	if strings.TrimSpace(version) == "" {
		version = "dev"
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "engram", Version: version}, nil)
	a := &Adapter{eng: eng, server: s, allow: normalizeAllow(allow)}
	a.registerTools()
	return a
}

func normalizeAllow(allow []string) map[string]bool {
	m := map[string]bool{}
	for _, name := range allow {
		n := strings.ToLower(strings.TrimSpace(name))
		if n != "" {
			m[n] = true
		}
	}
	return m
}

// enabled reports whether a tool should be registered given the allowlist.
func (a *Adapter) enabled(name string) bool {
	if len(a.allow) == 0 {
		return true
	}
	return a.allow[strings.ToLower(name)]
}

// Server exposes the underlying MCP server (for stdio runs).
func (a *Adapter) Server() *mcp.Server { return a.server }

// HTTPHandler returns a streamable-HTTP handler serving this MCP server.
//
// Idle sessions expire so abandoned clients cannot accumulate forever. The
// handler's built-in localhost protection stays on, and the handler is wrapped
// with cross-origin protection so this adapter is safe even when mounted
// outside the root CSRF wrapper. Non-browser MCP clients send neither
// Sec-Fetch-Site nor Origin and are unaffected.
func (a *Adapter) HTTPHandler() http.Handler {
	h := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return a.server },
		&mcp.StreamableHTTPOptions{
			SessionTimeout: 30 * time.Minute,
		},
	)
	return http.NewCrossOriginProtection().Handler(h)
}

// --- tool input types (the SDK derives JSON schemas from these) ------------

func filterFromParts(project string, tags []string, createdAfter, createdBefore, updatedAfter, updatedBefore string, metadata map[string]any) (core.NoteFilter, error) {
	f := core.NoteFilter{Project: project, Tags: tags, Metadata: metadata}
	for _, p := range []struct {
		raw string
		dst **time.Time
	}{
		{createdAfter, &f.CreatedAfter},
		{createdBefore, &f.CreatedBefore},
		{updatedAfter, &f.UpdatedAfter},
		{updatedBefore, &f.UpdatedBefore},
	} {
		t, err := core.ParseFilterTime(p.raw)
		if err != nil {
			return core.NoteFilter{}, err
		}
		*p.dst = t
	}
	return f, nil
}

type searchIn struct {
	Query         string         `json:"query" jsonschema:"the natural-language search query"`
	Project       string         `json:"project,omitempty" jsonschema:"restrict to this project scope (optional; omit to search all)"`
	Limit         int            `json:"limit,omitempty" jsonschema:"max results (default 10)"`
	Kind          string         `json:"kind,omitempty" jsonschema:"'semantic' (default), 'keyword', or 'hybrid' (combines both)"`
	ExcerptChars  int            `json:"excerpt_chars,omitempty" jsonschema:"maximum characters of the returned excerpt (or body when include_body=true); default 200, 0 uses the default"`
	IncludeBody   *bool          `json:"include_body,omitempty" jsonschema:"include full note bodies (default false); when false, results carry a short excerpt instead"`
	IncludeLinks  *bool          `json:"include_links,omitempty" jsonschema:"include outgoing wikilinks in results (default true)"`
	MaxChars      int            `json:"max_chars,omitempty" jsonschema:"total character budget for all returned note bodies; 0 means no budget"`
	Tags          []string       `json:"tags,omitempty" jsonschema:"require all of these tags (optional)"`
	CreatedAfter  string         `json:"created_after,omitempty" jsonschema:"RFC3339 lower bound on creation time (optional)"`
	CreatedBefore string         `json:"created_before,omitempty" jsonschema:"RFC3339 upper bound on creation time (optional)"`
	UpdatedAfter  string         `json:"updated_after,omitempty" jsonschema:"RFC3339 lower bound on update time (optional)"`
	UpdatedBefore string         `json:"updated_before,omitempty" jsonschema:"RFC3339 upper bound on update time (optional)"`
	Metadata      map[string]any `json:"metadata,omitempty" jsonschema:"JSONB metadata containment filter (optional)"`
}
type readIn struct {
	ID string `json:"id" jsonschema:"the note id"`
}
type writeIn struct {
	ID          string         `json:"id,omitempty" jsonschema:"note id; derived from title if omitted"`
	Project     string         `json:"project,omitempty" jsonschema:"project scope this memory belongs to; prefixes the derived id"`
	Title       string         `json:"title" jsonschema:"note title (required)"`
	Body        string         `json:"body" jsonschema:"markdown body; leading YAML frontmatter becomes stored metadata"`
	Frontmatter map[string]any `json:"frontmatter,omitempty" jsonschema:"optional structured metadata; body YAML takes precedence on conflicting keys; omitted on update preserves existing metadata"`
	Tags        []string       `json:"tags,omitempty" jsonschema:"optional tags; frontmatter tags take precedence when present; omitted on update preserves existing tags"`
	IfHash      string         `json:"if_hash,omitempty" jsonschema:"optional content_hash from mem_read; the write fails with conflict if the note changed since that read"`
}

// preserveMetadata reports whether this write omitted tags and frontmatter
// entirely, which means "keep the stored values" for existing notes.
func (in writeIn) preserveMetadata() (tags, frontmatter bool) {
	return in.Tags == nil, in.Frontmatter == nil
}

type patchIn struct {
	ID     string `json:"id" jsonschema:"note id"`
	OldStr string `json:"old_str" jsonschema:"exact text to replace (must be unique)"`
	NewStr string `json:"new_str" jsonschema:"replacement text"`
}
type linksIn struct {
	ID string `json:"id" jsonschema:"note id or title to find backlinks for"`
}
type suggestIn struct {
	ID    string `json:"id" jsonschema:"note id to find cross-link suggestions for"`
	Limit int    `json:"limit,omitempty" jsonschema:"max suggestions (default 10)"`
}
type summarizeIn struct {
	ID string `json:"id" jsonschema:"note id to summarize"`
}
type listIn struct {
	Project       string         `json:"project,omitempty" jsonschema:"restrict to this project scope (optional)"`
	Limit         int            `json:"limit,omitempty"`
	Offset        int            `json:"offset,omitempty"`
	ExcerptChars  int            `json:"excerpt_chars,omitempty" jsonschema:"maximum characters of each excerpt (default 200 when omitted)"`
	IncludeBody   *bool          `json:"include_body,omitempty" jsonschema:"include full note bodies (default false); when false, each note carries a short excerpt instead"`
	Tags          []string       `json:"tags,omitempty" jsonschema:"require all of these tags (optional)"`
	CreatedAfter  string         `json:"created_after,omitempty" jsonschema:"RFC3339 lower bound on creation time (optional)"`
	CreatedBefore string         `json:"created_before,omitempty" jsonschema:"RFC3339 upper bound on creation time (optional)"`
	UpdatedAfter  string         `json:"updated_after,omitempty" jsonschema:"RFC3339 lower bound on update time (optional)"`
	UpdatedBefore string         `json:"updated_before,omitempty" jsonschema:"RFC3339 upper bound on update time (optional)"`
	Metadata      map[string]any `json:"metadata,omitempty" jsonschema:"JSONB metadata containment filter (optional)"`
	Cursor        string         `json:"cursor,omitempty" jsonschema:"opaque keyset cursor; continue a prior page"`
	Paginate      bool           `json:"paginate,omitempty" jsonschema:"set true to receive a {notes,next_cursor} envelope; use cursor to continue"`
}
type deleteIn struct {
	ID string `json:"id" jsonschema:"note id to delete"`
}

type historyIn struct {
	ID       string `json:"id" jsonschema:"note id whose revision history to list"`
	Limit    int    `json:"limit,omitempty" jsonschema:"max revisions (default 50)"`
	Revision int64  `json:"revision,omitempty" jsonschema:"when set, return only this revision's full content"`
}
type restoreIn struct {
	ID       string `json:"id" jsonschema:"note id to restore"`
	Revision int64  `json:"revision,omitempty" jsonschema:"revision to restore; 0 restores the latest"`
}
type tombstonesIn struct {
	Limit int `json:"limit,omitempty" jsonschema:"max tombstones (default 50)"`
}

type statsIn struct{}

var (
	readOnlyAnnotations = &mcp.ToolAnnotations{
		ReadOnlyHint:  true,
		OpenWorldHint: boolPtr(false),
	}
	// writeAnnotations marks mutations. DestructiveHint is true even for
	// additive writes because an upsert can replace existing content.
	writeAnnotations = &mcp.ToolAnnotations{
		DestructiveHint: boolPtr(true),
		OpenWorldHint:   boolPtr(false),
	}
	destructiveAnnotations = &mcp.ToolAnnotations{
		DestructiveHint: boolPtr(true),
		OpenWorldHint:   boolPtr(false),
	}
)

func boolPtr(v bool) *bool { return &v }

// searchResult mirrors core.SearchHit's JSON shape while allowing mem_search's
// context controls to omit or truncate note bodies. Body is a pointer so an
// intentionally empty body remains visible when include_body is true, while
// include_body=false omits the field entirely.
type searchResult struct {
	Note  searchResultNote `json:"note"`
	Score float64          `json:"score"`
	Kind  string           `json:"kind"`
}

type searchResultNote struct {
	ID          string         `json:"id"`
	Project     string         `json:"project,omitempty"`
	Title       string         `json:"title"`
	Body        *string        `json:"body,omitempty"`
	Excerpt     string         `json:"excerpt,omitempty"`
	Frontmatter map[string]any `json:"frontmatter,omitempty"`
	Links       []string       `json:"links,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	ContentHash string         `json:"content_hash,omitempty"`
	Created     time.Time      `json:"created"`
	Updated     time.Time      `json:"updated"`
	Warnings    []string       `json:"warnings,omitempty"`
}

// listResult shapes mem_list output. Summaries are the default; when
// include_body=true, Body replaces Excerpt.
type listResult struct {
	ID          string         `json:"id"`
	Project     string         `json:"project,omitempty"`
	Title       string         `json:"title"`
	Body        *string        `json:"body,omitempty"`
	Excerpt     string         `json:"excerpt,omitempty"`
	Frontmatter map[string]any `json:"frontmatter,omitempty"`
	Links       []string       `json:"links,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	ContentHash string         `json:"content_hash,omitempty"`
	Created     time.Time      `json:"created"`
	Updated     time.Time      `json:"updated"`
}

type listPageResult struct {
	Notes      []listResult `json:"notes"`
	NextCursor string       `json:"next_cursor,omitempty"`
}

func shapeListResults(notes []core.Note, excerptChars int, includeBody bool) []listResult {
	out := make([]listResult, 0, len(notes))
	for _, n := range notes {
		item := listResult{
			ID: n.ID, Project: n.Project, Title: n.Title,
			Frontmatter: n.Frontmatter, Links: n.Links, Tags: n.Tags,
			ContentHash: n.ContentHash, Created: n.Created, Updated: n.Updated,
		}
		if includeBody {
			body := n.Body
			if excerptChars > 0 {
				body = truncateContext(body, excerptChars)
			}
			item.Body = &body
		} else {
			limit := excerptChars
			if limit <= 0 {
				limit = defaultExcerptChars
			}
			item.Excerpt = truncateContext(n.Body, limit)
		}
		out = append(out, item)
	}
	return out
}

// defaultExcerptChars bounds list/search result size when the caller does
// not opt into full bodies.
const defaultExcerptChars = 200

func shapeSearchResults(hits []core.SearchHit, in searchIn) []searchResult {
	includeBody := in.IncludeBody != nil && *in.IncludeBody
	includeLinks := in.IncludeLinks == nil || *in.IncludeLinks
	excerptChars := clampContextChars(in.ExcerptChars)
	maxChars := clampContextChars(in.MaxChars)
	remaining := maxChars

	out := make([]searchResult, 0, len(hits))
	for _, h := range hits {
		n := h.Note
		result := searchResult{
			Note: searchResultNote{
				ID: n.ID, Project: n.Project, Title: n.Title,
				Frontmatter: n.Frontmatter, Tags: n.Tags,
				ContentHash: n.ContentHash, Created: n.Created,
				Updated: n.Updated, Warnings: n.Warnings,
			},
			Score: h.Score,
			Kind:  h.Kind,
		}
		if includeBody {
			body := n.Body
			if excerptChars > 0 {
				body = truncateContext(body, excerptChars)
			}
			if maxChars > 0 {
				body = truncateContext(body, remaining)
				remaining -= len([]rune(body))
				if remaining < 0 {
					remaining = 0
				}
			}
			result.Note.Body = &body
		} else {
			limit := excerptChars
			if limit <= 0 {
				limit = defaultExcerptChars
			}
			source := n.Body
			if n.Excerpt != "" {
				source = n.Excerpt
			}
			result.Note.Excerpt = truncateContext(source, limit)
		}
		if includeLinks {
			result.Note.Links = n.Links
		}
		out = append(out, result)
	}
	return out
}

// clampContextChars normalizes caller-provided context limits. Zero means
// unlimited; values above the maximum note body size are capped.
func clampContextChars(n int) int {
	if n <= 0 {
		return 0
	}
	if n > core.MaxBodyLen {
		return core.MaxBodyLen
	}
	return n
}

// truncateContext shortens s to at most max runes, including the ellipsis
// that marks truncation. max <= 0 returns an empty string.
func truncateContext(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return string(r[:max-1]) + "…"
}

func (a *Adapter) registerTools() {
	if a.enabled("mem_search") {
		mcp.AddTool(a.server, &mcp.Tool{
			Name:        "mem_search",
			Description: "Search the agent's memory by meaning (semantic), by keyword, or with hybrid rank fusion of both. Returns ranked notes with scores. By default each result includes a short excerpt, not the full body; set include_body=true for full content, or use mem_read. Use excerpt_chars, include_links, and max_chars to control context size.",
			Annotations: readOnlyAnnotations,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, any, error) {
			filter, err := filterFromParts(in.Project, in.Tags, in.CreatedAfter, in.CreatedBefore, in.UpdatedAfter, in.UpdatedBefore, in.Metadata)
			if err != nil {
				return errResult(err), nil, nil
			}
			hits, err := a.eng.SearchFiltered(ctx, filter, in.Query, in.Limit, in.Kind)
			if err != nil {
				return errResult(err), nil, nil
			}
			return jsonResult(shapeSearchResults(hits, in)), nil, nil
		})
	}

	if a.enabled("mem_read") {
		mcp.AddTool(a.server, &mcp.Tool{
			Name:        "mem_read",
			Description: "Read a note from memory by id, including its markdown body and outgoing links.",
			Annotations: readOnlyAnnotations,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in readIn) (*mcp.CallToolResult, any, error) {
			n, err := a.eng.Read(ctx, in.ID)
			if err != nil {
				return errResult(err), nil, nil
			}
			if n == nil {
				return errResult(fmt.Errorf("%w: note %q", core.ErrNotFound, in.ID)), nil, nil
			}
			return jsonResult(n), nil, nil
		})
	}

	if a.enabled("mem_write") {
		mcp.AddTool(a.server, &mcp.Tool{
			Name:        "mem_write",
			Description: "Create or update a memory note. The body is markdown; [[wikilinks]] are parsed into links, and the note is embedded for semantic search. Omitted tags and frontmatter are preserved on update; pass an empty value to clear them.",
			Annotations: writeAnnotations,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in writeIn) (*mcp.CallToolResult, any, error) {
			preserveTags, preserveFrontmatter := in.preserveMetadata()
			n, err := a.eng.Write(ctx, core.WriteInput{
				ID: in.ID, Project: in.Project, Title: in.Title, Body: in.Body,
				Frontmatter: in.Frontmatter, Tags: in.Tags,
				Expect:              conditionalWrite(in.IfHash),
				PreserveTags:        preserveTags,
				PreserveFrontmatter: preserveFrontmatter,
			})
			if err != nil {
				return errResult(err), nil, nil
			}
			return jsonResult(n), nil, nil
		})
	}

	if a.enabled("mem_patch") {
		mcp.AddTool(a.server, &mcp.Tool{
			Name:        "mem_patch",
			Description: "Edit an existing note by replacing an exact, unique substring. Re-embeds and re-links automatically.",
			Annotations: writeAnnotations,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in patchIn) (*mcp.CallToolResult, any, error) {
			n, err := a.eng.Patch(ctx, in.ID, in.OldStr, in.NewStr)
			if err != nil {
				return errResult(err), nil, nil
			}
			return jsonResult(n), nil, nil
		})
	}

	if a.enabled("mem_links") {
		mcp.AddTool(a.server, &mcp.Tool{
			Name:        "mem_links",
			Description: "List notes that link to the given note (backlinks), by note id or title.",
			Annotations: readOnlyAnnotations,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in linksIn) (*mcp.CallToolResult, any, error) {
			bl, err := a.eng.Backlinks(ctx, in.ID, "")
			if err != nil {
				return errResult(err), nil, nil
			}
			return jsonResult(bl), nil, nil
		})
	}

	if a.enabled("mem_suggest_links") {
		mcp.AddTool(a.server, &mcp.Tool{
			Name:        "mem_suggest_links",
			Description: "Suggest notes in memory that are semantically related to a given note but not yet linked from it. Use this after writing a note to find candidates for [[wikilinks]].",
			Annotations: readOnlyAnnotations,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in suggestIn) (*mcp.CallToolResult, any, error) {
			hits, err := a.eng.SuggestLinks(ctx, in.ID, in.Limit)
			if err != nil {
				return errResult(err), nil, nil
			}
			return jsonResult(hits), nil, nil
		})
	}

	if a.enabled("mem_summarize") {
		mcp.AddTool(a.server, &mcp.Tool{
			Name:        "mem_summarize",
			Description: "Summarize a note's body in 2-3 sentences using a completion model. Only available when the deployment has a completion endpoint configured; returns an error otherwise.",
			Annotations: readOnlyAnnotations,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in summarizeIn) (*mcp.CallToolResult, any, error) {
			s, err := a.eng.Summarize(ctx, in.ID)
			if err != nil {
				return errResult(err), nil, nil
			}
			return jsonResult(map[string]string{"summary": s}), nil, nil
		})
	}

	if a.enabled("mem_list") {
		mcp.AddTool(a.server, &mcp.Tool{
			Name:        "mem_list",
			Description: "List notes, most-recently-updated first. By default returns id, title, tags, project, dates, and a short excerpt without full bodies; set include_body=true for full content. Supports project, tags, time, and metadata filters; set paginate=true for an initial {notes,next_cursor} page and pass cursor to continue.",
			Annotations: readOnlyAnnotations,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in listIn) (*mcp.CallToolResult, any, error) {
			filter, err := filterFromParts(in.Project, in.Tags, in.CreatedAfter, in.CreatedBefore, in.UpdatedAfter, in.UpdatedBefore, in.Metadata)
			if err != nil {
				return errResult(err), nil, nil
			}
			if in.Cursor != "" || in.Paginate {
				cursor, err := core.DecodeCursor(in.Cursor)
				if err != nil {
					return errResult(err), nil, nil
				}
				page, err := a.eng.ListPage(ctx, core.ListQuery{Filter: filter, Limit: in.Limit, After: cursor})
				if err != nil {
					return errResult(err), nil, nil
				}
				includeBody := in.IncludeBody != nil && *in.IncludeBody
				shaped := listPageResult{
					Notes:      shapeListResults(page.Notes, clampContextChars(in.ExcerptChars), includeBody),
					NextCursor: page.NextCursor,
				}
				return jsonResult(shaped), nil, nil
			}
			ns, err := a.eng.ListFiltered(ctx, core.ListQuery{
				Filter: filter, Limit: in.Limit, Offset: in.Offset,
			})
			if err != nil {
				return errResult(err), nil, nil
			}
			includeBody := in.IncludeBody != nil && *in.IncludeBody
			return jsonResult(shapeListResults(ns, clampContextChars(in.ExcerptChars), includeBody)), nil, nil
		})
	}

	if a.enabled("mem_delete") {
		mcp.AddTool(a.server, &mcp.Tool{
			Name:        "mem_delete",
			Description: "Delete a note by id. The note's final content stays in revision history and is recoverable with mem_restore.",
			Annotations: destructiveAnnotations,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in deleteIn) (*mcp.CallToolResult, any, error) {
			if err := a.eng.Delete(ctx, in.ID); err != nil {
				return errResult(err), nil, nil
			}
			return jsonResult(map[string]string{"deleted": in.ID}), nil, nil
		})
	}

	if a.enabled("mem_stats") {
		mcp.AddTool(a.server, &mcp.Tool{
			Name:        "mem_stats",
			Description: "Report summary statistics about the memory store: total notes, notes per project, total links, notes missing a vector, and notes updated in the last 7 days.",
			Annotations: readOnlyAnnotations,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, _ statsIn) (*mcp.CallToolResult, any, error) {
			st, err := a.eng.Stats(ctx)
			if err != nil {
				return errResult(err), nil, nil
			}
			return jsonResult(st), nil, nil
		})
	}

	if a.enabled("mem_history") {
		mcp.AddTool(a.server, &mcp.Tool{
			Name:        "mem_history",
			Description: "List a note's immutable content revisions, newest first. Set revision to retrieve one full historical snapshot. Deleted notes retain their history.",
			Annotations: readOnlyAnnotations,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in historyIn) (*mcp.CallToolResult, any, error) {
			if in.Revision > 0 {
				rev, err := a.eng.Revision(ctx, in.ID, in.Revision)
				if err != nil {
					return errResult(err), nil, nil
				}
				if rev == nil {
					return errResult(fmt.Errorf("%w: revision %d", core.ErrNotFound, in.Revision)), nil, nil
				}
				return jsonResult(rev), nil, nil
			}
			revs, err := a.eng.History(ctx, in.ID, in.Limit)
			if err != nil {
				return errResult(err), nil, nil
			}
			return jsonResult(revs), nil, nil
		})
	}

	if a.enabled("mem_restore") {
		mcp.AddTool(a.server, &mcp.Tool{
			Name:        "mem_restore",
			Description: "Restore a note's content from a prior revision (or its latest revision when revision is omitted). Restoration creates a new revision and re-embeds the note.",
			Annotations: destructiveAnnotations,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in restoreIn) (*mcp.CallToolResult, any, error) {
			n, err := a.eng.Restore(ctx, in.ID, in.Revision)
			if err != nil {
				return errResult(err), nil, nil
			}
			return jsonResult(n), nil, nil
		})
	}

	if a.enabled("mem_tombstones") {
		mcp.AddTool(a.server, &mcp.Tool{
			Name:        "mem_tombstones",
			Description: "List deleted notes and the final revision that holds their recoverable content, most recently deleted first.",
			Annotations: readOnlyAnnotations,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in tombstonesIn) (*mcp.CallToolResult, any, error) {
			stones, err := a.eng.Tombstones(ctx, in.Limit)
			if err != nil {
				return errResult(err), nil, nil
			}
			return jsonResult(stones), nil, nil
		})
	}
}

// --- result helpers ---------------------------------------------------------

func jsonResult(v any) *mcp.CallToolResult {
	b, err := json.Marshal(v)
	if err != nil {
		return errResult(err)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}
}

func conditionalWrite(ifHash string) *core.NoteVersion {
	if strings.TrimSpace(ifHash) == "" {
		return nil
	}
	return &core.NoteVersion{ContentHash: strings.TrimSpace(ifHash)}
}

// errResult maps engine failures to stable, caller-safe MCP error text.
// Store/embedding errors are logged server-side only: returning raw
// driver/connection text would disclose internals and encourage agents to
// retry permanent failures. The code prefix lets clients distinguish input
// errors from transient backend failures.
func errResult(err error) *mcp.CallToolResult {
	code := "internal"
	msg := "internal error"
	switch {
	case core.IsInvalidInput(err):
		code = "invalid_input"
		msg = err.Error()
	case core.IsNotFound(err):
		code = "not_found"
		msg = err.Error()
	case core.IsConflict(err):
		code = "conflict"
		msg = err.Error()
	case core.IsEmbeddingModelConflict(err):
		code = "conflict"
		msg = err.Error()
	case core.IsNotConfigured(err):
		code = "not_configured"
		msg = err.Error()
	default:
		log.Printf("mcp tool error: %v", err)
	}
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: "ERROR [" + code + "]: " + msg}},
	}
}
