package web

import (
	"net/url"
	"testing"
	"time"
)

func TestWebFilterFromQueryAcceptsDatetimeLocalAsUTC(t *testing.T) {
	values := url.Values{
		"created_after":  {"2026-01-02T03:04"},
		"updated_before": {"2026-02-03T04:05:06"},
	}
	filter, normalized, err := webFilterFromQuery(values)
	if err != nil {
		t.Fatalf("webFilterFromQuery: %v", err)
	}
	wantCreated := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	wantUpdated := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	if filter.CreatedAfter == nil || !filter.CreatedAfter.Equal(wantCreated) {
		t.Errorf("CreatedAfter = %v, want %v", filter.CreatedAfter, wantCreated)
	}
	if filter.UpdatedBefore == nil || !filter.UpdatedBefore.Equal(wantUpdated) {
		t.Errorf("UpdatedBefore = %v, want %v", filter.UpdatedBefore, wantUpdated)
	}
	if got := normalized.Get("created_after"); got != "2026-01-02T03:04:00Z" {
		t.Errorf("normalized created_after = %q", got)
	}
	// The caller's values must not be mutated in place.
	if got := values.Get("created_after"); got != "2026-01-02T03:04" {
		t.Errorf("input was mutated: %q", got)
	}
}

func TestWebFilterFromQueryRejectsBadTime(t *testing.T) {
	_, _, err := webFilterFromQuery(url.Values{"created_after": {"yesterday"}})
	if err == nil {
		t.Fatal("expected invalid timestamp error")
	}
}

func TestDatetimeLocalValue(t *testing.T) {
	cases := map[string]string{
		"":                       "",
		"2026-01-02T03:04:05Z":   "2026-01-02T03:04:05",
		"2026-01-02T03:04:05+02": "",
		"not-a-time":             "",
	}
	for in, want := range cases {
		if got := datetimeLocalValue(in); got != want {
			t.Errorf("datetimeLocalValue(%q) = %q, want %q", in, got, want)
		}
	}
}
