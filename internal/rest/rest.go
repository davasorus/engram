// Package rest exposes the engram engine as a JSON HTTP API. Like the MCP
// adapter, it is thin: handlers call the shared core.Engine so both
// interfaces stay in lockstep.
package rest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/davasorus/engram/internal/core"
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
	mux.HandleFunc("GET /api/notes", a.list)
	mux.HandleFunc("POST /api/notes", a.write)
	mux.HandleFunc("GET /api/notes/{id}", a.get)
	mux.HandleFunc("PATCH /api/notes/{id}", a.patch)
	mux.HandleFunc("DELETE /api/notes/{id}", a.delete)
	mux.HandleFunc("GET /api/notes/{id}/links", a.links)
	mux.HandleFunc("GET /api/notes/{id}/suggestions", a.suggestions)
	mux.HandleFunc("GET /api/notes/{id}/summary", a.summary)
	mux.HandleFunc("POST /api/reembed", a.reembed)
	mux.HandleFunc("GET /api/stats", a.stats)
	mux.HandleFunc("GET /api/health", a.health)
	return mux
}

func (a *API) health(w http.ResponseWriter, r *http.Request) {
	h, err := a.eng.Health(r.Context(), r.URL.Query().Get("probe") == "1")
	if err != nil {
		writeInternalError(r, err)
		writeErr(w, http.StatusInternalServerError, "internal server error")
		return
	}
	body := map[string]any{
		"status":          "ok",
		"notes":           h.Notes,
		"missing_vectors": h.MissingVector,
	}
	if h.Embedder != "" {
		body["embedder"] = h.Embedder
	}
	writeJSON(w, http.StatusOK, body)
}

func (a *API) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if q == "" {
		writeErr(w, http.StatusBadRequest, "missing ?q=")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	kind := r.URL.Query().Get("kind")
	filter, err := core.FilterFromQuery(r.URL.Query())
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	hits, err := a.eng.SearchFiltered(r.Context(), filter, q, limit, kind)
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, hits)
}

func (a *API) list(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	limit, _ := strconv.Atoi(values.Get("limit"))
	offset, _ := strconv.Atoi(values.Get("offset"))
	filter, err := core.FilterFromQuery(values)
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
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
	writeJSON(w, http.StatusOK, ns)
}

type writeBody struct {
	ID          string         `json:"id"`
	Project     string         `json:"project"`
	Title       string         `json:"title"`
	Body        string         `json:"body"`
	Frontmatter map[string]any `json:"frontmatter"`
	Tags        []string       `json:"tags"`
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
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

func (a *API) write(w http.ResponseWriter, r *http.Request) {
	var b writeBody
	if err := decodeJSONBody(w, r, &b); err != nil {
		writeErr(w, http.StatusBadRequest, bodyDecodeErr(wrapMaxBytesError(err)))
		return
	}
	n, err := a.eng.Write(r.Context(), core.WriteInput{
		ID: b.ID, Project: b.Project, Title: b.Title, Body: b.Body,
		Frontmatter: b.Frontmatter, Tags: b.Tags,
	})
	if err != nil {
		writeEngErr(w, r, err)
		return
	}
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
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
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
