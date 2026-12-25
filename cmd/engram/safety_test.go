package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedactDSNForms(t *testing.T) {
	for _, dsn := range []string{
		"postgres://u:hunter2@db/engram",
		"postgres://u@db/engram?password=hunter2&sslmode=disable",
		"host=db user=u password=hunter2 dbname=engram",
		"host=db password = hunter2 dbname=engram",
		`host=db password='hunter2 with \' quote' dbname=engram`,
		"host=db sslpassword=hunter2",
	} {
		got := redactDSN(dsn)
		if strings.Contains(got, "hunter2") || strings.Contains(got, "quote") {
			t.Errorf("password leaked: %s", got)
		}
		if !strings.Contains(got, "REDACTED") || !strings.Contains(got, "db") {
			t.Errorf("unexpected redaction: %s", got)
		}
	}
}

func TestExportKeepsPreviousFileOnFailure(t *testing.T) {
	fail := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail {
			http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("new\n"))
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "backup.jsonl")
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"export", "-server", srv.URL, "-output", path}
	for _, want := range []string{"old\n", "new\n"} {
		var out bytes.Buffer
		if code := runCLI(context.Background(), &out, args); (code != 0) != fail {
			t.Fatalf("exit code %d, output %s", code, out.String())
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("file=%q err=%v, want %q", got, err, want)
		}
		fail = false
	}
	if left, _ := filepath.Glob(path + ".partial-*"); len(left) != 0 {
		t.Fatalf("temporary files left behind: %v", left)
	}
}
