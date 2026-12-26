package markdown

import (
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// KindMathBlock is the AST node kind for a $$...$$ display math block.
var KindMathBlock = ast.NewNodeKind("MathBlock")

// MathBlock is a block-level display math node. Expr contains the raw TeX
// between the opening and closing $$ delimiters.
type MathBlock struct {
	ast.BaseBlock
	Expr string
	done bool
}

// NewMathBlock returns a display math block node.
func NewMathBlock(expr string) *MathBlock {
	return &MathBlock{Expr: expr}
}

// Kind implements ast.Node.
func (n *MathBlock) Kind() ast.NodeKind { return KindMathBlock }

// Dump implements ast.Node.
func (n *MathBlock) Dump(source []byte, level int) {
	ast.DumpHelper(n, source, level, map[string]string{"expr": n.Expr}, nil)
}

// MathBlockParser recognizes display math delimited by $$ on their own block
// boundaries. It handles both same-line $$E=mc^2$$ and multi-line blocks:
//
//	$$
//	E=mc^2
//	$$
//
// The parser intentionally does not depend on the math inline parser, so a
// display block never becomes part of a surrounding paragraph.
type MathBlockParser struct{}

// NewMathBlockParser returns the display math block parser.
func NewMathBlockParser() parser.BlockParser { return &MathBlockParser{} }

// Trigger implements parser.BlockParser.
func (p *MathBlockParser) Trigger() []byte { return []byte{'$'} }

// Open implements parser.BlockParser.
func (p *MathBlockParser) Open(_ ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, _ := reader.PeekLine()
	pos := pc.BlockOffset()
	if pos < 0 || pos+1 >= len(line) || line[pos] != '$' || line[pos+1] != '$' {
		return nil, parser.NoChildren
	}
	// Content begins immediately after the opening $$ marker.
	rest := strings.TrimSpace(string(line[pos+2:]))
	if strings.HasSuffix(rest, "$$") && len(rest) > 2 {
		expr := strings.TrimSpace(rest[:len(rest)-2])
		if expr != "" {
			reader.AdvanceToEOL()
			n := NewMathBlock(expr)
			n.done = true
			return n, parser.NoChildren
		}
	}
	reader.AdvanceToEOL()
	n := NewMathBlock("")
	if rest != "" && rest != "$$" {
		// Keep the first body line; Continue appends subsequent lines.
		n.Expr = rest + "\n"
	}
	return n, parser.NoChildren
}

// Continue implements parser.BlockParser.
func (p *MathBlockParser) Continue(node ast.Node, reader text.Reader, pc parser.Context) parser.State {
	n := node.(*MathBlock)
	if n.done {
		return parser.Close
	}
	line, _ := reader.PeekLine()
	pos := pc.BlockOffset()
	if pos >= 0 && pos+1 < len(line) && line[pos] == '$' && line[pos+1] == '$' &&
		strings.TrimSpace(string(line[pos+2:])) == "" {
		reader.AdvanceToEOL()
		return parser.Close
	}
	if pos < 0 {
		// Blank lines within the block are preserved.
		n.Expr += string(line)
		reader.AdvanceToEOL()
		return parser.Continue | parser.NoChildren
	}
	if n.Expr != "" && !strings.HasSuffix(n.Expr, "\n") {
		n.Expr += "\n"
	}
	n.Expr += string(line[pos:])
	reader.AdvanceToEOL()
	return parser.Continue | parser.NoChildren
}

// Close implements parser.BlockParser.
func (p *MathBlockParser) Close(node ast.Node, _ text.Reader, _ parser.Context) {
	n := node.(*MathBlock)
	n.Expr = strings.TrimSpace(n.Expr)
}

// CanInterruptParagraph implements parser.BlockParser.
func (p *MathBlockParser) CanInterruptParagraph() bool { return true }

// CanAcceptIndentedLine implements parser.BlockParser.
func (p *MathBlockParser) CanAcceptIndentedLine() bool { return false }
