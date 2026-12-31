package web

import (
	"net/url"
	"strings"
	"time"

	"github.com/davasorus/engram/internal/core"
)

// datetimeLocalLayouts are the browser's datetime-local wire formats. They
// carry no zone. The web UI treats them as UTC so a value submitted from one
// browser is interpreted identically by the server and by shared links.
var datetimeLocalLayouts = []string{
	"2006-01-02T15:04",
	"2006-01-02T15:04:05",
	"2006-01-02T15:04:05.999999999",
}

// webFilterFromQuery normalizes datetime-local inputs to RFC3339 before the
// shared filter parser runs. RFC3339 links remain valid; malformed values are
// left for core.FilterFromQuery to reject with its usual 400 response.
func webFilterFromQuery(values url.Values) (core.NoteFilter, url.Values, error) {
	normalized := make(url.Values, len(values))
	for key, vals := range values {
		normalized[key] = append([]string(nil), vals...)
	}
	for _, key := range []string{"created_after", "created_before", "updated_after", "updated_before"} {
		raw := strings.TrimSpace(normalized.Get(key))
		if raw == "" {
			continue
		}
		if t, ok := parseDatetimeLocal(raw); ok {
			normalized.Set(key, t.Format(time.RFC3339))
		}
	}
	filter, err := core.FilterFromQuery(normalized)
	return filter, normalized, err
}

func parseDatetimeLocal(raw string) (time.Time, bool) {
	for _, layout := range datetimeLocalLayouts {
		t, err := time.ParseInLocation(layout, raw, time.UTC)
		if err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// datetimeLocalValue renders a filter value for an <input type=datetime-local>.
// Invalid values become empty because the handler has already rejected them.
func datetimeLocalValue(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		if local, ok := parseDatetimeLocal(raw); ok {
			t = local
		} else {
			return ""
		}
	}
	return t.UTC().Format("2006-01-02T15:04:05")
}
