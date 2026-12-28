package store

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestRetryableOpen(t *testing.T) {
	_, parseErr := pgconn.ParseConfig("postgres://host:notaport/db")
	if parseErr == nil {
		t.Fatal("expected a parse error")
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"malformed DSN", fmt.Errorf("open: %w", parseErr), false},
		{"bad password", fmt.Errorf("open: %w", &pgconn.PgError{Code: "28P01"}), false},
		{"database starting", &pgconn.PgError{Code: "57P03"}, true},
		{"network", errors.New("connection refused"), true},
	} {
		if got := RetryableOpen(tc.err); got != tc.want {
			t.Errorf("%s: RetryableOpen = %v, want %v", tc.name, got, tc.want)
		}
	}
}
