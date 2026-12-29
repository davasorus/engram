package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/davasorus/engram/internal/cliclient"
)

// runOnTerminal runs a subcommand as if a person were at a terminal, typing
// input in answer to any prompt.
func runOnTerminal(t *testing.T, input string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	previous := cliTerminal
	cliTerminal = func(io.Writer) bool { return true }
	t.Cleanup(func() { cliTerminal = previous })
	var out, errOut bytes.Buffer
	w := cliWriters{out: &out, errOut: &errOut, in: strings.NewReader(input)}
	code = cliCommands[args[0]](context.Background(), w, args[1:])
	return out.String(), errOut.String(), code
}

func writeTestNote(t *testing.T, server, title, body string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "body.md")
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatalf("write body file: %v", err)
	}
	out, code := runCLIForTest(t, []string{"write", "-server", server, "-title", title, "-tags", "a,b", "-project", "proj", "-body-file", file})
	if code != 0 {
		t.Fatalf("write: code=%d out=%s", code, out)
	}
}

func TestCLI_TerminalOutput(t *testing.T) {
	server, _ := newTestServer(t)
	body := strings.Repeat("long body ", 40)
	writeTestNote(t, server, "Terminal Note", body)

	out, errOut, code := runOnTerminal(t, "", "get", "-server", server, "proj/terminal-note")
	if code != 0 || !strings.Contains(out, "ID:      proj/terminal-note") || !strings.Contains(out, "Tags:    a, b") {
		t.Fatalf("get: code=%d out=%s err=%s", code, out, errOut)
	}
	if !strings.Contains(out, body) {
		t.Fatalf("get must not truncate the body: %s", out)
	}

	for _, args := range [][]string{
		{"list", "-server", server},
		{"list", "-server", server, "-paginate"},
	} {
		out, errOut, code = runOnTerminal(t, "", args...)
		if code != 0 || !strings.Contains(out, "TITLE") || !strings.Contains(out, "Terminal Note") {
			t.Fatalf("%v: code=%d out=%s err=%s", args, code, out, errOut)
		}
		if strings.Contains(out, body) {
			t.Fatalf("%v: table must truncate the body: %s", args, out)
		}
	}

	out, _, code = runOnTerminal(t, "", "get", "-json", "-server", server, "proj/terminal-note")
	if code != 0 || !json.Valid([]byte(out)) {
		t.Fatalf("get -json: code=%d out=%s", code, out)
	}
}

func TestCLI_SearchTable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"score":0.5,"kind":"semantic","note":{"id":"n1","title":"Hit"}}]`))
	}))
	defer srv.Close()
	out, errOut, code := runOnTerminal(t, "", "search", "-server", srv.URL, "query")
	if code != 0 || !strings.Contains(out, "SCORE") || !strings.Contains(out, "0.500") {
		t.Fatalf("search: code=%d out=%s err=%s", code, out, errOut)
	}
}

func TestCLI_WriteBodyFileStdin(t *testing.T) {
	server, _ := newTestServer(t)
	var out, errOut bytes.Buffer
	w := cliWriters{out: &out, errOut: &errOut, in: strings.NewReader("body from stdin")}
	code := cliCommands["write"](context.Background(), w,
		[]string{"-server", server, "-title", "From stdin", "-body-file", "-"})
	if code != 0 {
		t.Fatalf("write: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	n, err := cliclient.New(server).Get(context.Background(), "from-stdin")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if n == nil || n.Body != "body from stdin" {
		t.Fatalf("note=%+v", n)
	}
}

func TestCLI_DeleteConfirmation(t *testing.T) {
	server, _ := newTestServer(t)
	writeTestNote(t, server, "Doomed", "body")

	_, errOut, code := runOnTerminal(t, "n\n", "delete", "-server", server, "proj/doomed")
	if code == 0 || !strings.Contains(errOut, "delete cancelled") {
		t.Fatalf("declined delete: code=%d err=%s", code, errOut)
	}
	if out, code := runCLIForTest(t, []string{"get", "-server", server, "proj/doomed"}); code != 0 {
		t.Fatalf("declined delete removed the note: %s", out)
	}

	out, errOut, code := runOnTerminal(t, "y\n", "delete", "-server", server, "proj/doomed")
	if code != 0 || !strings.Contains(out, "deleted proj/doomed") {
		t.Fatalf("confirmed delete: code=%d out=%s err=%s", code, out, errOut)
	}
}

func TestCLI_PurgeConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
		eligible          string
		wantCode, deletes int
	}{
		{name: "declined", input: "n\n", eligible: "2", want: "purge cancelled", wantCode: 1},
		{name: "no answer", input: "", eligible: "2", want: "purge cancelled", wantCode: 1},
		{name: "confirmed", input: "yes\n", eligible: "2", want: `"purged": 2`, deletes: 1},
		{name: "nothing eligible", input: "", eligible: "0", want: "no eligible revisions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deletes := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("purge body: %v", err)
				}
				if body["dry_run"] != true {
					deletes++
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"purged":` + tc.eligible + `}`))
			}))
			defer srv.Close()
			out, errOut, code := runOnTerminal(t, tc.input, "purge-history", "-server", srv.URL, "-before", "2026-01-01T00:00:00Z")
			if code != tc.wantCode || !strings.Contains(out+errOut, tc.want) {
				t.Fatalf("code=%d out=%s err=%s", code, out, errOut)
			}
			if deletes != tc.deletes {
				t.Fatalf("deleting requests = %d, want %d", deletes, tc.deletes)
			}
		})
	}
}

func TestCLI_SubcommandHelpExitsZero(t *testing.T) {
	for name := range cliCommands {
		if name == "help" || name == "--help" || name == "-h" {
			continue
		}
		stdout, stderr, code := runCLIStreamsForTest(t, []string{name, "-h"})
		if code != 0 || stdout != "" || !strings.Contains(stderr, "-server") {
			t.Errorf("%s -h: code=%d stdout=%q stderr=%q", name, code, stdout, stderr)
		}
	}
}
