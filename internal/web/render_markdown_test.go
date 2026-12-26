package web

import (
	"strings"
	"testing"
)

func TestRenderMarkdownCodeDoesNotInterpretEngramSyntax(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "bash test and variable",
			in:   "```bash\nif [[ -f \"$HOME/x\" ]]; then echo $HOME/bin:$PATH; fi\n```",
			want: []string{"language-bash", "$HOME/bin:$PATH"},
		},
		{
			name: "powershell variable",
			in:   "```powershell\n$x = $y + $HOME\n```",
			want: []string{"language-powershell", "$x = $y + $HOME"},
		},
		{
			name: "inline code",
			in:   "`[[Not Link]] and $HOME`",
			want: []string{"[[Not Link]] and $HOME", "<code>"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := RenderMarkdown(tc.in)
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Fatalf("RenderMarkdown(%q) missing %q: %s", tc.in, want, out)
				}
			}
			for _, bad := range []string{`href="/note/f-`, `class="math-inline"`} {
				if strings.Contains(out, bad) {
					t.Fatalf("code was interpreted as engram syntax: %s", out)
				}
			}
		})
	}
}

func TestRenderMarkdownCurrencyNotMath(t *testing.T) {
	out := RenderMarkdown("Costs $5 and $10")
	if strings.Contains(out, `class="math-inline"`) {
		t.Fatalf("currency rendered as math: %s", out)
	}
	if !strings.Contains(out, "Costs $5 and $10") {
		t.Fatalf("currency text changed: %s", out)
	}
}

func TestRenderMarkdownMathBoundaries(t *testing.T) {
	for _, in := range []string{
		"use $x+y$ here",
		"$$E=mc^2$$",
		"$$\nE=mc^2\n$$",
		"before\n$$E=mc^2$$\nafter",
	} {
		out := RenderMarkdown(in)
		if !strings.Contains(out, "class=\"math-") {
			t.Errorf("math not rendered for %q: %s", in, out)
		}
	}
	for _, in := range []string{"$ x$", "$x $", "$x$5"} {
		out := RenderMarkdown(in)
		if strings.Contains(out, "class=\"math-") {
			t.Errorf("invalid math rendered for %q: %s", in, out)
		}
	}
}

func TestExtractMermaidIgnoresOtherFences(t *testing.T) {
	in := "````text\n```mermaid\nnot a diagram\n```\n````\n\n```mermaid\ngraph TD; A-->B\n```"
	out := RenderMarkdown(in)
	if strings.Count(out, `class="mermaid"`) != 1 {
		t.Fatalf("expected one mermaid diagram: %s", out)
	}
	if !strings.Contains(out, "not a diagram") {
		t.Fatalf("nested code fence was lost: %s", out)
	}
	if !strings.Contains(out, "graph TD;") {
		t.Fatalf("diagram missing: %s", out)
	}
}

func TestExtractMermaidTildeFence(t *testing.T) {
	out := RenderMarkdown("~~~mermaid\ngraph TD; A-->B\n~~~")
	if !strings.Contains(out, `class="mermaid"`) || !strings.Contains(out, "graph TD;") {
		t.Fatalf("tilde mermaid fence not rendered: %s", out)
	}
}

func TestRenderMarkdownWikilinkInCodeSpanNotLinked(t *testing.T) {
	out := RenderMarkdown("[[Link]] and `[[Code]]`")
	if strings.Count(out, `href="/note/link"`) != 1 {
		t.Fatalf("expected exactly one real wikilink: %s", out)
	}
}
