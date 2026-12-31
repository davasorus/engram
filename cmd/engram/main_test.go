package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/davasorus/engram/internal/core"
)

func TestRedactDSN_HidesPassword(t *testing.T) {
	in := "postgres://engram:supersecret@localhost:5432/engram?sslmode=disable"
	got := redactDSN(in)
	if strings.Contains(got, "supersecret") {
		t.Fatalf("redactDSN leaked the password: %q", got)
	}
	if !strings.Contains(got, "engram:REDACTED@") {
		t.Fatalf("redactDSN did not mask as expected: %q", got)
	}
}

func TestRedactDSN_NoPasswordIsNoOp(t *testing.T) {
	in := "postgres://engram@localhost:5432/engram?sslmode=disable"
	got := redactDSN(in)
	if got != in {
		t.Fatalf("redactDSN changed a DSN with no password: got %q, want %q", got, in)
	}
}

func TestRedactDSN_InvalidURLPassesThrough(t *testing.T) {
	// Not a real scenario in practice (resolveDSN always produces a valid
	// URL), but redactDSN must not panic or drop the value if it's ever
	// handed something unparseable — logging is not the place to crash.
	in := "not a url at all"
	got := redactDSN(in)
	if got != in {
		t.Fatalf("redactDSN(invalid) = %q, want unchanged %q", got, in)
	}
}

func TestDeployHint(t *testing.T) {
	if deployHint == "" {
		t.Fatal("deployHint must not be empty")
	}
	for _, need := range []string{"ENGRAM_DSN", "ENGRAM_DB_HOST", "ENGRAM_EMBED_URL", "github.com/davasorus/engram"} {
		if !strings.Contains(deployHint, need) {
			t.Fatalf("deployHint missing required text %q", need)
		}
	}
}

func TestRunHealthcheck_Success(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Extract just the port from the httptest URL (e.g. "http://127.0.0.1:12345")
	// and pass it as ":port" so runHealthcheck can prepend "127.0.0.1".
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	code := runHealthcheck(":" + u.Port())
	if code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
}

func TestRunHealthcheck_Failure(t *testing.T) {
	code := runHealthcheck(":1")
	if code != 1 {
		t.Fatalf("expected exit 1 for unreachable server, got %d", code)
	}
}

func TestRunHealthcheck_NonOKStatus(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	code := runHealthcheck(":" + host)
	if code != 1 {
		t.Fatalf("expected exit 1 for non-200 status, got %d", code)
	}
}

func TestHealthcheckHost(t *testing.T) {
	cases := map[string]string{
		":8088":              "127.0.0.1:8088",
		"127.0.0.1:8088":     "127.0.0.1:8088",
		"0.0.0.0:8088":       "127.0.0.1:8088",
		"[::]:8088":          "127.0.0.1:8088",
		"localhost:8088":     "localhost:8088",
		"192.168.1.10:8088":  "192.168.1.10:8088",
		"engram.example:443": "engram.example:443",
	}
	for in, want := range cases {
		if got := healthcheckHost(in); got != want {
			t.Errorf("healthcheckHost(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSanitizeLog(t *testing.T) {
	in := "/api/notes/x\n2026-12-23 INFO forged\r"
	got := sanitizeLog(in)
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("control characters survived: %q", got)
	}
	if !strings.Contains(got, "?2026-12-23 INFO forged?") {
		t.Fatalf("unexpected sanitized output: %q", got)
	}
}

func TestLogRequests_Middleware(t *testing.T) {
	var logged bool
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logged = true
		w.WriteHeader(http.StatusOK)
	})
	middleware := logRequests(inner)

	req := httptest.NewRequest("GET", "/api/health", nil)
	rec := httptest.NewRecorder()
	middleware.ServeHTTP(rec, req)

	if !logged {
		t.Fatal("logRequests did not call the inner handler")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, rec.Code)
	}
}

func TestCLI_Reembed(t *testing.T) {
	_, sa := newTestServer(t)
	if _, code := runCLIForTest(t, append([]string{"write", "-title", "ReembedTarget", "-id", "reembed-note"}, sa...)); code != 0 {
		t.Fatalf("setup write failed")
	}
	out, code := runCLIForTest(t, append([]string{"reembed"}, sa...))
	if code != 0 {
		t.Fatalf("reembed: code=%d out=%s", code, out)
	}
	if !strings.Contains(out, "reembedded") {
		t.Fatalf("unexpected output: %s", out)
	}
}

func TestCLI_Reembed_FullFlag(t *testing.T) {
	_, sa := newTestServer(t)
	if _, code := runCLIForTest(t, append([]string{"write", "-title", "FullReembed", "-id", "full-note"}, sa...)); code != 0 {
		t.Fatalf("setup write failed")
	}
	out, code := runCLIForTest(t, append([]string{"reembed", "-full"}, sa...))
	if code != 0 {
		t.Fatalf("reembed -full: code=%d out=%s", code, out)
	}
	if !strings.Contains(out, "reembedded") {
		t.Fatalf("unexpected output: %s", out)
	}
}

func TestCLI_Stats(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append([]string{"stats"}, sa...))
	if code != 0 {
		t.Fatalf("stats: code=%d out=%s", code, out)
	}
	if !strings.Contains(out, `"total_notes"`) {
		t.Fatalf("stats output missing total_notes: %s", out)
	}
}

func TestCLI_Health_ServerDown(t *testing.T) {
	out, code := runCLIForTest(t, []string{"health", "-server", "http://localhost:1"})
	if code == 0 {
		t.Fatalf("expected non-zero exit for unreachable server, got 0")
	}
	if !strings.Contains(out, "error:") {
		t.Fatalf("expected an error message, got: %s", out)
	}
}

func TestCLI_Get_NotFound(t *testing.T) {
	_, sa := newTestServer(t)
	out, code := runCLIForTest(t, append(append([]string{"get"}, sa...), "nonexistent-id"))
	if code == 0 {
		t.Fatalf("expected non-zero exit for missing note, got 0")
	}
	if !strings.Contains(out, "error:") {
		t.Fatalf("expected an error message, got: %s", out)
	}
}

func TestCLI_Delete_Error(t *testing.T) {
	out, code := runCLIForTest(t, []string{"delete", "-server", "http://localhost:1", "any-id"})
	if code == 0 {
		t.Fatalf("expected non-zero exit for server error, got 0")
	}
	if !strings.Contains(out, "error:") {
		t.Fatalf("expected an error message, got: %s", out)
	}
}

func TestCLI_Links_Error(t *testing.T) {
	out, code := runCLIForTest(t, []string{"links", "-server", "http://localhost:1", "any-id"})
	if code == 0 {
		t.Fatalf("expected non-zero exit for server error, got 0")
	}
	if !strings.Contains(out, "error:") {
		t.Fatalf("expected an error message, got: %s", out)
	}
}

func TestCLI_Suggest_Error(t *testing.T) {
	out, code := runCLIForTest(t, []string{"suggest", "-server", "http://localhost:1", "any-id"})
	if code == 0 {
		t.Fatalf("expected non-zero exit for server error, got 0")
	}
	if !strings.Contains(out, "error:") {
		t.Fatalf("expected an error message, got: %s", out)
	}
}

func TestCLIWritersPrintJSONUsesConfiguredStderr(t *testing.T) {
	var out, errOut bytes.Buffer
	w := cliWriters{out: &out, errOut: &errOut}
	if code := w.printJSON(make(chan int)); code != 1 {
		t.Fatalf("code=%d, want 1", code)
	}
	if out.Len() != 0 || !strings.Contains(errOut.String(), "error:") {
		t.Fatalf("stdout=%q stderr=%q", out.String(), errOut.String())
	}
}

func TestCLI_PrintJSON_ErrorPath(t *testing.T) {
	badWriter := &errorWriter{}
	code := cliPrintJSON(badWriter, map[string]string{"key": "value"})
	if code != 1 {
		t.Fatalf("expected exit 1 for encode error, got %d", code)
	}
}

type purgeRecorder struct {
	*memStore
	mu     sync.Mutex
	calls  int
	before time.Time
}

func newPurgeRecorder() *purgeRecorder { return &purgeRecorder{memStore: newMem()} }

func (s *purgeRecorder) PurgeRevisions(_ context.Context, before time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.before = before
	return 1, nil
}

func (s *purgeRecorder) snapshot() (int, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, s.before
}

const purgeRecorderTestRetention = 24 * time.Hour

func TestHistoryRetentionInterval(t *testing.T) {
	cases := []struct {
		retention time.Duration
		want      time.Duration
	}{
		{time.Minute, time.Minute},
		{4 * time.Hour, time.Hour},
		{30 * 24 * time.Hour, 24 * time.Hour},
	}
	for _, tc := range cases {
		if got := historyRetentionInterval(tc.retention); got != tc.want {
			t.Errorf("historyRetentionInterval(%s) = %s, want %s", tc.retention, got, tc.want)
		}
	}
}

func TestRunHistoryRetentionPurgesImmediately(t *testing.T) {
	st := newPurgeRecorder()
	eng := core.NewEngine(st, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runHistoryRetention(ctx, eng, purgeRecorderTestRetention)
		close(done)
	}()
	deadline := time.Now().Add(time.Second)
	for {
		calls, _ := st.snapshot()
		if calls > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	calls, before := st.snapshot()
	if calls != 1 {
		t.Fatalf("purge calls = %d, want 1", calls)
	}
	want := time.Now().Add(-purgeRecorderTestRetention)
	if delta := before.Sub(want); delta < -time.Second || delta > time.Second {
		t.Fatalf("purge cutoff = %s, want about %s", before, want)
	}
	cancel()
	<-done
}

func TestRunHistoryRetentionStopsOnContextCancel(t *testing.T) {
	st := newPurgeRecorder()
	eng := core.NewEngine(st, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		runHistoryRetention(ctx, eng, time.Hour)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("retention loop did not stop")
	}
}

// errorWriter is an io.Writer that always returns an error.
type errorWriter struct{}

func (*errorWriter) Write(p []byte) (int, error) {
	return 0, fmt.Errorf("write error")
}
