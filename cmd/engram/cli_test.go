package main

import (
	"bytes"
	"context"
	"encoding/json"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/rest"
)

// memStore/fakeEmbedder mirror internal/rest's test doubles: a minimal
// in-memory core.Store and core.Embedder, just enough to run a real
// rest.API (and therefore a real CLI round-trip) without Postgres.
type memStore struct {
	fullStoreDefaults
	notes map[string]core.Note
}

func newMem() *memStore { return &memStore{notes: map[string]core.Note{}} }

func (m *memStore) Upsert(_ context.Context, n core.Note) error { m.notes[n.ID] = n; return nil }
func (m *memStore) Get(_ context.Context, id string) (*core.Note, error) {
	n, ok := m.notes[id]
	if !ok {
		return nil, nil
	}
	return &n, nil
}
func (m *memStore) Delete(_ context.Context, id string) error {
	if _, ok := m.notes[id]; !ok {
		return core.ErrNotFound
	}
	delete(m.notes, id)
	return nil
}
func (m *memStore) List(_ context.Context, _ string, limit, offset int) ([]core.Note, error) {
	var out []core.Note
	for _, n := range m.notes {
		out = append(out, n)
	}
	if offset > len(out) {
		return nil, nil
	}
	out = out[offset:]
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (m *memStore) ListFiltered(ctx context.Context, q core.ListQuery) ([]core.Note, error) {
	return m.List(ctx, q.Filter.Project, q.Limit, q.Offset)
}
func (m *memStore) EmbeddingState(_ context.Context) (core.EmbeddingState, error) {
	return core.EmbeddingState{}, nil
}
func (m *memStore) SetEmbeddingState(_ context.Context, _ string, _ int64) error { return nil }
func (m *memStore) ListAfter(_ context.Context, afterID string, limit int) ([]core.Note, error) {
	var out []core.Note
	for _, n := range m.notes {
		if n.ID > afterID {
			out = append(out, n)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (m *memStore) Count(_ context.Context) (int, error) { return len(m.notes), nil }
func (m *memStore) MissingVectorIDs(_ context.Context) ([]string, error) {
	var ids []string
	for id, n := range m.notes {
		if len(n.Vector) == 0 {
			ids = append(ids, id)
		}
	}
	return ids, nil
}
func (m *memStore) Stats(_ context.Context) (core.Stats, error) {
	return core.Stats{TotalNotes: len(m.notes)}, nil
}
func (m *memStore) SearchSemantic(_ context.Context, _ string, _ []float32, _ int) ([]core.SearchHit, error) {
	var out []core.SearchHit
	for _, n := range m.notes {
		out = append(out, core.SearchHit{Note: n, Score: 1, Kind: "semantic"})
	}
	return out, nil
}
func (m *memStore) KeywordSearch(_ context.Context, _ string, q string, _ int) ([]core.Note, error) {
	var out []core.Note
	for _, n := range m.notes {
		if strings.Contains(strings.ToLower(n.Body), strings.ToLower(q)) {
			out = append(out, n)
		}
	}
	return out, nil
}
func (m *memStore) SearchSemanticFiltered(ctx context.Context, f core.NoteFilter, q []float32, limit int) ([]core.SearchHit, error) {
	return m.SearchSemantic(ctx, f.Project, q, limit)
}
func (m *memStore) KeywordSearchFiltered(ctx context.Context, f core.NoteFilter, q string, limit int) ([]core.Note, error) {
	return m.KeywordSearch(ctx, f.Project, q, limit)
}
func (m *memStore) Backlinks(_ context.Context, _ string, _ string) ([]core.Backlink, error) {
	return nil, nil
}
func (m *memStore) Close() error { return nil }

func (m *memStore) ExportSnapshot(_ context.Context, req core.ExportRequest) iter.Seq2[core.ExportBatch, error] {
	return func(yield func(core.ExportBatch, error) bool) {
		out := make([]core.Note, 0, len(m.notes))
		for _, n := range m.notes {
			if req.Filter.Project != "" && n.Project != req.Filter.Project {
				continue
			}
			out = append(out, n)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		if req.Limit > 0 && len(out) > req.Limit {
			out = out[:req.Limit]
		}
		yield(core.ExportBatch{Notes: out}, nil)
	}
}

func (m *memStore) SearchTitles(_ context.Context, prefix, project string, limit int) ([]core.TitleEntry, error) {
	needle := strings.ToLower(prefix)
	out := make([]core.TitleEntry, 0, limit)
	for _, n := range m.notes {
		if project != "" && n.Project != project {
			continue
		}
		if needle != "" && !strings.HasPrefix(strings.ToLower(n.Title), needle) {
			continue
		}
		out = append(out, core.TitleEntry{ID: n.ID, Project: n.Project, Title: n.Title})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Title != out[j].Title {
			return out[i].Title < out[j].Title
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *memStore) ResolveEmbeddingState(_ context.Context, model string) (core.EmbeddingState, error) {
	return core.EmbeddingState{Model: model, Generation: 1}, nil
}

func (m *memStore) UpdateVector(_ context.Context, n core.Note) (bool, error) {
	current, ok := m.notes[n.ID]
	if !ok || current.Title != n.Title || current.Body != n.Body {
		return false, nil
	}
	m.notes[n.ID] = n
	return true, nil
}

func (m *memStore) CheckVersion(_ context.Context, id string, v core.NoteVersion) error {
	n, ok := m.notes[id]
	if !ok || n.ContentHash != v.ContentHash {
		return core.ErrConflict
	}
	if !v.Updated.IsZero() && !n.Updated.UTC().Truncate(time.Microsecond).Equal(v.Updated.UTC().Truncate(time.Microsecond)) {
		return core.ErrConflict
	}
	return nil
}

type fakeEmbedder struct{}

func (fakeEmbedder) Model() string                                    { return "fake" }
func (fakeEmbedder) Embed(context.Context, string) ([]float32, error) { return []float32{1, 0}, nil }

// newTestServer starts an httptest server backed by a real rest.API over a
// fresh in-memory store, and returns its base URL plus the -server args a
// subcommand needs to reach it.
func newTestServer(t *testing.T) (url string, serverArgs []string) {
	t.Helper()
	eng := core.NewEngine(newMem(), fakeEmbedder{})
	srv := httptest.NewServer(rest.New(eng).Routes())
	t.Cleanup(srv.Close)
	return srv.URL, []string{"-server", srv.URL}
}

func runCLIForTest(t *testing.T, args []string) (stdout string, code int) {
	t.Helper()
	return runCLICombinedForTest(t, args)
}

func runCLIStdoutForTest(t *testing.T, args []string) (stdout string, code int) {
	t.Helper()
	stdout, _, code = runCLIStreamsForTest(t, args)
	return stdout, code
}

// runCLICombinedForTest keeps stdout and diagnostics together for behavior
// tests that only care about the message. Use runCLIStreamsForTest when the
// stdout/stderr contract matters.
func runCLICombinedForTest(t *testing.T, args []string) (string, int) {
	t.Helper()
	stdout, stderr, code := runCLIStreamsForTest(t, args)
	return stdout + stderr, code
}

func runCLIStreamsForTest(t *testing.T, args []string) (stdout, stderr string, code int) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	code = runCLIWriters(context.Background(), &outBuf, &errBuf, args)
	return outBuf.String(), errBuf.String(), code
}

func TestCLI_ProjectScopedNote_RoundTrip(t *testing.T) {
	_, sa := newTestServer(t)

	bodyFile := filepath.Join(t.TempDir(), "body.md")
	if err := os.WriteFile(bodyFile, []byte("original body"), 0o600); err != nil {
		t.Fatalf("write body file: %v", err)
	}

	out, code := runCLIForTest(t, append([]string{"write", "-project", "proj", "-title", "Scoped Note", "-body-file", bodyFile}, sa...))
	if code != 0 {
		t.Fatalf("write project note: code=%d out=%s", code, out)
	}
	var n core.Note
	if err := json.Unmarshal([]byte(out), &n); err != nil {
		t.Fatalf("write output: %v", err)
	}
	if n.ID != "proj/scoped-note" {
		t.Fatalf("ID = %q, want proj/scoped-note", n.ID)
	}

	out, code = runCLIForTest(t, append([]string{"get"}, append(sa, n.ID)...))
	if code != 0 || !strings.Contains(out, `"proj/scoped-note"`) {
		t.Fatalf("get: code=%d out=%s", code, out)
	}

	out, code = runCLIForTest(t, append([]string{"patch", "-old", "body", "-new", "updated body"}, append(sa, n.ID)...))
	if code != 0 {
		t.Fatalf("patch: code=%d out=%s", code, out)
	}

	out, code = runCLIForTest(t, append([]string{"delete"}, append(sa, n.ID)...))
	if code != 0 {
		t.Fatalf("delete: code=%d out=%s", code, out)
	}
}

func TestCLI_HealthAndWriteGetListDeleteRoundTrip(t *testing.T) {
	_, sa := newTestServer(t)

	out, code := runCLIForTest(t, append([]string{"health"}, sa...))
	if code != 0 {
		t.Fatalf("health: code=%d out=%s", code, out)
	}
	if !strings.Contains(out, `"status": "ok"`) {
		t.Fatalf("health output missing status: %s", out)
	}

	out, code = runCLIForTest(t, append([]string{
		"write", "-title", "Test Note", "-tags", "a,b",
		"-frontmatter", `{"owner":"agent"}`,
	}, sa...))
	if code != 0 {
		t.Fatalf("write: code=%d out=%s", code, out)
	}
	var n core.Note
	if err := json.Unmarshal([]byte(out), &n); err != nil {
		t.Fatalf("write output not valid JSON: %v\n%s", err, out)
	}
	if n.ID != "test-note" || n.Title != "Test Note" {
		t.Fatalf("unexpected note from write: %+v", n)
	}
	if n.Frontmatter["owner"] != "agent" {
		t.Fatalf("frontmatter not sent through CLI: %#v", n.Frontmatter)
	}

	out, code = runCLIForTest(t, append(append([]string{"get"}, sa...), n.ID))
	if code != 0 {
		t.Fatalf("get: code=%d out=%s", code, out)
	}
	if !strings.Contains(out, `"test-note"`) {
		t.Fatalf("get output missing id: %s", out)
	}

	out, code = runCLIForTest(t, append([]string{"list"}, sa...))
	if code != 0 {
		t.Fatalf("list: code=%d out=%s", code, out)
	}
	if !strings.Contains(out, `"test-note"`) {
		t.Fatalf("list output missing note: %s", out)
	}

	out, code = runCLIForTest(t, append(append([]string{"delete"}, sa...), n.ID))
	if code != 0 {
		t.Fatalf("delete: code=%d out=%s", code, out)
	}
	if !strings.Contains(out, "deleted test-note") {
		t.Fatalf("delete output unexpected: %s", out)
	}
}

func TestCLI_Search(t *testing.T) {
	_, sa := newTestServer(t)
	if _, code := runCLIForTest(t, append([]string{"write", "-title", "Alpha"}, sa...)); code != 0 {
		t.Fatalf("setup write failed")
	}
	out, code := runCLIForTest(t, append(append([]string{"search", "-kind", "keyword"}, sa...), "alpha"))
	if code != 0 {
		t.Fatalf("search: code=%d out=%s", code, out)
	}
}

func TestCLI_PatchAndLinksAndSuggest(t *testing.T) {
	_, sa := newTestServer(t)
	if _, code := runCLIForTest(t, append([]string{"write", "-id", "n1", "-title", "N1"}, sa...)); code != 0 {
		t.Fatalf("setup write failed")
	}

	out, code := runCLIForTest(t, append(append([]string{"patch", "-old", "", "-new", "x"}, sa...), "n1"))
	if code != 2 {
		t.Fatalf("patch with empty -old should be a usage error, got code=%d out=%s", code, out)
	}

	out, code = runCLIForTest(t, append(append([]string{"links"}, sa...), "n1"))
	if code != 0 {
		t.Fatalf("links: code=%d out=%s", code, out)
	}

	out, code = runCLIForTest(t, append(append([]string{"suggest"}, sa...), "n1"))
	if code != 0 {
		t.Fatalf("suggest: code=%d out=%s", code, out)
	}
}

func TestCLI_SummaryNotConfigured(t *testing.T) {
	_, sa := newTestServer(t)
	if _, code := runCLIForTest(t, append([]string{"write", "-id", "n1", "-title", "N1"}, sa...)); code != 0 {
		t.Fatalf("setup write failed")
	}
	out, code := runCLIForTest(t, append(append([]string{"summary"}, sa...), "n1"))
	if code == 0 {
		t.Fatalf("expected non-zero exit for unconfigured summarizer, got 0: %s", out)
	}
	if !strings.Contains(out, "error:") {
		t.Fatalf("expected an error message, got: %s", out)
	}
}

func TestCLI_HelpFlagExitsZeroForAllSubcommands(t *testing.T) {
	for name := range cliCommands {
		if name == "--help" || name == "-h" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			stdout, stderr, code := runCLIStreamsForTest(t, []string{name, "-h"})
			if code != 0 {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			// Top-level "help" is the command that prints global usage; -h
			// on real subcommands is handled by flag.FlagSet.
			if name == "help" {
				if !strings.Contains(stdout, "engram: memory service") {
					t.Fatalf("help output missing global usage: stdout=%q stderr=%q", stdout, stderr)
				}
				return
			}
			if !strings.Contains(stderr, "Usage of") {
				t.Fatalf("help output missing usage: stdout=%q stderr=%q", stdout, stderr)
			}
		})
	}
}

func TestCLI_InterspersedFlagsAfterPositionalArgs(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append([]string{"write", "-title", "Interspersed", "-id", "interspersed"}, sa...))
	if code != 0 {
		t.Fatalf("write: code=%d out=%s", code, out)
	}
	// -server appears after the positional ID and must still be honored.
	out, code = runCLIForTest(t, []string{"get", "interspersed", sa[0], sa[1]})
	if code != 0 || !strings.Contains(out, `"interspersed"`) {
		t.Fatalf("get with trailing -server: code=%d out=%s", code, out)
	}
}

func TestCLI_ListRequestsSummaryByDefaultAndFullOnFlag(t *testing.T) {
	var includeBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		includeBody = r.URL.Query().Get("include_body")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	out, code := runCLIForTest(t, []string{"list", "-server", srv.URL})
	if code != 0 {
		t.Fatalf("list: code=%d out=%s", code, out)
	}
	if includeBody != "false" {
		t.Fatalf("default include_body=%q, want false (CLI asks for summaries)", includeBody)
	}

	out, code = runCLIForTest(t, []string{"list", "-server", srv.URL, "-full"})
	if code != 0 {
		t.Fatalf("list -full: code=%d out=%s", code, out)
	}
	if includeBody != "" {
		t.Fatalf("-full include_body = %q, want full REST default", includeBody)
	}
}

func TestCLI_DeleteMissingNoteFails(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append(append([]string{"delete"}, sa...), "missing"))
	if code == 0 || !strings.Contains(out, "404") || !strings.Contains(out, "not found") {
		t.Fatalf("delete missing: code=%d out=%s", code, out)
	}
}

func TestCLI_PurgeHistoryDryRun(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("purge body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"purged":12,"dry_run":true}`))
	}))
	defer srv.Close()
	out, code := runCLIForTest(t, []string{"purge-history", "-dry-run", "-before", "2026-01-01T00:00:00Z", "-server", srv.URL})
	if code != 0 {
		t.Fatalf("code=%d out=%s", code, out)
	}
	if body["dry_run"] != true || !strings.Contains(out, `"purged": 12`) {
		t.Fatalf("body=%v out=%s", body, out)
	}
}

func TestCLI_UnknownCommand(t *testing.T) {
	out, code := runCLIForTest(t, []string{"bogus"})
	if code != 1 {
		t.Fatalf("expected exit 1 for unknown command, got %d", code)
	}
	if !strings.Contains(out, "unknown command") {
		t.Fatalf("unexpected output: %s", out)
	}
}

func TestCLI_HelpAndNoArgs(t *testing.T) {
	out, code := runCLIForTest(t, []string{"help"})
	if code != 0 || !strings.Contains(out, "engram: memory service") {
		t.Fatalf("help: code=%d out=%s", code, out)
	}
	if strings.Contains(out, "--complete-url") || !strings.Contains(out, "ENGRAM_COMPLETE_URL") {
		t.Fatalf("server help should describe ENGRAM_COMPLETE_URL, got: %s", out)
	}
	out, code = runCLIForTest(t, nil)
	if code != 0 || !strings.Contains(out, "engram: memory service") {
		t.Fatalf("no-args help: code=%d out=%s", code, out)
	}
}

func TestIsCLICommand(t *testing.T) {
	for _, name := range []string{"health", "search", "list", "get", "write", "patch", "delete", "links", "suggest", "summary", "reembed", "help", "history", "restore", "tombstones", "export", "import", "purge-history"} {
		if !isCLICommand(name) {
			t.Fatalf("expected %q to be recognized as a CLI command", name)
		}
	}
	for _, name := range []string{"-dsn", "-addr", "", "notacommand"} {
		if isCLICommand(name) {
			t.Fatalf("did not expect %q to be recognized as a CLI command", name)
		}
	}
}

func TestCLI_ExportImportRoundTrip(t *testing.T) {
	_, sa := newTestServer(t)
	for _, n := range []struct {
		id, title, body, tags string
	}{
		{"alpha", "Alpha", "first [[beta]]", "x"},
		{"beta", "Beta", "second", ""},
	} {
		bodyPath := filepath.Join(t.TempDir(), n.id+".md")
		if err := os.WriteFile(bodyPath, []byte(n.body), 0o600); err != nil {
			t.Fatal(err)
		}
		args := []string{"write", "-id", n.id, "-title", n.title, "-body-file", bodyPath}
		if n.tags != "" {
			args = append(args, "-tags", n.tags)
		}
		args = append(args, sa...)
		out, code := runCLIForTest(t, args)
		if code != 0 {
			t.Fatalf("write %s: code=%d out=%s", n.id, code, out)
		}
	}

	exportPath := filepath.Join(t.TempDir(), "export.jsonl")
	out, code := runCLIForTest(t, append([]string{"export", "-output", exportPath}, sa...))
	if code != 0 {
		t.Fatalf("export: code=%d out=%s", code, out)
	}
	raw, err := os.ReadFile(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"id":"alpha"`) || !strings.Contains(string(raw), `"id":"beta"`) {
		t.Fatalf("export missing notes: %s", raw)
	}

	// Re-importing the same vault with the default skip policy reports both
	// existing records and leaves them intact.
	out, code = runCLIForTest(t, append([]string{"import", "-file", exportPath}, sa...))
	if code != 0 {
		t.Fatalf("import: code=%d out=%s", code, out)
	}
	if !strings.Contains(out, `"skipped": 2`) {
		t.Fatalf("import output = %s, want two skipped notes", out)
	}

	out, code = runCLIForTest(t, append([]string{"import", "-file", exportPath, "-dry-run"}, sa...))
	if code != 0 || !strings.Contains(out, `"dry_run": true`) {
		t.Fatalf("dry-run import: code=%d out=%s", code, out)
	}
}

func TestCLI_HistoryRestoreTombstonesAndPurge(t *testing.T) {
	_, sa := newTestServer(t)
	for _, args := range [][]string{
		{"history", "-revision", "-1", "n1"},
		{"restore", "-revision", "-1", "n1"},
		{"tombstones", "-limit", "-1"},
		{"export", "-revision", "-1"},
		{"export", "-limit", "-1"},
	} {
		out, code := runCLIForTest(t, append(args, sa...))
		if code == 0 {
			t.Errorf("%v should fail, got code=0 out=%s", args, out)
		}
	}

	// The CLI test server deliberately has no history capability. These
	// calls must surface the server's 501 as a clean CLI error.
	out, code := runCLIForTest(t, append([]string{"history"}, append(sa, "n1")...))
	if code == 0 || !strings.Contains(out, "not configured") {
		t.Fatalf("history without capability: code=%d out=%s", code, out)
	}
	out, code = runCLIForTest(t, append([]string{"tombstones"}, sa...))
	if code == 0 || !strings.Contains(out, "not configured") {
		t.Fatalf("tombstones without capability: code=%d out=%s", code, out)
	}
	out, code = runCLIForTest(t, append([]string{"purge-history", "-before", "2026-01-01T00:00:00Z"}, sa...))
	if code == 0 || !strings.Contains(out, "not configured") {
		t.Fatalf("purge without capability: code=%d out=%s", code, out)
	}

	out, code = runCLIForTest(t, []string{"purge-history", "-before", "not-a-time"})
	if code == 0 || !strings.Contains(out, "RFC3339") {
		t.Fatalf("bad purge timestamp: code=%d out=%s", code, out)
	}
}

// --- Flag parse error paths ---

func TestCLI_Search_FlagParseError(t *testing.T) {
	out, code := runCLIStdoutForTest(t, []string{"search", "-bogus", "query"})
	if code != 2 {
		t.Fatalf("expected exit 2 for unknown flag, got %d", code)
	}
	if out != "" {
		t.Fatalf("expected empty stdout (flag errors go to stderr), got: %s", out)
	}
}

func TestCLI_Search_MissingQuery(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append([]string{"search"}, sa...))
	if code != 2 {
		t.Fatalf("expected exit 2 for missing query, got %d", code)
	}
	if !strings.Contains(out, "usage: engram search") {
		t.Fatalf("expected usage message, got: %s", out)
	}
}

func TestCLI_List_FlagParseError(t *testing.T) {
	out, code := runCLIStdoutForTest(t, []string{"list", "-bogus"})
	if code != 2 {
		t.Fatalf("expected exit 2 for unknown flag, got %d", code)
	}
	if out != "" {
		t.Fatalf("expected empty stdout (flag errors go to stderr), got: %s", out)
	}
}

func TestCLI_Get_FlagParseError(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIStdoutForTest(t, append([]string{"get", "-bogus"}, sa...))
	if code != 2 {
		t.Fatalf("expected exit 2 for unknown flag, got %d", code)
	}
	if out != "" {
		t.Fatalf("expected empty stdout (flag errors go to stderr), got: %s", out)
	}
}

func TestCLI_Get_MissingID(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append([]string{"get"}, sa...))
	if code != 2 {
		t.Fatalf("expected exit 2 for missing ID, got %d", code)
	}
	if !strings.Contains(out, "usage: engram get") {
		t.Fatalf("expected usage message, got: %s", out)
	}
}

func TestCLI_Write_MissingTitle(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append([]string{"write"}, sa...))
	if code != 2 {
		t.Fatalf("expected exit 2 for missing title, got %d", code)
	}
	if !strings.Contains(out, "usage: engram write") {
		t.Fatalf("expected usage message, got: %s", out)
	}
}

func TestCLI_Write_BodyFileError(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append([]string{"write", "-title", "Test", "-body-file", "/nonexistent/path"}, sa...))
	if code != 1 {
		t.Fatalf("expected exit 1 for file read error, got %d", code)
	}
	if !strings.Contains(out, "error:") {
		t.Fatalf("expected error message, got: %s", out)
	}
}

func TestCLI_Patch_FlagParseError(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIStdoutForTest(t, append([]string{"patch", "-bogus", "n1"}, sa...))
	if code != 2 {
		t.Fatalf("expected exit 2 for unknown flag, got %d", code)
	}
	if out != "" {
		t.Fatalf("expected empty stdout (flag errors go to stderr), got: %s", out)
	}
}

func TestCLI_Patch_MissingOld(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append([]string{"patch", "n1"}, sa...))
	if code != 2 {
		t.Fatalf("expected exit 2 for missing -old, got %d", code)
	}
	if !strings.Contains(out, "usage: engram patch") {
		t.Fatalf("expected usage message, got: %s", out)
	}
}

func TestCLI_Patch_MissingID(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append([]string{"patch", "-old", "x"}, sa...))
	if code != 2 {
		t.Fatalf("expected exit 2 for missing ID, got %d", code)
	}
	if !strings.Contains(out, "usage: engram patch") {
		t.Fatalf("expected usage message, got: %s", out)
	}
}

func TestCLI_Delete_FlagParseError(t *testing.T) {
	out, code := runCLIStdoutForTest(t, []string{"delete", "-bogus", "id"})
	if code != 2 {
		t.Fatalf("expected exit 2 for unknown flag, got %d", code)
	}
	if out != "" {
		t.Fatalf("expected empty stdout (flag errors go to stderr), got: %s", out)
	}
}

func TestCLI_Delete_MissingID(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append([]string{"delete"}, sa...))
	if code != 2 {
		t.Fatalf("expected exit 2 for missing ID, got %d", code)
	}
	if !strings.Contains(out, "usage: engram delete") {
		t.Fatalf("expected usage message, got: %s", out)
	}
}

func TestCLI_Links_FlagParseError(t *testing.T) {
	out, code := runCLIStdoutForTest(t, []string{"links", "-bogus", "id"})
	if code != 2 {
		t.Fatalf("expected exit 2 for unknown flag, got %d", code)
	}
	if out != "" {
		t.Fatalf("expected empty stdout (flag errors go to stderr), got: %s", out)
	}
}

func TestCLI_Links_MissingID(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append([]string{"links"}, sa...))
	if code != 2 {
		t.Fatalf("expected exit 2 for missing ID, got %d", code)
	}
	if !strings.Contains(out, "usage: engram links") {
		t.Fatalf("expected usage message, got: %s", out)
	}
}

func TestCLI_Suggest_FlagParseError(t *testing.T) {
	out, code := runCLIStdoutForTest(t, []string{"suggest", "-bogus", "id"})
	if code != 2 {
		t.Fatalf("expected exit 2 for unknown flag, got %d", code)
	}
	if out != "" {
		t.Fatalf("expected empty stdout (flag errors go to stderr), got: %s", out)
	}
}

func TestCLI_Suggest_MissingID(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append([]string{"suggest"}, sa...))
	if code != 2 {
		t.Fatalf("expected exit 2 for missing ID, got %d", code)
	}
	if !strings.Contains(out, "usage: engram suggest") {
		t.Fatalf("expected usage message, got: %s", out)
	}
}

func TestCLI_Summary_FlagParseError(t *testing.T) {
	out, code := runCLIStdoutForTest(t, []string{"summary", "-bogus", "id"})
	if code != 2 {
		t.Fatalf("expected exit 2 for unknown flag, got %d", code)
	}
	if out != "" {
		t.Fatalf("expected empty stdout (flag errors go to stderr), got: %s", out)
	}
}

func TestCLI_Summary_MissingID(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append([]string{"summary"}, sa...))
	if code != 2 {
		t.Fatalf("expected exit 2 for missing ID, got %d", code)
	}
	if !strings.Contains(out, "usage: engram summary") {
		t.Fatalf("expected usage message, got: %s", out)
	}
}

func TestCLI_Reembed_FlagParseError(t *testing.T) {
	out, code := runCLIStdoutForTest(t, []string{"reembed", "-bogus"})
	if code != 2 {
		t.Fatalf("expected exit 2 for unknown flag, got %d", code)
	}
	if out != "" {
		t.Fatalf("expected empty stdout (flag errors go to stderr), got: %s", out)
	}
}

func TestCLI_Stats_FlagParseError(t *testing.T) {
	out, code := runCLIStdoutForTest(t, []string{"stats", "-bogus"})
	if code != 2 {
		t.Fatalf("expected exit 2 for unknown flag, got %d", code)
	}
	if out != "" {
		t.Fatalf("expected empty stdout (flag errors go to stderr), got: %s", out)
	}
}
