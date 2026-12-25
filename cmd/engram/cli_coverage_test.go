package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/cliclient"
	"github.com/davasorus/engram/internal/core"
)

func TestCLIFilterFlags(t *testing.T) {
	f := &cliFilterFlags{
		project:       " engram ",
		tags:          "one, two ,,three",
		createdAfter:  "2026-01-02T03:04:05Z",
		createdBefore: "2026-02-02T03:04:05Z",
		updatedAfter:  "2026-03-02T03:04:05Z",
		updatedBefore: "2026-04-02T03:04:05Z",
		metadata:      `{"type":"decision"}`,
	}
	got, err := f.filter()
	if err != nil {
		t.Fatalf("filter: %v", err)
	}
	if got.Project != "engram" || len(got.Tags) != 3 {
		t.Fatalf("scope/tags = %+v", got)
	}
	if got.CreatedAfter == nil || got.CreatedBefore == nil || got.UpdatedAfter == nil || got.UpdatedBefore == nil {
		t.Fatalf("timestamps not set: %+v", got)
	}
	if got.Metadata["type"] != "decision" {
		t.Fatalf("metadata = %#v", got.Metadata)
	}

	for name, bad := range map[string]cliFilterFlags{
		"timestamp": {createdAfter: "yesterday"},
		"metadata":  {metadata: `{"unterminated"`},
		"null meta": {metadata: `null`},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := bad.filter(); err == nil {
				t.Fatal("expected filter error")
			}
		})
	}
}

func TestValidateCLIServerArgsStopsAtDoubleDash(t *testing.T) {
	t.Setenv("ENGRAM_CLI_SERVER", "http://localhost:8088")
	// The -server after -- is a positional argument, not a flag. It must not
	// replace the valid default and make the command fail validation.
	if err := validateCLIServerArgs([]string{"note", "--", "-server", "file:///tmp/x"}); err != nil {
		t.Fatalf("arguments after -- must be ignored: %v", err)
	}
}

func TestCLICommandsValidationAndFlagErrors(t *testing.T) {
	_, sa := newTestServer(t)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"search bad filter", append([]string{"search", "-created-after", "bad", "query"}, sa...), "invalid timestamp"},
		{"list bad filter", append([]string{"list", "-metadata", "null"}, sa...), "-metadata"},
		{"write invalid frontmatter", append([]string{"write", "-title", "T", "-frontmatter", `{"x"`}, sa...), "-frontmatter"},
		{"history missing id", append([]string{"history"}, sa...), "usage: engram history"},
		{"restore missing id", append([]string{"restore"}, sa...), "usage: engram restore"},
		{"restore negative", []string{"restore", "-revision", "-1", "id"}, "must not be negative"},
		{"export bad format", append([]string{"export", "-format", "yaml"}, sa...), "-format"},
		{"export filters with id", append([]string{"export", "-id", "x", "-project", "p"}, sa...), "cannot be combined"},
		{"export revision without id", append([]string{"export", "-revision", "2"}, sa...), "requires -id"},
		{"import bad format", append([]string{"import", "-file", "x", "-format", "yaml"}, sa...), "-format"},
		{"import missing file", append([]string{"import"}, sa...), "usage: engram import"},
		{"import unreadable file", append([]string{"import", "-file", filepath.Join(t.TempDir(), "missing")}, sa...), "error:"},
		{"tombstones negative", append([]string{"tombstones", "-limit", "-1"}, sa...), "must not be negative"},
		{"purge bad time", []string{"purge-history", "-before", "yesterday"}, "RFC3339"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, code := runCLIForTest(t, tc.args)
			if code == 0 || !strings.Contains(out, tc.want) {
				t.Fatalf("code=%d out=%q, want substring %q", code, out, tc.want)
			}
		})
	}
}

func TestCLIHistoryRevisionAndListPagination(t *testing.T) {
	var sawHistory, sawRevision, sawPage bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/notes/n/history":
			sawHistory = true
			_ = json.NewEncoder(w).Encode([]core.Revision{{NoteID: "n", Revision: 2, Op: core.RevisionUpdate}})
		case "/api/notes/n/history/2":
			sawRevision = true
			_ = json.NewEncoder(w).Encode(core.Revision{NoteID: "n", Revision: 2, Op: core.RevisionUpdate})
		case "/api/notes":
			sawPage = true
			if r.URL.Query().Get("cursor") != "next" {
				t.Errorf("cursor = %q", r.URL.Query().Get("cursor"))
			}
			_ = json.NewEncoder(w).Encode(core.NotePage{
				Notes:      []core.Note{{ID: "n", Title: "N"}},
				NextCursor: "later",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	sa := []string{"-server", srv.URL}

	out, code := runCLIForTest(t, append([]string{"history"}, append(sa, "n")...))
	if code != 0 || !sawHistory || !strings.Contains(out, `"revision": 2`) {
		t.Fatalf("history: code=%d out=%s", code, out)
	}
	out, code = runCLIForTest(t, append([]string{"history", "-revision", "2"}, append(sa, "n")...))
	if code != 0 || !sawRevision || !strings.Contains(out, `"revision": 2`) {
		t.Fatalf("revision: code=%d out=%s", code, out)
	}
	out, code = runCLIForTest(t, append([]string{"list", "-cursor", "next"}, sa...))
	if code != 0 || !sawPage || !strings.Contains(out, `"next_cursor": "later"`) {
		t.Fatalf("paginated list: code=%d out=%s", code, out)
	}
}

func TestCLIImportFromStdin(t *testing.T) {
	old := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.WriteString(`{"id":"stdin-note"}` + "\n")
	_ = w.Close()
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = old; _ = r.Close() })

	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/import" {
			http.NotFound(w, r)
			return
		}
		b, _ := ioReadAll(r)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"imported":1}`))
	}))
	defer srv.Close()
	out, code := runCLIForTest(t, []string{"import", "-file", "-", "-dry-run", "-policy", "fail", "-server", srv.URL})
	if code != 0 || !strings.Contains(out, `"imported": 1`) || !strings.Contains(gotBody, "stdin-note") {
		t.Fatalf("stdin import: code=%d out=%s body=%q", code, out, gotBody)
	}
}

func TestExportToErrorAndSpecialFiles(t *testing.T) {
	ctx := context.Background()
	t.Run("failing writer leaves no temp files", func(t *testing.T) {
		dir := t.TempDir()
		c := cliclient.New("http://127.0.0.1:1").WithTimeout(time.Second)
		if err := exportTo(ctx, c, cliclient.ExportOptions{}, filepath.Join(dir, "out.jsonl"), &bytes.Buffer{}); err == nil {
			t.Fatal("expected export error")
		}
		entries, _ := os.ReadDir(dir)
		if len(entries) != 0 {
			t.Fatalf("temporary exports left behind: %v", entries)
		}
	})

	t.Run("existing file replaced only after success", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "out.jsonl")
		if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		c := cliclient.New("http://127.0.0.1:1").WithTimeout(time.Second)
		if err := exportTo(ctx, c, cliclient.ExportOptions{}, path, &bytes.Buffer{}); err == nil {
			t.Fatal("expected export error")
		}
		if got, _ := os.ReadFile(path); string(got) != "old" {
			t.Fatalf("previous export was destroyed: %q", got)
		}
	})

	t.Run("non-regular destination", func(t *testing.T) {
		c := cliclient.New("http://127.0.0.1:1").WithTimeout(time.Second)
		if err := exportTo(ctx, c, cliclient.ExportOptions{}, os.DevNull, &bytes.Buffer{}); err == nil {
			t.Fatal("expected export error")
		}
	})
}

func TestReadCLIBodyReadError(t *testing.T) {
	if _, err := readCLIBody(errReader{}); err == nil {
		t.Fatal("expected reader error")
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func ioReadAll(r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(r.Body)
	return b, err
}

func TestCLIHelpCommands(t *testing.T) {
	for _, name := range []string{"help", "--help", "-h"} {
		out, code := runCLIForTest(t, []string{name})
		if code != 0 || !strings.Contains(out, "engram: memory service") {
			t.Fatalf("%s: code=%d out=%q", name, code, out)
		}
	}
}
