// Package web serves the human-facing UI: browse, read (rendered markdown),
// semantic search, and a live-preview editor. It renders server-side via
// goldmark; mermaid and KaTeX render client-side. It's a window into the
// agent's brain, not a full PKM app.
package web

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/davasorus/engram/internal/core"
)

const (
	webListLimit    = 100
	webHistoryLimit = 100
)

//go:embed templates/*.html static
var assets embed.FS

// maxPreviewBytes bounds live-preview request bodies, matching the REST API's
// maxBodyBytes.
const maxPreviewBytes = 4 * 1024 * 1024

type Server struct {
	eng   *core.Engine
	pages map[string]*template.Template
	frags *template.Template
}

func New(eng *core.Engine) (*Server, error) {
	funcs := template.FuncMap{
		"rendermd": func(v any) template.HTML {
			s, _ := v.(string)
			return template.HTML(RenderMarkdown(s))
		},
		"rendermdproject": func(v any, project string) template.HTML {
			s, _ := v.(string)
			return template.HTML(RenderMarkdownForProject(s, project))
		},
		"notepath": func(target, project string) string {
			return linkURLPath(target, project)
		},
		"dtlocal": datetimeLocalValue,
	}

	// Each page template defines {{"content"}} and {{"title"}}. Because those
	// names are shared across page files, parsing all pages into ONE template
	// set makes the last-parsed page silently overwrite the others' blocks.
	// So we build a SEPARATE template set per page, each containing only
	// base.html + shared partials + that ONE page. This isolates the content
	// block so every page renders its own.
	shared := []string{"templates/base.html", "templates/search_results.html", "templates/search_dropdown.html"}
	pageFiles := []string{"list.html", "view.html", "history.html", "revision.html", "deleted.html", "search.html", "edit.html", "stats.html"}

	pages := map[string]*template.Template{}
	for _, p := range pageFiles {
		files := append(append([]string{}, shared...), "templates/"+p)
		t, err := template.New("").Funcs(funcs).ParseFS(assets, files...)
		if err != nil {
			return nil, err
		}
		pages[p] = t
	}

	// Fragments render standalone (no base shell) for HTMX swaps.
	frags, err := template.New("").Funcs(funcs).ParseFS(assets, "templates/search_results.html", "templates/search_dropdown.html")
	if err != nil {
		return nil, err
	}

	return &Server{eng: eng, pages: pages, frags: frags}, nil
}

func (s *Server) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	staticFS, _ := fs.Sub(assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /note/{id...}", s.view)
	mux.HandleFunc("GET /history/{id...}", s.history)
	mux.HandleFunc("GET /revision/{id...}", s.revision)
	mux.HandleFunc("GET /deleted/{id...}", s.deleted)
	mux.HandleFunc("GET /search", s.search)
	mux.HandleFunc("GET /stats", s.stats)
	mux.HandleFunc("GET /frag/search", s.searchFragment)
	mux.HandleFunc("GET /edit/{id...}", s.edit)
	mux.HandleFunc("GET /new", s.newNote)
	mux.HandleFunc("POST /preview", s.preview)
	return mux
}

type listPageData struct {
	Notes         []core.Note
	Count         int
	Project       string
	Kind          string
	Query         string
	Tags          string
	Metadata      string
	CreatedAfter  string
	CreatedBefore string
	UpdatedAfter  string
	UpdatedBefore string
	NextCursor    string
	NextURL       string
	PrevURL       string
	HasPrev       bool
	Paginated     bool
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	filter, normalized, err := webFilterFromQuery(values)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	page := core.NotePage{Notes: []core.Note{}}
	cursor := values.Get("cursor")
	_, hasCursor := values["cursor"]
	if hasCursor {
		decoded, err := core.DecodeCursor(cursor)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		page, err = s.eng.ListPage(r.Context(), core.ListQuery{Filter: filter, Limit: webListLimit, After: decoded})
		if err != nil {
			log.Printf("web: index: %v", err)
			http.Error(w, "internal server error", 500)
			return
		}
	} else {
		// The home page always uses keyset pagination so the next-page link
		// cannot be disturbed by notes written while browsing.
		page, err = s.eng.ListPage(r.Context(), core.ListQuery{Filter: filter, Limit: webListLimit})
		if err != nil {
			log.Printf("web: index: %v", err)
			http.Error(w, "internal server error", 500)
			return
		}
	}
	count, _ := s.eng.Count(r.Context())
	nextURL := ""
	if page.NextCursor != "" {
		nextURL = pageURL(values, page.NextCursor)
	}
	data := listPageData{
		Notes: page.Notes, Count: count, Project: filter.Project,
		Tags: strings.Join(filter.Tags, ","), Metadata: values.Get("metadata"),
		CreatedAfter: normalized.Get("created_after"), CreatedBefore: normalized.Get("created_before"),
		UpdatedAfter: normalized.Get("updated_after"), UpdatedBefore: normalized.Get("updated_before"),
		NextCursor: page.NextCursor, NextURL: nextURL,
		HasPrev: hasCursor, PrevURL: pageURL(values, ""),
		Paginated: true,
	}
	s.render(w, "list.html", data)
}

// pageURL builds a browse URL that preserves the active filters and moves the
// keyset cursor forward. An empty cursor resets to the first page.
func pageURL(values map[string][]string, cursor string) string {
	out := url.Values{}
	for _, key := range []string{"project", "tags", "created_after", "created_before", "updated_after", "updated_before", "metadata"} {
		if v := values[key]; len(v) > 0 && v[0] != "" {
			out.Set(key, v[0])
		}
	}
	out.Set("cursor", cursor)
	return "/?" + out.Encode()
}

// searchURL builds the "see all" link for a quick-search fragment. Building
// the query in one place avoids double-escaping values before they reach
// html/template; the template remains responsible for attribute escaping.
func searchURL(q, kind string, values url.Values) string {
	out := url.Values{}
	for _, key := range []string{"project", "tags", "created_after", "created_before", "updated_after", "updated_before", "metadata"} {
		if v := values.Get(key); v != "" {
			out.Set(key, v)
		}
	}
	out.Set("q", q)
	out.Set("kind", kind)
	return "/search?" + out.Encode()
}

func (s *Server) view(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	n, err := s.eng.Read(r.Context(), id)
	if err != nil {
		if core.IsInvalidInput(err) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		log.Printf("web: view: %v", err)
		http.Error(w, "internal server error", 500)
		return
	}
	if n == nil {
		http.NotFound(w, r)
		return
	}
	bl, err := s.eng.Backlinks(r.Context(), id, "")
	if err != nil {
		log.Printf("web: view backlinks: %v", err)
	}
	s.render(w, "view.html", map[string]any{"Note": n, "Backlinks": bl, "Project": n.Project, "Kind": ""})
}

type historyPageData struct {
	Note        *core.Note
	Tombstone   *core.Tombstone
	Revisions   []core.Revision
	Unavailable bool
	Project     string
	Query       string
	Kind        string
}

// revisionPageData carries one immutable revision and a bounded line diff
// against the preceding revision, when it is still retained.
type revisionPageData struct {
	Note         *core.Note
	Revision     *core.Revision
	Previous     *core.Revision
	Diff         []diffLine
	DiffTooLarge bool
	DiffChanged  bool
	Project      string
	Query        string
	Kind         string
}

// deletedPageData is the recoverable view of a note whose live row is gone.
type deletedPageData struct {
	Tombstone *core.Tombstone
	Revision  *core.Revision
	Project   string
	Query     string
	Kind      string
}

// history renders a note's immutable revision snapshots. Restore is performed
// client-side against POST /api/notes/{id}/restore so the web UI does not
// duplicate the engine's restore path.
func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	n, err := s.eng.Read(r.Context(), id)
	if err != nil {
		if core.IsInvalidInput(err) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		log.Printf("web: history: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if n == nil {
		stone, stoneErr := s.eng.ExportTombstone(r.Context(), id)
		if stoneErr != nil && !core.IsNotConfigured(stoneErr) && !core.IsInvalidInput(stoneErr) {
			log.Printf("web: history tombstone: %v", stoneErr)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		if stone == nil {
			http.NotFound(w, r)
			return
		}
		revs, revErr := s.eng.History(r.Context(), id, webHistoryLimit)
		data := historyPageData{Tombstone: stone, Project: stone.Project}
		if revErr != nil {
			if core.IsNotConfigured(revErr) {
				data.Unavailable = true
				s.render(w, "history.html", data)
				return
			}
			log.Printf("web: deleted history: %v", revErr)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		data.Revisions = revs
		s.render(w, "history.html", data)
		return
	}
	revs, err := s.eng.History(r.Context(), id, webHistoryLimit)
	data := historyPageData{Note: n, Project: n.Project}
	if err != nil {
		if core.IsNotConfigured(err) {
			data.Unavailable = true
			s.render(w, "history.html", data)
			return
		}
		log.Printf("web: history: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	data.Revisions = revs
	s.render(w, "history.html", data)
}

// revision renders one immutable snapshot. The optional ?revision=N compares
// it with the previous retained revision using a bounded line diff.
func (s *Server) revision(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	revision, err := revisionParam(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rev, err := s.eng.Revision(r.Context(), id, revision)
	if err != nil {
		if core.IsInvalidInput(err) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		log.Printf("web: revision: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if rev == nil {
		http.NotFound(w, r)
		return
	}
	live, err := s.eng.Read(r.Context(), id)
	if err != nil {
		log.Printf("web: revision note: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	data := revisionPageData{
		Note: live, Revision: rev, Project: rev.Project, Kind: "",
	}
	previous, err := s.eng.HistoryPage(r.Context(), id, rev.Revision, 1)
	if err == nil && len(previous) == 0 && rev.Revision > 1 {
		// Defensive fallback for store implementations whose cursor semantics
		// differ from the interface contract.
		history, histErr := s.eng.History(r.Context(), id, webHistoryLimit)
		if histErr == nil {
			for _, candidate := range history {
				if candidate.Revision < rev.Revision {
					previous = []core.Revision{candidate}
					break
				}
			}
		}
	}
	if err != nil && !core.IsNotConfigured(err) {
		log.Printf("web: revision previous: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if len(previous) > 0 {
		data.Previous = &previous[0]
		diff, ok := lineDiff(previous[0].Body, rev.Body)
		data.Diff = diff
		data.DiffTooLarge = !ok
		data.DiffChanged = diffHasChanges(diff)
	}
	s.render(w, "revision.html", data)
}

// deleted renders a recoverable deleted note. The full revision stream stays
// available through history, which no longer 404s for deleted notes.
func (s *Server) deleted(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	n, err := s.eng.Read(r.Context(), id)
	if err != nil {
		if core.IsInvalidInput(err) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		log.Printf("web: deleted note: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if n != nil {
		http.Redirect(w, r, "/note/"+id, http.StatusSeeOther)
		return
	}
	stone, err := s.eng.ExportTombstone(r.Context(), id)
	if err != nil {
		if core.IsInvalidInput(err) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		log.Printf("web: deleted tombstone: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if stone == nil {
		http.NotFound(w, r)
		return
	}
	revision, err := revisionParam(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if revision == 0 {
		revision = stone.Revision
	}
	rev, err := s.eng.Revision(r.Context(), id, revision)
	if err != nil {
		log.Printf("web: deleted revision: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if rev == nil {
		http.NotFound(w, r)
		return
	}
	s.render(w, "deleted.html", deletedPageData{Tombstone: stone, Revision: rev, Project: stone.Project})
}

func revisionParam(r *http.Request) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("revision"))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0, errors.New("revision must be a positive integer")
	}
	return n, nil
}

func diffHasChanges(lines []diffLine) bool {
	for _, line := range lines {
		if line.Kind != "context" {
			return true
		}
	}
	return false
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	kind := searchKind(r.URL.Query().Get("kind"))
	filter, normalized, err := webFilterFromQuery(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var hits []core.SearchHit
	if q != "" {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		var err error
		hits, err = s.eng.SearchFiltered(r.Context(), filter, q, limit, kind)
		if err != nil {
			if core.IsInvalidInput(err) {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			log.Printf("web: search: %v", err)
			http.Error(w, "internal server error", 500)
			return
		}
	}
	vms := toVMs(hits)
	s.render(w, "search.html", map[string]any{
		"Query": q, "Kind": kind, "Project": filter.Project,
		"Tags": strings.Join(filter.Tags, ","), "Metadata": r.URL.Query().Get("metadata"),
		"CreatedAfter":  normalized.Get("created_after"),
		"CreatedBefore": normalized.Get("created_before"),
		"UpdatedAfter":  normalized.Get("updated_after"),
		"UpdatedBefore": normalized.Get("updated_before"),
		"Results":       vms, "Count": len(vms),
	})
}

// searchFragment serves result fragments for HTMX. mode=dropdown renders the
// compact nav quick-search; otherwise the full /search results list.
func (s *Server) searchFragment(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	kind := searchKind(r.URL.Query().Get("kind"))
	filter, normalized, err := webFilterFromQuery(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	mode := r.URL.Query().Get("mode")
	var hits []core.SearchHit
	if q != "" {
		limit := 0
		if mode == "dropdown" {
			limit = 6
		}
		var err error
		hits, err = s.eng.SearchFiltered(r.Context(), filter, q, limit, kind)
		if err != nil {
			if core.IsInvalidInput(err) {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			log.Printf("web: searchFragment: %v", err)
			http.Error(w, "internal server error", 500)
			return
		}
	}
	vms := toVMs(hits)
	data := map[string]any{
		"Query": q, "Kind": kind, "Project": filter.Project,
		"Tags": strings.Join(filter.Tags, ","), "Metadata": r.URL.Query().Get("metadata"),
		"CreatedAfter":  normalized.Get("created_after"),
		"CreatedBefore": normalized.Get("created_before"),
		"UpdatedAfter":  normalized.Get("updated_after"),
		"UpdatedBefore": normalized.Get("updated_before"),
		"SeeAllURL":     searchURL(q, kind, normalized),
		"Results":       vms, "Count": len(vms),
	}
	if mode == "dropdown" {
		s.renderFragment(w, "search_dropdown", data)
		return
	}
	// Push the canonical /search URL, not the /frag/search request path.
	reviewURL := searchURL(q, kind, normalized)
	if limit := r.URL.Query().Get("limit"); limit != "" {
		u, _ := url.Parse(reviewURL)
		values := u.Query()
		values.Set("limit", limit)
		u.RawQuery = values.Encode()
		reviewURL = u.String()
	}
	w.Header().Set("HX-Push-Url", reviewURL)
	s.renderFragment(w, "search_results", data)
}

// searchKind normalizes the requested search mode. Unknown values fall back
// to semantic so the selected radio always matches the query that ran.
func searchKind(kind string) string {
	switch kind {
	case "keyword", "hybrid":
		return kind
	default:
		return "semantic"
	}
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	st, err := s.eng.Stats(r.Context())
	if err != nil {
		log.Printf("web: stats: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	s.render(w, "stats.html", map[string]any{"Stats": st, "Project": "", "Kind": ""})
}

type noteEditData struct {
	Note            *core.Note
	FrontmatterJSON string
	InitialJSON     string
	Query           string
	Kind            string
	Project         string
	ETag            string
}

func editorInitialJSON(title, project, tags, frontmatter, body string) string {
	raw, err := json.Marshal(struct {
		Title       string `json:"title"`
		Project     string `json:"project"`
		Tags        string `json:"tags"`
		Frontmatter string `json:"frontmatter"`
		Body        string `json:"body"`
	}{title, project, tags, frontmatter, body})
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func (s *Server) edit(w http.ResponseWriter, r *http.Request) {
	n, err := s.eng.Read(r.Context(), r.PathValue("id"))
	if err != nil {
		if core.IsInvalidInput(err) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// A backend failure is not a missing note. Log it server-side and
		// return a generic 500 rather than misreporting it as a 404.
		log.Printf("web: edit: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if n == nil {
		http.NotFound(w, r)
		return
	}
	fm := frontmatterJSON(n.Frontmatter)
	s.render(w, "edit.html", noteEditData{
		Note: n, FrontmatterJSON: fm, Project: n.Project,
		ETag:        n.ETagValue(),
		InitialJSON: editorInitialJSON(n.Title, n.Project, strings.Join(n.Tags, ", "), fm, n.Body),
	})
}

func (s *Server) newNote(w http.ResponseWriter, r *http.Request) {
	project := strings.TrimSpace(r.URL.Query().Get("project"))
	s.render(w, "edit.html", noteEditData{
		Note: &core.Note{}, FrontmatterJSON: "{}",
		Project:     project,
		InitialJSON: editorInitialJSON("", project, "", "{}", ""),
	})
}

// frontmatterJSON serializes stored metadata for the editor. The bytes are
// HTML-escaped by html/template when interpolated into the textarea.
func frontmatterJSON(fm map[string]any) string {
	if len(fm) == 0 {
		return "{}"
	}
	b, err := json.Marshal(fm)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// preview renders posted markdown to HTML for the editor's live preview.
// Accepts either a form field 'body' (HTMX default encoding) or a JSON body.
// Bodies are bounded with the same limit as the REST write API.
func (s *Server) preview(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxPreviewBytes)
	var md, project string
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		var body struct {
			Body    string `json:"body"`
			Project string `json:"project"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeBodyError(w, err, "bad json")
			return
		}
		md = body.Body
		project = strings.TrimSpace(body.Project)
	} else {
		if err := r.ParseForm(); err != nil {
			writeBodyError(w, err, "bad form")
			return
		}
		md = r.FormValue("body")
		project = strings.TrimSpace(r.FormValue("project"))
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(RenderMarkdownForProject(md, project)))
}

// writeBodyError maps an oversized request body to 413 and other parse
// failures to 400.
func writeBodyError(w http.ResponseWriter, err error, fallback string) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	http.Error(w, fallback, http.StatusBadRequest)
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	t, ok := s.pages[name]
	if !ok {
		http.Error(w, "unknown page: "+name, http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	// The page file's top level is {{template "base" .}}, and base pulls in the
	// page's {{"content"}}/{{"title"}} blocks. So the entry point is the page
	// file itself.
	if err := t.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("web: render %s: %v", name, err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := w.Write(buf.Bytes()); err != nil {
		log.Printf("web: render: write: %v", err)
	}
}

// renderFragment renders a single {{define}}'d template by name (an HTML
// fragment, no page shell) for HTMX swaps.
func (s *Server) renderFragment(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := s.frags.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("web: renderFragment %s: %v", name, err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := w.Write(buf.Bytes()); err != nil {
		log.Printf("web: renderFragment: write: %v", err)
	}
}
