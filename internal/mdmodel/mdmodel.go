// Package mdmodel treats a markdown note as a first-class structured document:
// a frontmatter block plus an ordered tree of sections split on ATX headings.
// It round-trips losslessly — String() of a parsed, unmodified document equals
// the original input byte-for-byte — so structural edits (append/replace a
// section, set a frontmatter field) never disturb unrelated content.
//
// This is the shared model MCP, REST, and the UI all manipulate, so markdown
// is a real data model rather than an opaque blob.
package mdmodel

import (
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Document is a parsed markdown note.
type Document struct {
	// Frontmatter is the parsed YAML frontmatter (nil if none or if the
	// frontmatter is not valid YAML). Order is not preserved on re-serialize;
	// use SetMeta/GetMeta for field access.
	Frontmatter map[string]any
	// Err reports a parse problem that does not prevent the document from
	// round-tripping. Currently it is set when the leading frontmatter block
	// is not valid YAML; the raw block is preserved and String() is lossless.
	Err     error
	hadFM   bool
	rawFM   string // original frontmatter block, verbatim, including delimiters
	fmDirty bool   // set when frontmatter is modified (forces re-marshal)
	// Preamble is any content between frontmatter and the first heading
	// (kept verbatim).
	Preamble string
	// Sections are the heading-delimited blocks, in order.
	Sections []*Section
}

// Section is a heading and everything under it up to the next heading of the
// same or higher level is NOT nested here — sections are a flat, ordered list
// mirroring the document, which keeps editing predictable. Level is the ATX
// depth (1 = #, 2 = ##, …). Heading is the text after the #'s. Body is the raw
// content lines beneath the heading (verbatim, may include sub-headings only
// if deeper — see note in Parse).
type Section struct {
	Level   int
	Heading string
	Body    string // raw text under the heading (excludes the heading line)

	// rawHeading is the original heading line, including its line ending.
	// It is kept so an unmodified parse round-trips closing ATX markers,
	// trailing spaces, and CRLF line endings exactly.
	rawHeading string
}

var atxRe = regexp.MustCompile(`^(#{1,6})[ \t]+(.*?)[ \t]*#*[ \t]*$`)

// Parse splits raw markdown into frontmatter + preamble + flat sections.
// It never discards input: malformed or oversized lines are kept verbatim and
// reported through Document.Err where relevant.
func Parse(raw string) *Document {
	d := &Document{}

	body := raw
	lines := splitLines(raw)
	// Frontmatter: leading --- ... --- block. The opening and closing
	// delimiters are recognized by their line content, independent of whether
	// the file uses LF or CRLF and whether the final line has a newline.
	if len(lines) > 0 && lineText(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			if lineText(lines[i]) != "---" {
				continue
			}
			fmText := strings.Join(lines[1:i], "")
			d.hadFM = true
			d.rawFM = strings.Join(lines[:i+1], "")
			body = strings.Join(lines[i+1:], "")
			var m map[string]any
			if err := yaml.Unmarshal([]byte(fmText), &m); err != nil {
				d.Err = fmt.Errorf("parse frontmatter: %w", err)
			} else {
				d.Frontmatter = m
			}
			break
		}
	}

	var cur *Section
	var pre strings.Builder
	var bodyBuf strings.Builder
	var fence string // non-empty while inside a ``` or ~~~ fenced code block
	flush := func() {
		if cur != nil {
			cur.Body = bodyBuf.String()
			d.Sections = append(d.Sections, cur)
			bodyBuf.Reset()
		}
	}
	for _, rawLine := range splitLines(body) {
		line := lineText(rawLine)
		// Track fenced code blocks so a line inside one that merely looks
		// like an ATX heading (e.g. a "# comment" in a code sample) is never
		// mistaken for a real heading. A fence opens or closes on a line
		// whose trimmed content starts with the same run of ``` or ~~~ that
		// opened it (per CommonMark, the closing fence needs at least as
		// many characters as the opening one).
		if fenceMark, _ := fenceOpen(line); fence == "" && fenceMark != "" {
			fence = fenceMark
		} else if fence != "" && fenceCloses(line, fence) {
			fence = ""
		}
		if fence == "" {
			if m := atxRe.FindStringSubmatch(line); m != nil {
				flush()
				cur = &Section{Level: len(m[1]), Heading: m[2], rawHeading: rawLine}
				continue
			}
		}
		if cur == nil {
			pre.WriteString(rawLine)
		} else {
			bodyBuf.WriteString(rawLine)
		}
	}
	flush()
	d.Preamble = pre.String()
	return d
}

// splitLines splits s into lines while preserving every byte, including each
// line's original LF or CRLF ending. A final line without a newline is returned
// as-is; an empty input returns no lines.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	var lines []string
	for len(s) > 0 {
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			lines = append(lines, s[:i+1])
			s = s[i+1:]
			continue
		}
		lines = append(lines, s)
		break
	}
	return lines
}

// lineText removes only the line ending, leaving all other bytes (including
// a trailing carriage return that is not part of a CRLF) untouched.
func lineText(line string) string {
	line = strings.TrimSuffix(line, "\n")
	return strings.TrimSuffix(line, "\r")
}

// fenceOpen reports the fence marker (the run of ` or ~ characters, 3+) if
// line opens a fenced code block, per CommonMark: the line, once trimmed of
// up to 3 leading spaces, starts with three or more backticks or tildes.
func fenceOpen(line string) (marker string, ok bool) {
	t := strings.TrimLeft(line, " ")
	if len(line)-len(t) > 3 {
		return "", false
	}
	for _, ch := range []byte{'`', '~'} {
		i := 0
		for i < len(t) && t[i] == ch {
			i++
		}
		if i >= 3 {
			return t[:i], true
		}
	}
	return "", false
}

// fenceCloses reports whether line closes a fence opened with marker: a line
// containing only (optional leading spaces plus) a run of the same fence
// character at least as long as the opener.
func fenceCloses(line, marker string) bool {
	t := strings.TrimSpace(line)
	if len(t) < len(marker) || !strings.HasPrefix(t, marker) {
		return false
	}
	ch := marker[0]
	for _, c := range t {
		if byte(c) != ch {
			return false
		}
	}
	return true
}

// String re-serializes the document. For an unmodified parse this reproduces
// the original input byte-for-byte.
func (d *Document) String() string {
	var b strings.Builder
	if d.rawFM != "" && !d.fmDirty {
		b.WriteString(d.rawFM)
	} else if d.hadFM || len(d.Frontmatter) > 0 {
		b.WriteString("---\n")
		out, _ := yaml.Marshal(d.Frontmatter)
		b.Write(out)
		b.WriteString("---\n")
	}
	b.WriteString(d.Preamble)
	for _, s := range d.Sections {
		if s.rawHeading != "" {
			b.WriteString(s.rawHeading)
		} else {
			b.WriteString(strings.Repeat("#", s.Level))
			b.WriteByte(' ')
			b.WriteString(s.Heading)
			b.WriteByte('\n')
		}
		b.WriteString(s.Body)
	}
	return b.String()
}

// --- structural operations --------------------------------------------------

// FindSection returns the first section whose heading matches (case-insensitive,
// trimmed), or nil.
func (d *Document) FindSection(heading string) *Section {
	h := strings.ToLower(strings.TrimSpace(heading))
	for _, s := range d.Sections {
		if strings.ToLower(strings.TrimSpace(s.Heading)) == h {
			return s
		}
	}
	return nil
}

// GetSection returns the raw body under a heading, or ("", false).
func (d *Document) GetSection(heading string) (string, bool) {
	if s := d.FindSection(heading); s != nil {
		return s.Body, true
	}
	return "", false
}

// ReplaceSection swaps the body under an existing heading. Returns false if
// the heading is not found.
func (d *Document) ReplaceSection(heading, newBody string) bool {
	s := d.FindSection(heading)
	if s == nil {
		return false
	}
	s.Body = ensureTrailingNL(newBody)
	return true
}

// AppendToSection appends content to the end of a section's body. Creates the
// section (at the given level, default 2) if it does not exist.
func (d *Document) AppendToSection(heading, content string, level int) {
	s := d.FindSection(heading)
	if s == nil {
		if level <= 0 {
			level = 2
		}
		d.Sections = append(d.Sections, &Section{Level: level, Heading: heading, Body: ensureTrailingNL(content)})
		return
	}
	s.Body = ensureTrailingNL(strings.TrimRight(s.Body, "\n") + "\n\n" + strings.TrimSpace(content))
}

// SetMeta sets a frontmatter field.
func (d *Document) SetMeta(key string, value any) {
	if d.Frontmatter == nil {
		d.Frontmatter = map[string]any{}
	}
	d.Frontmatter[key] = value
	d.hadFM = true
	d.fmDirty = true
}

// GetMeta returns a frontmatter field.
func (d *Document) GetMeta(key string) (any, bool) {
	v, ok := d.Frontmatter[key]
	return v, ok
}

// Tags returns the frontmatter tags as a string slice (handles []any or []string).
func (d *Document) Tags() []string {
	v, ok := d.Frontmatter["tags"]
	if !ok {
		return nil
	}
	return toStringSlice(v)
}

// SetTags writes the tags field.
func (d *Document) SetTags(tags []string) {
	d.SetMeta("tags", tags)
}

// Title returns a best-effort title: frontmatter `title`, else the first H1.
func (d *Document) Title() string {
	if v, ok := d.Frontmatter["title"]; ok {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	for _, s := range d.Sections {
		if s.Level == 1 {
			return strings.TrimSpace(s.Heading)
		}
	}
	return ""
}

// Outline returns the heading structure for UI/agent navigation.
func (d *Document) Outline() []string {
	var out []string
	for _, s := range d.Sections {
		out = append(out, fmt.Sprintf("%s %s", strings.Repeat("#", s.Level), s.Heading))
	}
	return out
}

// --- helpers ----------------------------------------------------------------

func ensureTrailingNL(s string) string {
	if s == "" {
		return "\n"
	}
	if !strings.HasSuffix(s, "\n") {
		return s + "\n"
	}
	return s
}

func toStringSlice(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			out = append(out, fmt.Sprint(e))
		}
		return out
	case string:
		return []string{t}
	}
	return nil
}
