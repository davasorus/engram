package core

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// validateFilter enforces the same bounds for list and search filters.
func validateFilter(f NoteFilter) error {
	if f.Project != "" {
		if len([]rune(f.Project)) > MaxProjectLen {
			return invalidf("project exceeds %d characters", MaxProjectLen)
		}
		if err := validateID(f.Project); err != nil {
			return invalidf("invalid project: %s", err.Error())
		}
	}
	if err := validateTags(f.Tags); err != nil {
		return err
	}
	if f.CreatedAfter != nil && f.CreatedBefore != nil && f.CreatedAfter.After(*f.CreatedBefore) {
		return invalidf("created_after must not be later than created_before")
	}
	if f.UpdatedAfter != nil && f.UpdatedBefore != nil && f.UpdatedAfter.After(*f.UpdatedBefore) {
		return invalidf("updated_after must not be later than updated_before")
	}
	return nil
}

// EncodeCursor serializes a keyset cursor as an opaque URL-safe token.
func EncodeCursor(c NoteCursor) string {
	if c.ID == "" || c.Updated.IsZero() {
		return ""
	}
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor parses a token produced by EncodeCursor. Empty input means
// "start from the beginning" and is not an error.
func DecodeCursor(raw string) (*NoteCursor, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	if len(raw) > 1024 {
		return nil, invalidf("cursor is too long")
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, invalidf("invalid cursor")
	}
	var c NoteCursor
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, invalidf("invalid cursor")
	}
	if c.ID == "" || c.Updated.IsZero() {
		return nil, invalidf("invalid cursor")
	}
	if err := validateID(c.ID); err != nil {
		return nil, invalidf("invalid cursor")
	}
	return &c, nil
}

// ParseFilterTime accepts RFC3339 timestamps for query-string filters.
func ParseFilterTime(raw string) (*time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, invalidf("invalid timestamp %q: use RFC3339", raw)
	}
	t = t.UTC()
	return &t, nil
}

// FilterFromQuery builds a NoteFilter from URL query parameters. The
// metadata filter is a JSON object, e.g. metadata={"type":"decision"}.
func FilterFromQuery(values map[string][]string) (NoteFilter, error) {
	get := func(key string) string {
		if vs := values[key]; len(vs) > 0 {
			return vs[0]
		}
		return ""
	}
	f := NoteFilter{Project: strings.TrimSpace(get("project"))}
	if raw := strings.TrimSpace(get("tags")); raw != "" {
		for _, t := range strings.Split(raw, ",") {
			if t = strings.TrimSpace(t); t != "" {
				f.Tags = append(f.Tags, t)
			}
		}
	}
	for _, p := range []struct {
		key string
		dst **time.Time
	}{
		{"created_after", &f.CreatedAfter},
		{"created_before", &f.CreatedBefore},
		{"updated_after", &f.UpdatedAfter},
		{"updated_before", &f.UpdatedBefore},
	} {
		t, err := ParseFilterTime(get(p.key))
		if err != nil {
			return NoteFilter{}, err
		}
		*p.dst = t
	}
	if raw := strings.TrimSpace(get("metadata")); raw != "" {
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return NoteFilter{}, invalidf("metadata must be a JSON object")
		}
		if m == nil {
			return NoteFilter{}, invalidf("metadata must be a JSON object")
		}
		f.Metadata = m
	}
	return f, nil
}

// FilterFromValues is a convenience wrapper for url.Values.
func FilterFromValues(v map[string][]string) (NoteFilter, error) {
	return FilterFromQuery(v)
}

func (f NoteFilter) String() string {
	b, _ := json.Marshal(f)
	return string(b)
}
