package web

import (
	"io/fs"
	"regexp"
	"testing"
)

// The CSP has no 'unsafe-inline' for scripts, so an inline event handler is
// silently dead in every browser. Handlers belong in static/app.js.
func TestTemplatesHaveNoInlineEventHandlers(t *testing.T) {
	inline := regexp.MustCompile(`(?i)\son[a-z]+\s*=`)
	files, err := fs.Glob(assets, "templates/*.html")
	if err != nil || len(files) == 0 {
		t.Fatalf("templates: %v %v", files, err)
	}
	for _, f := range files {
		raw, err := fs.ReadFile(assets, f)
		if err != nil {
			t.Fatal(err)
		}
		if m := inline.Find(raw); m != nil {
			t.Errorf("%s: inline handler %q is blocked by the CSP", f, m)
		}
	}
}
