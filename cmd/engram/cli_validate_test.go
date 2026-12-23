package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/davasorus/engram/internal/core"
)

func TestValidateCLIServerArgs(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		env     string
		wantErr bool
	}{
		{name: "default loopback", args: nil},
		{name: "explicit http", args: []string{"-server", "http://localhost:9000"}},
		{name: "explicit https", args: []string{"-server=https://example.com"}},
		{name: "env server", args: nil, env: "https://example.com"},
		{name: "bad scheme", args: []string{"-server", "ftp://example.com"}, wantErr: true},
		{name: "missing host", args: []string{"-server", "http://"}, wantErr: true},
		{name: "bad env", args: nil, env: "file:///tmp/socket", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ENGRAM_CLI_SERVER", tc.env)
			err := validateCLIServerArgs(tc.args)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateCLIServerArgs(%v) = %v, wantErr=%v", tc.args, err, tc.wantErr)
			}
		})
	}
}

func TestRunCLI_BadServerRejectedBeforeDispatch(t *testing.T) {
	var out bytes.Buffer
	code := runCLI(context.Background(), &out, []string{"health", "-server", "file:///etc/passwd"})
	if code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	if !strings.Contains(out.String(), "scheme must be http or https") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestReadCLIBody(t *testing.T) {
	body, err := readCLIBody(strings.NewReader("hello"))
	if err != nil || string(body) != "hello" {
		t.Fatalf("body=%q err=%v", body, err)
	}
	if _, err := readCLIBody(strings.NewReader(strings.Repeat("x", core.MaxBodyLen+1))); err == nil {
		t.Fatal("expected oversized body to be rejected")
	}
}
