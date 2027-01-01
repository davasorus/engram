package core

import (
	"strings"
	"testing"
)

func TestSplitNoteChunksHeadingSections(t *testing.T) {
	body := "intro text\n\n# First\nfirst body\n\n## Second\nsecond body"
	chunks := SplitNoteChunks(body)
	if len(chunks) != 3 {
		t.Fatalf("chunks = %d, want 3: %+v", len(chunks), chunks)
	}
	if chunks[0].Heading != "" || !strings.Contains(chunks[0].Text, "intro") {
		t.Fatalf("intro chunk = %+v", chunks[0])
	}
	if chunks[1].Heading != "First" || !strings.Contains(chunks[1].Text, "first body") {
		t.Fatalf("first chunk = %+v", chunks[1])
	}
	if chunks[2].Heading != "Second" || !strings.Contains(chunks[2].Text, "second body") {
		t.Fatalf("second chunk = %+v", chunks[2])
	}
	for i := range chunks {
		if chunks[i].Ordinal != i {
			t.Fatalf("ordinal = %d, want %d", chunks[i].Ordinal, i)
		}
	}
}

func TestSplitNoteChunksSplitsLongSection(t *testing.T) {
	// A long section must be split into bounded pieces even without headings.
	long := strings.Repeat("alpha beta gamma delta ", 200)
	chunks := SplitNoteChunks(long)
	if len(chunks) < 2 {
		t.Fatalf("chunks = %d, want multiple", len(chunks))
	}
	for _, c := range chunks {
		if len([]rune(c.Text)) > ChunkTargetRunes+len(" ") {
			// Allow a trailing space after a boundary marker; anything more
			// indicates the target was not respected.
			t.Fatalf("chunk length = %d > target %d", len([]rune(c.Text)), ChunkTargetRunes)
		}
	}
}

func TestSplitNoteChunksEmptyAndWhitespace(t *testing.T) {
	if got := SplitNoteChunks("  \n "); len(got) != 0 {
		t.Fatalf("whitespace chunks = %+v", got)
	}
}

func TestChunkContentIncludesHeadingAndTitle(t *testing.T) {
	c := NoteChunk{Heading: "Deployment", Text: "Run the migration first."}
	got := c.ChunkContent("Runbook")
	for _, want := range []string{"Runbook", "Deployment", "Run the migration first."} {
		if !strings.Contains(got, want) {
			t.Fatalf("ChunkContent() = %q, want %q", got, want)
		}
	}
}

func TestSplitPointPrefersWordBoundary(t *testing.T) {
	text := strings.Repeat("word ", 100)
	cut := splitPoint(text, 40)
	if cut == 0 || cut > 41 {
		t.Fatalf("splitPoint = %d, want boundary near 40", cut)
	}
	if got := string([]rune(text)[:cut]); strings.TrimSpace(got) == "" {
		t.Fatal("splitPoint returned an empty prefix")
	}
}

func TestSplitNoteChunksIgnoresHeadingsInsideFencedCode(t *testing.T) {
	body := "# Real\ntext\n\n```sh\n# not a heading\necho ok\n```\n\n## Next\nnext"
	chunks := SplitNoteChunks(body)
	if len(chunks) != 2 {
		t.Fatalf("chunks = %d, want 2: %+v", len(chunks), chunks)
	}
	if chunks[0].Heading != "Real" || !strings.Contains(chunks[0].Text, "# not a heading") {
		t.Fatalf("fenced line split the section: %+v", chunks[0])
	}
	if chunks[1].Heading != "Next" {
		t.Fatalf("second heading = %q, want Next", chunks[1].Heading)
	}

	tilde := "~~~md\n# hidden\n~~~\n# Shown\nbody"
	chunks = SplitNoteChunks(tilde)
	if len(chunks) != 2 || chunks[0].Heading != "" || !strings.Contains(chunks[0].Text, "# hidden") {
		t.Fatalf("tilde fence chunks = %+v", chunks)
	}
}

func TestChunkVectorTextAndMarkdownHeading(t *testing.T) {
	for in, want := range map[string]string{
		"# Title":       "Title",
		"### Deep":      "Deep",
		"## Trim ##":    "Trim",
		"####### no":    "",
		"#nospace":      "",
		"text # no":     "",
		"":              "",
		"    ## Indent": "",
	} {
		got, ok := MarkdownHeading(in)
		if want == "" {
			if ok {
				t.Errorf("markdownHeading(%q) = %q, true; want false", in, got)
			}
			continue
		}
		if !ok || got != want {
			t.Errorf("markdownHeading(%q) = %q, %v; want %q, true", in, got, ok, want)
		}
	}
}

func TestSplitNoteChunksPreservesHashInHeading(t *testing.T) {
	if got, ok := MarkdownHeading("## C#"); !ok || got != "C#" {
		t.Fatalf("markdownHeading(C#) = %q, %v", got, ok)
	}
	if got, ok := MarkdownHeading("## Done ##"); !ok || got != "Done" {
		t.Fatalf("markdownHeading(Done ##) = %q, %v", got, ok)
	}
}
