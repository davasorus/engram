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
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/util"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/markdown"
)

var (
	// Obsidian-style callouts: a blockquote whose first line is > [!TYPE] Title.
	// The title part is optional — > [!NOTE] alone is valid. We match the
	// marker line plus the contiguous blockquote lines that form its body.
	calloutBlockRe = regexp.MustCompile(`(?m)^> ?\[!(\w+)\][^\S\n]*(.*)\n?((?:>.*(?:\n|$))*)`)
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

// RenderMarkdown converts a note body to HTML. It extracts mermaid fenced
// blocks and callouts into placeholders, then renders CommonMark/GFM with
// engram's wikilink and math inline parsers. Every emitted HTML fragment is
// fully escaped and placeholder-substituted afterward.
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

	// 2. Extract fenced mermaid blocks. This scanner understands fences, so it
	//    cannot rewrite text inside another code block.
	body = extractMermaid(body, ctx)

	// 3. Parse CommonMark/GFM with engram's shared inline parsers. Goldmark
	//    does not invoke inline parsers inside code spans or code blocks, so
	//    links, math, and shell syntax are rendered literally there.
	engine := goldmark.New(
		goldmark.WithExtensions(extension.GFM),
		goldmark.WithParserOptions(markdown.ParserOptions(project)...),
	)
	engine.Renderer().AddOptions(renderer.WithNodeRenderers(
		util.Prioritized(&placeholderRenderer{ctx: ctx, project: project}, 100),
	))
	var buf bytes.Buffer
	if err := engine.Convert([]byte(body), &buf); err != nil {
		return "<pre>" + html.EscapeString(body) + "</pre>"
	}
	return ctx.substitute(buf.String())
}

// extractMermaid replaces ```mermaid fenced blocks with a block placeholder.
// It recognizes both backtick and tilde fences and ignores text inside other
// fenced code blocks.
func extractMermaid(body string, ctx *renderCtx) string {
	lines := strings.SplitAfter(body, "\n")
	var out strings.Builder
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimLeft(line, " \t")
		if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
			out.WriteString(line)
			continue
		}
		marker := trimmed[0]
		n := 0
		for n < len(trimmed) && trimmed[n] == marker {
			n++
		}
		if n < 3 {
			out.WriteString(line)
			continue
		}
		info := strings.TrimSpace(strings.TrimSuffix(trimmed[n:], "\n"))
		if !strings.EqualFold(info, "mermaid") {
			// Copy the whole non-mermaid fence verbatim so its contents are
			// never considered by this scanner.
			out.WriteString(line)
			for i++; i < len(lines); i++ {
				out.WriteString(lines[i])
				if isClosingFence(lines[i], marker, n) {
					break
				}
			}
			continue
		}
		var code strings.Builder
		for i++; i < len(lines); i++ {
			if isClosingFence(lines[i], marker, n) {
				break
			}
			code.WriteString(lines[i])
		}
		out.WriteString("\n\n")
		out.WriteString(ctx.blockPlaceholder(`<div class="mermaid">` + html.EscapeString(strings.TrimSpace(code.String())) + `</div>`))
		out.WriteString("\n\n")
	}
	return out.String()
}

func isClosingFence(line string, marker byte, min int) bool {
	trimmed := strings.TrimLeft(line, " \t")
	n := 0
	for n < len(trimmed) && trimmed[n] == marker {
		n++
	}
	if n < min {
		return false
	}
	return strings.TrimSpace(trimmed[n:]) == ""
}

// placeholderRenderer implements renderer.NodeRenderer for engram's inline
// nodes. It lives for one RenderMarkdown call so placeholder tokens never leak
// between requests.
type placeholderRenderer struct {
	ctx     *renderCtx
	project string
}

func (r *placeholderRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(markdown.KindWikilink, func(w util.BufWriter, source []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		link := n.(*markdown.Wikilink)
		label := link.Label
		if label == "" {
			label = link.Target
		}
		anchor := `<a href="/note/` + linkURLPath(link.Target, r.project) + `">` + html.EscapeString(label) + `</a>`
		token := r.ctx.placeholder(anchor)
		_, _ = w.WriteString(token)
		return ast.WalkSkipChildren, nil
	})
	reg.Register(markdown.KindMath, func(w util.BufWriter, source []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		math := n.(*markdown.Math)
		var token string
		if math.Display {
			token = r.ctx.blockPlaceholder(`<div class="math-block">` + html.EscapeString(strings.TrimSpace(math.Expr)) + `</div>`)
		} else {
			token = r.ctx.placeholder(`<span class="math-inline">` + html.EscapeString(math.Expr) + `</span>`)
		}
		_, _ = w.WriteString(token)
		return ast.WalkSkipChildren, nil
	})
	reg.Register(markdown.KindMathBlock, func(w util.BufWriter, source []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		math := n.(*markdown.MathBlock)
		token := r.ctx.blockPlaceholder(`<div class="math-block">` + html.EscapeString(strings.TrimSpace(math.Expr)) + `</div>`)
		_, _ = w.WriteString(token)
		return ast.WalkSkipChildren, nil
	})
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
