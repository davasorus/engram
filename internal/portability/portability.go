// Package portability moves notes between engram instances without a raw
// Postgres dump. Exports are versioned JSON Lines: each record is one note's
// current content (or an explicit revision), excluding derived embeddings.
// Imports validate records and either re-create notes through the core
// engine or report per-record conflicts.
package portability

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/davasorus/engram/internal/core"
)

// FormatVersion is the JSONL export schema version. Additive changes keep
// this value; incompatible changes must increment it.
const FormatVersion = 1

// MaxImportBytes bounds a complete import request. Individual JSONL records
// are additionally bounded by MaxRecordBytes while scanning. The request cap
// is deliberately much larger than one record so a real multi-note export can
// be restored, while still preventing unbounded request bodies.
const MaxImportBytes = 64 << 20 // 64 MiB

// MaxExportBytes bounds the export body a CLI client will accept. The server
// streams JSONL, so this is a client-side safety bound rather than a format
// limit; callers that need larger exports can use the REST API directly.
const MaxExportBytes = 64 << 20 // 64 MiB

// MaxRecordBytes bounds one JSONL line while scanning. It includes the note
// body plus JSON escaping and the other record fields. A valid UTF-8 body can
// expand by up to 6x in JSON (a control byte becomes \u00XX), so the scanner
// must allow for that worst case rather than rejecting our own exports.
const MaxRecordBytes = 6*core.MaxBodyLen + 4<<20

// Record is one portable note. Vector data is deliberately absent: import
// re-embeds from title/body so the target instance can use its own model.
//
// Kind distinguishes ordinary live-note records from revision history and
// deletion tombstones. Older exports omitted Kind; readers infer it from
// Revision/Op/DeletedAt.
type Record struct {
	Version     int            `json:"version"`
	Kind        string         `json:"kind,omitempty"`
	ID          string         `json:"id"`
	Project     string         `json:"project,omitempty"`
	Title       string         `json:"title"`
	Body        string         `json:"body"`
	Frontmatter map[string]any `json:"frontmatter,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	Links       []string       `json:"links,omitempty"`
	ContentHash string         `json:"content_hash,omitempty"`
	Created     time.Time      `json:"created"`
	Updated     time.Time      `json:"updated"`
	Revision    int64          `json:"revision,omitempty"`
	Op          string         `json:"op,omitempty"`
	RecordedAt  *time.Time     `json:"recorded_at,omitempty"`
	DeletedAt   *time.Time     `json:"deleted_at,omitempty"`
}

// Record kinds. Empty is treated as a normal note when reading older
// exports that predate history support.
const (
	KindNote      = "note"
	KindRevision  = "revision"
	KindTombstone = "tombstone"
)

// RecordKind returns the effective kind, inferring it for legacy records.
func RecordKind(r Record) string {
	switch r.Kind {
	case KindNote, KindRevision, KindTombstone:
		return r.Kind
	case "":
		switch {
		case r.DeletedAt != nil:
			return KindTombstone
		case r.Revision > 0 || r.Op != "":
			return KindRevision
		default:
			return KindNote
		}
	default:
		return r.Kind
	}
}

// ValidateKind rejects an unknown explicit kind rather than silently
// treating it as history during import.
func ValidateKind(r Record) error {
	switch RecordKind(r) {
	case KindNote, KindRevision, KindTombstone:
		return nil
	default:
		return fmt.Errorf("unknown record kind %q", r.Kind)
	}
}

// NoteRecord converts a live note into an export record.
func NoteRecord(n core.Note) Record {
	return Record{
		Version: FormatVersion, Kind: KindNote, ID: n.ID, Project: n.Project, Title: n.Title,
		Body: n.Body, Frontmatter: n.Frontmatter, Tags: n.Tags, Links: n.Links,
		ContentHash: n.ContentHash, Created: n.Created, Updated: n.Updated,
	}
}

// RevisionRecord converts a historical revision into an export record.
func RevisionRecord(r core.Revision) Record {
	rec := Record{
		Version: FormatVersion, Kind: KindRevision, ID: r.NoteID, Project: r.Project, Title: r.Title,
		Body: r.Body, Frontmatter: r.Frontmatter, Tags: r.Tags, Links: r.Links,
		ContentHash: r.ContentHash, Created: r.Created, Updated: r.Updated,
		Revision: r.Revision, Op: r.Op,
	}
	if !r.RecordedAt.IsZero() {
		recorded := r.RecordedAt
		rec.RecordedAt = &recorded
	}
	return rec
}

// TombstoneRecord converts a deleted-note marker into an export record. The
// final content stays in the accompanying revision records.
func TombstoneRecord(t core.Tombstone) Record {
	deleted := t.DeletedAt
	return Record{
		Version: FormatVersion, Kind: KindTombstone, ID: t.NoteID,
		Project: t.Project, Title: t.Title, Revision: t.Revision,
		DeletedAt: &deleted,
	}
}

// WriteJSONL writes records as newline-delimited JSON. It writes a complete
// stream or returns an error; partial output remains the caller's concern.
func WriteJSONL(w io.Writer, records []Record) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, rec := range records {
		if rec.Version == 0 {
			rec.Version = FormatVersion
		}
		if err := enc.Encode(rec); err != nil {
			return err
		}
	}
	return nil
}

// ReadJSONL decodes and validates records one at a time. Empty lines are
// skipped; each non-empty line must be a complete JSON object.
func ReadJSONL(r io.Reader) ([]Record, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), MaxRecordBytes)
	var out []Record
	line := 0
	for scanner.Scan() {
		line++
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		var rec Record
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&rec); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		// Each line is exactly one JSON value. Decode a second time and
		// require EOF: json.Decoder.More only reports whether the *next* token
		// is another array/object element, so it misses trailing garbage and
		// additional top-level values here.
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			return nil, fmt.Errorf("line %d: unexpected trailing JSON", line)
		}
		if err := ValidateRecord(rec); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		out = append(out, rec)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ValidateRecord rejects records that cannot be safely imported. Title/body
// and ID checks mirror normal write validation; the body must remain UTF-8.
func ValidateRecord(rec Record) error {
	if rec.Version != 0 && rec.Version != FormatVersion {
		return fmt.Errorf("unsupported export version %d", rec.Version)
	}
	if strings.TrimSpace(rec.ID) == "" {
		return fmt.Errorf("id is required")
	}
	if err := core.ValidateID(rec.ID); err != nil {
		return fmt.Errorf("invalid id: %w", err)
	}
	if rec.Project != "" {
		if err := core.ValidateID(rec.Project); err != nil {
			return fmt.Errorf("invalid project: %w", err)
		}
	}
	if len([]rune(rec.ID)) > core.MaxIDLen {
		return fmt.Errorf("id exceeds %d characters", core.MaxIDLen)
	}
	if err := validateRecordKind(rec); err != nil {
		return err
	}
	if err := ValidateKind(rec); err != nil {
		return err
	}
	// Reuse the engine's write validation for title/body/project/tags.
	if _, err := exportNote(rec); err != nil {
		return err
	}
	if len(rec.Body) > core.MaxBodyLen {
		return fmt.Errorf("body exceeds %d bytes", core.MaxBodyLen)
	}
	if !utf8.ValidString(rec.Body) {
		return fmt.Errorf("body is not valid UTF-8")
	}
	return nil
}

func validateRecordKind(rec Record) error {
	switch RecordKind(rec) {
	case KindNote:
		if rec.Revision != 0 {
			return fmt.Errorf("note record must not carry a revision")
		}
		if rec.Op != "" {
			return fmt.Errorf("note record must not carry an op")
		}
		if rec.DeletedAt != nil {
			return fmt.Errorf("note record must not carry deleted_at")
		}
	case KindRevision:
		if rec.Revision <= 0 {
			return fmt.Errorf("revision must be positive")
		}
		switch rec.Op {
		case core.RevisionCreate, core.RevisionUpdate, core.RevisionPatch, core.RevisionDelete, core.RevisionRestore:
		default:
			return fmt.Errorf("invalid revision op %q", rec.Op)
		}
		if rec.DeletedAt != nil {
			return fmt.Errorf("revision record must not carry deleted_at")
		}
	case KindTombstone:
		if rec.Revision <= 0 {
			return fmt.Errorf("tombstone revision must be positive")
		}
		if rec.DeletedAt == nil {
			return fmt.Errorf("tombstone deleted_at is required")
		}
	}
	return nil
}

func exportNote(rec Record) (core.Note, error) {
	n := core.Note{
		ID: rec.ID, Project: rec.Project, Title: rec.Title, Body: rec.Body,
		Frontmatter: rec.Frontmatter, Tags: rec.Tags, Links: rec.Links,
		ContentHash: rec.ContentHash, Created: rec.Created, Updated: rec.Updated,
	}
	// validateWriteInput is unexported; validate through an engine write
	// only after structural checks that do not need the store.
	if strings.TrimSpace(n.Title) == "" {
		return core.Note{}, fmt.Errorf("title is required")
	}
	if len([]rune(n.Title)) > core.MaxTitleLen {
		return core.Note{}, fmt.Errorf("title exceeds %d characters", core.MaxTitleLen)
	}
	if n.Project != "" && len([]rune(n.Project)) > core.MaxProjectLen {
		return core.Note{}, fmt.Errorf("project exceeds %d characters", core.MaxProjectLen)
	}
	if len(n.Tags) > core.MaxTags {
		return core.Note{}, fmt.Errorf("too many tags (max %d)", core.MaxTags)
	}
	for _, tag := range n.Tags {
		if strings.TrimSpace(tag) == "" {
			return core.Note{}, fmt.Errorf("tags must not be empty")
		}
		if len([]rune(tag)) > core.MaxTagLen {
			return core.Note{}, fmt.Errorf("tag %q exceeds %d characters", tag, core.MaxTagLen)
		}
	}
	return n, nil
}

// ConflictPolicy controls what import does when a record's ID already exists.
type ConflictPolicy string

const (
	// PolicySkip leaves the existing note untouched.
	PolicySkip ConflictPolicy = "skip"
	// PolicyOverwrite replaces the existing note from the record.
	PolicyOverwrite ConflictPolicy = "overwrite"
	// PolicyFail aborts on the first existing ID.
	PolicyFail ConflictPolicy = "fail"
)

// ParsePolicy validates an import conflict policy.
func ParsePolicy(s string) (ConflictPolicy, error) {
	switch ConflictPolicy(strings.ToLower(strings.TrimSpace(s))) {
	case "", PolicySkip:
		return PolicySkip, nil
	case PolicyOverwrite:
		return PolicyOverwrite, nil
	case PolicyFail:
		return PolicyFail, nil
	default:
		return "", fmt.Errorf("unknown conflict policy %q (use skip, overwrite, or fail)", s)
	}
}

// ImportOptions controls an import run.
type ImportOptions struct {
	Policy ConflictPolicy
	DryRun bool
}

// Result reports per-record outcomes and aggregate counts.
type Result struct {
	Imported int            `json:"imported"`
	Skipped  int            `json:"skipped"`
	Failed   int            `json:"failed"`
	Errors   []RecordError  `json:"errors,omitempty"`
	DryRun   bool           `json:"dry_run,omitempty"`
	Would    map[string]int `json:"would,omitempty"`
}

// RecordError identifies one rejected record.
type RecordError struct {
	Line int    `json:"line,omitempty"`
	ID   string `json:"id,omitempty"`
	Err  string `json:"error"`
}

// ErrConflict marks a PolicyFail import that stopped because a record's ID
// already exists. REST maps it to 409; other failures are server errors.
var ErrConflict = errors.New("import conflict")

// Importer applies records through the core engine. It holds no storage
// knowledge; the engine decides how each write is persisted.
type Importer struct {
	eng *core.Engine
}

func NewImporter(eng *core.Engine) *Importer { return &Importer{eng: eng} }

// Import applies records. It continues past per-record failures unless the
// policy is fail, in which case the first conflict stops the run.
func (im *Importer) Import(ctx context.Context, records []Record, opts ImportOptions) (Result, error) {
	policy := opts.Policy
	if policy == "" {
		policy = PolicySkip
	}
	res := Result{DryRun: opts.DryRun}
	if opts.DryRun {
		res.Would = map[string]int{}
	}

	// PolicyFail must not leave earlier records in place when a later record
	// conflicts. Check all IDs first and refuse the run before writing.
	if policy == PolicyFail && !opts.DryRun {
		if conflict := im.firstConflict(ctx, records); conflict != "" {
			res.Failed = 1
			res.Errors = append(res.Errors, RecordError{ID: conflict, Err: "note already exists"})
			return res, fmt.Errorf("%s: %w", res.Errors[0].Err, ErrConflict)
		}
	}

	// History exports contain multiple records per note. Group them so an
	// exact import can replace the whole stream atomically, instead of
	// replaying each revision as a new write (which would renumber history).
	histories := map[string][]Record{}
	plain := make([]Record, 0, len(records))
	plainIDs := map[string]bool{}
	for _, rec := range records {
		if RecordKind(rec) == KindNote {
			plain = append(plain, rec)
			plainIDs[rec.ID] = true
			continue
		}
		histories[rec.ID] = append(histories[rec.ID], rec)
	}
	// A mixed stream has ambiguous conflict semantics: the ordinary note
	// write could recreate a note immediately before its history is restored.
	// Reject the ID once rather than allowing order to decide the outcome.
	mixed := map[string]bool{}
	for id := range histories {
		if plainIDs[id] {
			mixed[id] = true
			res.Failed++
			res.Errors = append(res.Errors, RecordError{ID: id, Err: "mixed note and history records for the same id"})
		}
	}
	for _, rec := range plain {
		if mixed[rec.ID] {
			continue
		}
		im.importOne(ctx, rec, policy, opts.DryRun, &res)
		if res.Errors != nil && policy == PolicyFail && res.Failed > 0 {
			return res, errors.New(res.Errors[len(res.Errors)-1].Err)
		}
	}
	// Stable order makes per-record errors and dry-run counts reproducible.
	ids := make([]string, 0, len(histories))
	for id := range histories {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if mixed[id] {
			continue
		}
		im.importHistory(ctx, id, histories[id], policy, opts.DryRun, &res)
		if res.Errors != nil && policy == PolicyFail && res.Failed > 0 {
			return res, errors.New(res.Errors[len(res.Errors)-1].Err)
		}
	}
	return res, nil
}

func (im *Importer) importOne(ctx context.Context, rec Record, policy ConflictPolicy, dryRun bool, res *Result) {
	if err := ValidateRecord(rec); err != nil {
		res.Failed++
		res.Errors = append(res.Errors, RecordError{ID: rec.ID, Err: err.Error()})
		return
	}
	exists, err := im.noteExists(ctx, rec.ID)
	if err != nil {
		res.Failed++
		res.Errors = append(res.Errors, RecordError{ID: rec.ID, Err: err.Error()})
		return
	}
	if exists {
		switch policy {
		case PolicySkip:
			res.Skipped++
			if dryRun {
				res.Would["skipped"]++
			}
			return
		case PolicyFail:
			res.Failed++
			res.Errors = append(res.Errors, RecordError{ID: rec.ID, Err: "note already exists"})
			return
		}
	}
	if dryRun {
		if !exists {
			res.Would["imported"]++
		} else {
			res.Would["overwritten"]++
		}
		return
	}
	in := core.WriteInput{
		ID: rec.ID, Project: rec.Project, Title: rec.Title, Body: rec.Body,
		Frontmatter: rec.Frontmatter, Tags: rec.Tags,
		Created: rec.Created, Updated: rec.Updated,
	}
	if !exists {
		in.RevisionOp = core.RevisionCreate
	} else {
		in.RevisionOp = core.RevisionUpdate
	}
	if _, err := im.eng.Write(ctx, in); err != nil {
		res.Failed++
		res.Errors = append(res.Errors, RecordError{ID: rec.ID, Err: err.Error()})
		return
	}
	res.Imported++
}

// historyRecords validates and normalizes one note's revision stream. It is
// used before both dry-run reporting and real writes so the two paths reject
// the same malformed histories.
func historyRecords(id string, recs []Record) ([]core.Revision, *core.Tombstone, error) {
	revisions := make([]core.Revision, 0, len(recs))
	var tombstone *core.Tombstone
	for _, rec := range recs {
		if err := ValidateRecord(rec); err != nil {
			return nil, nil, err
		}
		switch RecordKind(rec) {
		case KindRevision:
			revisions = append(revisions, core.Revision{
				NoteID: rec.ID, Revision: rec.Revision, Op: rec.Op,
				Project: rec.Project, Title: rec.Title, Body: rec.Body,
				Frontmatter: rec.Frontmatter, Tags: rec.Tags, Links: rec.Links,
				ContentHash: rec.ContentHash, Created: rec.Created, Updated: rec.Updated,
				RecordedAt: derefTime(rec.RecordedAt, rec.Updated),
			})
		case KindTombstone:
			if tombstone != nil {
				return nil, nil, fmt.Errorf("multiple tombstones for one note")
			}
			if rec.DeletedAt == nil {
				return nil, nil, fmt.Errorf("tombstone missing deleted_at")
			}
			tombstone = &core.Tombstone{
				NoteID: rec.ID, Project: rec.Project, Title: rec.Title,
				Revision: rec.Revision, DeletedAt: *rec.DeletedAt,
			}
		default:
			return nil, nil, fmt.Errorf("mixed note and history records for the same id")
		}
	}
	ordered, err := core.NormalizeRevisionHistory(id, revisions, tombstone)
	if err != nil {
		return nil, nil, err
	}
	return ordered, tombstone, nil
}

// importHistory restores an exact revision stream. An import without the
// optional HistoryImporter falls back to replaying live-note revisions
// through ordinary writes; deleted streams are rejected rather than
// resurrecting content in a store that cannot represent tombstones.
func (im *Importer) importHistory(ctx context.Context, id string, recs []Record, policy ConflictPolicy, dryRun bool, res *Result) {
	revisions, tombstone, err := historyRecords(id, recs)
	if err != nil {
		res.Failed++
		res.Errors = append(res.Errors, RecordError{ID: id, Err: err.Error()})
		return
	}
	exists, err := im.noteExists(ctx, id)
	if err != nil {
		res.Failed++
		res.Errors = append(res.Errors, RecordError{ID: id, Err: err.Error()})
		return
	}
	if exists {
		switch policy {
		case PolicySkip:
			res.Skipped++
			if dryRun {
				res.Would["skipped"]++
			}
			return
		case PolicyFail:
			res.Failed++
			res.Errors = append(res.Errors, RecordError{ID: id, Err: "note already exists"})
			return
		}
	}
	if dryRun {
		if !exists {
			res.Would["imported"]++
		} else {
			res.Would["overwritten"]++
		}
		return
	}
	store, ok := im.eng.Store().(core.HistoryImporter)
	if !ok {
		if tombstone != nil {
			res.Failed++
			res.Errors = append(res.Errors, RecordError{ID: id, Err: "deleted history requires a history-capable store"})
			return
		}
		// Legacy/fallback store: preserve live content via ordinary writes.
		// Each revision gets appended, so callers should use a history-capable
		// store for exact restoration.
		for _, rev := range revisions {
			im.importOne(ctx, RevisionRecord(rev), PolicyOverwrite, false, res)
		}
		return
	}
	if err := store.ReplaceHistory(ctx, id, revisions, tombstone); err != nil {
		res.Failed++
		res.Errors = append(res.Errors, RecordError{ID: id, Err: err.Error()})
		return
	}
	// Rebuild the derived vector after the exact content is in place. This
	// does not append a revision because it is index maintenance, not a
	// content mutation.
	if tombstone == nil {
		if err := im.eng.Reindex(ctx, id); err != nil {
			res.Failed++
			res.Errors = append(res.Errors, RecordError{ID: id, Err: err.Error()})
			return
		}
	}
	res.Imported++
}

func derefTime(t *time.Time, fallback time.Time) time.Time {
	if t != nil && !t.IsZero() {
		return *t
	}
	return fallback
}

// noteExists treats a deleted note as existing for import conflict policy:
// skip must not resurrect it, and overwrite must be explicit.
func (im *Importer) noteExists(ctx context.Context, id string) (bool, error) {
	n, err := im.eng.Read(ctx, id)
	if err != nil {
		return false, err
	}
	if n != nil {
		return true, nil
	}
	rev, err := im.eng.Revision(ctx, id, 0)
	if err != nil {
		if core.IsNotConfigured(err) {
			return false, nil
		}
		return false, err
	}
	return rev != nil, nil
}

// firstConflict returns the first note ID that already exists, or an empty
// string. It is used to reject a PolicyFail import before any write.
func (im *Importer) firstConflict(ctx context.Context, records []Record) string {
	seen := map[string]bool{}
	for _, rec := range records {
		if seen[rec.ID] {
			continue
		}
		seen[rec.ID] = true
		exists, err := im.noteExists(ctx, rec.ID)
		if err == nil && exists {
			return rec.ID
		}
	}
	return ""
}

// MarkdownBundle is the human-readable export shape: one entry per note,
// with a manifest preserving IDs/timestamps that do not belong in a body.
type MarkdownBundle struct {
	Manifest []ManifestEntry   `json:"manifest"`
	Files    map[string]string `json:"files"`
}

// ManifestEntry holds identity data for one markdown file.
type ManifestEntry struct {
	ID          string         `json:"id"`
	Path        string         `json:"path"`
	Project     string         `json:"project,omitempty"`
	Title       string         `json:"title"`
	Tags        []string       `json:"tags,omitempty"`
	Frontmatter map[string]any `json:"frontmatter,omitempty"`
	Created     time.Time      `json:"created"`
	Updated     time.Time      `json:"updated"`
	Revision    int64          `json:"revision,omitempty"`
	Op          string         `json:"op,omitempty"`
	RecordedAt  *time.Time     `json:"recorded_at,omitempty"`
	DeletedAt   *time.Time     `json:"deleted_at,omitempty"`
	ContentHash string         `json:"content_hash,omitempty"`
	// BodyFrontmatter marks a file whose leading YAML block is part of the
	// note body itself, not metadata emitted by the exporter. Import must
	// not strip it, because the body is stored byte-for-byte.
	BodyFrontmatter bool `json:"body_frontmatter,omitempty"`
}

// Markdown converts records to a readable bundle. A body that already
// starts with YAML frontmatter is written verbatim; otherwise explicit
// frontmatter is emitted as a leading YAML block so the file is readable.
// The manifest always preserves identity and timestamps.
func Markdown(records []Record) MarkdownBundle {
	bundle := MarkdownBundle{Files: map[string]string{}}
	for _, rec := range records {
		name := uniqueFilename(rec.ID, rec.Revision, bundle.Files)
		hasBodyFM := hasFrontmatterBlock(rec.Body)
		var b strings.Builder
		if !hasBodyFM && len(rec.Frontmatter) > 0 {
			b.WriteString("---\n")
			raw, err := yaml.Marshal(rec.Frontmatter)
			if err != nil {
				// Metadata came from JSON/YAML already, so this is
				// unexpected; fall back to JSON rather than dropping it.
				fallback, _ := json.Marshal(rec.Frontmatter)
				b.Write(fallback)
			} else {
				b.Write(raw)
			}
			b.WriteString("---\n")
		}
		b.WriteString(rec.Body)
		bundle.Files[name] = b.String()
		bundle.Manifest = append(bundle.Manifest, ManifestEntry{
			ID: rec.ID, Path: name, Project: rec.Project, Title: rec.Title,
			Tags: rec.Tags, Frontmatter: rec.Frontmatter, Created: rec.Created,
			Updated: rec.Updated, Revision: rec.Revision,
			Op: rec.Op, RecordedAt: rec.RecordedAt, DeletedAt: rec.DeletedAt,
			ContentHash: rec.ContentHash, BodyFrontmatter: hasBodyFM,
		})
	}
	return bundle
}

func hasFrontmatterBlock(body string) bool {
	return strings.HasPrefix(body, "---\n") || strings.HasPrefix(body, "---\r\n")
}

// uniqueFilename keeps paths inside a bundle flat and portable. Distinct IDs
// that normalize to the same filename get a stable digest suffix so one
// exported file cannot overwrite another in the bundle map.
func uniqueFilename(id string, revision int64, used map[string]string) string {
	stem := safeFilename(id)
	candidate := stem + ".md"
	if _, exists := used[candidate]; !exists {
		return candidate
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d", id, revision)))
	candidate = fmt.Sprintf("%s-%x.md", stem, sum[:6])
	for i := 2; ; i++ {
		if _, exists := used[candidate]; !exists {
			return candidate
		}
		candidate = fmt.Sprintf("%s-%x-%d.md", stem, sum[:6], i)
	}
}

// safeFilename keeps paths inside a bundle flat and portable. Slashes and
// control characters become dashes; an empty result gets a stable fallback.
func safeFilename(id string) string {
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), ".-")
	if out == "" {
		return "note"
	}
	if len(out) > 120 {
		out = out[:120]
	}
	return out
}

// RecordsFromMarkdownBundle reconstructs records from a Markdown bundle.
// The manifest supplies identity, timestamps, and tags. If a file begins
// with a YAML frontmatter block, its metadata is attached to the record and
// the remainder is the body, preserving the body's original bytes.
func RecordsFromMarkdownBundle(bundle MarkdownBundle) ([]Record, error) {
	var out []Record
	seen := map[string]bool{}
	for i, entry := range bundle.Manifest {
		if strings.TrimSpace(entry.ID) == "" {
			return nil, fmt.Errorf("manifest entry %d: id is required", i+1)
		}
		// A markdown bundle may contain multiple revisions of one note,
		// plus a tombstone row, so identity is (id, revision, kind).
		kind := "note"
		if entry.DeletedAt != nil {
			kind = KindTombstone
		} else if entry.Revision > 0 || entry.Op != "" {
			kind = KindRevision
		}
		key := fmt.Sprintf("%s\x00%d\x00%s", entry.ID, entry.Revision, kind)
		if seen[key] {
			return nil, fmt.Errorf("manifest entry %d: duplicate id %q revision %d", i+1, entry.ID, entry.Revision)
		}
		seen[key] = true
		body, ok := bundle.Files[entry.Path]
		if !ok {
			return nil, fmt.Errorf("manifest entry %d: missing file %q", i+1, entry.Path)
		}
		// A body that already carries YAML is authoritative and must be
		// restored byte-for-byte, so the leading block is not stripped.
		// Otherwise the exporter may have prepended explicit metadata; strip
		// that generated block and return it as structured frontmatter.
		fm := entry.Frontmatter
		content := body
		if !entry.BodyFrontmatter {
			parsedFM, rest, err := splitFrontmatter(body)
			if err != nil {
				return nil, fmt.Errorf("manifest entry %d (%s): %w", i+1, entry.ID, err)
			}
			if parsedFM != nil {
				fm = parsedFM
				content = rest
			}
		}
		tags := append([]string(nil), entry.Tags...)
		if fm != nil {
			if fmTags, present := fm["tags"]; present {
				if parsed, ok := tagsFromValue(fmTags); ok {
					tags = parsed
				}
			}
		}
		out = append(out, Record{
			Version: FormatVersion, ID: entry.ID, Project: entry.Project,
			Title: entry.Title, Body: content, Frontmatter: fm, Tags: tags,
			Created: entry.Created, Updated: entry.Updated,
			Revision: entry.Revision, Op: entry.Op,
			RecordedAt: entry.RecordedAt, DeletedAt: entry.DeletedAt,
			ContentHash: entry.ContentHash,
		})
	}
	return out, nil
}

// splitFrontmatter removes one leading YAML block from a markdown file and
// returns it as metadata plus the exact remaining bytes.
func splitFrontmatter(content string) (map[string]any, string, error) {
	if !strings.HasPrefix(content, "---\n") && !strings.HasPrefix(content, "---\r\n") {
		return nil, content, nil
	}
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.SplitAfter(normalized, "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], "\n") != "---" {
		return nil, content, nil
	}
	var fmLines []string
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], "\n") == "---" {
			end = i
			break
		}
		fmLines = append(fmLines, lines[i])
	}
	if end < 0 {
		return nil, content, nil
	}
	var fm map[string]any
	if err := yaml.Unmarshal([]byte(strings.Join(fmLines, "")), &fm); err != nil {
		return nil, "", fmt.Errorf("parse frontmatter: %w", err)
	}
	body := strings.Join(lines[end+1:], "")
	// splitFrontmatter normalizes CRLF only for YAML parsing. Preserve the
	// original bytes by slicing the original content at the same line count.
	if strings.Contains(content, "\r\n") {
		origLines := strings.SplitAfter(content, "\n")
		if end+1 <= len(origLines) {
			body = strings.Join(origLines[end+1:], "")
		}
	}
	return fm, body, nil
}

func tagsFromValue(v any) ([]string, bool) {
	switch t := v.(type) {
	case string:
		if strings.TrimSpace(t) == "" {
			return nil, false
		}
		return []string{t}, true
	case []string:
		return append([]string(nil), t...), true
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}
