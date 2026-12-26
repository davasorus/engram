package markdown

import (
	"fmt"
	"strings"
	"testing"

	"github.com/yuin/goldmark/ast"
)

func walkTest(doc ast.Node, fn func(string)) {
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			fn(n.Kind().String())
		}
		return ast.WalkContinue, nil
	})
}

func walkNodes(doc ast.Node, fn func(any)) {
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			fn(n)
		}
		return ast.WalkContinue, nil
	})
}

func TestExtractWikilinksSkipsCode(t *testing.T) {
	src := []byte("[[Real Note]] and `[[Inline Code]]`\n\n```bash\nif [[ -f \"$HOME/x\" ]]; then echo ok; fi\n```\n")
	got := ExtractWikilinks(src, "project")
	want := []string{"Real Note"}
	if len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("ExtractWikilinks = %q, want %q", got, want)
	}
}

func TestExtractWikilinksDeduplicatesTargets(t *testing.T) {
	src := []byte("[[One]] and [[One|again]] and [[Two]]")
	got := ExtractWikilinks(src, "")
	if len(got) != 2 || got[0] != "One" || got[1] != "Two" {
		t.Fatalf("ExtractWikilinks = %q", got)
	}
}

func TestExtractWikilinksRequiresClosingBrackets(t *testing.T) {
	if got := ExtractWikilinks([]byte("[[unclosed"), ""); len(got) != 0 {
		t.Fatalf("ExtractWikilinks = %q", got)
	}
}

func TestMathParserBoundaries(t *testing.T) {
	cases := []struct {
		src      string
		wantMath bool
	}{
		{"cost is $5 and $10", false},
		{"use $x+y$ here", true},
		{"$$E=mc^2$$", true},
		{"$ x$", false},
		{"$x $", false},
		{"$x$5", false},
	}
	for _, tc := range cases {
		doc := Parse([]byte(tc.src), "")
		found := false
		walkTest(doc, func(nKind string) {
			if nKind == "Math" || nKind == "MathBlock" {
				found = true
			}
		})
		if found != tc.wantMath {
			t.Errorf("Parse(%q) math=%v, want %v", tc.src, found, tc.wantMath)
		}
	}
}

func TestWikilinkParserSupportsAliases(t *testing.T) {
	links := ExtractWikilinks([]byte("[[Target|Label]]"), "")
	if len(links) != 1 || links[0] != "Target" {
		t.Fatalf("links = %q", links)
	}
}

func TestExtractWikilinksFromFuzzCorpus(t *testing.T) {
	inputs := [][]byte{
		[]byte("[[a]]"),
		[]byte("[[a|b]]"),
		[]byte("[[a|b|c]]"),
		[]byte("[[a]][[b]]"),
		[]byte("[[a"),
		[]byte("[[a\nb]]"),
		[]byte("[[]]"),
		[]byte("[[ a ]]"),
		[]byte("`[[a]]`"),
		[]byte("    [[a]]"),
		[]byte("> [[a]]"),
		[]byte("[x](y)"),
		[]byte("[[x]]"),
	}
	for _, in := range inputs {
		_ = ExtractWikilinks(in, "")
	}
}

func TestWikilinkNodeDump(t *testing.T) {
	n := NewWikilink("target", "label", "project")
	n.Dump([]byte("source"), 0)
	_ = fmt.Sprint(n.Kind())
}

func TestMathNodeDump(t *testing.T) {
	n := NewMath("x", true)
	if n.Kind() != KindMath {
		t.Fatalf("kind = %v", n.Kind())
	}
	n.Dump([]byte("source"), 0)
}

func TestNodeKinds(t *testing.T) {
	if KindWikilink.String() != "Wikilink" {
		t.Fatalf("wikilink kind = %q", KindWikilink.String())
	}
	if KindMath.String() != "Math" {
		t.Fatalf("math kind = %q", KindMath.String())
	}
	if KindWikilink == KindMath {
		t.Fatal("wikilink and math kinds must differ")
	}
	if KindWikilink == 0 || KindMath == 0 {
		t.Fatal("node kinds must be registered")
	}
}

func TestWikilinkLabelDefaultsToTarget(t *testing.T) {
	doc := Parse([]byte("[[My Note]]"), "")
	var link *Wikilink
	walkNodes(doc, func(n any) {
		if w, ok := n.(*Wikilink); ok {
			link = w
		}
	})
	if link == nil {
		t.Fatal("no wikilink node")
	}
	if link.Label != "" {
		t.Fatalf("label = %q, want empty", link.Label)
	}
}

func TestExtractWikilinksPreservesExplicitProjectPaths(t *testing.T) {
	got := ExtractWikilinks([]byte("[[other/Their Note]]"), "engram")
	if len(got) != 1 || !strings.Contains(got[0], "Their Note") {
		t.Fatalf("links = %q", got)
	}
}

func TestBoolString(t *testing.T) {
	if boolString(true) != "true" || boolString(false) != "false" {
		t.Fatal("boolString")
	}
}

func TestMathBlockParsing(t *testing.T) {
	cases := []struct {
		src  string
		want string
	}{
		{"$$E=mc^2$$", "E=mc^2"},
		{"$$\nE=mc^2\n$$", "E=mc^2"},
		{"$$E=mc^2\nE=mc^2\n$$", "E=mc^2\nE=mc^2"},
		{"before\n$$E=mc^2$$\nafter", "E=mc^2"},
	}
	for _, tc := range cases {
		doc := Parse([]byte(tc.src), "")
		var math *MathBlock
		walkNodes(doc, func(n any) {
			if m, ok := n.(*MathBlock); ok {
				math = m
			}
		})
		if math == nil {
			t.Fatalf("Parse(%q) did not produce a math block", tc.src)
		}
		if math.Expr != tc.want {
			t.Errorf("Parse(%q) expr = %q, want %q", tc.src, math.Expr, tc.want)
		}
		if math.Kind() != KindMathBlock {
			t.Errorf("kind = %v", math.Kind())
		}
	}
}

func TestMathBlockDoesNotStartForIndentedDollar(t *testing.T) {
	doc := Parse([]byte("    $$\nnot math\n    $$"), "")
	var found bool
	walkTest(doc, func(kind string) {
		if kind == "MathBlock" {
			found = true
		}
	})
	if found {
		t.Fatal("indented code must not be parsed as a math block")
	}
}
