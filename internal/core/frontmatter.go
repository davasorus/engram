package core

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/davasorus/engram/internal/mdmodel"
)

// resolveMetadata combines body frontmatter, explicit write metadata, and
// first-class tags into the values stored on a note.
//
// Precedence is deliberate and shared by every adapter:
//   - The body is the source of truth. A key in leading body YAML wins over
//     the same key in WriteInput.Frontmatter; explicit metadata only fills
//     keys the body does not declare.
//   - Body frontmatter "tags" wins over first-class Tags when present.
//     Otherwise explicit Tags wins, then explicit frontmatter "tags".
//   - The caller's Title remains the display title; a frontmatter title is
//     retained as metadata but does not override it.
//
// The merged frontmatter is normalized through JSON so YAML-specific values
// (timestamps, non-string map keys) become valid JSONB values. The effective
// tag list is mirrored into the frontmatter "tags" key, keeping structured
// metadata and Note.Tags from drifting apart.
func resolveMetadata(in WriteInput) (map[string]any, []string, []string, error) {
	var warnings []string

	bodyFM, bodyFMOK := parseBodyFrontmatter(in.Body, &warnings)
	explicitFM, err := normalizeFrontmatter(in.Frontmatter)
	if err != nil {
		return nil, nil, nil, invalidf("invalid frontmatter: %s", err)
	}

	// Start with body metadata and let explicit metadata fill gaps only.
	merged := make(map[string]any, len(bodyFM))
	for k, v := range bodyFM {
		merged[k] = v
	}
	for k, v := range explicitFM {
		if _, exists := merged[k]; !exists {
			merged[k] = v
		}
	}

	tags := in.Tags
	tagsResolved := false
	if bodyFMOK {
		if bodyTags, present, valid := frontmatterTags(bodyFM); present {
			if valid {
				tags = bodyTags
				tagsResolved = true
			} else {
				warnings = append(warnings, "frontmatter tags must be a string or a list of scalars; ignored")
			}
		}
	}
	// A non-empty first-class Tags list is authoritative. An empty list is
	// treated as "not supplied" so adapters that always send [] (the web
	// editor) can still use explicit frontmatter tags.
	if !tagsResolved && len(tags) > 0 {
		tagsResolved = true
	}
	if !tagsResolved {
		if fmTags, present, valid := frontmatterTags(explicitFM); present {
			if !valid {
				return nil, nil, nil, invalidf("frontmatter tags must be a string or a list of scalars")
			}
			tags = fmTags
		}
	}

	// Validate tags before they are persisted, including tags sourced from
	// frontmatter rather than the caller's first-class Tags field.
	if err := validateTags(tags); err != nil {
		return nil, nil, nil, err
	}
	if len(tags) == 0 {
		delete(merged, "tags")
	} else {
		merged["tags"] = append([]string(nil), tags...)
	}
	if len(merged) == 0 {
		merged = nil
	}
	return merged, tags, warnings, nil
}

// parseBodyFrontmatter parses leading YAML without altering the body. Invalid
// YAML is a metadata warning, not a write failure: the raw body remains the
// source of truth and round-trips unchanged.
func parseBodyFrontmatter(body string, warnings *[]string) (map[string]any, bool) {
	doc := mdmodel.Parse(body)
	if doc.Err != nil {
		*warnings = append(*warnings, "invalid frontmatter YAML ignored: "+doc.Err.Error())
		return nil, false
	}
	if len(doc.Frontmatter) == 0 {
		return nil, true
	}
	fm, err := normalizeFrontmatter(doc.Frontmatter)
	if err != nil {
		*warnings = append(*warnings, "frontmatter metadata could not be stored: "+err.Error())
		return nil, false
	}
	return fm, true
}

// normalizeFrontmatter converts arbitrary YAML/JSON-decoded values into a
// JSON-compatible map. yaml.v3 can produce time.Time, binary, and non-string
// map keys that the JSONB column cannot store directly.
func normalizeFrontmatter(in map[string]any) (map[string]any, error) {
	if len(in) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// frontmatterHasTags reports whether fm contains a tags key, including a
// key with an invalid value; resolveMetadata will surface the appropriate
// error or warning for it.
func frontmatterHasTags(fm map[string]any) bool {
	if fm == nil {
		return false
	}
	_, ok := fm["tags"]
	return ok
}

// frontmatterTags extracts a tags value. present reports whether the key
// existed; valid reports whether it had a supported scalar-list shape.
func frontmatterTags(fm map[string]any) (tags []string, present, valid bool) {
	if fm == nil {
		return nil, false, true
	}
	v, ok := fm["tags"]
	if !ok {
		return nil, false, true
	}
	switch t := v.(type) {
	case nil:
		return nil, true, true
	case string:
		if strings.TrimSpace(t) == "" {
			return nil, true, false
		}
		return []string{t}, true, true
	case []string:
		return append([]string(nil), t...), true, true
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			switch s := item.(type) {
			case string:
				out = append(out, s)
			case fmt.Stringer:
				out = append(out, s.String())
			case float64, bool:
				out = append(out, fmt.Sprint(s))
			default:
				return nil, true, false
			}
		}
		return out, true, true
	default:
		return nil, true, false
	}
}
