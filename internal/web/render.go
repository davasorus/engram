package web

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"html"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"

	"github.com/davasorus/engram/internal/core"
)

// md is a goldmark instance with GFM (tables, strikethrough, task lists,
// autolinks) enabled. Raw HTML is deliberately NOT rendered: note bodies can
// contain text ingested from untrusted sources (web pages, tool output), so
// goldmark's safe default (raw HTML omitted, dangerous URL schemes blanked) is
// the security boundary. The constructs we intentionally emit (callouts,
// mermaid, math, wikilinks) are extracted into placeholders and substituted
// after rendering, so they never depend on unsafe HTML.
var md = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
)

var (
	wikilinkRe = regexp.MustCompile(`\[\[([^\]|]+)(?:\|([^\]]+))?\]\]`)
	// Obsidian-style callouts: a blockquote whose first line is > [!TYPE] Title.
	// The title part is optional — > [!NOTE] alone is valid. We match the
	// marker line plus the contiguous blockquote lines that form its body.
	calloutBlockRe = regexp.MustCompile(`(?m)^> ?\[!(\w+)\][^\S\n]*(.*)\n?((?:>.*(?:\n|$))*)`)
	mathBlock      = regexp.MustCompile(`(?s)\$\$(.+?)\$\$`)
	mathInline     = regexp.MustCompile(`\$([^$\n]+?)\$`)
	fenceRe        = regexp.MustCompile("(?s)```mermaid\\s*\\n(.+?)```")
)

// Placeholders are alphanumeric tokens that markdown treats as plain text.
// The per-process random salt makes them unguessable, so note text cannot
// smuggle a token that would be replaced with live HTML at render time.
var (
	placeholderSalt = newSalt()
	placeholderSeq  uint64
)

func newSalt() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure is extraordinarily unlikely; fall back to a
		// non-secret but still token-shaped value.
		return "0000000000000000"
	}
	return hex.EncodeToString(b)
}

func placeholderToken() string {
	n := atomic.AddUint64(&placeholderSeq, 1)
	return "engramPH" + placeholderSalt + "x" + itoa(n) + "x"
}

func itoa(n uint64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// renderCtx accumulates placeholder -> safe HTML substitutions for one
// RenderMarkdown call. Nested constructs (e.g. callout bodies) get their own
// context so token substitution never has to recurse.
type renderCtx struct {
	tokens []string
	markup []string
	block  []bool
}

// placeholder registers inline markup. blockPlaceholder registers markup that
// must stand as its own block: goldmark wraps lone text lines in <p>, so those
// wrappers are removed during substitution.
func (c *renderCtx) placeholder(markup string) string {
	return c.add(markup, false)
}

func (c *renderCtx) blockPlaceholder(markup string) string {
	return c.add(markup, true)
}

func (c *renderCtx) add(markup string, block bool) string {
	tok := placeholderToken()
	c.tokens = append(c.tokens, tok)
	c.markup = append(c.markup, markup)
	c.block = append(c.block, block)
	return tok
}

func (c *renderCtx) substitute(s string) string {
	// Block placeholders: drop the paragraph goldmark wraps around a token
	// that occupies its own line. Do this before inline replacement.
	for i, tok := range c.tokens {
		if !c.block[i] {
			continue
		}
		s = strings.ReplaceAll(s, "<p>"+tok+"</p>", c.markup[i])
	}
	// Replace remaining tokens in reverse insertion order. NewReplacer does a
	// single pass and never re-scans replacement text.
	pairs := make([]string, 0, len(c.tokens)*2)
	for i := len(c.tokens) - 1; i >= 0; i-- {
		pairs = append(pairs, c.tokens[i], c.markup[i])
	}
	return strings.NewReplacer(pairs...).Replace(s)
}

// RenderMarkdown converts a note body to HTML. It preprocesses:
//   - mermaid fenced blocks -> <div class="mermaid"> (rendered client-side)
//   - $$...$$ / $...$ math   -> spans KaTeX renders client-side
//   - [[wikilinks]]          -> internal <a> links to /note/<slug>
//   - > [!NOTE] callouts     -> styled callout blocks
//
// then runs the result through goldmark with raw HTML disabled. Every emitted
// HTML fragment is fully escaped and placeholder-substituted afterward.
func RenderMarkdown(body string) string {
	return RenderMarkdownForProject(body, "")
}

// RenderMarkdownForProject renders a note body with wikilinks canonicalized
// relative to the note's project. Title-style links become project-scoped IDs,
// while explicit project/slug links are preserved.
func RenderMarkdownForProject(body, project string) string {
	return renderMarkdown(body, 0, project)
}

const maxCalloutDepth = 4

func renderMarkdown(body string, depth int, project string) string {
	ctx := &renderCtx{}

	// 1. Callouts first: extract the whole blockquote so its body can be
	//    rendered as markdown independently, then wrap the result.
	if depth < maxCalloutDepth {
		body = calloutBlockRe.ReplaceAllStringFunc(body, func(m string) string {
			sub := calloutBlockRe.FindStringSubmatch(m)
			typ := strings.ToLower(sub[1])
			title := sub[2]
			if title == "" && typ != "" {
				title = strings.ToUpper(typ[:1]) + typ[1:]
			}
			inner := stripBlockquote(sub[3])
			rendered := renderMarkdown(inner, depth+1, project)
			return "\n\n" + ctx.blockPlaceholder(
				`<blockquote><div class="callout callout-`+typ+`"><div class="callout-title">`+
					html.EscapeString(title)+`</div>`+rendered+`</div></blockquote>`,
			) + "\n\n"
		})
	}

	// 2. Extract mermaid fences BEFORE markdown sees them (so it does not
	//    treat them as code).
	body = fenceRe.ReplaceAllStringFunc(body, func(m string) string {
		sub := fenceRe.FindStringSubmatch(m)
		code := ""
		if len(sub) > 1 {
			code = sub[1]
		}
		return "\n\n" + ctx.blockPlaceholder(
			`<div class="mermaid">`+html.EscapeString(strings.TrimSpace(code))+`</div>`,
		) + "\n\n"
	})

	// 3. Wikilinks -> internal anchors. The label is substituted as escaped
	//    HTML afterward, so it cannot inject markup or attributes.
	body = wikilinkRe.ReplaceAllStringFunc(body, func(m string) string {
		sub := wikilinkRe.FindStringSubmatch(m)
		target := strings.TrimSpace(sub[1])
		label := target
		if len(sub) > 2 && sub[2] != "" {
			label = sub[2]
		}
		return "[" + ctx.placeholder(html.EscapeString(label)) + "](/note/" + linkURLPath(target, project) + ")"
	})

	// 4. Math -> placeholders KaTeX picks up. The inner TeX is escaped.
	body = mathBlock.ReplaceAllStringFunc(body, func(m string) string {
		inner := mathBlock.FindStringSubmatch(m)[1]
		return "\n\n" + ctx.blockPlaceholder(
			`<div class="math-block">`+html.EscapeString(strings.TrimSpace(inner))+`</div>`,
		) + "\n\n"
	})
	body = mathInline.ReplaceAllStringFunc(body, func(m string) string {
		inner := mathInline.FindStringSubmatch(m)[1]
		return ctx.placeholder(`<span class="math-inline">` + html.EscapeString(inner) + `</span>`)
	})

	var buf bytes.Buffer
	if err := md.Convert([]byte(body), &buf); err != nil {
		return "<pre>" + html.EscapeString(body) + "</pre>"
	}
	return ctx.substitute(buf.String())
}

// stripBlockquote removes the leading "> " marker from each line of a
// blockquote body so it can be rendered as standalone markdown.
func stripBlockquote(s string) string {
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		ln = strings.TrimPrefix(ln, ">")
		ln = strings.TrimPrefix(ln, " ")
		lines[i] = ln
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

var linkSlugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slugForLink(title string) string {
	s := strings.ToLower(strings.TrimSpace(title))
	s = linkSlugRe.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

// linkURLPath builds the /note/ suffix for a wikilink target. Explicit
// project/slug IDs are kept; title-style links are canonicalized with the
// current note's project so they resolve to the same ID write would create.
func linkURLPath(target, project string) string {
	id := core.LinkID(target, project)
	if id == "" {
		return slugForLink(target)
	}
	return id
}
