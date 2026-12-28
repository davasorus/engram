// Package rest exposes the engram engine as a JSON HTTP API. Like the MCP
// adapter, it is thin: handlers call the shared core.Engine so both
// interfaces stay in lockstep.
package rest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/davasorus/engram/internal/core"
	"github.com/davasorus/engram/internal/portability"
)

// maxBodyBytes bounds the size of a request body the server will read. It
// protects the server from an oversized POST/PATCH before it ever reaches
// core validation.
const maxBodyBytes = 4 * 1024 * 1024

type API struct {
	eng *core.Engine
}

func New(eng *core.Engine) *API { return &API{eng: eng} }

// Routes returns a mux with the REST endpoints mounted under /api/. Note
// IDs may be project-scoped ("project/slug"); callers must URL-escape the
// slash (for example "project%2Fslug"). Go's ServeMux decodes the escaped
// slash into the single {id} path value, so a raw "/project/slug" path
// does not match these routes.
func (a *API) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/search", a.search)
	mux.HandleFunc("GET /api/titles", a.titles)
	mux.HandleFunc("GET /api/notes", a.list)
	mux.HandleFunc("POST /api/notes", a.write)
	mux.HandleFunc("GET /api/notes/{id}", a.get)
	mux.HandleFunc("PATCH /api/notes/{id}", a.patch)
	mux.HandleFunc("DELETE /api/notes/{id}", a.delete)
	mux.HandleFunc("GET /api/notes/{id}/links", a.links)
	mux.HandleFunc("GET /api/notes/{id}/suggestions", a.suggestions)
	mux.HandleFunc("GET /api/notes/{id}/summary", a.summary)
	mux.HandleFunc("GET /api/notes/{id}/history", a.history)
	mux.HandleFunc("GET /api/notes/{id}/history/{revision}", a.revision)
	mux.HandleFunc("POST /api/notes/{id}/restore", a.restore)
	mux.HandleFunc("GET /api/tombstones", a.tombstones)
	mux.HandleFunc("GET /api/export", a.export)
	mux.HandleFunc("POST /api/import", a.importNotes)
	mux.HandleFunc("POST /api/revisions/purge", a.purgeRevisions)
	mux.HandleFunc("POST /api/reembed", a.reembed)
	mux.HandleFunc("GET /api/stats", a.stats)
	mux.HandleFunc("GET /api/health", a.health)
	return mux
}

func (a *API) health(w http.ResponseWriter, r *http.Request) {
	// DB-7: liveness uses a cheap ping rather than the aggregate statistics
	// query set. Counts and embedder status live at /api/stats.
	if _, err := a.eng.HealthLive(r.Context()); err != nil {
		writeEngErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (a *API) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if q == "" {
		writeErr(w, http.StatusBadRequest, "missing ?q=")
		return
	}
	limit, err := parseNonNegativeQuery(r.URL.Query(), "limit")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	values := r.URL.Query()
	kind := values.Get("kind")
	filter, err := core.FilterFromQuery(values)
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	includeBody := true
	if values.Has("include_body") {
		includeBody, err = parseBoolQuery(values, "include_body")
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	excerptChars, err := parseNonNegativeQuery(values, "excerpt_chars")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	hits, err := a.eng.SearchFiltered(r.Context(), filter, q, limit, kind)
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	if values.Has("include_body") && !includeBody {
		writeJSON(w, http.StatusOK, shapeSearchSummaries(hits, excerptChars))
		return
	}
	writeJSON(w, http.StatusOK, hits)
}

func (a *API) titles(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	limit, err := parseNonNegativeQuery(values, "limit")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	entries, err := a.eng.TitleEntries(r.Context(), values.Get("prefix"), values.Get("project"), limit)
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

func (a *API) list(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	limit, err := parseNonNegativeQuery(values, "limit")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	offset, err := parseNonNegativeQuery(values, "offset")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	filter, err := core.FilterFromQuery(values)
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	// include_body defaults to true for compatibility with the original REST
	// contract. Callers that want a compact response (the CLI) pass
	// include_body=false and receive an excerpt without a body field.
	includeBody := true
	if values.Has("include_body") {
		includeBody, err = parseBoolQuery(values, "include_body")
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	excerptChars, err := parseNonNegativeQuery(values, "excerpt_chars")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	summary := values.Has("include_body") && !includeBody
	// Passing cursor (even an empty first-page value) opts into keyset
	// pagination and returns a {notes,next_cursor} envelope. Without the
	// parameter the legacy array response remains unchanged.
	if values.Has("cursor") {
		cursor, err := core.DecodeCursor(values.Get("cursor"))
		if err != nil {
			writeEngErr(w, r, err)
			return
		}
		page, err := a.eng.ListPage(r.Context(), core.ListQuery{
			Filter: filter, Limit: limit, After: cursor,
		})
		if err != nil {
			writeEngErr(w, r, err)
			return
		}
		if summary {
			writeJSON(w, http.StatusOK, notePageSummary{
				Notes:      shapeNoteSummaries(page.Notes, excerptChars),
				NextCursor: page.NextCursor,
			})
			return
		}
		writeJSON(w, http.StatusOK, page)
		return
	}
	ns, err := a.eng.ListFiltered(r.Context(), core.ListQuery{
		Filter: filter, Limit: limit, Offset: offset,
	})
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	if summary {
		writeJSON(w, http.StatusOK, shapeNoteSummaries(ns, excerptChars))
		return
	}
	writeJSON(w, http.StatusOK, ns)
}

// parseBoolQuery accepts 1/true/0/false; an absent parameter is false.
func parseBoolQuery(values url.Values, key string) (bool, error) {
	if !values.Has(key) {
		return false, nil
	}
	switch strings.ToLower(strings.TrimSpace(values.Get(key))) {
	case "1", "true":
		return true, nil
	case "0", "false":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be true or false", key)
	}
}

// noteSummary is the compact list/search shape. Body is deliberately absent:
// an empty string here still costs bytes and encourages callers to treat the
// excerpt as note content. Use include_body=true when the real body is needed.
type noteSummary struct {
	ID          string         `json:"id"`
	Project     string         `json:"project,omitempty"`
	Title       string         `json:"title"`
	Excerpt     string         `json:"excerpt,omitempty"`
	Frontmatter map[string]any `json:"frontmatter,omitempty"`
	Links       []string       `json:"links,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	ContentHash string         `json:"content_hash,omitempty"`
	Created     time.Time      `json:"created"`
	Updated     time.Time      `json:"updated"`
	Warnings    []string       `json:"warnings,omitempty"`
}

type notePageSummary struct {
	Notes      []noteSummary `json:"notes"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

type searchHitSummary struct {
	Note  noteSummary `json:"note"`
	Score float64     `json:"score"`
	Kind  string      `json:"kind"`
}

// shapeNoteSummaries keeps list responses small by replacing bodies with a
// short excerpt. This is the REST equivalent of MCP's mem_list summary mode
// (API-1/CLI-4).
func shapeNoteSummaries(notes []core.Note, excerptChars int) []noteSummary {
	limit := excerptChars
	if limit <= 0 {
		limit = 200
	}
	out := make([]noteSummary, len(notes))
	for i, n := range notes {
		out[i] = noteSummary{
			ID: n.ID, Project: n.Project, Title: n.Title,
			Excerpt:     excerptText(n.Body, limit),
			Frontmatter: n.Frontmatter, Links: n.Links, Tags: n.Tags,
			ContentHash: n.ContentHash, Created: n.Created, Updated: n.Updated,
			Warnings: n.Warnings,
		}
	}
	return out
}

func shapeSearchSummaries(hits []core.SearchHit, excerptChars int) []searchHitSummary {
	notes := make([]core.Note, len(hits))
	for i, h := range hits {
		notes[i] = h.Note
	}
	shaped := shapeNoteSummaries(notes, excerptChars)
	out := make([]searchHitSummary, len(hits))
	for i, h := range hits {
		out[i] = searchHitSummary{Note: shaped[i], Score: h.Score, Kind: h.Kind}
	}
	return out
}

// excerptText cuts at a rune boundary and appends an ellipsis when content
// was removed. It mirrors the MCP excerpt behavior.
func excerptText(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	if limit == 1 {
		return "…"
	}
	return string(r[:limit-1]) + "…"
}

type writeBody struct {
	ID          string         `json:"id"`
	Project     string         `json:"project"`
	Title       string         `json:"title"`
	Body        string         `json:"body"`
	Frontmatter map[string]any `json:"frontmatter"`
	Tags        []string       `json:"tags"`
	IfHash      string         `json:"if_hash"`
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	// encoding/json replaces malformed UTF-8 with U+FFFD instead of
	// returning an error. Read the raw request first so CORE-8 validation
	// can reject invalid input before the decoder loses it.
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if !utf8.Valid(raw) {
		return errInvalidUTF8
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// Reject trailing data: a valid object followed by junk is a client bug
	// and silently accepting it hides protocol mismatches.
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON value")
		}
		return err
	}
	return nil
}

var errInvalidUTF8 = errors.New("request body must be valid UTF-8")

func (a *API) write(w http.ResponseWriter, r *http.Request) {
	var b writeBody
	if err := decodeJSONBody(w, r, &b); err != nil {
		writeErr(w, http.StatusBadRequest, bodyDecodeErr(wrapMaxBytesError(err)))
		return
	}
	in := core.WriteInput{
		ID: b.ID, Project: b.Project, Title: b.Title, Body: b.Body,
		Frontmatter: b.Frontmatter, Tags: b.Tags,
	}
	ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
	if b.IfHash != "" {
		ifMatch = strings.TrimSpace(b.IfHash)
	}
	if ifMatch != "" {
		if b.IfHash != "" {
			// if_hash is a content hash, not an ETag. A stale value
			// must conflict even if the timestamp is unknown.
			in.Expect = &core.NoteVersion{ContentHash: b.IfHash}
		} else {
			expected, err := core.ParseETag(ifMatch)
			if err != nil {
				writeErr(w, http.StatusBadRequest, "invalid If-Match")
				return
			}
			in.Expect = expected
		}
	}
	n, err := a.eng.Write(r.Context(), in)
	if err != nil {
		if core.IsConflict(err) {
			writeConflictWithNote(w, r, a.eng, in.ID, err)
			return
		}
		writeEngErr(w, r, err)
		return
	}
	n.ETag = n.ETagValue()
	w.Header().Set("ETag", n.ETag)
	writeJSON(w, http.StatusOK, n)
}

func (a *API) get(w http.ResponseWriter, r *http.Request) {
	n, err := a.eng.Read(r.Context(), r.PathValue("id"))
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	if n == nil {
		writeErr(w, http.StatusNotFound, "note not found")
		return
	}
	w.Header().Set("ETag", n.ETagValue())
	writeJSON(w, http.StatusOK, n)
}

type patchBody struct {
	OldStr string `json:"old_str"`
	NewStr string `json:"new_str"`
}

func (a *API) patch(w http.ResponseWriter, r *http.Request) {
	var b patchBody
	if err := decodeJSONBody(w, r, &b); err != nil {
		writeErr(w, http.StatusBadRequest, bodyDecodeErr(wrapMaxBytesError(err)))
		return
	}
	n, err := a.eng.Patch(r.Context(), r.PathValue("id"), b.OldStr, b.NewStr)
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (a *API) delete(w http.ResponseWriter, r *http.Request) {
	if err := a.eng.Delete(r.Context(), r.PathValue("id")); err != nil {
		writeEngErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": r.PathValue("id")})
}

func (a *API) links(w http.ResponseWriter, r *http.Request) {
	bl, err := a.eng.Backlinks(r.Context(), r.PathValue("id"), "")
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, bl)
}

func (a *API) suggestions(w http.ResponseWriter, r *http.Request) {
	limit, err := parseNonNegativeQuery(r.URL.Query(), "limit")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	hits, err := a.eng.SuggestLinks(r.Context(), r.PathValue("id"), limit)
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, hits)
}

func (a *API) summary(w http.ResponseWriter, r *http.Request) {
	s, err := a.eng.Summarize(r.Context(), r.PathValue("id"))
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"summary": s})
}

func (a *API) stats(w http.ResponseWriter, r *http.Request) {
	st, err := a.eng.Stats(r.Context())
	if err != nil {
		writeInternalError(r, err)
		writeErr(w, http.StatusInternalServerError, "internal server error")
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (a *API) history(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	limit, err := parseNonNegativeQuery(values, "limit")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var before int64
	if values.Has("before") {
		before, err = strconv.ParseInt(values.Get("before"), 10, 64)
		if err != nil || before < 0 {
			writeErr(w, http.StatusBadRequest, "before must be a non-negative integer")
			return
		}
	}
	var revs []core.Revision
	if values.Has("before") {
		revs, err = a.eng.HistoryPage(r.Context(), r.PathValue("id"), before, limit)
	} else {
		revs, err = a.eng.History(r.Context(), r.PathValue("id"), limit)
	}
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	if revs == nil {
		revs = []core.Revision{}
	}
	writeJSON(w, http.StatusOK, revs)
}

func (a *API) revision(w http.ResponseWriter, r *http.Request) {
	revision, err := strconv.ParseInt(r.PathValue("revision"), 10, 64)
	if err != nil || revision <= 0 {
		writeErr(w, http.StatusBadRequest, "revision must be a positive integer")
		return
	}
	rev, err := a.eng.Revision(r.Context(), r.PathValue("id"), revision)
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	if rev == nil {
		writeErr(w, http.StatusNotFound, "revision not found")
		return
	}
	writeJSON(w, http.StatusOK, rev)
}

func (a *API) restore(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Revision int64 `json:"revision"`
	}
	// An empty body means "restore latest"; a non-empty body must be one
	// valid JSON object with no trailing values.
	if r.Body != nil {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil {
			writeErr(w, http.StatusBadRequest, bodyDecodeErr(wrapMaxBytesError(err)))
			return
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&body); err != nil {
				writeErr(w, http.StatusBadRequest, bodyDecodeErr(wrapMaxBytesError(err)))
				return
			}
			if err := dec.Decode(&struct{}{}); err != io.EOF {
				writeErr(w, http.StatusBadRequest, "invalid JSON body")
				return
			}
			if body.Revision < 0 {
				writeErr(w, http.StatusBadRequest, "revision must not be negative")
				return
			}
		}
	}
	n, err := a.eng.Restore(r.Context(), r.PathValue("id"), body.Revision)
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (a *API) tombstones(w http.ResponseWriter, r *http.Request) {
	limit, err := parseNonNegativeQuery(r.URL.Query(), "limit")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	stones, err := a.eng.Tombstones(r.Context(), limit)
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	if stones == nil {
		stones = []core.Tombstone{}
	}
	writeJSON(w, http.StatusOK, stones)
}

// parseNonNegativeQuery parses an optional integer query parameter. An
// absent parameter returns zero (the server's normal default); a present
// malformed or negative value is a client error rather than silently
// selecting the default.
func parseNonNegativeQuery(values url.Values, key string) (int, error) {
	if !values.Has(key) {
		return 0, nil
	}
	n, err := strconv.Atoi(values.Get(key))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer", key)
	}
	return n, nil
}

// export returns portable content. By default it streams JSONL for the
// current notes; include=history adds revision streams and tombstones;
// format=markdown returns a JSON bundle with a manifest and individual
// markdown files. A single note can be exported by ID, optionally at a
// specific revision.
func (a *API) export(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	format := strings.ToLower(values.Get("format"))
	if format == "" {
		format = "jsonl"
	}
	if format != "jsonl" && format != "markdown" {
		writeErr(w, http.StatusBadRequest, "format must be jsonl or markdown")
		return
	}
	include := strings.ToLower(strings.TrimSpace(values.Get("include")))
	if include == "" {
		include = "notes"
	}
	if include != "notes" && include != "history" {
		writeErr(w, http.StatusBadRequest, "include must be notes or history")
		return
	}
	if include == "history" {
		for _, key := range []string{"tags", "created_after", "created_before", "updated_after", "updated_before", "metadata", "limit"} {
			if values.Has(key) {
				writeErr(w, http.StatusBadRequest, "include=history cannot be combined with "+key+"; deleted notes are not filtered")
				return
			}
		}
	}
	if values.Has("limit") {
		limit, err := strconv.Atoi(values.Get("limit"))
		if err != nil || limit < 0 {
			writeErr(w, http.StatusBadRequest, "limit must be a non-negative integer")
			return
		}
	}

	var records []portability.Record
	if id := values.Get("id"); id != "" {
		if values.Has("project") || values.Has("tags") || values.Has("limit") {
			writeErr(w, http.StatusBadRequest, "project, tags, and limit cannot be combined with id")
			return
		}
		if values.Has("revision") {
			revision, err := strconv.ParseInt(values.Get("revision"), 10, 64)
			if err != nil || revision <= 0 {
				writeErr(w, http.StatusBadRequest, "revision must be a positive integer")
				return
			}
			rev, err := a.eng.Revision(r.Context(), id, revision)
			if err != nil {
				writeEngErr(w, r, err)
				return
			}
			if rev == nil {
				writeErr(w, http.StatusNotFound, "revision not found")
				return
			}
			records = append(records, portability.RevisionRecord(*rev))
			writeExport(w, format, records)
			return
		}
		if include == "history" {
			recs, found, err := a.exportOneHistory(r, id)
			if err != nil {
				writeEngErr(w, r, err)
				return
			}
			if !found {
				writeErr(w, http.StatusNotFound, "note not found")
				return
			}
			writeExport(w, format, recs)
			return
		}
		n, err := a.eng.Read(r.Context(), id)
		if err != nil {
			writeEngErr(w, r, err)
			return
		}
		if n == nil {
			writeErr(w, http.StatusNotFound, "note not found")
			return
		}
		records = append(records, portability.NoteRecord(*n))
	} else {
		if values.Has("revision") {
			writeErr(w, http.StatusBadRequest, "revision requires id")
			return
		}
		limit, err := parseNonNegativeQuery(values, "limit")
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		filter, err := core.FilterFromQuery(values)
		if err != nil {
			writeEngErr(w, r, err)
			return
		}
		notes, err := a.eng.ExportNotes(r.Context(), core.ListQuery{Filter: filter, Limit: limit})
		if err != nil {
			writeEngErr(w, r, err)
			return
		}
		for _, n := range notes {
			if include == "history" {
				recs, found, err := a.exportOneHistory(r, n.ID)
				if err != nil {
					writeEngErr(w, r, err)
					return
				}
				if found {
					records = append(records, recs...)
				} else {
					records = append(records, portability.NoteRecord(n))
				}
			} else {
				records = append(records, portability.NoteRecord(n))
			}
		}
		if include == "history" {
			strecs, err := a.exportTombstoneHistory(r, filter.Project)
			if err != nil {
				writeEngErr(w, r, err)
				return
			}
			records = append(records, strecs...)
		}
	}
	writeExport(w, format, records)
}

func writeExport(w http.ResponseWriter, format string, records []portability.Record) {
	if format == "markdown" {
		writeJSON(w, http.StatusOK, portability.Markdown(records))
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", `attachment; filename="engram-export.jsonl"`)
	w.WriteHeader(http.StatusOK)
	_ = portability.WriteJSONL(w, records)
}

// exportOneHistory returns a note's full revision stream. A live note with
// no recorded revisions is exported as a normal note record so pre-history
// vaults remain portable. Deleted notes are found through their revision
// stream and tombstone.
func (a *API) exportOneHistory(r *http.Request, id string) ([]portability.Record, bool, error) {
	var out []portability.Record
	after := int64(0)
	for {
		revs, err := a.eng.ExportRevisions(r.Context(), id, after, core.MaxListLimit)
		if err != nil {
			if core.IsNotConfigured(err) {
				n, readErr := a.eng.Read(r.Context(), id)
				if readErr != nil {
					return nil, false, readErr
				}
				if n == nil {
					return nil, false, nil
				}
				return []portability.Record{portability.NoteRecord(*n)}, true, nil
			}
			return nil, false, err
		}
		if len(revs) == 0 {
			break
		}
		for _, rev := range revs {
			out = append(out, portability.RevisionRecord(rev))
		}
		after = revs[len(revs)-1].Revision
		if len(revs) < core.MaxListLimit {
			break
		}
	}
	stone, err := a.eng.ExportTombstone(r.Context(), id)
	if err != nil {
		if core.IsNotConfigured(err) {
			if len(out) == 0 {
				n, readErr := a.eng.Read(r.Context(), id)
				if readErr != nil {
					return nil, false, readErr
				}
				if n == nil {
					return nil, false, nil
				}
				out = append(out, portability.NoteRecord(*n))
			}
			return out, true, nil
		}
		return nil, false, err
	}
	if stone != nil {
		out = append(out, portability.TombstoneRecord(*stone))
	}
	if len(out) == 0 {
		n, err := a.eng.Read(r.Context(), id)
		if err != nil {
			return nil, false, err
		}
		if n == nil {
			return nil, false, nil
		}
		out = append(out, portability.NoteRecord(*n))
	}
	return out, true, nil
}

// exportTombstoneHistory streams all deleted-note states, including the
// revision streams that hold their recoverable content.
func (a *API) exportTombstoneHistory(r *http.Request, project string) ([]portability.Record, error) {
	var out []portability.Record
	after := ""
	for {
		stones, err := a.eng.ExportTombstones(r.Context(), after, core.MaxListLimit)
		if err != nil {
			if core.IsNotConfigured(err) {
				return nil, nil
			}
			return nil, err
		}
		if len(stones) == 0 {
			break
		}
		for _, stone := range stones {
			if project != "" && stone.Project != project {
				continue
			}
			revs, err := a.eng.ExportRevisions(r.Context(), stone.NoteID, 0, core.MaxListLimit)
			if err != nil {
				return nil, err
			}
			// A very long history needs paging by the caller's store; the
			// revision pager is also used for live notes above.
			for _, rev := range revs {
				out = append(out, portability.RevisionRecord(rev))
			}
			for len(revs) == core.MaxListLimit {
				revs, err = a.eng.ExportRevisions(r.Context(), stone.NoteID, revs[len(revs)-1].Revision, core.MaxListLimit)
				if err != nil {
					return nil, err
				}
				for _, rev := range revs {
					out = append(out, portability.RevisionRecord(rev))
				}
			}
			out = append(out, portability.TombstoneRecord(stone))
		}
		after = stones[len(stones)-1].NoteID
		if len(stones) < core.MaxListLimit {
			break
		}
	}
	return out, nil
}

func (a *API) importNotes(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	policy, err := portability.ParsePolicy(values.Get("policy"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	opts := portability.ImportOptions{
		Policy: policy,
		DryRun: values.Get("dry_run") == "1" || values.Get("dry_run") == "true",
	}
	format := strings.ToLower(strings.TrimSpace(values.Get("format")))
	if format == "" {
		format = "jsonl"
	}
	if format != "jsonl" && format != "markdown" {
		writeErr(w, http.StatusBadRequest, "format must be jsonl or markdown")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, portability.MaxImportBytes)
	var records []portability.Record
	if format == "markdown" {
		var bundle portability.MarkdownBundle
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&bundle); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid markdown bundle")
			return
		}
		records, err = portability.RecordsFromMarkdownBundle(bundle)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	} else {
		records, err = portability.ReadJSONL(r.Body)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	result, err := portability.NewImporter(a.eng).Import(r.Context(), records, opts)
	if errors.Is(err, portability.ErrConflict) {
		writeJSON(w, http.StatusConflict, result)
		return
	}
	if err != nil && policy == portability.PolicyFail {
		writeJSON(w, http.StatusBadRequest, result)
		return
	}
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *API) purgeRevisions(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Before string `json:"before"`
		DryRun bool   `json:"dry_run"`
	}
	if err := decodeJSONBody(w, r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, bodyDecodeErr(wrapMaxBytesError(err)))
		return
	}
	before, err := time.Parse(time.RFC3339, strings.TrimSpace(body.Before))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "before must be an RFC3339 timestamp")
		return
	}
	if body.DryRun {
		n, err := a.eng.CountPurgeHistory(r.Context(), before)
		if err != nil {
			writeEngErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"purged": n, "dry_run": true})
		return
	}
	n, err := a.eng.PurgeHistory(r.Context(), before)
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"purged": n})
}

func (a *API) reembed(w http.ResponseWriter, r *http.Request) {
	full := r.URL.Query().Get("full") == "1" || r.URL.Query().Get("full") == "true"
	n, err := a.eng.Reembed(r.Context(), full)
	if err != nil {
		writeInternalError(r, err)
		writeErr(w, http.StatusInternalServerError, "internal server error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"reembedded": n})
}

// --- helpers ----------------------------------------------------------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
	}
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": strings.TrimSpace(msg)})
}

// writeConflictWithNote returns a 409 with the current server note when a
// conditional write loses a race. This lets clients show both versions.
func writeConflictWithNote(w http.ResponseWriter, r *http.Request, eng *core.Engine, id string, err error) {
	body := map[string]any{"error": err.Error()}
	if id != "" {
		if n, readErr := eng.Read(r.Context(), id); readErr == nil && n != nil {
			n.ETag = n.ETagValue()
			body["note"] = n
		}
	}
	writeJSON(w, http.StatusConflict, body)
}

// writeEngErr maps a core.Engine error to the correct HTTP status: 400 for
// bad input, 404 for a missing note, 501 for unavailable features, and 500 for
// everything else (store or embedding failures). Unexpected failures are
// logged with request context; clients receive only a generic message.
func writeEngErr(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case core.IsInvalidInput(err):
		writeErr(w, http.StatusBadRequest, err.Error())
	case core.IsNotFound(err):
		writeErr(w, http.StatusNotFound, err.Error())
	case core.IsConflict(err), core.IsEmbeddingModelConflict(err):
		writeErr(w, http.StatusConflict, err.Error())
	case core.IsNotConfigured(err):
		writeErr(w, http.StatusNotImplemented, err.Error())
	default:
		writeInternalError(r, err)
		writeErr(w, http.StatusInternalServerError, "internal server error")
	}
}

// writeInternalError logs unexpected backend failures without exposing
// driver, SQL, host, or credential details to API clients.
func writeInternalError(r *http.Request, err error) {
	log.Printf("rest: %s %s: %v", r.Method, r.URL.EscapedPath(), err)
}

// errBodyTooLarge is the sentinel error for request bodies that exceed
// maxBodyBytes. Handlers use errors.Is to distinguish it from generic JSON
// decode errors, avoiding fragile string comparison.
var errBodyTooLarge = errors.New("http: request body too large")

// wrapMaxBytesError wraps the error returned by http.MaxBytesReader so that
// errors.Is(err, errBodyTooLarge) succeeds. http.MaxBytesReader returns an
// unexported error type, so we detect it by message prefix and wrap it.
func wrapMaxBytesError(err error) error {
	if err != nil && strings.HasPrefix(err.Error(), "http: request body too large") {
		return fmt.Errorf("%w: %s", errBodyTooLarge, err.Error())
	}
	return err
}

// bodyDecodeErr turns a JSON-decode error into a client-facing message. A
// request that was rejected for exceeding maxBodyBytes gets a specific
// message instead of a generic "invalid JSON body".
func bodyDecodeErr(err error) string {
	if errors.Is(err, errBodyTooLarge) {
		return "request body too large"
	}
	return "invalid JSON body"
}
