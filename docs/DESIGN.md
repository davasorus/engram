# engram — design

engram is a self-contained memory service for an AI agent. It is a brain,
not an Obsidian clone. It stores markdown notes as data, not as files. It
indexes notes for semantic search with vector embeddings. It indexes notes
for structured and link queries. It exposes all functions over MCP for the
agent. It exposes all functions over a REST API and a web UI for humans and
scripts. One Go process in one container owns all of this state.

## Why the system has this shape

An earlier setup relied on shared filesystems and network shims between the
agent and its memory. That setup was fragile: WSL-to-Windows mounts, and an
Obsidian REST plugin over TLS across a port proxy. engram removes this class
of failure.

- **The container owns its data.** No host bind mounts hold note files.
  Nothing is shared between host and container. There is nothing to
  coordinate or corrupt. State lives in the Postgres volume, the single unit
  you back up or move (Podman today, managed cloud Postgres later).
- **Notes are records, not files.** A note's markdown body is a column, not
  a `.md` file on disk. This design collapses three conceptual layers —
  markdown content, structured metadata and links, and vectors — into one
  store with one write path. It removes file drift and two-writer hazards.
- **One process, two interfaces.** MCP and REST are thin adapters over one
  core library. The two interfaces cannot drift apart.

## Storage: Postgres and pgvector, behind a Store interface

The core depends on a `Store` interface, not on the database directly. The
implementation (`internal/store`) uses Postgres and pgvector. Notes are
rows. The markdown body is a column. Embeddings use a `vector(N)` column
with an HNSW cosine index, so KNN search runs in SQL and scales past brute
force. Keyword search uses a GIN full-text index as a complementary
exact-match path.

The engine also supports a hybrid search mode (`kind=hybrid`). Hybrid
search runs the semantic and keyword queries side by side, then merges
their ranked lists with Reciprocal Rank Fusion (RRF). RRF sums, for each
note, one term per list it appears in: 1 divided by a constant plus the
note's rank in that list. This method combines two scores on different
scales, cosine similarity and text-search relevance, without normalizing
either one. A note that ranks well in both searches moves to the top. A
note that only one search finds still appears, ranked lower.

Postgres runs as its own container in the compose and kube stack. engram
connects over a normal DSN through `jackc/pgx`, with a short retry loop so
start order does not matter. Because storage sits behind the interface, a
future release could add an embedded or alternative backend without
changing anything above it.

The connection pool (`pgxpool`) uses its own defaults out of the box. Four
optional settings tune it for busier deployments: `ENGRAM_DB_MAX_CONNS`,
`ENGRAM_DB_MIN_CONNS`, `ENGRAM_DB_CONN_MAX_LIFETIME`, and
`ENGRAM_DB_CONN_MAX_IDLE_TIME`. Set these when you see connection
exhaustion, or want to keep a minimum pool warm. Leave them unset to keep
pgxpool's own defaults. Malformed integer or duration environment values
stop startup instead of silently using a default; an explicitly supplied
flag takes precedence over its environment default.

When the DSN is assembled from discrete `ENGRAM_DB_*` variables,
`ENGRAM_DB_SSLMODE` controls Postgres TLS. The default is `disable` for the
local container database. Use `require` (encryption without CA validation) or
`verify-full` (encryption plus hostname/CA validation) for remote Postgres.
An explicit `ENGRAM_DSN` or `-dsn` remains authoritative and should carry its
own `sslmode` query parameter.

An earlier iteration used embedded SQLite for a single-file artifact. The
project moved to Postgres and pgvector for mature, indexed vector search
and a clean path to managed cloud databases. This trade accepts a
two-service stack in exchange.

## Data model

A note record:

| field         | meaning                                                        |
|---------------|----------------------------------------------------------------|
| `id`          | stable slug or UUID                                             |
| `title`       | display title                                                  |
| `body`        | the markdown text (source of truth, served verbatim)           |
| `frontmatter` | parsed YAML/JSON metadata (tags, type, etc.)                   |
| `links`       | outgoing `[[wikilinks]]` (edges; backlinks derived by reverse) |
| `content_hash`| hash of the body; lets the store skip re-embedding unchanged notes |
| `vector`      | embedding of the body (BLOB of float32)                        |
| `created`/`updated` | timestamps                                               |

Links are first-class. The write path parses links and stores them as
edges. The store computes backlinks by reverse lookup.

### Revision history and tombstones

Every content mutation also appends an immutable row to `note_revisions`.
A revision stores a snapshot of the note's searchable/structured state,
its `operation` (`create`, `update`, `patch`, `delete`, or `restore`), a
per-note sequence number, timestamps, and a content hash. Reads, searches,
and re-embedding do not append revisions. `note_revisions` has no foreign
key to `notes`, so history outlives the live row.

Delete writes a final `delete` revision and a row in `note_tombstones`.
The note disappears from live queries but remains recoverable. Restore
appends a new revision rather than rewriting history. A restore of a
deleted note reads the tombstone revision; a normal restore reads a live
revision. The same revision-number sequence is shared by the live row and
its tombstone.

Vectors are derived data and are not stored in revisions. Restore and
portability import rebuild vectors through the configured embedder. Both
operations may run without an embedder; the restored note then enters the
normal missing-vector backfill path.

Retention is explicit by default. `PurgeRevisions` deletes revisions recorded
before a cutoff, but always preserves each note's newest revision and the
revision referenced by its tombstone. Purging is irreversible and does not
change live note content. `ENGRAM_HISTORY_RETENTION` optionally schedules
this same purge at startup and periodically, using a Go duration such as
`720h`; unset or zero leaves retention manual.

### Frontmatter precedence

The markdown body remains authoritative. A leading YAML block is parsed into
the `frontmatter` column without changing the body bytes. Writes may also
carry an explicit `frontmatter` object (REST/MCP/CLI/web). The merge rules
are shared by every adapter:

1. A key in leading body YAML wins over the same key in explicit metadata.
2. Explicit metadata fills keys the body does not declare.
3. Body frontmatter `tags` wins; otherwise first-class `tags` wins over
   explicit metadata `tags`.
4. The effective tag list is mirrored into `frontmatter.tags`.
5. The caller's `title` remains the display title. A body frontmatter
   `title` is retained as metadata only.

Invalid body YAML, or invalid body tags, produces a response-only `warnings`
entry but does not reject the write. Explicit metadata that is not
JSON-serializable is invalid input. YAML values such as timestamps are
normalized through JSON before being stored as JSONB.

`Patch` re-parses the edited body. Metadata derived from the old body is not
fed back as explicit metadata, so removing a key from body YAML does not
resurrect it on the next patch.

## Intelligence

- **Embeddings** come from an OpenAI-compatible embeddings endpoint. By
  default this is the user's local LM Studio instance
  (`text-embedding-nomic-embed-text-v1.5`), so the whole system stays local.
  You can configure a different endpoint. `ENGRAM_API_KEY` sets a Bearer token
  for authenticated embedding and completion endpoints. The provider-specific
  `ENGRAM_EMBED_API_KEY` and `ENGRAM_COMPLETE_API_KEY` values override it.
  `ENGRAM_EMBED_DIMENSIONS` requests an output width when the provider
  supports the OpenAI `dimensions` field.
- **Embedding fallback**: `ENGRAM_EMBED_URL` accepts a comma-separated list
  of base URLs. The client tries them in order and falls back to the next
  one when a call fails. It remembers the last endpoint that worked and
  tries that one first next time. This lets a secondary provider stand in
  when the primary is down, for example when a local LM Studio instance
  restarts.
- **Semantic search**: the engine embeds the query and queries both the
  heading-aware chunk index and whole-note vectors. Chunk hits provide the
  best matching section as the excerpt; whole-note vectors protect recall for
  queries better answered by the full note. Results are merged best-per-note,
  ranked by cosine similarity, and resolvable to full markdown.
- **Keyword search**: Postgres GIN full-text search acts as a complementary
  exact-match path.
- **Sync**: because content lives in the database, the write path updates
  the body, hash, and vector atomically. There is no separate file to
  drift. A reembed operation can rebuild vectors, for example after you
  change embedding models. By default, `POST /api/reembed` only backfills
  notes with no vector yet (written while the embedder was down) and notes
  whose chunk index is missing or stale; add `?full=1` to rebuild every
  note's vector and chunk index unconditionally, for example after a model
  change. The CLI mirrors this with `engram reembed [-full]`.
- **Cross-link suggestions**: `mem_suggest_links` (and
  `GET /api/notes/{id}/suggestions`) reuse the note's own vector to find
  other notes that are semantically close but not yet linked. This gives
  an agent a proactive cross-linking aid without a separate completion
  call. It does not generate a written summary.
- **Summarization**: `mem_summarize` (and `GET /api/notes/{id}/summary`)
  send the note body to an optional chat-completion endpoint and return
  a short written summary. This feature is opt-in. Set `ENGRAM_COMPLETE_URL`
  and `ENGRAM_COMPLETE_MODEL` to enable it. Without a configured endpoint,
  engram returns a 501 error for both the tool
  call and the REST endpoint. The `internal/complete` package mirrors
  `internal/embed`: it talks to an OpenAI-compatible
  `/v1/chat/completions` endpoint, and it accepts the same
  comma-separated fallback list.
- **Analytics**: `mem_stats` (and `GET /api/stats`) return a snapshot of
  the store: total notes, total projects, a per-project note count,
  total links, notes with no vector yet, and notes updated in the last
  7 days. The web UI shows the same figures on a stats panel. This
  gives an operator a quick health check without a database client.

## Interfaces (one process)

- **MCP** (stdio and streamable HTTP): tools `mem_search`, `mem_read`,
  `mem_write`, `mem_patch`, `mem_links`, `mem_list`, `mem_delete`,
  `mem_suggest_links`, `mem_summarize`, `mem_stats`, `mem_history`,
  `mem_restore`, `mem_tombstones`.
- **REST**: `GET/POST/PATCH/DELETE /api/notes`, `GET /api/search`,
  `GET /api/notes/{id}/links`, `GET /api/notes/{id}/suggestions`,
  `GET /api/notes/{id}/summary`, `GET /api/notes/{id}/history`,
  `GET /api/notes/{id}/history/{revision}`, `POST /api/notes/{id}/restore`,
  `GET /api/tombstones`, `POST /api/revisions/purge`,
  `GET /api/export`, `POST /api/import`, `POST /api/reembed`,
  `GET /api/stats`, `GET /api/health`. Health is a cheap liveness probe
  returning only `{"status":"ok"}`; stats reports `notes_missing_vector`.
  `POST /api/notes` accepts `body`, first-class `tags`, and an optional
  `frontmatter` JSON object; responses include merged `frontmatter`,
  `tags`, and any response-only `warnings`.
  `GET /api/notes/{id}` returns an `ETag`; send it as `If-Match` on
  `POST /api/notes` to make a whole-note write conditional. The body may
  instead carry `if_hash` with a previously read `content_hash`. Both forms
  return `409` on conflict.
  Project-scoped IDs are `project/slug`, so REST path parameters must be
  URL-encoded (e.g. `/api/notes/my-project%2Fmy-note`); the CLI escapes IDs
  and the web UI uses multi-segment `/note/{id...}` routes.
  `/api/search` and `/api/notes` accept composable filters: `project`,
  comma-separated `tags`, RFC3339 time bounds (`created_after`,
  `created_before`, `updated_after`, `updated_before`), and `metadata`
  (JSON object containment). Without a `cursor` parameter, list/search
  responses preserve their legacy shapes. Passing `cursor` (empty for the
  first page) to `/api/notes` returns a `{notes,next_cursor}` keyset page
  ordered by `(updated DESC, id DESC)`.
  REST list/search responses keep full note bodies by default. The
  `include_body=false` opt-in returns compact summaries with an `excerpt`
  and no `body` field; `excerpt_chars` sets the excerpt length (default
  200). `POST /api/revisions/purge` accepts `{"dry_run":true}` and
  returns the count that would be removed without deleting.
- **Web UI**: the server renders markdown to HTML with goldmark
  (CommonMark and GFM, extended for `[[wikilinks]]` and callouts). The
  client renders mermaid diagrams and math (KaTeX). The UI favors
  reading, browsing, and search, with a live-preview editor and wikilink
  autocomplete for occasional hand edits. It is a window into the agent's
  brain, not a full PKM suite. Live notes have a history page that can
  restore prior revisions. Deleted notes do not yet have a web history
  page; use REST, MCP, or the CLI with the tombstone's ID.

## Command-line client

The `engram` binary also acts as a REST client against a running server.
A recognized subcommand as the first argument, for example `engram search
foo`, switches the binary to client mode. `engram serve` starts the
server explicitly. Any other flag-based invocation, for example
`engram -addr :9000`, starts the server as before. An unknown bare word is
a typo and exits with an error rather than starting the server.
`internal/cliclient` holds the HTTP calls; each subcommand in
`cmd/engram/cli.go` issues one REST call and prints JSON or a short
message. This gives a human a terminal-based way to manage, inspect, or
debug notes, without the web UI or hand-written `curl` calls.

Subcommands: `health`, `search`, `list`, `get`, `write`, `patch`,
`delete`, `links`, `suggest`, `summary`, `reembed`, `history`, `restore`,
`tombstones`, `export`, `import`, `purge-history`, `stats`. Each accepts a
`-server` flag (default `http://localhost:8088`, or `ENGRAM_CLI_SERVER`).
Run `engram help` for the full list with per-command options.

`search` and `list` accept the same structured-filter flags:
`-project`, `-tags` (comma-separated, all required), RFC3339
`-created-after`, `-created-before`, `-updated-after`,
`-updated-before`, and `-metadata` (a JSON object). `list` also accepts
`-offset` for legacy paging, plus `-cursor` and `-paginate` for keyset
paging. `-paginate` returns a `{notes,next_cursor}` envelope; `-cursor`
continues from a prior `next_cursor`. Both commands request compact
summaries (`excerpt`, no `body`) unless `-full` is passed. On a terminal,
`search`, `list`, and `get` render human-oriented output; redirected
output stays JSON. `-json` forces JSON on a terminal. Flags may appear
before or after positional arguments.

`delete` and `purge-history` prompt on a terminal and accept `-yes` to
skip confirmation. Non-interactive callers proceed without a prompt.
`purge-history -dry-run` reports the eligible revision count without
deleting. Errors and usage go to stderr, leaving redirected stdout clean.

## Portability

The export format is versioned and line-delimited. The default JSONL
stream contains one record per live note. Add `include=history` (REST) or
`engram export -include-history` to include each matching note's revision
stream, plus tombstones and their recoverable history. A note can be
exported alone with `id`; `revision` selects one historical snapshot and
is mutually exclusive with full-export filters.

Exports stream through `internal/portability` from one `ExportSnapshot`
call. The Postgres store opens one read-only `REPEATABLE READ` transaction
for the whole export, so live notes, revision rows, and tombstones all come
from the same point in time even when another writer deletes or updates a
note while the response is being written. The REST handler writes JSONL
records as they arrive rather than collecting the whole vault in memory;
the Markdown format still collects a bundle because its JSON shape requires
a manifest and file map.

Import accepts note, revision, and tombstone records. A plain note export
replays as normal writes and creates a new revision in the destination.
A history export restores the recorded revision numbers, operations,
timestamps, and deletion state exactly, one note transaction at a time.
The importer rejects malformed sequences, duplicate revisions, unknown
record kinds, and records that mix live-note and history semantics for
the same note. Existing notes are skipped by default; `overwrite` replaces
the destination history explicitly.

JSONL excludes vectors. After import the engine embeds the current live
state without appending a revision. Markdown export is a JSON bundle of a
manifest and individual `.md` files. Its manifest preserves IDs,
timestamps, revision metadata, and tombstone metadata. A body that already
starts with YAML frontmatter is emitted verbatim rather than wrapped
again. Neither format is encrypted; treat exports as backups.

## Packaging

engram is a standalone project: a Go service and a Postgres container, a
container image, a compose stack, and kube manifests. Because the
container owns its state as one database, it runs the same way on local
Podman or on a cloud host. Persistence lives in the Postgres data volume.
