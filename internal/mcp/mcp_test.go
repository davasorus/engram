package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/davasorus/engram/internal/core"
	emcp "github.com/davasorus/engram/internal/mcp"
)

// --- minimal fakes, just enough to construct a core.Engine -----------------

type fakeStore struct {
	notes map[string]core.Note

	// embedState gives tests realistic embedding-generation tracking without
	// requiring a database. The recording fields let tests assert the exact
	// filter/query the adapter forwarded.
	embedState    core.EmbeddingState
	lastListQuery core.ListQuery
	lastSearch    core.NoteFilter
}

func newFakeStore() *fakeStore { return &fakeStore{notes: map[string]core.Note{}} }

func (s *fakeStore) Upsert(_ context.Context, n core.Note) error {
	s.notes[n.ID] = n
	return nil
}
func (s *fakeStore) UpsertTx(_ context.Context, _ core.Tx, n core.Note) error {
	s.notes[n.ID] = n
	return nil
}
func (s *fakeStore) BeginTx(_ context.Context) (core.Tx, error) { return nil, nil }
func (s *fakeStore) Get(_ context.Context, id string) (*core.Note, error) {
	if n, ok := s.notes[id]; ok {
		return &n, nil
	}
	return nil, nil
}
func (s *fakeStore) Delete(_ context.Context, id string) error {
	if _, ok := s.notes[id]; !ok {
		return core.ErrNotFound
	}
	delete(s.notes, id)
	return nil
}
func (s *fakeStore) List(ctx context.Context, project string, limit, offset int) ([]core.Note, error) {
	return s.ListFiltered(ctx, core.ListQuery{
		Filter: core.NoteFilter{Project: project}, Limit: limit, Offset: offset,
	})
}
func (s *fakeStore) ListFiltered(_ context.Context, q core.ListQuery) ([]core.Note, error) {
	s.lastListQuery = q
	notes := make([]core.Note, 0, len(s.notes))
	for _, n := range s.notes {
		if noteMatchesFilter(n, q.Filter) {
			notes = append(notes, n)
		}
	}
	sort.Slice(notes, func(i, j int) bool {
		if notes[i].Updated.Equal(notes[j].Updated) {
			return notes[i].ID > notes[j].ID
		}
		return notes[i].Updated.After(notes[j].Updated)
	})
	start := 0
	if q.After != nil {
		start = len(notes)
		for i, n := range notes {
			if n.Updated.Before(q.After.Updated) ||
				(n.Updated.Equal(q.After.Updated) && n.ID < q.After.ID) {
				start = i
				break
			}
		}
	} else if q.Offset > 0 {
		start = min(q.Offset, len(notes))
	}
	end := len(notes)
	if q.Limit > 0 && start+q.Limit < end {
		end = start + q.Limit
	}
	return notes[start:end], nil
}
func (s *fakeStore) ListAfter(_ context.Context, afterID string, limit int) ([]core.Note, error) {
	notes := make([]core.Note, 0, len(s.notes))
	for _, n := range s.notes {
		if n.ID > afterID {
			notes = append(notes, n)
		}
	}
	sort.Slice(notes, func(i, j int) bool { return notes[i].ID < notes[j].ID })
	if limit > 0 && len(notes) > limit {
		notes = notes[:limit]
	}
	return notes, nil
}
func (s *fakeStore) Count(_ context.Context) (int, error)                 { return len(s.notes), nil }
func (s *fakeStore) MissingVectorIDs(_ context.Context) ([]string, error) { return nil, nil }
func (s *fakeStore) Stats(_ context.Context) (core.Stats, error) {
	return core.Stats{TotalNotes: len(s.notes)}, nil
}
func (s *fakeStore) EmbeddingState(_ context.Context) (core.EmbeddingState, error) {
	return s.embedState, nil
}
func (s *fakeStore) SetEmbeddingState(_ context.Context, model string, generation int64) error {
	s.embedState = core.EmbeddingState{Model: model, Generation: generation}
	return nil
}
func (s *fakeStore) SearchSemantic(_ context.Context, _ string, _ []float32, _ int) ([]core.SearchHit, error) {
	return nil, nil
}
func (s *fakeStore) SearchSemanticFiltered(_ context.Context, f core.NoteFilter, _ []float32, _ int) ([]core.SearchHit, error) {
	s.lastSearch = f
	return nil, nil
}
func (s *fakeStore) KeywordSearch(_ context.Context, _ string, _ string, _ int) ([]core.Note, error) {
	return nil, nil
}
func (s *fakeStore) KeywordSearchFiltered(_ context.Context, f core.NoteFilter, _ string, _ int) ([]core.Note, error) {
	s.lastSearch = f
	return nil, nil
}

// noteMatchesFilter mirrors the store's SQL filter semantics for the
// in-memory fake: equality on project, all-tags containment, inclusive time
// bounds, and JSONB-style metadata containment.
func noteMatchesFilter(n core.Note, f core.NoteFilter) bool {
	if f.Project != "" && n.Project != f.Project {
		return false
	}
	for _, tag := range f.Tags {
		if !contains(n.Tags, tag) {
			return false
		}
	}
	if f.CreatedAfter != nil && n.Created.Before(*f.CreatedAfter) {
		return false
	}
	if f.CreatedBefore != nil && n.Created.After(*f.CreatedBefore) {
		return false
	}
	if f.UpdatedAfter != nil && n.Updated.Before(*f.UpdatedAfter) {
		return false
	}
	if f.UpdatedBefore != nil && n.Updated.After(*f.UpdatedBefore) {
		return false
	}
	return metadataContains(n.Frontmatter, f.Metadata)
}

func metadataContains(have, want map[string]any) bool {
	for k, v := range want {
		if !reflect.DeepEqual(have[k], v) {
			return false
		}
	}
	return true
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}
func (s *fakeStore) Backlinks(_ context.Context, _ string, _ string) ([]core.Backlink, error) {
	return nil, nil
}
func (s *fakeStore) Close() error { return nil }

type fakeEmbedder struct{}

func (fakeEmbedder) Model() string                                    { return "fake" }
func (fakeEmbedder) Embed(context.Context, string) ([]float32, error) { return []float32{0.1}, nil }

// listToolNames connects a real MCP client to the adapter's server over an
// in-memory transport and asks (over the actual protocol, not by peeking at
// internals) which tools it advertises. This is the only way to verify the
// allowlist end-to-end: the SDK's tool registry is private to its Server
// type, so there is no exported introspection API — driving a real
// tools/list exchange is the legitimate black-box test.
func listToolNames(t *testing.T, a *emcp.Adapter) []string {
	t.Helper()
	ctx := context.Background()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	return names
}

func TestNew_EmptyAllowlistExposesAllTools(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	a := emcp.New(eng, nil)

	got := listToolNames(t, a)
	want := []string{"mem_delete", "mem_history", "mem_links", "mem_list", "mem_patch", "mem_read", "mem_restore", "mem_search", "mem_stats", "mem_suggest_links", "mem_summarize", "mem_tombstones", "mem_write"}
	sort.Strings(want)
	if len(got) != len(want) {
		t.Fatalf("got %d tools %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tool[%d] = %q, want %q (full: got=%v want=%v)", i, got[i], want[i], got, want)
		}
	}
}

// TestNew_AllowlistRestrictsToolSurface is the regression target: the
// deploy default (compose/.env.example, kube ConfigMap) sets
// ENGRAM_MCP_TOOLS=mem_search,mem_read,mem_write specifically so smaller
// local models see a minimal tool surface. If the allowlist filter ever
// broke (e.g. registered everything regardless of the list), the agent
// would silently get all seven tools instead of three, with no visible
// error — this is exactly the kind of drift that goes unnoticed without a
// test pinning the exact expected set.
func TestNew_AllowlistRestrictsToolSurface(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	a := emcp.New(eng, []string{"mem_search", "mem_read", "mem_write"})

	got := listToolNames(t, a)
	want := []string{"mem_read", "mem_search", "mem_write"}
	if len(got) != len(want) {
		t.Fatalf("got %d tools %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tool[%d] = %q, want %q (full: got=%v want=%v)", i, got[i], want[i], got, want)
		}
	}
}

// TestNew_AllowlistIsCaseInsensitiveAndTrims covers the actual parsing of
// -mcp-tools / ENGRAM_MCP_TOOLS (a comma-split string from an env var or
// flag, so stray casing or whitespace from a human-edited .env file is a
// realistic input, e.g. "mem_search, MEM_READ , mem_write").
func TestNew_AllowlistIsCaseInsensitiveAndTrims(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	a := emcp.New(eng, []string{" mem_search", "MEM_READ ", "  mem_write  ", ""})

	got := listToolNames(t, a)
	want := []string{"mem_read", "mem_search", "mem_write"}
	if len(got) != len(want) {
		t.Fatalf("got %d tools %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tool[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestNew_UnknownAllowlistEntryExposesNothingExtra(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	a := emcp.New(eng, []string{"mem_search", "not_a_real_tool"})

	got := listToolNames(t, a)
	want := []string{"mem_search"}
	if len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// TestMemWrite_RoundTrip is a light smoke test that a registered tool
// actually calls through to the engine and returns something — catches a
// handler wiring mistake (e.g. calling the wrong Engine method) that the
// allowlist tests above would not catch, since they only check tool NAMES.
func TestMemWrite_RoundTrip(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	a := emcp.New(eng, nil)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	body := "---\ntype: decision\ntags: [body-tag]\n---\nhello from mem_write"
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "mem_write",
		Arguments: map[string]any{
			"title":       "Test Note",
			"body":        body,
			"frontmatter": map[string]any{"owner": "agent"},
			"tags":        []string{"caller"},
		},
	})
	if err != nil {
		t.Fatalf("call mem_write: %v", err)
	}
	if res.IsError {
		t.Fatalf("mem_write returned an error result: %+v", res.Content)
	}

	var n core.Note
	text := res.Content[0].(*mcp.TextContent).Text
	if err := json.Unmarshal([]byte(text), &n); err != nil {
		t.Fatalf("decode mem_write result: %v\n%s", err, text)
	}
	if n.Body != body {
		t.Fatalf("body changed: %q", n.Body)
	}
	if n.Frontmatter["type"] != "decision" || n.Frontmatter["owner"] != "agent" {
		t.Fatalf("frontmatter not merged: %#v", n.Frontmatter)
	}
	if len(n.Tags) != 1 || n.Tags[0] != "body-tag" {
		t.Fatalf("tags = %v, want body-tag", n.Tags)
	}
}

// TestMemWrite_IfHashConflict verifies that an agent can make a whole-note
// write conditional on the content hash it read. A stale hash must return a
// conflict result instead of overwriting a newer edit.
func TestMemWrite_IfHashConflict(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	a := emcp.New(eng, nil)
	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	write := func(body, ifHash string) *mcp.CallToolResult {
		t.Helper()
		args := map[string]any{"id": "conditional", "title": "Conditional", "body": body}
		if ifHash != "" {
			args["if_hash"] = ifHash
		}
		res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "mem_write", Arguments: args})
		if err != nil {
			t.Fatalf("call mem_write: %v", err)
		}
		return res
	}
	created := write("one", "")
	if created.IsError {
		t.Fatalf("create failed: %+v", created.Content)
	}
	var n core.Note
	if err := json.Unmarshal([]byte(created.Content[0].(*mcp.TextContent).Text), &n); err != nil {
		t.Fatal(err)
	}
	if updated := write("two", n.ContentHash); updated.IsError {
		t.Fatalf("current hash failed: %+v", updated.Content)
	}
	if stale := write("three", n.ContentHash); !stale.IsError ||
		!strings.Contains(stale.Content[0].(*mcp.TextContent).Text, "conflict") {
		t.Fatalf("stale hash result = %+v, want conflict", stale.Content)
	}
}

// TestMemWrite_PreservesOmittedMetadata verifies API-7: an update that sends
// only title/body keeps the stored tags and frontmatter instead of clearing
// them. Explicit empty values still clear.
func TestMemWrite_PreservesOmittedMetadata(t *testing.T) {
	st := newFakeStore()
	res := callTool(t, st, "mem_write", map[string]any{
		"id": "keep", "title": "Keep", "body": "body",
		"frontmatter": map[string]any{"owner": "agent"}, "tags": []string{"one"},
	})
	if res.IsError {
		t.Fatalf("create failed: %+v", res.Content)
	}
	res = callTool(t, st, "mem_write", map[string]any{"id": "keep", "title": "Keep", "body": "body v2"})
	if res.IsError {
		t.Fatalf("update failed: %+v", res.Content)
	}
	var n core.Note
	toolJSON(t, res, &n)
	if !reflect.DeepEqual(n.Tags, []string{"one"}) {
		t.Fatalf("tags = %v, want preserved", n.Tags)
	}
	if n.Frontmatter["owner"] != "agent" {
		t.Fatalf("frontmatter = %#v, want preserved", n.Frontmatter)
	}

	res = callTool(t, st, "mem_write", map[string]any{
		"id": "keep", "title": "Keep", "body": "body v3",
		"tags": []string{}, "frontmatter": map[string]any{},
	})
	if res.IsError {
		t.Fatalf("clearing update failed: %+v", res.Content)
	}
	var cleared core.Note
	toolJSON(t, res, &cleared)
	if len(cleared.Tags) != 0 || len(cleared.Frontmatter) != 0 {
		t.Fatalf("explicit empty values did not clear: tags=%v frontmatter=%#v", cleared.Tags, cleared.Frontmatter)
	}
}

// TestMemList_SummaryDefaults verifies API-1: mem_list returns excerpts by
// default and full bodies only when include_body=true.
func TestMemList_SummaryDefaults(t *testing.T) {
	st := newFakeStore()
	long := strings.Repeat("word ", 80)
	st.notes["proj/one"] = core.Note{ID: "proj/one", Project: "proj", Title: "One", Body: long, Tags: []string{"t"}}
	res := callTool(t, st, "mem_list", map[string]any{})
	if res.IsError {
		t.Fatalf("mem_list failed: %+v", res.Content)
	}
	var summaries []map[string]any
	toolJSON(t, res, &summaries)
	if len(summaries) != 1 {
		t.Fatalf("summaries = %d", len(summaries))
	}
	if _, ok := summaries[0]["body"]; ok {
		t.Fatalf("body present by default: %#v", summaries[0]["body"])
	}
	excerpt, _ := summaries[0]["excerpt"].(string)
	if excerpt == "" || len([]rune(excerpt)) > defaultExcerptCharsForTest {
		t.Fatalf("excerpt = %q", excerpt)
	}
	res = callTool(t, st, "mem_list", map[string]any{"include_body": true})
	var full []map[string]any
	toolJSON(t, res, &full)
	if full[0]["body"] != long {
		t.Fatalf("body = %#v, want full body", full[0]["body"])
	}
}

const defaultExcerptCharsForTest = 200

// TestToolAnnotations verifies clients can distinguish read-only and
// destructive tools without a name allowlist.
func TestToolAnnotations(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	a := emcp.New(eng, nil)
	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()
	tools, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	seen := map[string]*mcp.Tool{}
	for _, tool := range tools.Tools {
		seen[tool.Name] = tool
	}
	readOnly := []string{"mem_search", "mem_read", "mem_links", "mem_list", "mem_stats", "mem_history", "mem_tombstones", "mem_suggest_links", "mem_summarize"}
	for _, name := range readOnly {
		tool := seen[name]
		if tool == nil || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Fatalf("%s is not annotated read-only: %+v", name, tool)
		}
	}
	for _, name := range []string{"mem_write", "mem_patch", "mem_delete", "mem_restore"} {
		tool := seen[name]
		if tool == nil || tool.Annotations == nil || tool.Annotations.ReadOnlyHint {
			t.Fatalf("%s is annotated read-only: %+v", name, tool)
		}
	}
	for _, name := range []string{"mem_write", "mem_patch", "mem_delete", "mem_restore"} {
		tool := seen[name]
		if tool == nil || tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
			t.Fatalf("%s is not annotated destructive", name)
		}
	}
	if tool := seen["mem_links"]; tool == nil || !strings.Contains(tool.Description, "notes that link to") {
		t.Fatalf("mem_links description is unclear: %+v", tool)
	}
}

// --- Phase 5: HTTPHandler (5.8) ---

// TestHTTPHandler_ReturnsHandler confirms HTTPHandler returns a non-nil
// http.Handler that can be used with httptest.Server.
func TestHTTPHandler_ReturnsHandler(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	a := emcp.New(eng, nil)

	h := a.HTTPHandler()
	if h == nil {
		t.Fatal("HTTPHandler returned nil")
	}

	// Verify the handler does not panic on a minimal request.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	h.ServeHTTP(rec, req)
	// We do not assert status code here — streamable HTTP may return 405
	// for GET. We only care that it does not panic or hang.
}

// TestHTTPHandler_PostRequest verifies the handler accepts POST requests
// without panicking. The exact response depends on MCP transport negotiation.
func TestHTTPHandler_PostRequest(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	a := emcp.New(eng, nil)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	a.HTTPHandler().ServeHTTP(rec, req)
	// Again: no status assertion — transport negotiation may vary.
	// Just verify no panic.
}

func TestHTTPHandler_RejectsCrossOriginBrowserRequests(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	h := emcp.New(eng, nil).HTTPHandler()

	// A malicious web page POSTing from another origin must be rejected.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("cross-site POST status = %d, want 403", rec.Code)
	}

	// Old-browser variant: Origin without Sec-Fetch-Site must also be rejected.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("cross-origin POST without Sec-Fetch-Site status = %d, want 403", rec.Code)
	}

	// Non-browser MCP clients send neither header and must still be served.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code == 403 {
		t.Fatal("non-browser MCP request must not be blocked by cross-origin protection")
	}
}

// --- Phase 5: error-returning tool handlers (5.9) ---

// TestErrResult_Mapping pins the stable error codes and the information
// boundary: callers get invalid/not-found/not-configured detail, while
// unexpected store/driver failures must never leak internal text.
func TestErrResult_Mapping(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"invalid", core.ErrInvalidInput, "ERROR [invalid_input]: invalid input"},
		{"not found", core.ErrNotFound, "ERROR [not_found]: not found"},
		{"not configured", core.ErrNotConfigured, "ERROR [not_configured]: not configured"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := emcp.ErrorResultForTest(tc.err)
			if !res.IsError {
				t.Fatal("expected IsError")
			}
			text := res.Content[0].(*mcp.TextContent).Text
			if text != tc.want {
				t.Fatalf("text = %q, want %q", text, tc.want)
			}
		})
	}

	res := emcp.ErrorResultForTest(fmt.Errorf("pq: password authentication failed for host db.internal"))
	text := res.Content[0].(*mcp.TextContent).Text
	if text != "ERROR [internal]: internal error" {
		t.Fatalf("internal error text = %q", text)
	}
	if strings.Contains(text, "password") || strings.Contains(text, "db.internal") {
		t.Fatalf("internal detail leaked: %q", text)
	}
}

// TestMemRead_MissingNote returns an error result when reading a note
// that does not exist.
func TestMemRead_MissingNote(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	a := emcp.New(eng, nil)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mem_read",
		Arguments: map[string]any{"id": "nonexistent"},
	})
	if err != nil {
		t.Fatalf("call mem_read: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected error result for missing note, got success")
	}
}

// TestMemRead_RoundTrip writes a note then reads it back to cover the
// mem_read success path in registerTools (which the allowlist tests
// only verify by name, not by execution).
func TestMemRead_RoundTrip(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	a := emcp.New(eng, nil)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	// Write a note first.
	_, err = clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mem_write",
		Arguments: map[string]any{"id": "read-test", "title": "Read Test", "body": "test body"},
	})
	if err != nil {
		t.Fatalf("call mem_write: %v", err)
	}

	// Read it back.
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mem_read",
		Arguments: map[string]any{"id": "read-test"},
	})
	if err != nil {
		t.Fatalf("call mem_read: %v", err)
	}
	if res.IsError {
		t.Fatalf("mem_read returned an error result: %+v", res.Content)
	}
}

// TestMemList_RoundTrip exercises the mem_list success path in
// registerTools, covering a different tool handler than the mem_write
// round-trip test above.
func TestMemList_RoundTrip(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	a := emcp.New(eng, nil)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	// Write a note so list returns something.
	_, err = clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mem_write",
		Arguments: map[string]any{"id": "list-test", "title": "List Test", "body": "test"},
	})
	if err != nil {
		t.Fatalf("call mem_write: %v", err)
	}

	// List notes.
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "mem_list",
	})
	if err != nil {
		t.Fatalf("call mem_list: %v", err)
	}
	if res.IsError {
		t.Fatalf("mem_list returned an error result: %+v", res.Content)
	}
}

// TestMemStats_RoundTrip exercises the mem_stats success path in
// registerTools.
func TestMemStats_RoundTrip(t *testing.T) {
	eng := core.NewEngine(newFakeStore(), fakeEmbedder{})
	a := emcp.New(eng, nil)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "mem_stats",
	})
	if err != nil {
		t.Fatalf("call mem_stats: %v", err)
	}
	if res.IsError {
		t.Fatalf("mem_stats returned an error result: %+v", res.Content)
	}
}

// TestMemDelete_StoreError returns an error result when the store fails.
func TestMemDelete_StoreError(t *testing.T) {
	st := newFakeStoreWithFail("Delete")
	eng := core.NewEngine(st, fakeEmbedder{})
	a := emcp.New(eng, nil)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mem_delete",
		Arguments: map[string]any{"id": "foo"},
	})
	if err != nil {
		t.Fatalf("call mem_delete: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected error result for store failure, got success")
	}
}

// TestMemSearch_StoreError returns an error result when Search fails.
func TestMemSearch_StoreError(t *testing.T) {
	st := newFakeStoreWithFail("SearchSemantic")
	eng := core.NewEngine(st, fakeEmbedder{})
	a := emcp.New(eng, nil)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mem_search",
		Arguments: map[string]any{"query": "test"},
	})
	if err != nil {
		t.Fatalf("call mem_search: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected error result for store failure, got success")
	}
}

// TestMemList_StoreError returns an error result when List fails.
func TestMemList_StoreError(t *testing.T) {
	st := newFakeStoreWithFail("List")
	eng := core.NewEngine(st, fakeEmbedder{})
	a := emcp.New(eng, nil)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "mem_list",
	})
	if err != nil {
		t.Fatalf("call mem_list: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected error result for store failure, got success")
	}
}

// TestMemStats_StoreError returns an error result when Stats fails.
func TestMemStats_StoreError(t *testing.T) {
	st := newFakeStoreWithFail("Stats")
	eng := core.NewEngine(st, fakeEmbedder{})
	a := emcp.New(eng, nil)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "mem_stats",
	})
	if err != nil {
		t.Fatalf("call mem_stats: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected error result for store failure, got success")
	}
}

// TestMemLinks_StoreError returns an error result when Backlinks fails.
func TestMemLinks_StoreError(t *testing.T) {
	st := newFakeStoreWithFail("Backlinks")
	eng := core.NewEngine(st, fakeEmbedder{})
	a := emcp.New(eng, nil)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mem_links",
		Arguments: map[string]any{"id": "foo"},
	})
	if err != nil {
		t.Fatalf("call mem_links: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected error result for store failure, got success")
	}
}

// TestMemSuggestLinks_StoreError returns an error result when SuggestLinks fails.
func TestMemSuggestLinks_StoreError(t *testing.T) {
	st := newFakeStoreWithFail("SearchSemantic")
	eng := core.NewEngine(st, fakeEmbedder{})
	a := emcp.New(eng, nil)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mem_suggest_links",
		Arguments: map[string]any{"id": "foo"},
	})
	if err != nil {
		t.Fatalf("call mem_suggest_links: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected error result for store failure, got success")
	}
}

// TestMemPatch_StoreError returns an error result when Patch fails.
// Patch calls Get then Write (which calls Upsert). We test the Upsert
// failure path via TestMemWrite_StoreError since the store interface
// does not distinguish between Write and Upsert.

// TestMemWrite_StoreError returns an error result when Write fails.
func TestMemWrite_StoreError(t *testing.T) {
	st := newFakeStoreWithFail("Upsert")
	eng := core.NewEngine(st, fakeEmbedder{})
	a := emcp.New(eng, nil)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mem_write",
		Arguments: map[string]any{"title": "FailNote", "body": "body"},
	})
	if err != nil {
		t.Fatalf("call mem_write: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected error result for store failure, got success")
	}
}

// TestMemSummarize_StoreError returns an error result when Summarize's Get fails.
func TestMemSummarize_StoreError(t *testing.T) {
	st := newFakeStoreWithFail("Get")
	eng := core.NewEngine(st, fakeEmbedder{})
	a := emcp.New(eng, nil)

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mem_summarize",
		Arguments: map[string]any{"id": "foo"},
	})
	if err != nil {
		t.Fatalf("call mem_summarize: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected error result for store failure, got success")
	}
}

// --- helper: fake store that can fail specific methods ---

type fakeStoreWithFail struct {
	fails map[string]bool
	notes map[string]core.Note
}

func newFakeStoreWithFail(failMethod string) *fakeStoreWithFail {
	s := &fakeStoreWithFail{
		fails: map[string]bool{},
		notes: map[string]core.Note{},
	}
	if failMethod != "" {
		s.fails[failMethod] = true
	}
	return s
}

func (s *fakeStoreWithFail) Upsert(_ context.Context, n core.Note) error {
	if s.fails["Upsert"] {
		return fmt.Errorf("store error: Upsert")
	}
	s.notes[n.ID] = n
	return nil
}
func (s *fakeStoreWithFail) UpsertTx(_ context.Context, _ core.Tx, n core.Note) error {
	if s.fails["Upsert"] {
		return fmt.Errorf("store error: Upsert")
	}
	s.notes[n.ID] = n
	return nil
}
func (s *fakeStoreWithFail) BeginTx(_ context.Context) (core.Tx, error) { return nil, nil }
func (s *fakeStoreWithFail) Get(_ context.Context, id string) (*core.Note, error) {
	if s.fails["Get"] {
		return nil, fmt.Errorf("store error: Get")
	}
	if n, ok := s.notes[id]; ok {
		return &n, nil
	}
	return nil, nil
}
func (s *fakeStoreWithFail) Delete(_ context.Context, id string) error {
	if s.fails["Delete"] {
		return fmt.Errorf("store error: Delete")
	}
	if _, ok := s.notes[id]; !ok {
		return core.ErrNotFound
	}
	delete(s.notes, id)
	return nil
}
func (s *fakeStoreWithFail) List(_ context.Context, _ string, _, _ int) ([]core.Note, error) {
	if s.fails["List"] {
		return nil, fmt.Errorf("store error: List")
	}
	return nil, nil
}
func (s *fakeStoreWithFail) ListFiltered(_ context.Context, _ core.ListQuery) ([]core.Note, error) {
	if s.fails["List"] {
		return nil, fmt.Errorf("store error: List")
	}
	return nil, nil
}
func (s *fakeStoreWithFail) ListAfter(_ context.Context, _ string, _ int) ([]core.Note, error) {
	if s.fails["List"] {
		return nil, fmt.Errorf("store error: List")
	}
	return nil, nil
}
func (s *fakeStoreWithFail) Count(_ context.Context) (int, error) { return len(s.notes), nil }
func (s *fakeStoreWithFail) MissingVectorIDs(_ context.Context) ([]string, error) {
	if s.fails["MissingVectorIDs"] {
		return nil, fmt.Errorf("store error: MissingVectorIDs")
	}
	return nil, nil
}
func (s *fakeStoreWithFail) Stats(_ context.Context) (core.Stats, error) {
	if s.fails["Stats"] {
		return core.Stats{}, fmt.Errorf("store error: Stats")
	}
	return core.Stats{TotalNotes: len(s.notes)}, nil
}
func (s *fakeStoreWithFail) EmbeddingState(_ context.Context) (core.EmbeddingState, error) {
	return core.EmbeddingState{}, nil
}
func (s *fakeStoreWithFail) SetEmbeddingState(_ context.Context, _ string, _ int64) error {
	return nil
}
func (s *fakeStoreWithFail) SearchSemantic(_ context.Context, _ string, _ []float32, _ int) ([]core.SearchHit, error) {
	if s.fails["SearchSemantic"] {
		return nil, fmt.Errorf("store error: SearchSemantic")
	}
	return nil, nil
}
func (s *fakeStoreWithFail) SearchSemanticFiltered(_ context.Context, _ core.NoteFilter, _ []float32, _ int) ([]core.SearchHit, error) {
	if s.fails["SearchSemantic"] {
		return nil, fmt.Errorf("store error: SearchSemantic")
	}
	return nil, nil
}
func (s *fakeStoreWithFail) KeywordSearch(_ context.Context, _ string, _ string, _ int) ([]core.Note, error) {
	return nil, nil
}
func (s *fakeStoreWithFail) KeywordSearchFiltered(_ context.Context, _ core.NoteFilter, _ string, _ int) ([]core.Note, error) {
	return nil, nil
}
func (s *fakeStoreWithFail) Backlinks(_ context.Context, _ string, _ string) ([]core.Backlink, error) {
	if s.fails["Backlinks"] {
		return nil, fmt.Errorf("store error: Backlinks")
	}
	return nil, nil
}
func (s *fakeStoreWithFail) Close() error { return nil }

// revisionFakeStore extends the MCP fake with optional history support.
type revisionFakeStore struct {
	*fakeStore
	revisions []core.Revision
	stones    []core.Tombstone
}

func newRevisionFakeStore() *revisionFakeStore {
	return &revisionFakeStore{fakeStore: newFakeStore()}
}

func (s *revisionFakeStore) ListRevisions(_ context.Context, noteID string, limit int) ([]core.Revision, error) {
	out := make([]core.Revision, 0, len(s.revisions))
	for _, rev := range s.revisions {
		if rev.NoteID == noteID {
			out = append(out, rev)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *revisionFakeStore) GetRevision(_ context.Context, noteID string, revision int64) (*core.Revision, error) {
	for i := len(s.revisions) - 1; i >= 0; i-- {
		if s.revisions[i].NoteID == noteID && (revision <= 0 || s.revisions[i].Revision == revision) {
			rev := s.revisions[i]
			return &rev, nil
		}
	}
	return nil, nil
}

func (s *revisionFakeStore) ListTombstones(_ context.Context, limit int) ([]core.Tombstone, error) {
	out := append([]core.Tombstone(nil), s.stones...)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *revisionFakeStore) PurgeRevisions(context.Context, time.Time) (int, error) { return 0, nil }

func TestMemHistoryRestoreAndTombstones(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	st := newRevisionFakeStore()
	st.notes["gone"] = core.Note{ID: "gone", Title: "Gone", Body: "recover", Created: created, Updated: created}
	st.revisions = []core.Revision{
		{
			NoteID: "gone", Revision: 2, Op: core.RevisionDelete,
			Title: "Gone", Body: "recover", Created: created, Updated: created.Add(time.Hour),
		},
		{
			NoteID: "gone", Revision: 1, Op: core.RevisionCreate,
			Title: "Gone", Body: "original", Created: created, Updated: created,
		},
	}
	st.stones = []core.Tombstone{{NoteID: "gone", Title: "Gone", Revision: 2, DeletedAt: created.Add(time.Hour)}}

	res := callTool(t, st, "mem_history", map[string]any{"id": "gone", "limit": 1})
	if res.IsError {
		t.Fatalf("mem_history error: %+v", res.Content)
	}
	var revs []core.Revision
	toolJSON(t, res, &revs)
	if len(revs) != 1 || revs[0].Revision != 2 {
		t.Fatalf("mem_history = %+v", revs)
	}

	res = callTool(t, st, "mem_history", map[string]any{"id": "gone", "revision": 1})
	if res.IsError {
		t.Fatalf("mem_history revision error: %+v", res.Content)
	}
	var rev core.Revision
	toolJSON(t, res, &rev)
	if rev.Revision != 1 || rev.Body != "original" {
		t.Fatalf("mem_history revision = %+v", rev)
	}

	res = callTool(t, st, "mem_history", map[string]any{"id": "gone", "revision": 99})
	if !res.IsError {
		t.Fatal("missing revision should return an error")
	}
	if text := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, "not_found") {
		t.Fatalf("missing revision error = %q", text)
	}

	res = callTool(t, st, "mem_tombstones", map[string]any{"limit": 5})
	if res.IsError {
		t.Fatalf("mem_tombstones error: %+v", res.Content)
	}
	var stones []core.Tombstone
	toolJSON(t, res, &stones)
	if len(stones) != 1 || stones[0].NoteID != "gone" || stones[0].Revision != 2 {
		t.Fatalf("mem_tombstones = %+v", stones)
	}

	// Restore writes through the fake store, which records a new live note.
	delete(st.notes, "gone")
	res = callTool(t, st, "mem_restore", map[string]any{"id": "gone", "revision": 1})
	if res.IsError {
		t.Fatalf("mem_restore error: %+v", res.Content)
	}
	var restored core.Note
	toolJSON(t, res, &restored)
	if restored.ID != "gone" || restored.Body != "original" || !restored.Created.Equal(created) {
		t.Fatalf("restored = %+v", restored)
	}
}

// context-control tests.
type searchContextStore struct {
	*fakeStore
	notes []core.Note
}

func (s *searchContextStore) KeywordSearch(_ context.Context, _, _ string, _ int) ([]core.Note, error) {
	return s.notes, nil
}

func callSearchTool(t *testing.T, store core.Store, args map[string]any) map[string]any {
	t.Helper()
	eng := core.NewEngine(store, fakeEmbedder{})
	a := emcp.New(eng, nil)
	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "mem_search", Arguments: args})
	if err != nil {
		t.Fatalf("call mem_search: %v", err)
	}
	if res.IsError {
		t.Fatalf("mem_search error result: %+v", res.Content)
	}
	var out []map[string]any
	text := res.Content[0].(*mcp.TextContent).Text
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("decode mem_search result: %v\n%s", err, text)
	}
	return map[string]any{"hits": out}
}

func searchHitNote(t *testing.T, result map[string]any, i int) map[string]any {
	t.Helper()
	hits := result["hits"].([]map[string]any)
	return hits[i]["note"].(map[string]any)
}

func TestMemSearch_ContextControls(t *testing.T) {
	store := &searchContextStore{
		fakeStore: newFakeStore(),
		notes: []core.Note{
			{ID: "one", Title: "One", Body: "hello world", Links: []string{"two"}},
			{ID: "two", Title: "Two", Body: "second body"},
		},
	}

	t.Run("default returns excerpt and links", func(t *testing.T) {
		result := callSearchTool(t, store, map[string]any{"query": "test", "kind": "keyword"})
		note := searchHitNote(t, result, 0)
		if _, ok := note["body"]; ok {
			t.Fatalf("body present by default: %#v", note["body"])
		}
		if note["excerpt"] != "hello world" {
			t.Fatalf("excerpt = %#v", note["excerpt"])
		}
		if links, ok := note["links"].([]any); !ok || len(links) != 1 {
			t.Fatalf("links = %#v", note["links"])
		}
	})

	t.Run("include_body returns full body", func(t *testing.T) {
		result := callSearchTool(t, store, map[string]any{
			"query": "test", "kind": "keyword", "include_body": true,
		})
		note := searchHitNote(t, result, 0)
		if note["body"] != "hello world" {
			t.Fatalf("body = %#v", note["body"])
		}
		if _, ok := note["excerpt"]; ok {
			t.Fatalf("excerpt present with include_body: %#v", note["excerpt"])
		}
	})

	t.Run("excerpt and include flags", func(t *testing.T) {
		result := callSearchTool(t, store, map[string]any{
			"query": "test", "kind": "keyword",
			"excerpt_chars": 5, "include_body": true, "include_links": false,
		})
		note := searchHitNote(t, result, 0)
		if note["body"] != "hell…" {
			t.Fatalf("body = %#v, want truncated excerpt", note["body"])
		}
		if _, ok := note["links"]; ok {
			t.Fatalf("links present despite include_links=false: %#v", note["links"])
		}
	})

	t.Run("body omitted", func(t *testing.T) {
		result := callSearchTool(t, store, map[string]any{
			"query": "test", "kind": "keyword", "include_body": false,
		})
		note := searchHitNote(t, result, 0)
		if _, ok := note["body"]; ok {
			t.Fatalf("body present despite include_body=false: %#v", note["body"])
		}
	})

	t.Run("aggregate budget", func(t *testing.T) {
		result := callSearchTool(t, store, map[string]any{
			"query": "test", "kind": "keyword", "max_chars": 8, "include_body": true,
		})
		first := searchHitNote(t, result, 0)["body"]
		second := searchHitNote(t, result, 1)["body"]
		if first != "hello w…" || second != "" {
			t.Fatalf("budgeted bodies = %#v, %#v", first, second)
		}
	})
}

// --- mem_list / mem_search filter and pagination coverage -------------------

func callTool(t *testing.T, store core.Store, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	eng := core.NewEngine(store, fakeEmbedder{})
	a := emcp.New(eng, nil)
	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := a.Server().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = serverSession.Close() }()
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = clientSession.Close() }()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	return res
}

func toolJSON(t *testing.T, res *mcp.CallToolResult, dst any) {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatalf("tool result has no content: %+v", res)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if err := json.Unmarshal([]byte(text), dst); err != nil {
		t.Fatalf("decode tool result: %v\n%s", err, text)
	}
}

func seedListStore() *fakeStore {
	st := newFakeStore()
	st.notes = map[string]core.Note{
		"proj/alpha": {
			ID: "proj/alpha", Project: "proj", Title: "Alpha",
			Tags:        []string{"red", "blue"},
			Frontmatter: map[string]any{"type": "decision"},
			Created:     time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
			Updated:     time.Date(2026, 1, 3, 3, 4, 5, 0, time.UTC),
		},
		"proj/beta": {
			ID: "proj/beta", Project: "proj", Title: "Beta",
			Tags:        []string{"red"},
			Frontmatter: map[string]any{"type": "note"},
			Created:     time.Date(2026, 2, 2, 3, 4, 5, 0, time.UTC),
			Updated:     time.Date(2026, 2, 3, 3, 4, 5, 0, time.UTC),
		},
		"other/gamma": {
			ID: "other/gamma", Project: "other", Title: "Gamma",
			Tags:        []string{"red", "blue"},
			Frontmatter: map[string]any{"type": "decision"},
			Created:     time.Date(2026, 3, 2, 3, 4, 5, 0, time.UTC),
			Updated:     time.Date(2026, 3, 3, 3, 4, 5, 0, time.UTC),
		},
	}
	return st
}

func TestMemList_ForwardsFiltersAndReturnsMatches(t *testing.T) {
	st := seedListStore()
	res := callTool(t, st, "mem_list", map[string]any{
		"project":        "proj",
		"tags":           []string{"red", "blue"},
		"metadata":       map[string]any{"type": "decision"},
		"created_after":  "2026-01-01T00:00:00Z",
		"updated_before": "2026-01-04T00:00:00Z",
	})
	if res.IsError {
		t.Fatalf("mem_list returned an error result: %+v", res.Content)
	}

	var notes []core.Note
	toolJSON(t, res, &notes)
	if len(notes) != 1 || notes[0].ID != "proj/alpha" {
		t.Fatalf("notes = %+v, want only proj/alpha", notes)
	}

	// Verify the adapter built a complete core filter rather than silently
	// dropping any of the optional arguments.
	f := st.lastListQuery.Filter
	if f.Project != "proj" || !reflect.DeepEqual(f.Tags, []string{"red", "blue"}) {
		t.Fatalf("forwarded filter = %+v", f)
	}
	if !reflect.DeepEqual(f.Metadata, map[string]any{"type": "decision"}) {
		t.Fatalf("forwarded metadata = %#v", f.Metadata)
	}
	wantCreated := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	wantUpdated := time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC)
	if f.CreatedAfter == nil || !f.CreatedAfter.Equal(wantCreated) {
		t.Fatalf("created_after = %v, want %v", f.CreatedAfter, wantCreated)
	}
	if f.UpdatedBefore == nil || !f.UpdatedBefore.Equal(wantUpdated) {
		t.Fatalf("updated_before = %v, want %v", f.UpdatedBefore, wantUpdated)
	}
}

func TestMemList_PaginateStartsEnvelope(t *testing.T) {
	st := seedListStore()
	res := callTool(t, st, "mem_list", map[string]any{"paginate": true, "limit": 1})
	if res.IsError {
		t.Fatalf("mem_list paginate=true returned an error result: %+v", res.Content)
	}

	var page struct {
		Notes      []core.Note `json:"notes"`
		NextCursor string      `json:"next_cursor"`
	}
	toolJSON(t, res, &page)
	if len(page.Notes) != 1 {
		t.Fatalf("page notes = %d, want 1", len(page.Notes))
	}
	if page.NextCursor == "" {
		t.Fatal("first paginated response has no next_cursor")
	}
	// The oldest note must not be forced onto the first page. This is the
	// regression where paginate=true returned the legacy plain array.
	if page.Notes[0].ID != "other/gamma" {
		t.Fatalf("first page note = %q, want other/gamma", page.Notes[0].ID)
	}
}

func TestMemList_CursorContinuesWithoutDuplicates(t *testing.T) {
	st := seedListStore()
	seen := map[string]bool{}
	cursor := ""
	for page := 0; page < 3; page++ {
		args := map[string]any{"paginate": true, "limit": 1}
		if cursor != "" {
			args["cursor"] = cursor
		}
		res := callTool(t, st, "mem_list", args)
		if res.IsError {
			t.Fatalf("page %d returned an error result: %+v", page, res.Content)
		}
		var envelope core.NotePage
		toolJSON(t, res, &envelope)
		if len(envelope.Notes) != 1 {
			t.Fatalf("page %d notes = %d, want 1", page, len(envelope.Notes))
		}
		id := envelope.Notes[0].ID
		if seen[id] {
			t.Fatalf("note %q appeared on more than one page", id)
		}
		seen[id] = true
		if page < 2 && envelope.NextCursor == "" {
			t.Fatalf("page %d unexpectedly has no next_cursor", page)
		}
		if page == 2 && envelope.NextCursor != "" {
			t.Fatalf("last page next_cursor = %q, want empty", envelope.NextCursor)
		}
		cursor = envelope.NextCursor
	}
	if len(seen) != 3 {
		t.Fatalf("saw %d distinct notes, want 3", len(seen))
	}
}

func TestMemList_InvalidCursorReturnsError(t *testing.T) {
	st := seedListStore()
	res := callTool(t, st, "mem_list", map[string]any{
		"paginate": true, "cursor": "!!!not-base64!!!",
	})
	if !res.IsError {
		t.Fatal("expected error result for malformed cursor, got success")
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, "invalid_input") || !strings.Contains(text, "invalid cursor") {
		t.Fatalf("error text = %q, want invalid_input cursor error", text)
	}
}

func TestMemList_LegacyReturnsPlainArray(t *testing.T) {
	st := seedListStore()
	res := callTool(t, st, "mem_list", map[string]any{"project": "proj"})
	if res.IsError {
		t.Fatalf("mem_list returned an error result: %+v", res.Content)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	var notes []core.Note
	if err := json.Unmarshal([]byte(text), &notes); err != nil {
		t.Fatalf("legacy mem_list must return a plain array: %v\n%s", err, text)
	}
	if len(notes) != 2 {
		t.Fatalf("legacy notes = %d, want 2", len(notes))
	}
	if strings.Contains(text, `"next_cursor"`) || strings.Contains(text, `"notes"`) {
		t.Fatalf("legacy response unexpectedly contains pagination envelope fields: %s", text)
	}
}

func TestMemSearch_ForwardsProjectAndTagFilters(t *testing.T) {
	st := seedListStore()
	res := callTool(t, st, "mem_search", map[string]any{
		"query":    "needle",
		"kind":     "keyword",
		"project":  "proj",
		"tags":     []string{"red", "blue"},
		"metadata": map[string]any{"type": "decision"},
	})
	if res.IsError {
		t.Fatalf("mem_search returned an error result: %+v", res.Content)
	}
	if st.lastSearch.Project != "proj" {
		t.Fatalf("forwarded project = %q, want proj", st.lastSearch.Project)
	}
	if !reflect.DeepEqual(st.lastSearch.Tags, []string{"red", "blue"}) {
		t.Fatalf("forwarded tags = %v", st.lastSearch.Tags)
	}
	if !reflect.DeepEqual(st.lastSearch.Metadata, map[string]any{"type": "decision"}) {
		t.Fatalf("forwarded metadata = %#v", st.lastSearch.Metadata)
	}
}
