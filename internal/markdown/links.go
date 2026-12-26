// Package markdown holds the shared markdown constructs engram adds on top of
// CommonMark. Keeping the parser and AST nodes here lets both the core link
// extractor and the web renderer use exactly the same syntax rules.
package markdown

import (
	"bytes"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// KindWikilink is the AST node kind for [[target|label]] links.
var KindWikilink = ast.NewNodeKind("Wikilink")

// KindMath is the AST node kind for $inline$ and $$display$$ math.
var KindMath = ast.NewNodeKind("Math")

// Wikilink is an inline node for [[target]] or [[target|label]]. Project is
// the note project used to resolve title-only links.
type Wikilink struct {
	ast.BaseInline
	Target  string
	Label   string
	Project string
}

// NewWikilink returns a wikilink node.
func NewWikilink(target, label, project string) *Wikilink {
	return &Wikilink{Target: target, Label: label, Project: project}
}

// Kind implements ast.Node.
func (n *Wikilink) Kind() ast.NodeKind { return KindWikilink }

// Dump implements ast.Node.
func (n *Wikilink) Dump(source []byte, level int) {
	ast.DumpHelper(n, source, level,
		map[string]string{"target": n.Target, "label": n.Label, "project": n.Project}, nil)
}

// Math is an inline or display math node.
type Math struct {
	ast.BaseInline
	Expr    string
	Display bool
}

// NewMath returns a math node.
func NewMath(expr string, display bool) *Math {
	return &Math{Expr: expr, Display: display}
}

// Kind implements ast.Node.
func (n *Math) Kind() ast.NodeKind { return KindMath }

// Dump implements ast.Node.
func (n *Math) Dump(source []byte, level int) {
	ast.DumpHelper(n, source, level,
		map[string]string{"expr": n.Expr, "display": boolString(n.Display)}, nil)
}

func boolString(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// WikilinkParser recognizes [[target]] and [[target|label]].
type WikilinkParser struct {
	project string
}

// NewWikilinkParser returns a wikilink inline parser for the given note
// project.
func NewWikilinkParser(project string) parser.InlineParser {
	return &WikilinkParser{project: project}
}

// Trigger implements parser.InlineParser.
func (p *WikilinkParser) Trigger() []byte { return []byte{'['} }

// Parse implements parser.InlineParser.
func (p *WikilinkParser) Parse(_ ast.Node, block text.Reader, _ parser.Context) ast.Node {
	line, _ := block.PeekLine()
	if !bytes.HasPrefix(line, []byte("[[")) {
		return nil
	}
	rest := string(line[2:])
	end := strings.Index(rest, "]]")
	if end < 0 {
		return nil
	}
	inner := rest[:end]
	if strings.ContainsAny(inner, "\r\n") {
		return nil
	}
	target, label, _ := strings.Cut(inner, "|")
	target = strings.TrimSpace(target)
	if target == "" {
		return nil
	}
	block.Advance(2 + end + 2)
	return NewWikilink(target, label, p.project)
}

// MathParser recognizes $$display$$ and $inline$ math. The inline form follows
// the same rules as the old web preprocessor: the opening '$' must not be
// followed by whitespace, and the closing '$' must not be followed by a digit.
type MathParser struct{}

// NewMathParser returns the shared math inline parser.
func NewMathParser() parser.InlineParser { return &MathParser{} }

// Trigger implements parser.InlineParser.
func (p *MathParser) Trigger() []byte { return []byte{'$'} }

// Parse implements parser.InlineParser.
func (p *MathParser) Parse(_ ast.Node, block text.Reader, _ parser.Context) ast.Node {
	line, _ := block.PeekLine()
	if len(line) == 0 {
		return nil
	}
	if bytes.HasPrefix(line, []byte("$$")) {
		end := bytes.Index(line[2:], []byte("$$"))
		if end < 0 {
			return nil
		}
		expr := string(line[2 : 2+end])
		if expr == "" {
			return nil
		}
		block.Advance(2 + end + 2)
		return NewMath(expr, true)
	}
	if len(line) < 2 || isSpace(line[1]) {
		return nil
	}
	end := bytes.IndexByte(line[1:], '$')
	if end < 0 {
		return nil
	}
	end++ // make end relative to line
	if end == 1 || isSpace(line[end-1]) {
		return nil
	}
	if end+1 < len(line) && line[end+1] >= '0' && line[end+1] <= '9' {
		return nil
	}
	block.Advance(end + 1)
	return NewMath(string(line[1:end]), false)
}

func isSpace(b byte) bool { return b == ' ' || b == '\t' }

// ParserOptions returns goldmark parser options for engram's block and inline
// syntax. Wiki links and inline math are registered before the default parsers
// so a [[wikilink]] is not consumed as a regular Markdown link destination.
func ParserOptions(project string) []parser.Option {
	return []parser.Option{
		parser.WithBlockParsers(
			util.Prioritized(NewMathBlockParser(), 900),
		),
		parser.WithInlineParsers(
			util.Prioritized(NewWikilinkParser(project), 150),
			util.Prioritized(NewMathParser(), 150),
		),
	}
}

// Parse parses source with the shared engram inline syntax and CommonMark
// defaults. Callers may pass additional parser options.
func Parse(source []byte, project string, opts ...parser.Option) ast.Node {
	p := parser.NewParser(
		parser.WithBlockParsers(parser.DefaultBlockParsers()...),
		parser.WithInlineParsers(parser.DefaultInlineParsers()...),
		parser.WithParagraphTransformers(parser.DefaultParagraphTransformers()...),
	)
	p.AddOptions(ParserOptions(project)...)
	p.AddOptions(opts...)
	return p.Parse(text.NewReader(source))
}

// ExtractWikilinks parses source and returns each unique wikilink target in
// document order. Code spans and code blocks are skipped naturally because
// goldmark does not run inline parsers inside them.
func ExtractWikilinks(source []byte, project string) []string {
	doc := Parse(source, project)
	var out []string
	seen := map[string]bool{}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		link, ok := n.(*Wikilink)
		if !ok {
			return ast.WalkContinue, nil
		}
		target := strings.TrimSpace(link.Target)
		if target != "" && !seen[target] {
			seen[target] = true
			out = append(out, target)
		}
		return ast.WalkSkipChildren, nil
	})
	return out
}
