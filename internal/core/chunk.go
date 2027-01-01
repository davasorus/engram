package core

import "strings"

// ChunkTargetRunes is the approximate per-chunk size. It deliberately uses
// runes rather than a model-specific tokenizer so chunking is deterministic
// and works for any embedding provider. Four runes per token is a rough but
// useful approximation for mixed prose, yielding chunks near 400 tokens.
const ChunkTargetRunes = 1600

// NoteChunk is one derived, searchable section of a note. Chunks are a
// semantic-search index only: notes.body remains the source of truth.
type NoteChunk struct {
	NoteID     string    `json:"note_id"`
	Ordinal    int       `json:"ordinal"`
	Heading    string    `json:"heading,omitempty"`
	Text       string    `json:"text"`
	Vector     []float32 `json:"-"`
	Model      string    `json:"-"`
	Generation int64     `json:"-"`
}

// ChunkContent identifies a chunk's text plus the heading context used when
// embedding it. The note title contributes to every chunk so a section stays
// meaningful when it is retrieved without the rest of the note.
func (c NoteChunk) ChunkContent(title string) string {
	parts := make([]string, 0, 3)
	if strings.TrimSpace(title) != "" {
		parts = append(parts, strings.TrimSpace(title))
	}
	if h := strings.TrimSpace(c.Heading); h != "" && !startsWithHeading(c.Text, h) {
		parts = append(parts, h)
	}
	parts = append(parts, strings.TrimSpace(c.Text))
	return strings.Join(parts, "\n\n")
}

// startsWithHeading reports whether text already begins with the markdown
// heading line, so the heading is not duplicated in embedding input.
func startsWithHeading(text, heading string) bool {
	first := text
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = first[:i]
	}
	parsed, ok := MarkdownHeading(first)
	return ok && parsed == heading
}

// ChunkVectorText is the text sent to the embedding provider for one chunk.
func ChunkVectorText(title string, chunk NoteChunk) string {
	return chunk.ChunkContent(title)
}

type chunkSection struct {
	heading string
	lines   []string
}

// SplitNoteChunks splits body into heading-delimited sections, then splits
// long sections near paragraph, sentence, or word boundaries. Short notes
// produce one chunk. Heading text is retained in every derived chunk.
func SplitNoteChunks(body string) []NoteChunk {
	sections := splitHeadingSections(body)
	var chunks []NoteChunk
	for _, section := range sections {
		text := strings.TrimSpace(strings.Join(section.lines, "\n"))
		if text == "" {
			continue
		}
		for _, piece := range splitChunkText(text, ChunkTargetRunes) {
			piece = strings.TrimSpace(piece)
			if piece == "" {
				continue
			}
			chunks = append(chunks, NoteChunk{
				Ordinal: len(chunks),
				Heading: section.heading,
				Text:    piece,
			})
		}
	}
	if len(chunks) == 0 && strings.TrimSpace(body) != "" {
		chunks = append(chunks, NoteChunk{Ordinal: 0, Text: strings.TrimSpace(body)})
	}
	return chunks
}

func splitHeadingSections(body string) []chunkSection {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	var sections []chunkSection
	current := chunkSection{}
	flush := func() {
		if len(current.lines) == 0 && current.heading == "" {
			return
		}
		sections = append(sections, current)
		current = chunkSection{}
	}
	var fenceChar byte
	var fenceLen int
	for _, line := range lines {
		if fenceChar != 0 {
			current.lines = append(current.lines, line)
			if char, n, rest, ok := fenceLine(line); ok &&
				char == fenceChar && n >= fenceLen && strings.TrimSpace(rest) == "" {
				// Closing fence: the opening info string is not allowed here.
				// Ending the fenced block resumes heading detection.
				fenceChar, fenceLen = 0, 0
			}
			continue
		}
		if char, n, _, ok := fenceLine(line); ok {
			fenceChar, fenceLen = char, n
			current.lines = append(current.lines, line)
			continue
		}
		if heading, ok := MarkdownHeading(line); ok {
			flush()
			current.heading = heading
			current.lines = append(current.lines, line)
			continue
		}
		current.lines = append(current.lines, line)
	}
	flush()
	if len(sections) == 0 {
		return []chunkSection{{lines: lines}}
	}
	return sections
}

// fenceLine recognizes a CommonMark-style backtick or tilde fence. The
// returned rest is everything after the run, so callers can distinguish an
// opening fence (which may carry an info string) from a closing fence (which
// may only contain whitespace).
func fenceLine(line string) (char byte, count int, rest string, ok bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return 0, 0, "", false
	}
	char = trimmed[0]
	for count < len(trimmed) && trimmed[count] == char {
		count++
	}
	if count < 3 {
		return 0, 0, "", false
	}
	return char, count, trimmed[count:], true
}

// MarkdownHeading recognizes ATX headings (# through ######). Setext headings
// are uncommon in notes and are intentionally not guessed at; the body stays
// intact in its section either way.
func MarkdownHeading(line string) (string, bool) {
	// CommonMark permits up to three leading spaces before an ATX heading;
	// four or more makes the line indented code, not a heading.
	indent := 0
	for indent < len(line) && line[indent] == ' ' {
		indent++
	}
	if indent > 3 {
		return "", false
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || trimmed[0] != '#' {
		return "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == '#' {
		n++
	}
	if n > 6 || n == len(trimmed) {
		return "", false
	}
	next := trimmed[n]
	if next != ' ' && next != '\t' {
		return "", false
	}
	heading := strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
	// Strip a CommonMark closing sequence only when it is separated from
	// the heading text by whitespace, so "## C#" keeps its trailing hash.
	if i := strings.LastIndexAny(heading, " \t"); i >= 0 {
		candidate := strings.TrimSpace(heading[i:])
		if candidate != "" && strings.Trim(candidate, "#") == "" {
			heading = strings.TrimSpace(heading[:i])
		}
	}
	if heading == "" || strings.Trim(heading, "#") == "" {
		return "", false
	}
	return heading, true
}

// splitChunkText keeps headings and prose intact where possible. It first
// tries paragraph boundaries, then line/sentence boundaries, then words, and
// finally hard-splits a single oversized token.
func splitChunkText(text string, target int) []string {
	if target <= 0 || len([]rune(text)) <= target {
		return []string{text}
	}
	var chunks []string
	paragraphs := splitKeepingDelimiter(text, "\n\n")
	var current strings.Builder
	flush := func() {
		if strings.TrimSpace(current.String()) == "" {
			current.Reset()
			return
		}
		chunks = append(chunks, strings.TrimSpace(current.String()))
		current.Reset()
	}
	for _, para := range paragraphs {
		if len([]rune(para)) > target {
			flush()
			chunks = append(chunks, splitOversizedText(para, target)...)
			continue
		}
		candidate := strings.TrimSpace(current.String() + para)
		if current.Len() > 0 && len([]rune(candidate)) > target {
			flush()
		}
		current.WriteString(para)
	}
	flush()
	return chunks
}

func splitOversizedText(text string, target int) []string {
	var chunks []string
	for len([]rune(text)) > target {
		cut := splitPoint(text, target)
		chunks = append(chunks, strings.TrimSpace(string([]rune(text)[:cut])))
		text = strings.TrimSpace(string([]rune(text)[cut:]))
	}
	if strings.TrimSpace(text) != "" {
		chunks = append(chunks, strings.TrimSpace(text))
	}
	return chunks
}

func splitKeepingDelimiter(text, delim string) []string {
	parts := strings.Split(text, delim)
	out := make([]string, 0, len(parts))
	for i, part := range parts {
		if i < len(parts)-1 {
			part += delim
		}
		out = append(out, part)
	}
	return out
}

// splitPoint returns a rune index at or before target, preferring a newline,
// sentence boundary, comma, or whitespace. The caller guarantees the input
// is longer than target.
func splitPoint(text string, target int) int {
	runes := []rune(text)
	if target >= len(runes) {
		return len(runes)
	}
	window := string(runes[:target+1])
	for _, marker := range []string{"\n", ". ", "! ", "? ", "; ", ", ", " "} {
		if i := strings.LastIndex(window, marker); i > target/2 {
			return len([]rune(window[:i])) + len([]rune(marker))
		}
	}
	return target
}
