package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/davasorus/engram/internal/cliclient"
	"github.com/davasorus/engram/internal/core"
)

// cliCommands lists the subcommands runCLI understands. main() checks the
// first argument against this set before falling through to server
// startup, so "engram search foo" and "engram -addr :9000" both work: a
// bare flag never collides with a subcommand name.
// cliWriters separates normal command output from diagnostics. Production
// passes stdout and stderr; tests and library callers may pass the same
// writer for both.
type cliWriters struct {
	out    io.Writer
	errOut io.Writer
	in     io.Reader
}

func (w cliWriters) input() io.Reader {
	if w.in != nil {
		return w.in
	}
	return os.Stdin
}

func (w cliWriters) err() io.Writer {
	if w.errOut != nil {
		return w.errOut
	}
	return w.out
}

func (w cliWriters) printJSON(v any) int {
	return cliPrintJSONTo(w.out, w.err(), v)
}

var cliCommands = map[string]func(ctx context.Context, w cliWriters, args []string) int{
	"health":        cliHealth,
	"search":        cliSearch,
	"list":          cliList,
	"get":           cliGet,
	"write":         cliWrite,
	"patch":         cliPatch,
	"delete":        cliDelete,
	"history":       cliHistory,
	"restore":       cliRestore,
	"links":         cliLinks,
	"suggest":       cliSuggest,
	"summary":       cliSummary,
	"reembed":       cliReembed,
	"export":        cliExport,
	"import":        cliImport,
	"tombstones":    cliTombstones,
	"purge-history": cliPurgeHistory,
	"stats":         cliStats,
	"help":          cliHelp,
	"--help":        cliHelp,
	"-h":            cliHelp,
}

// isCLICommand reports whether name is one of the recognized subcommands.
func isCLICommand(name string) bool {
	_, ok := cliCommands[name]
	return ok
}

// runCLI dispatches a CLI subcommand and returns the process exit code.
// Diagnostics go to the same writer as normal output so existing callers
// keep one stream; runCLIWriters lets the process separate stderr.
func runCLI(ctx context.Context, out io.Writer, args []string) int {
	return runCLIWriters(ctx, out, out, args)
}

// runCLIWriters is runCLI with distinct stdout and stderr streams. All
// error and usage paths write to stderr so a shell redirect such as
// `engram export > backup.jsonl` can never contain an error message.
func runCLIWriters(ctx context.Context, stdout, stderr io.Writer, args []string) int {
	w := cliWriters{out: stdout, errOut: stderr, in: os.Stdin}
	if len(args) == 0 {
		return cliHelp(ctx, w, args)
	}
	fn, ok := cliCommands[args[0]]
	if !ok {
		_, _ = fmt.Fprintf(w.err(), "unknown command %q; run \"engram help\" for a list\n", args[0])
		return 1
	}
	// Validate the effective server URL before any subcommand runs. The
	// value may come from -server or ENGRAM_CLI_SERVER; both are operator
	// input, and note contents are sent to it.
	if args[0] != "help" && args[0] != "--help" && args[0] != "-h" {
		if err := validateCLIServerArgs(args[1:]); err != nil {
			_, _ = fmt.Fprintf(w.err(), "error: %v\n", err)
			return 2
		}
	}
	return fn(ctx, w, args[1:])
}

// validateCLIServerArgs resolves -server (flag wins, then ENGRAM_CLI_SERVER,
// then the localhost default) from raw subcommand args and verifies it is an
// absolute http(s) URL. It mirrors the flag semantics closely enough to fail
// fast; the subcommand still performs the real flag parse.
func validateCLIServerArgs(args []string) error {
	server := cliEnv("ENGRAM_CLI_SERVER", "http://localhost:8088")
	boolFlags := map[string]bool{
		"json": true, "full": true, "paginate": true, "yes": true,
		"dry-run": true, "include-history": true, "revision": false,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "-server" || a == "--server" {
			if i+1 < len(args) {
				server = args[i+1]
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "-server=") {
			server = strings.TrimPrefix(a, "-server=")
			continue
		}
		if strings.HasPrefix(a, "--server=") {
			server = strings.TrimPrefix(a, "--server=")
			continue
		}
		if len(a) < 2 || a[0] != '-' {
			continue
		}
		name := strings.TrimLeft(a, "-")
		if _, _, hasValue := strings.Cut(name, "="); hasValue {
			continue
		}
		// Skip a value flag's argument so a title/body value that happens to
		// be "-server" cannot be mistaken for the server flag. Unknown flags
		// are treated as value-taking here; the real parser rejects them.
		if !boolFlags[name] && i+1 < len(args) {
			i++
		}
	}
	_, err := cliclient.NewChecked(server)
	return err
}

// cliServerFlag adds the shared -server flag to a subcommand's FlagSet and
// returns a func to read its resolved value (flag wins, then
// ENGRAM_CLI_SERVER, then a localhost default).
func cliServerFlag(fs *flag.FlagSet) func() string {
	def := cliEnv("ENGRAM_CLI_SERVER", "http://localhost:8088")
	v := fs.String("server", def, "engram server base URL")
	return func() string { return *v }
}

func cliEnv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// cliFilterFlags holds the structured-filter flags shared by search and list.
type cliFilterFlags struct {
	project       string
	tags          string
	createdAfter  string
	createdBefore string
	updatedAfter  string
	updatedBefore string
	metadata      string
}

func addCLIFilterFlags(fs *flag.FlagSet) *cliFilterFlags {
	f := &cliFilterFlags{}
	fs.StringVar(&f.project, "project", "", "restrict to this project")
	fs.StringVar(&f.tags, "tags", "", "require all of these comma-separated tags")
	fs.StringVar(&f.createdAfter, "created-after", "", "RFC3339 lower bound on creation time")
	fs.StringVar(&f.createdBefore, "created-before", "", "RFC3339 upper bound on creation time")
	fs.StringVar(&f.updatedAfter, "updated-after", "", "RFC3339 lower bound on update time")
	fs.StringVar(&f.updatedBefore, "updated-before", "", "RFC3339 upper bound on update time")
	fs.StringVar(&f.metadata, "metadata", "", "JSON object of metadata to match")
	return f
}

func (f *cliFilterFlags) filter() (core.NoteFilter, error) {
	out := core.NoteFilter{Project: strings.TrimSpace(f.project)}
	if f.tags != "" {
		for _, tag := range strings.Split(f.tags, ",") {
			if tag = strings.TrimSpace(tag); tag != "" {
				out.Tags = append(out.Tags, tag)
			}
		}
	}
	for _, p := range []struct {
		raw string
		dst **time.Time
	}{
		{f.createdAfter, &out.CreatedAfter},
		{f.createdBefore, &out.CreatedBefore},
		{f.updatedAfter, &out.UpdatedAfter},
		{f.updatedBefore, &out.UpdatedBefore},
	} {
		t, err := core.ParseFilterTime(p.raw)
		if err != nil {
			return core.NoteFilter{}, err
		}
		*p.dst = t
	}
	if strings.TrimSpace(f.metadata) != "" {
		if err := json.Unmarshal([]byte(f.metadata), &out.Metadata); err != nil || out.Metadata == nil {
			return core.NoteFilter{}, fmt.Errorf("-metadata must be a JSON object")
		}
	}
	return out, nil
}

func cliPrintJSON(out io.Writer, v any) int {
	return cliPrintJSONTo(out, os.Stderr, v)
}

// cliPrintJSONTo keeps encode failures out of the stdout stream so a
// redirected backup or pipeline cannot contain a diagnostic line.
func cliPrintJSONTo(stdout, stderr io.Writer, v any) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func cliFail(out io.Writer, err error) int {
	_, _ = fmt.Fprintf(out, "error: %v\n", err)
	return 1
}

func cliConfirm(w cliWriters, prompt string) bool {
	_, _ = fmt.Fprint(w.err(), prompt)
	answer, err := bufio.NewReader(w.input()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true
	default:
		return false
	}
}

// cliNeedsConfirm reports whether a destructive command should stop for a
// terminal prompt. Non-interactive callers proceed: there is no terminal to
// answer, and requiring a flag would break existing scripts. On a terminal,
// -yes bypasses the prompt (CLI-8).
func cliNeedsConfirm(w cliWriters, yes bool) bool {
	if yes {
		return false
	}
	// Prompt only when a person can answer: stdin must be a terminal. A
	// redirected stdout does not make a destructive command safer, and a
	// piped stdin cannot answer, so scripts proceed as before.
	if f, ok := w.input().(*os.File); ok {
		return term.IsTerminal(int(f.Fd()))
	}
	return cliTerminal(w.out)
}

// parseCLIFlags parses a subcommand's flags, writing usage and errors to
// stderr. Go's flag package stops at the first positional argument, so
// `engram get ID -server URL` previously ignored the trailing flag. The
// argument list is reordered so flags may appear before or after
// positional arguments (CLI-3), matching what users expect from other CLIs.
func parseCLIFlags(fs *flag.FlagSet, stderr io.Writer, args []string) error {
	fs.SetOutput(stderr)
	return fs.Parse(interspersedFlags(fs, args))
}

// cliFlagTakesValue reports whether a flag consumes the following argument.
func cliFlagTakesValue(f *flag.Flag) bool {
	if f == nil {
		return true
	}
	b, ok := f.Value.(interface{ IsBoolFlag() bool })
	return !ok || !b.IsBoolFlag()
}

// interspersedFlags moves flags ahead of positional arguments while
// preserving their relative order. A `--` ends flag processing, matching
// the standard flag package's behavior.
func interspersedFlags(fs *flag.FlagSet, args []string) []string {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if len(a) < 2 || a[0] != '-' {
			positional = append(positional, a)
			continue
		}
		name := strings.TrimLeft(a, "-")
		if name == "" {
			positional = append(positional, a)
			continue
		}
		if _, _, hasValue := strings.Cut(name, "="); !hasValue && cliFlagTakesValue(fs.Lookup(name)) {
			flags = append(flags, a)
			if i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		flags = append(flags, a)
	}
	return append(flags, positional...)
}

// cliHelpRequested reports whether parsing exited because the user asked
// for help. The flag package returns flag.ErrHelp for -h/-help when the
// flag is not otherwise defined.
func cliHelpRequested(err error) bool {
	return errors.Is(err, flag.ErrHelp)
}

// cliTerminal reports whether w is a terminal. Only *os.File writers can be
// terminals; bytes.Buffer and pipes produce JSON instead. It is a variable
// so tests can exercise the terminal-only paths.
var cliTerminal = func(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// printCLI emits v as a table when the destination is a terminal and
// jsonOutput is false, and as JSON otherwise (CLI-7). A pipe or -json flag
// keeps the stable machine-readable contract.
func printCLI(w cliWriters, jsonOutput bool, v any, table func(io.Writer) error) int {
	if jsonOutput || !cliTerminal(w.out) {
		return cliPrintJSONTo(w.out, w.err(), v)
	}
	if err := table(w.out); err != nil {
		return cliFail(w.err(), err)
	}
	return 0
}

// cliTable renders simple rows as tab-aligned columns.
func cliTable(out io.Writer, headers []string, rows [][]string) int {
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	if len(headers) > 0 {
		_, _ = fmt.Fprintln(tw, strings.Join(headers, "\t"))
	}
	for _, row := range rows {
		_, _ = fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	_ = tw.Flush()
	return 0
}

func noteTableRow(n core.Note) []string {
	body := n.Body
	if body == "" {
		body = n.Excerpt
	}
	if r := []rune(body); len(r) > 60 {
		body = string(r[:59]) + "…"
	}
	return []string{n.ID, n.Title, strings.Join(n.Tags, ","), n.Updated.Format("2006-01-02 15:04"), body}
}

// cliNoteDetail prints the complete note for a terminal. Unlike a table row,
// it never truncates the body; this is what `engram get` is for.
func cliNoteDetail(out io.Writer, n core.Note) {
	_, _ = fmt.Fprintf(out, "ID:      %s\n", n.ID)
	_, _ = fmt.Fprintf(out, "Title:   %s\n", n.Title)
	if n.Project != "" {
		_, _ = fmt.Fprintf(out, "Project: %s\n", n.Project)
	}
	if len(n.Tags) > 0 {
		_, _ = fmt.Fprintf(out, "Tags:    %s\n", strings.Join(n.Tags, ", "))
	}
	_, _ = fmt.Fprintf(out, "Updated: %s\n\n", n.Updated.Format(time.RFC3339))
	_, _ = fmt.Fprintln(out, n.Body)
}

// readCLIBody reads at most core.MaxBodyLen bytes from r and rejects larger
// inputs, matching the server's note body limit instead of allowing an
// unbounded local allocation.
func readCLIBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, core.MaxBodyLen+1))
	if err != nil {
		return nil, err
	}
	if len(body) > core.MaxBodyLen {
		return nil, fmt.Errorf("body exceeds %d bytes", core.MaxBodyLen)
	}
	return body, nil
}

func cliHealth(ctx context.Context, w cliWriters, args []string) int {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	server := cliServerFlag(fs)
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	h, err := cliclient.New(server()).Health(ctx)
	if err != nil {
		return cliFail(w.err(), err)
	}
	return w.printJSON(h)
}

func cliSearch(ctx context.Context, w cliWriters, args []string) int {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	server := cliServerFlag(fs)
	filters := addCLIFilterFlags(fs)
	limit := fs.Int("limit", 0, "max results (0 = server default)")
	kind := fs.String("kind", "", "semantic (default) | keyword | hybrid")
	jsonOut := fs.Bool("json", false, "emit JSON even on a terminal")
	full := fs.Bool("full", false, "include full note bodies (default: 200-rune excerpts)")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	q := strings.Join(fs.Args(), " ")
	if q == "" {
		_, _ = fmt.Fprintln(w.err(), "usage: engram search [-project P] [-tags a,b] [-kind semantic|keyword|hybrid] [-created-after T] [-created-before T] [-updated-after T] [-updated-before T] [-metadata JSON] <query>")
		return 2
	}
	filter, err := filters.filter()
	if err != nil {
		return cliFail(w.err(), err)
	}
	hits, err := cliclient.New(server()).SearchFiltered(ctx, cliclient.SearchOptions{
		Filter: filter, Query: q, Limit: *limit, Kind: *kind, Summary: !*full,
	})
	if err != nil {
		return cliFail(w.err(), err)
	}
	return printCLI(w, *jsonOut, hits, func(w io.Writer) error {
		rows := make([][]string, 0, len(hits))
		for _, h := range hits {
			rows = append(rows, []string{
				fmt.Sprintf("%.3f", h.Score), h.Kind, h.Note.ID, h.Note.Title,
				strings.Join(h.Note.Tags, ","),
			})
		}
		cliTable(w, []string{"SCORE", "KIND", "ID", "TITLE", "TAGS"}, rows)
		return nil
	})
}

func cliList(ctx context.Context, w cliWriters, args []string) int {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	server := cliServerFlag(fs)
	filters := addCLIFilterFlags(fs)
	limit := fs.Int("limit", 0, "max results (0 = server default)")
	offset := fs.Int("offset", 0, "pagination offset (legacy mode)")
	cursor := fs.String("cursor", "", "continue from an opaque keyset cursor")
	paginate := fs.Bool("paginate", false, "return a {notes,next_cursor} page")
	full := fs.Bool("full", false, "include full note bodies (default: 200-rune excerpts)")
	jsonOut := fs.Bool("json", false, "emit JSON even on a terminal")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	filter, err := filters.filter()
	if err != nil {
		return cliFail(w.err(), err)
	}
	page, err := cliclient.New(server()).ListFiltered(ctx, cliclient.ListOptions{
		Filter: filter, Limit: *limit, Offset: *offset, Cursor: *cursor,
		Paginate: *paginate, Summary: !*full,
	})
	if err != nil {
		return cliFail(w.err(), err)
	}
	if !*paginate && *cursor == "" {
		return printCLI(w, *jsonOut, page.Notes, func(w io.Writer) error {
			rows := make([][]string, 0, len(page.Notes))
			for _, n := range page.Notes {
				rows = append(rows, noteTableRow(n))
			}
			cliTable(w, []string{"ID", "TITLE", "TAGS", "UPDATED", "BODY"}, rows)
			return nil
		})
	}
	return printCLI(w, *jsonOut, page, func(w io.Writer) error {
		rows := make([][]string, 0, len(page.Notes))
		for _, n := range page.Notes {
			rows = append(rows, noteTableRow(n))
		}
		cliTable(w, []string{"ID", "TITLE", "TAGS", "UPDATED", "BODY"}, rows)
		if page.NextCursor != "" {
			_, _ = fmt.Fprintf(w, "next cursor: %s\n", page.NextCursor)
		}
		return nil
	})
}

func cliGet(ctx context.Context, w cliWriters, args []string) int {
	fs := flag.NewFlagSet("get", flag.ContinueOnError)
	server := cliServerFlag(fs)
	jsonOut := fs.Bool("json", false, "emit JSON even on a terminal")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(w.err(), "usage: engram get <id>")
		return 2
	}
	n, err := cliclient.New(server()).Get(ctx, fs.Arg(0))
	if err != nil {
		return cliFail(w.err(), err)
	}
	return printCLI(w, *jsonOut, n, func(w io.Writer) error {
		cliNoteDetail(w, *n)
		return nil
	})
}

func cliWrite(ctx context.Context, w cliWriters, args []string) int {
	fs := flag.NewFlagSet("write", flag.ContinueOnError)
	server := cliServerFlag(fs)
	id := fs.String("id", "", "note id (optional; derived from title if empty)")
	project := fs.String("project", "", "project scope")
	title := fs.String("title", "", "note title (required)")
	tags := fs.String("tags", "", "comma-separated tags")
	frontmatter := fs.String("frontmatter", "", "JSON object of structured metadata (optional)")
	bodyFile := fs.String("body-file", "", "read the note body from this file (- for stdin)")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	if *title == "" {
		_, _ = fmt.Fprintln(w.err(), "usage: engram write -title T [-id ID] [-project P] [-tags a,b] [-frontmatter JSON] [-body-file F|-]")
		return 2
	}
	// An empty -body-file writes an empty body (e.g. for a title-only
	// placeholder note); "-" reads from stdin, anything else is a path.
	var body []byte
	var err error
	switch *bodyFile {
	case "":
	case "-":
		body, err = readCLIBody(os.Stdin)
	default:
		var f *os.File
		f, err = os.Open(*bodyFile)
		if err == nil {
			body, err = readCLIBody(f)
			_ = f.Close()
		}
	}
	if err != nil {
		return cliFail(w.err(), err)
	}
	var tagList []string
	if *tags != "" {
		tagList = strings.Split(*tags, ",")
	}
	var fm map[string]any
	if *frontmatter != "" {
		if err := json.Unmarshal([]byte(*frontmatter), &fm); err != nil {
			return cliFail(w.err(), fmt.Errorf("-frontmatter must be a JSON object: %w", err))
		}
	}
	n, err := cliclient.New(server()).Write(ctx, core.WriteInput{
		ID: *id, Project: *project, Title: *title, Body: string(body),
		Frontmatter: fm, Tags: tagList,
	})
	if err != nil {
		return cliFail(w.err(), err)
	}
	return w.printJSON(n)
}

func cliPatch(ctx context.Context, w cliWriters, args []string) int {
	fs := flag.NewFlagSet("patch", flag.ContinueOnError)
	server := cliServerFlag(fs)
	oldStr := fs.String("old", "", "exact text to replace (required)")
	newStr := fs.String("new", "", "replacement text")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 || *oldStr == "" {
		_, _ = fmt.Fprintln(w.err(), "usage: engram patch -old TEXT [-new TEXT] <id>")
		return 2
	}
	n, err := cliclient.New(server()).Patch(ctx, fs.Arg(0), *oldStr, *newStr)
	if err != nil {
		return cliFail(w.err(), err)
	}
	return w.printJSON(n)
}

func cliDelete(ctx context.Context, w cliWriters, args []string) int {
	out := w.out
	fs := flag.NewFlagSet("delete", flag.ContinueOnError)
	server := cliServerFlag(fs)
	yes := fs.Bool("yes", false, "delete without confirmation on a terminal")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(w.err(), "usage: engram delete [-yes] <id>")
		return 2
	}
	id := fs.Arg(0)
	if cliNeedsConfirm(w, *yes) && !cliConfirm(w, fmt.Sprintf("Delete note %q? [y/N] ", id)) {
		return cliFail(w.err(), fmt.Errorf("delete cancelled"))
	}
	if err := cliclient.New(server()).Delete(ctx, id); err != nil {
		return cliFail(w.err(), err)
	}
	_, _ = fmt.Fprintf(out, "deleted %s\n", id)
	return 0
}

func cliHistory(ctx context.Context, w cliWriters, args []string) int {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	server := cliServerFlag(fs)
	limit := fs.Int("limit", 50, "max revisions to return")
	revision := fs.Int64("revision", 0, "show one revision instead of the history list")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(w.err(), "usage: engram history [-limit N] [-revision N] <id>")
		return 2
	}
	if *revision < 0 {
		return cliFail(w.err(), fmt.Errorf("-revision must not be negative"))
	}
	c := cliclient.New(server())
	if *revision > 0 {
		rev, err := c.Revision(ctx, fs.Arg(0), *revision)
		if err != nil {
			return cliFail(w.err(), err)
		}
		return w.printJSON(rev)
	}
	revs, err := c.History(ctx, fs.Arg(0), *limit)
	if err != nil {
		return cliFail(w.err(), err)
	}
	return w.printJSON(revs)
}

func cliRestore(ctx context.Context, w cliWriters, args []string) int {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	server := cliServerFlag(fs)
	revision := fs.Int64("revision", 0, "revision to restore (0 = latest)")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(w.err(), "usage: engram restore [-revision N] <id>")
		return 2
	}
	if *revision < 0 {
		return cliFail(w.err(), fmt.Errorf("-revision must not be negative"))
	}
	n, err := cliclient.New(server()).Restore(ctx, fs.Arg(0), *revision)
	if err != nil {
		return cliFail(w.err(), err)
	}
	return w.printJSON(n)
}

func cliExport(ctx context.Context, w cliWriters, args []string) int {
	out := w.out
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	server := cliServerFlag(fs)
	format := fs.String("format", "jsonl", "export format: jsonl | markdown")
	id := fs.String("id", "", "export one note id (default: all matching notes)")
	revision := fs.Int64("revision", 0, "with -id, export this historical revision")
	project := fs.String("project", "", "restrict full export to this project")
	tags := fs.String("tags", "", "restrict full export to these comma-separated tags")
	limit := fs.Int("limit", 0, "maximum notes for a full export (0 = all)")
	includeHistory := fs.Bool("include-history", false, "include all revision history and tombstones")
	output := fs.String("output", "", "write to this file instead of stdout")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	if *format != "jsonl" && *format != "markdown" {
		return cliFail(w.err(), fmt.Errorf("-format must be jsonl or markdown"))
	}
	if *revision < 0 {
		return cliFail(w.err(), fmt.Errorf("-revision must not be negative"))
	}
	if *limit < 0 {
		return cliFail(w.err(), fmt.Errorf("-limit must not be negative"))
	}
	c := cliclient.New(server()).WithTimeout(bulkRequestTimeout)
	run := func(opts cliclient.ExportOptions) int {
		if err := exportTo(ctx, c, opts, *output, out); err != nil {
			return cliFail(w.err(), err)
		}
		return 0
	}
	if *id != "" {
		if *project != "" || *tags != "" || *limit != 0 {
			return cliFail(w.err(), fmt.Errorf("-project, -tags, and -limit cannot be combined with -id"))
		}
		return run(cliclient.ExportOptions{
			Format: *format, ID: *id, Revision: *revision,
			IncludeHistory: *includeHistory,
		})
	}
	if *revision != 0 {
		return cliFail(w.err(), fmt.Errorf("-revision requires -id"))
	}
	return run(cliclient.ExportOptions{
		Format: *format, Project: *project, Tags: *tags, Limit: *limit,
		IncludeHistory: *includeHistory,
	})
}

// exportTo writes an export to stdout, or to path when it is set. A file is
// written beside its destination and renamed only after a complete export, so
// a failed run never destroys the previous backup.
func exportTo(ctx context.Context, c *cliclient.Client, opts cliclient.ExportOptions, path string, stdout io.Writer) error {
	if path == "" {
		return c.Export(ctx, opts, stdout)
	}
	if fi, err := os.Stat(path); err == nil && !fi.Mode().IsRegular() {
		// A device or pipe such as /dev/stdout cannot be replaced by rename.
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		if err := c.Export(ctx, opts, f); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".partial-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op after the rename
	if err := c.Export(ctx, opts, tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func cliImport(ctx context.Context, w cliWriters, args []string) int {
	out := w.out
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	server := cliServerFlag(fs)
	format := fs.String("format", "jsonl", "import format: jsonl | markdown")
	policy := fs.String("policy", "skip", "on existing ids: skip | overwrite | fail")
	dryRun := fs.Bool("dry-run", false, "validate and report without writing")
	file := fs.String("file", "", "read export from this file (- for stdin)")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	if *format != "jsonl" && *format != "markdown" {
		return cliFail(w.err(), fmt.Errorf("-format must be jsonl or markdown"))
	}
	var r io.Reader
	switch *file {
	case "":
		_, _ = fmt.Fprintln(w.err(), "usage: engram import -file F|- [-format jsonl|markdown] [-policy skip|overwrite|fail] [-dry-run]")
		return 2
	case "-":
		r = w.input()
	default:
		f, err := os.Open(*file)
		if err != nil {
			return cliFail(w.err(), err)
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	raw, err := cliclient.New(server()).WithTimeout(bulkRequestTimeout).Import(ctx, *format, *policy, *dryRun, r)
	if err != nil {
		return cliFail(w.err(), err)
	}
	return cliPrintJSONTo(out, w.err(), raw)
}

func cliTombstones(ctx context.Context, w cliWriters, args []string) int {
	out := w.out
	fs := flag.NewFlagSet("tombstones", flag.ContinueOnError)
	server := cliServerFlag(fs)
	limit := fs.Int("limit", 100, "max tombstones to return")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	if *limit < 0 {
		return cliFail(w.err(), fmt.Errorf("-limit must not be negative"))
	}
	stones, err := cliclient.New(server()).Tombstones(ctx, *limit)
	if err != nil {
		return cliFail(w.err(), err)
	}
	return cliPrintJSON(out, stones)
}

func cliPurgeHistory(ctx context.Context, w cliWriters, args []string) int {
	out := w.out
	fs := flag.NewFlagSet("purge-history", flag.ContinueOnError)
	server := cliServerFlag(fs)
	beforeRaw := fs.String("before", "", "delete eligible revisions created before this RFC3339 timestamp (required)")
	dryRun := fs.Bool("dry-run", false, "count eligible revisions without deleting them")
	yes := fs.Bool("yes", false, "purge without confirmation on a terminal")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	before, err := time.Parse(time.RFC3339, strings.TrimSpace(*beforeRaw))
	if err != nil {
		return cliFail(w.err(), fmt.Errorf("-before must be an RFC3339 timestamp"))
	}
	client := cliclient.New(server())
	if *dryRun {
		n, err := client.PurgeHistoryWithOptions(ctx, before, true)
		if err != nil {
			return cliFail(w.err(), err)
		}
		return cliPrintJSON(out, map[string]any{"purged": n, "dry_run": true})
	}
	if cliNeedsConfirm(w, *yes) {
		n, err := client.PurgeHistoryWithOptions(ctx, before, true)
		if err != nil {
			return cliFail(w.err(), err)
		}
		if n == 0 {
			_, _ = fmt.Fprintln(out, "no eligible revisions to purge")
			return 0
		}
		if !cliConfirm(w, fmt.Sprintf("Permanently delete %d revisions? [y/N] ", n)) {
			return cliFail(w.err(), fmt.Errorf("purge cancelled"))
		}
	}
	n, err := client.PurgeHistory(ctx, before)
	if err != nil {
		return cliFail(w.err(), err)
	}
	return cliPrintJSON(out, map[string]int{"purged": n})
}

func cliLinks(ctx context.Context, w cliWriters, args []string) int {
	out := w.out
	fs := flag.NewFlagSet("links", flag.ContinueOnError)
	server := cliServerFlag(fs)
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(w.err(), "usage: engram links <id>")
		return 2
	}
	bl, err := cliclient.New(server()).Links(ctx, fs.Arg(0))
	if err != nil {
		return cliFail(w.err(), err)
	}
	return cliPrintJSON(out, bl)
}

func cliSuggest(ctx context.Context, w cliWriters, args []string) int {
	out := w.out
	fs := flag.NewFlagSet("suggest", flag.ContinueOnError)
	server := cliServerFlag(fs)
	limit := fs.Int("limit", 0, "max results (0 = server default)")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(w.err(), "usage: engram suggest [-limit N] <id>")
		return 2
	}
	hits, err := cliclient.New(server()).Suggestions(ctx, fs.Arg(0), *limit)
	if err != nil {
		return cliFail(w.err(), err)
	}
	return cliPrintJSON(out, hits)
}

func cliSummary(ctx context.Context, w cliWriters, args []string) int {
	out := w.out
	fs := flag.NewFlagSet("summary", flag.ContinueOnError)
	server := cliServerFlag(fs)
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(w.err(), "usage: engram summary <id>")
		return 2
	}
	s, err := cliclient.New(server()).Summary(ctx, fs.Arg(0))
	if err != nil {
		return cliFail(w.err(), err)
	}
	_, _ = fmt.Fprintln(out, s)
	return 0
}

func cliReembed(ctx context.Context, w cliWriters, args []string) int {
	out := w.out
	fs := flag.NewFlagSet("reembed", flag.ContinueOnError)
	server := cliServerFlag(fs)
	full := fs.Bool("full", false, "rebuild every note's vector, not just notes missing one")
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	// Both modes call the provider once per note, so use the bulk timeout;
	// aborting the client request would also cancel the server's work.
	c := cliclient.New(server()).WithTimeout(bulkRequestTimeout)
	n, err := c.Reembed(ctx, *full)
	if err != nil {
		return cliFail(w.err(), err)
	}
	_, _ = fmt.Fprintf(out, "reembedded %d notes\n", n)
	return 0
}

func cliStats(ctx context.Context, w cliWriters, args []string) int {
	out := w.out
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	server := cliServerFlag(fs)
	if err := parseCLIFlags(fs, w.err(), args); err != nil {
		if cliHelpRequested(err) {
			return 0
		}
		return 2
	}
	st, err := cliclient.New(server()).Stats(ctx)
	if err != nil {
		return cliFail(w.err(), err)
	}
	return cliPrintJSON(out, st)
}

const cliHelpText = `engram: memory service for AI agents

Run with no subcommand, "serve", or server flags to start the service. Run with one of these subcommands to act as a client against a
running server (default http://localhost:8088, override with -server or
ENGRAM_CLI_SERVER):

  health                          check server status
  search [opts] <query>           semantic/keyword/hybrid search
  list [opts]                     list notes, most recently updated first
  get <id>                        fetch one note
  write -title T [opts]           create or update a note
  patch -old T [-new T] <id>      replace one exact string in a note's body
  delete [-yes] <id>               delete a note (prompts on a terminal)
  history [-revision N] <id>      list revisions, or show one revision
  restore [-revision N] <id>      restore a note from history
  tombstones [-limit N]           list deleted-note tombstones
  export [-format jsonl|markdown] [-id ID] [-revision N]
         [-project P] [-tags a,b] [-limit N] [-include-history] [-output F]
                                  export notes, or exact revision history + tombstones
  import -file F|- [-format jsonl|markdown]
         [-policy skip|overwrite|fail] [-dry-run]
                                  import notes or restore portable history
  purge-history [-dry-run] [-yes] -before T
                                  count or delete eligible history before RFC3339 T
  links <id>                      list backlinks to a note
  suggest [-limit N] <id>         suggest related notes to cross-link
  summary <id>                    summarize a note (needs ENGRAM_COMPLETE_URL)
  reembed [-full]                 backfill missing vectors (-full: rebuild all)
  stats                           show summary counts (notes, projects, links)

Run "engram <subcommand> -h" for a subcommand's own options.

Server mode (no subcommand) is configured with flags or environment:
  -addr / ENGRAM_ADDR                  HTTP listen address (default 127.0.0.1:8088)
ENGRAM_AUTH_TOKEN                    bearer token for /mcp, /api, and UI
ENGRAM_ALLOW_UNAUTHENTICATED         allow non-loopback bind without a token
ENGRAM_ALLOWED_HOSTS                 extra Host values (comma-separated)
  -dsn / ENGRAM_DSN                    full Postgres connection string
  ENGRAM_DB_HOST/PORT/USER/PASSWORD/NAME
                                      discrete Postgres settings when -dsn
                                      is not set; ENGRAM_DB_SSLMODE selects
                                      disable/allow/prefer/require/verify-ca/
                                      verify-full (default disable)
  ENGRAM_EMBED_URL                     embedding endpoint(s)
  ENGRAM_COMPLETE_URL                  completion endpoint(s)
  ENGRAM_COMPLETE_MODEL                completion model id
  ENGRAM_MCP_TOOLS                     optional MCP tool allowlist
  -stdio / -healthcheck / -version
                                      alternate process modes
`

func cliHelp(_ context.Context, w cliWriters, _ []string) int {
	_, _ = fmt.Fprint(w.out, cliHelpText)
	return 0
}
