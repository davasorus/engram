package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestNoteCursorRoundTrip(t *testing.T) {
	want := NoteCursor{Updated: time.Date(2026, 12, 24, 1, 2, 3, 4, time.UTC), ID: "project/note"}
	token := EncodeCursor(want)
	if token == "" || strings.ContainsAny(token, "+/=") {
		t.Fatalf("cursor is not an opaque URL-safe token: %q", token)
	}
	got, err := DecodeCursor(token)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got == nil || got.ID != want.ID || !got.Updated.Equal(want.Updated) {
		t.Fatalf("round trip = %+v, want %+v", got, want)
	}
}

func TestDecodeCursorRejectsMalformedAndInvalidInput(t *testing.T) {
	for _, raw := range []string{"not base64!", "e30", EncodeCursor(NoteCursor{ID: "bad..id", Updated: time.Now()})} {
		if _, err := DecodeCursor(raw); !IsInvalidInput(err) {
			t.Errorf("DecodeCursor(%q) error = %v, want invalid input", raw, err)
		}
	}
	if _, err := DecodeCursor(strings.Repeat("a", 1025)); !IsInvalidInput(err) {
		t.Fatalf("oversized cursor error = %v", err)
	}
	if got, err := DecodeCursor(""); err != nil || got != nil {
		t.Fatalf("empty cursor = %+v, %v", got, err)
	}
}

func TestFilterFromQuery(t *testing.T) {
	values := map[string][]string{
		"project":        {"proj"},
		"tags":           {"one, two"},
		"created_after":  {"2026-01-02T03:04:05Z"},
		"updated_before": {"2026-02-03T04:05:06-07:00"},
		"metadata":       {`{"type":"decision","nested":{"x":1}}`},
	}
	f, err := FilterFromQuery(values)
	if err != nil {
		t.Fatalf("FilterFromQuery: %v", err)
	}
	if f.Project != "proj" || len(f.Tags) != 2 || f.Tags[0] != "one" || f.Tags[1] != "two" {
		t.Fatalf("filter scope/tags = %+v", f)
	}
	if f.CreatedAfter == nil || f.CreatedAfter.Location() != time.UTC {
		t.Fatalf("created_after = %v", f.CreatedAfter)
	}
	if f.UpdatedBefore == nil || f.UpdatedBefore.Format(time.RFC3339) != "2026-02-03T11:05:06Z" {
		t.Fatalf("updated_before = %v", f.UpdatedBefore)
	}
	if f.Metadata["type"] != "decision" || f.Metadata["nested"].(map[string]any)["x"] != float64(1) {
		t.Fatalf("metadata = %#v", f.Metadata)
	}

	for _, bad := range []map[string][]string{
		{"created_after": {"yesterday"}},
		{"metadata": {`[]`}},
		{"metadata": {`null`}},
		{"metadata": {`{`}},
	} {
		if _, err := FilterFromQuery(bad); !IsInvalidInput(err) {
			t.Errorf("FilterFromQuery(%v) error = %v, want invalid input", bad, err)
		}
	}
}

func TestValidateFilter(t *testing.T) {
	after := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	before := after.Add(-time.Hour)
	cases := []NoteFilter{
		{Project: "bad..project"},
		{Tags: []string{""}},
		{CreatedAfter: &after, CreatedBefore: &before},
		{UpdatedAfter: &after, UpdatedBefore: &before},
	}
	for _, f := range cases {
		if err := validateFilter(f); !IsInvalidInput(err) {
			t.Errorf("validateFilter(%+v) = %v, want invalid input", f, err)
		}
	}
	if err := validateFilter(NoteFilter{Project: "ok", Tags: []string{"a"}}); err != nil {
		t.Fatalf("valid filter: %v", err)
	}
}

func TestNoteFilterJSON(t *testing.T) {
	b, err := json.Marshal(NoteFilter{Project: "p", Tags: []string{"a", "b"}})
	if err != nil {
		t.Fatal(err)
	}
	var f NoteFilter
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if f.Project != "p" || len(f.Tags) != 2 {
		t.Fatalf("round trip = %+v", f)
	}
}
