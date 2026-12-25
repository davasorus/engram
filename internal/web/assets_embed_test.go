package web

import (
	"io/fs"
	"testing"
)

func TestVendoredAssetsEmbedded(t *testing.T) {
	for _, p := range []string{
		"static/mermaid.min.js",
		"static/katex/katex.min.js",
		"static/katex/katex.min.css",
		"static/katex/fonts/KaTeX_Main-Regular.woff2",
	} {
		if _, err := fs.Stat(assets, p); err != nil {
			t.Errorf("embedded asset %s: %v", p, err)
		}
	}
}
