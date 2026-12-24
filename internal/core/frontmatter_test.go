package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/davasorus/engram/internal/core"
)

func TestFrontmatterFromBodyYAML(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	body := "---\ntype: decision\ntags: [alpha, beta]\n---\n\n# Body\n"

	n, err := e.Write(ctx, core.WriteInput{
		Title: "Frontmatter Note",
		Body:  body,
		Tags:  []string{"caller"},
		Frontmatter: map[string]any{
			"type":   "explicit-should-not-win",
			"owner":  "agent",
			"custom": map[string]any{"nested": true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n.Body != body {
		t.Fatalf("body was not preserved verbatim:\n%q", n.Body)
	}
	if n.Frontmatter["type"] != "decision" {
		t.Fatalf("body frontmatter should win, got %v", n.Frontmatter["type"])
	}
	if n.Frontmatter["owner"] != "agent" {
		t.Fatalf("explicit metadata should fill missing keys, got %v", n.Frontmatter["owner"])
	}
	if got := n.Frontmatter["custom"].(map[string]any)["nested"]; got != true {
		t.Fatalf("nested metadata lost: %#v", n.Frontmatter["custom"])
	}
	if strings.Join(n.Tags, ",") != "alpha,beta" {
		t.Fatalf("frontmatter tags should win, got %v", n.Tags)
	}
	if got := fmt.Sprint(n.Frontmatter["tags"]); got != "[alpha beta]" {
		t.Fatalf("frontmatter tags not mirrored: %#v", n.Frontmatter["tags"])
	}

	stored, err := e.Read(ctx, n.ID)
	if err != nil || stored == nil {
		t.Fatalf("read: %v", err)
	}
	if stored.Frontmatter["owner"] != "agent" || strings.Join(stored.Tags, ",") != "alpha,beta" {
		t.Fatalf("stored metadata mismatch: %+v", stored)
	}
	if len(stored.Warnings) != 0 {
		t.Fatalf("warnings should be response-only, got %v", stored.Warnings)
	}
}

func TestFrontmatterExplicitTagsAndTimestampNormalization(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	n, err := e.Write(ctx, core.WriteInput{
		Title: "Explicit metadata",
		Body:  "body",
		Frontmatter: map[string]any{
			"tags":   []any{"one", "two"},
			"when":   "2026-01-01",
			"nested": map[string]any{"number": 3},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(n.Tags, ",") != "one,two" {
		t.Fatalf("explicit frontmatter tags: %v", n.Tags)
	}
	if n.Frontmatter["when"] != "2026-01-01" {
		t.Fatalf("explicit metadata changed unexpectedly: %#v", n.Frontmatter["when"])
	}
	// Re-marshal simulates the JSONB round trip.
	if _, err := json.Marshal(n.Frontmatter); err != nil {
		t.Fatalf("frontmatter not JSON-compatible: %v", err)
	}
}

func TestFrontmatterYAMLTimestampNormalizedForJSONB(t *testing.T) {
	e := newEngine(t)
	n, err := e.Write(context.Background(), core.WriteInput{
		Title: "YAML timestamp",
		Body:  "---\nwhen: 2026-01-01\n---\nbody",
	})
	if err != nil {
		t.Fatal(err)
	}
	if n.Frontmatter["when"] != "2026-01-01T00:00:00Z" {
		t.Fatalf("YAML timestamp not normalized for JSONB: %#v", n.Frontmatter["when"])
	}
	if _, err := json.Marshal(n.Frontmatter); err != nil {
		t.Fatalf("frontmatter not JSON-compatible: %v", err)
	}
}

func TestFrontmatterFirstClassTagsWinOverExplicitMetadata(t *testing.T) {
	e := newEngine(t)
	n, err := e.Write(context.Background(), core.WriteInput{
		Title:       "Tag precedence",
		Tags:        []string{"first-class"},
		Frontmatter: map[string]any{"tags": []any{"metadata"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(n.Tags, ",") != "first-class" {
		t.Fatalf("explicit tags should win over explicit frontmatter tags: %v", n.Tags)
	}
}

func TestFrontmatterEmptyFirstClassTagsDoesNotBlockMetadataTags(t *testing.T) {
	e := newEngine(t)
	n, err := e.Write(context.Background(), core.WriteInput{
		Title:       "Empty tags",
		Tags:        []string{},
		Frontmatter: map[string]any{"tags": []any{"metadata"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(n.Tags, ",") != "metadata" {
		t.Fatalf("explicit frontmatter tags should apply: %v", n.Tags)
	}
}

func TestFrontmatterExplicitEmptyBodyTagsClearTags(t *testing.T) {
	e := newEngine(t)
	n, err := e.Write(context.Background(), core.WriteInput{
		Title:       "Empty body tags",
		Body:        "---\ntags: []\n---\nbody",
		Tags:        []string{"caller"},
		Frontmatter: map[string]any{"tags": []any{"metadata"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Tags) != 0 {
		t.Fatalf("explicit empty body tags should clear tags: %v", n.Tags)
	}
	if _, ok := n.Frontmatter["tags"]; ok {
		t.Fatalf("empty body tags should not fall back to metadata: %#v", n.Frontmatter)
	}
}

func TestFrontmatterInvalidBodyYAMLWarnsAndPreservesBody(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	body := "---\ninvalid: [yaml\n---\nbody\n"

	n, err := e.Write(ctx, core.WriteInput{Title: "Invalid FM", Body: body})
	if err != nil {
		t.Fatalf("invalid YAML must not fail write: %v", err)
	}
	if n.Body != body {
		t.Fatalf("body changed: %q", n.Body)
	}
	if len(n.Frontmatter) != 0 {
		t.Fatalf("invalid body YAML should not populate metadata: %#v", n.Frontmatter)
	}
	if len(n.Warnings) == 0 || !strings.Contains(n.Warnings[0], "invalid frontmatter YAML") {
		t.Fatalf("expected metadata warning, got %v", n.Warnings)
	}

	stored, _ := e.Read(ctx, n.ID)
	if stored.Body != body {
		t.Fatalf("stored body changed: %q", stored.Body)
	}
}

func TestFrontmatterCRLFAndNoFinalNewline(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	cases := []string{
		"---\r\ntype: decision\r\ntags: [x]\r\n---\r\nbody\r\n",
		"---\ntype: decision\n---\nbody without final newline",
		"---\ntitle: x\n---",
	}
	for i, body := range cases {
		n, err := e.Write(ctx, core.WriteInput{Title: fmt.Sprintf("Case %d", i), Body: body})
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		if n.Body != body {
			t.Fatalf("case %d body not byte-lossless: %q", i, n.Body)
		}
		if n.Frontmatter["type"] != "decision" && i < 2 {
			t.Fatalf("case %d frontmatter missing: %#v", i, n.Frontmatter)
		}
	}
}

func TestFrontmatterInvalidTagsRejected(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	_, err := e.Write(ctx, core.WriteInput{
		Title:       "Bad explicit tags",
		Frontmatter: map[string]any{"tags": []any{map[string]any{"x": 1}}},
	})
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected invalid input, got %v", err)
	}

	_, err = e.Write(ctx, core.WriteInput{
		Title: "Bad body tags",
		Body:  "---\ntags: [valid, {nested: no}]\n---\nbody",
	})
	if err != nil {
		t.Fatalf("invalid body tags must not fail write: %v", err)
	}
	written, err := e.Write(ctx, core.WriteInput{
		Title: "Bad body tags",
		Body:  "---\ntags: [valid, {nested: no}]\n---\nbody",
	})
	if err != nil {
		t.Fatalf("repeat invalid-body-tags write: %v", err)
	}
	if len(written.Warnings) == 0 || !strings.Contains(written.Warnings[0], "frontmatter tags") {
		t.Fatalf("expected invalid tags warning, got %v", written.Warnings)
	}
	if len(written.Tags) != 0 {
		t.Fatalf("invalid body tags should not become first-class tags: %v", written.Tags)
	}
	bodyNote, err := e.Read(ctx, "bad-body-tags")
	if err != nil || bodyNote == nil {
		t.Fatalf("read invalid-body-tags note: %v", err)
	}
	if len(bodyNote.Warnings) != 0 {
		t.Fatalf("warnings should be response-only, got %v", bodyNote.Warnings)
	}
	if _, ok := bodyNote.Frontmatter["tags"]; ok {
		t.Fatalf("invalid body tags should not be stored: %#v", bodyNote.Frontmatter)
	}
}

func TestFrontmatterTagsStringForm(t *testing.T) {
	e := newEngine(t)
	n, err := e.Write(context.Background(), core.WriteInput{
		Title: "String tags",
		Body:  "---\ntags: solo\n---\nbody",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Tags) != 1 || n.Tags[0] != "solo" {
		t.Fatalf("string tag: %v", n.Tags)
	}
}

func TestFrontmatterPatchKeepsMetadataInSync(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()

	n, err := e.Write(ctx, core.WriteInput{
		Title: "Patch metadata",
		Body:  "---\ntype: old\ntags: [x]\n---\nold body",
		Frontmatter: map[string]any{
			"owner": "agent",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := e.Patch(ctx, n.ID, "type: old", "type: new")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Frontmatter["type"] != "new" {
		t.Fatalf("patch did not reparse frontmatter: %#v", updated.Frontmatter)
	}
	if updated.Frontmatter["owner"] != "agent" {
		t.Fatalf("patch dropped explicit metadata: %#v", updated.Frontmatter)
	}
	updated, err = e.Patch(ctx, n.ID, "tags: [x]", "tags: [y]")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(updated.Tags, ",") != "y" {
		t.Fatalf("patch did not refresh tags: %v", updated.Tags)
	}

	// Removing body metadata must not let the old persisted values return
	// through the explicit metadata used by Patch.
	updated, err = e.Patch(ctx, n.ID, "type: new\ntags: [y]\n", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := updated.Frontmatter["type"]; ok {
		t.Fatalf("removed body key was resurrected: %#v", updated.Frontmatter)
	}
	if _, ok := updated.Frontmatter["tags"]; ok {
		t.Fatalf("removed body tags were resurrected: %#v", updated.Frontmatter)
	}
	if len(updated.Tags) != 0 {
		t.Fatalf("removed body tags remained first-class tags: %v", updated.Tags)
	}
	if updated.Frontmatter["owner"] != "agent" {
		t.Fatalf("unrelated explicit metadata should survive: %#v", updated.Frontmatter)
	}
}

func TestFrontmatterRejectsNonJSONValues(t *testing.T) {
	e := newEngine(t)
	_, err := e.Write(context.Background(), core.WriteInput{
		Title:       "Bad metadata",
		Frontmatter: map[string]any{"bad": func() {}},
	})
	if !core.IsInvalidInput(err) {
		t.Fatalf("expected invalid input for non-JSON metadata, got %v", err)
	}
}

func TestFrontmatterReplacesTagsFromPreviousBody(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	n, err := e.Write(ctx, core.WriteInput{
		Title: "Changing tags",
		Body:  "---\ntags: [old]\n---\nbody",
	})
	if err != nil {
		t.Fatal(err)
	}
	n, err = e.Write(ctx, core.WriteInput{
		ID:    n.ID,
		Title: n.Title,
		Body:  "body",
		Tags:  []string{"new"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(n.Tags, ",") != "new" {
		t.Fatalf("old body tags should not leak into replacement write: %v", n.Tags)
	}
	if _, ok := n.Frontmatter["tags"]; !ok {
		t.Fatalf("new tags should be mirrored: %#v", n.Frontmatter)
	}
}
