# engram

[![Coverage Status](https://coveralls.io/repos/github/davasorus/engram/badge.svg?branch=live)](https://coveralls.io/github/davasorus/engram?branch=live)
![ci](https://github.com/davasorus/engram/actions/workflows/ci.yml/badge.svg)

engram is a containerized memory service for an AI agent. It is a brain, not
an Obsidian clone. It stores markdown notes as data in Postgres, not as
files. It indexes notes for semantic search with pgvector. It indexes notes
for link and structure queries. It exposes all functions over MCP for the
agent. It exposes all functions over a REST API and a web UI for humans and
scripts. A single Go service runs these functions alongside its database as
a declared container stack.

## Why the system has this shape

The agent's memory used to depend on a chain of fragile parts: a note-taking
desktop app, a plugin HTTP server, TLS, and an OS filesystem bridge. engram
replaces that chain with a normal service and a database.

- **Notes are records, not files.** A note's markdown body is a column. This
  design unifies three layers — markdown content, structured metadata and
  links, and vectors — into one store with one write path. No filesystem is
  shared between host and container. There is nothing to coordinate or
  corrupt.
- **Real vector search.** Embeddings live in Postgres through pgvector, with
  an HNSW index. KNN search runs in SQL and scales past brute force. Semantic
  retrieval combines heading-aware note chunks with whole-note vectors, so a
  long note can be found by its best matching section.
- **One service, two interfaces.** MCP and REST are thin adapters over one
  core engine. The two interfaces cannot drift apart.
- **Declared stack.** engram and Postgres are both containers in compose and
  kube files. The stack is reproducible. You can host it locally with Podman
  or on a managed cloud Postgres instance.

## Architecture

```
                 ┌───────────────────────────────┐
   agent ──MCP──▶│  engram (Go)                  │
  scripts ─REST─▶│   core engine ── embeds via ──┼──▶ LM Studio (/v1/embeddings)
   you ────UI───▶│   MCP + REST + web adapters   │
                 └──────────────┬────────────────┘
                                │ pgx
                       ┌────────▼─────────┐
                       │ Postgres+pgvector│  (its own container / PVC)
                       └──────────────────┘
```

## Storage: Postgres and pgvector, behind a Store interface

The core depends on the `core.Store` interface, not on Postgres directly.
`internal/store` holds the pgvector implementation. Vectors use a
`vector(N)` column with an HNSW cosine index. Keyword search uses a GIN
full-text index as a fallback.

## Quick start (compose)

```bash
cd compose && cp .env.example .env   # set POSTGRES_PASSWORD, ENGRAM_DIMS, ENGRAM_EMBED_URL, ENGRAM_VERSION
podman-compose -f compose.yml up -d  # pulls engram + engram-migrate from GHCR

# To develop engram itself, build from source with the overlay:
#   podman-compose -f compose.yml -f Compose.dev.yml up -d --build
# UI:   http://localhost:8088/
# MCP:  http://localhost:8088/mcp/
# REST: http://localhost:8088/api/
```

`ENGRAM_DIMS` sets the database vector width. The migration changes the
column when this value differs. A change clears the existing vectors but
keeps the notes. When vectors already exist, the migration refuses this
destructive change unless `ENGRAM_CONFIRM_DIMS_CHANGE=1` is set; unset it
afterward. Run `engram reembed -full` after a change. Set
`ENGRAM_EMBED_DIMENSIONS` to the same value when the provider supports a
`dimensions` request field.

The server logs structured requests to stderr with method, path, status,
and duration. `ENGRAM_LOG_LEVEL` accepts `debug`, `info` (the default),
`warn`, or `error`. Termination signals trigger a graceful HTTP shutdown,
so in-flight requests finish before the process exits. Invalid numeric or
duration environment values such as `ENGRAM_DIMS=abc` or
`ENGRAM_DB_CONN_MAX_IDLE_TIME=soon` stop startup with a clear error instead
of silently falling back to defaults; an explicit flag overrides the
corresponding environment value.

By default engram binds `127.0.0.1:8088`. To serve other machines, set
`ENGRAM_ADDR` (or `ENGRAM_BIND` in compose) and `ENGRAM_AUTH_TOKEN`; the
server refuses a non-loopback listen address without a token unless
`ENGRAM_ALLOW_UNAUTHENTICATED=1` is set. Clients send the token as
`Authorization: Bearer <token>`; `/api/health` stays open for probes. A
Host allowlist rejects DNS-rebinding requests; add a same-host reverse
proxy's hostname to `ENGRAM_ALLOWED_HOSTS` when needed.

When engram builds the DSN from the discrete `ENGRAM_DB_*` variables,
`ENGRAM_DB_SSLMODE` controls Postgres TLS (default `disable` for the local
container). Use `require` or `verify-full` for remote Postgres. An explicit
`ENGRAM_DSN`/`-dsn` is authoritative and should include its own `sslmode`.

## Quick start (Kubernetes-shaped)

```bash
podman play kube kube/engram.yaml       # runs on Podman
# or: kubectl apply -f kube/engram.yaml  # on a real cluster
```

## Pointing the agent at engram

Configure the agent's MCP client with an HTTP server at
`http://<host>:8088/mcp/`. engram exposes these tools: `mem_search`,
`mem_read`, `mem_write`, `mem_patch`, `mem_links`, `mem_list`, `mem_delete`,
`mem_suggest_links`, `mem_summarize`, `mem_stats`, `mem_history`,
`mem_restore`, `mem_tombstones`.

`mem_summarize` needs a chat-completion endpoint. Set `ENGRAM_COMPLETE_URL` and
`ENGRAM_COMPLETE_MODEL` to enable it. Without these values, engram returns 501
for summary requests.

`mem_search` accepts optional context controls so agents can bound retrieval
responses before calling `mem_read`:

- `excerpt_chars`: maximum characters per excerpt (or body when
  `include_body=true`). Defaults to 200.
- `include_body`: set `true` to return full note bodies. By default results
  carry a short `excerpt` instead, which keeps large vaults out of the
  model's context.
- `include_links`: set `false` to omit outgoing wikilinks.
- `max_chars`: cap the total characters returned across all result bodies
  when `include_body=true`.

`mem_list` accepts the same `excerpt_chars` and `include_body` controls and
also returns summaries by default.

`mem_search` and `mem_list` accept structured filters: `project`,
`tags` (all required), RFC3339 `created_after`/`created_before` and
`updated_after`/`updated_before` bounds, and a `metadata` JSON object matched
by containment. `mem_list` also supports stable keyset pagination: set
`paginate: true` to get a `{notes, next_cursor}` envelope, then pass the
returned `next_cursor` as `cursor` for the next page. Without `paginate` or
`cursor`, `mem_list` keeps its legacy array response.

Provider credentials are optional. `ENGRAM_API_KEY` is the shared Bearer token;
`ENGRAM_EMBED_API_KEY` and `ENGRAM_COMPLETE_API_KEY` override it per provider.
For fallback endpoint lists with different credentials, set
`ENGRAM_EMBED_API_KEYS` or `ENGRAM_COMPLETE_API_KEYS` as a comma-separated
positional list aligned with the URL list. An empty entry uses the
shared/provider key for that endpoint.

Provider base URLs may be configured with or without a trailing `/v1`; engram
normalizes the base and appends `/v1/embeddings` or
`/v1/chat/completions`, so `http://host:1234`, `http://host:1234/`, and
`http://host:1234/v1` all reach the same endpoint.

## Interfaces

- **MCP** — `POST /mcp/` for streamable HTTP. Run `engram -stdio` for a
  subprocess transport.
- **REST** — `GET /api/search?q=&kind=semantic|keyword|hybrid`, `GET|POST /api/notes`,
  `GET|PATCH|DELETE /api/notes/{id}`, `GET /api/notes/{id}/links`,
  `GET /api/notes/{id}/suggestions`, `GET /api/notes/{id}/summary`,
  `GET /api/notes/{id}/history`, `GET /api/notes/{id}/history/{revision}`,
  `POST /api/notes/{id}/restore`, `GET /api/tombstones`,
  `GET /api/export`, `POST /api/import`, `POST /api/revisions/purge`,
  `POST /api/reembed`, `GET /api/stats`, `GET /api/health`. Health is a
  cheap liveness probe returning only `{"status":"ok"}`; stats reports
  `notes_missing_vector`.
  `GET /api/notes/{id}` returns an `ETag`; send it back as `If-Match` on
  `POST /api/notes` to reject an overwrite if another writer changed the
  note. The body may instead carry `if_hash` with the `content_hash` from a
  previous read. Both forms return `409` on conflict.
  Project-scoped note IDs contain a slash (`project/slug`), so URL-encode the
  ID in the path (e.g. `GET /api/notes/my-project%2Fmy-note`). The CLI and web
  UI do this automatically; direct REST callers must escape the full ID.
  `/api/search` and `/api/notes` accept structured filters: `project`,
  comma-separated `tags` (all required), RFC3339 `created_after`,
  `created_before`, `updated_after`, and `updated_before`, and `metadata`
  as a URL-encoded JSON object. List endpoints keep the legacy array
  response by default; pass a `cursor` parameter (even empty for the first
  page) to get a `{notes,next_cursor}` envelope with stable
  `(updated DESC, id DESC)` keyset pagination.

  REST list and search responses keep full note bodies by default. Pass
  `include_body=false` to receive compact summaries instead: each note has
  an `excerpt` and no `body` field, and `excerpt_chars` controls the excerpt
  length (default 200). `include_body=true` is the explicit legacy form.
  `POST /api/revisions/purge` accepts `{"dry_run":true}` and returns the
  number of revisions that would be removed without deleting them.
- **Web UI** — browse notes, view rendered markdown (GFM, callouts, mermaid,
  KaTeX), run semantic, keyword, or hybrid search, and edit notes with a
  live-preview editor and wikilink autocomplete.
- **CLI** — the same `engram` binary acts as a REST client when its first
  argument is a subcommand. Point it at a running server and manage notes
  from a terminal:

  ```bash
  engram health
  engram search -kind hybrid "postgres migrations"
  engram search -project engram -tags source:agent -metadata '{"type":"decision"}' "memory"
  engram write -title "Meeting notes" -body-file notes.md
  engram get meeting-notes
  engram list -project engram -paginate -limit 25
  engram list -project engram -paginate -cursor OPAQUE_NEXT_CURSOR
  engram patch meeting-notes -old "draft" -new "final"
  engram summary meeting-notes
  engram reembed
  engram links meeting-notes
  engram suggest meeting-notes
  engram delete meeting-notes
  ```

`search` and `list` request compact summaries by default: a note's body is
replaced by a 200-rune `excerpt`. Pass `-full` to include complete bodies.
On a terminal, `search`, `list`, and `get` print tables and formatted
notes; output remains JSON when piped or redirected. Use `-json` to force
JSON on a terminal. Flags may appear before or after positional arguments,
so both `engram get -server URL ID` and `engram get ID -server URL` work.

History and portability commands operate against the same server:

  ```bash
  engram history meeting-notes
  engram history -revision 3 meeting-notes
  engram restore -revision 3 meeting-notes
  engram tombstones -limit 25
  engram export -output vault.jsonl
  engram export -include-history -output vault-history.jsonl
  engram import -file vault-history.jsonl -policy skip
  engram purge-history -dry-run -before 2025-01-01T00:00:00Z
  engram purge-history -before 2025-01-01T00:00:00Z
  ```

`delete` and `purge-history` ask for confirmation when attached to a
terminal. Pass `-yes` to skip the prompt. Non-interactive calls proceed
without a prompt so existing scripts keep working; use `-yes` in scripts
for clarity and to guard against accidental terminal execution.

`-include-history` exports each matching note's complete revision stream,
plus tombstones and their recoverable history. Without it, export contains
only current live notes. The note `limit` caps live-note iteration only:
history and tombstone records for the selected notes are complete, and
project-scoped history exports include all tombstones in that project even
when a live-note limit is set. A single note can be exported with `-id`;
`-revision` selects one historical snapshot and cannot be combined with the
full-export filters. Importing an ordinary note export creates a new revision
in the target vault. Importing a history export restores the recorded revision
numbers, operations, timestamps, and deletion state atomically per note, then
rebuilds embeddings. `-policy skip` never replaces an existing live or
deleted note; use `overwrite` to replace the target's history explicitly.

  `search` and `list` share the structured-filter flags: `-project`,
`-tags` (comma-separated, all required), `-created-after`,
`-created-before`, `-updated-after`, `-updated-before` (RFC3339), and
`-metadata` (JSON object). `list` also accepts `-cursor`; `-paginate`
prints a `{notes,next_cursor}` envelope, while a plain `list` keeps the
legacy array output.

Run `engram help` for the full command list. Every subcommand accepts
`-server` (default `http://localhost:8088`, or `ENGRAM_CLI_SERVER`).
`engram serve [server flags]` starts the service explicitly. Running with
no arguments or with server flags also starts the service, but an unknown
bare command now exits with an error instead of starting the server.
`engram -version` prints the build version.

### History, retention, and portability

Every content mutation is stored as an immutable revision in Postgres. Reads,
searches, and re-embedding do not create revisions. Deleting a note removes it
from the live vault but leaves a final delete revision and a tombstone, so the
content remains recoverable. Restoring always appends a new revision; it never
rewrites existing history. The web UI exposes a history page for live notes and
can restore an older revision. Deleted notes currently have no web history
page; use the REST API, MCP tools, or CLI with the tombstone's note ID.

History grows until an operator purges it. `purge-history` removes revisions
recorded before the supplied RFC3339 cutoff, while preserving each note's latest
revision and any revision referenced by a tombstone. Purging is irreversible
and does not affect live note content. Example: `engram purge-history -before
2025-01-01T00:00:00Z`. On a terminal, confirm the count before deletion;
`-dry-run` reports the eligible revision count without deleting, and
`-yes` bypasses the prompt.

Set `ENGRAM_HISTORY_RETENTION` (or `-history-retention`) to a Go duration to
enable automatic retention, for example `720h` for 30 days. It is disabled by
default. At startup and then on a schedule, engram purges revisions older than
the configured age using the same safety rules as `purge-history`: each note's
latest revision and any tombstone-referenced revision are always preserved,
and live notes are never changed. The schedule runs every quarter of the
retention window, clamped between one minute and one day.

JSONL exports are versioned, line-delimited records. The default export contains
live notes only; `include=history` adds revision records and tombstone records.
Embeddings are deliberately excluded and regenerated on import. Markdown export
is a JSON bundle containing a manifest and individual `.md` files; its manifest
preserves IDs, timestamps, revision metadata, and tombstone metadata. A file
whose body already starts with YAML frontmatter is exported verbatim and is not
wrapped a second time.

Exports stream through the same `ExportSnapshot` store contract used by the
REST, MCP, and CLI surfaces. Postgres reads all pages from one read-only
snapshot transaction; JSONL is written incrementally instead of collecting
the complete vault in memory. Exports can contain sensitive historical
content, including note versions that are no longer live. Treat them with
the same care as a database backup.

### Frontmatter and structured metadata

A note's body may start with a YAML frontmatter block. engram stores the body
byte-for-byte and also exposes parsed metadata in the `frontmatter` JSON
field. REST and MCP writes can additionally supply a `frontmatter` object;
body YAML wins when both define the same key.

```markdown
---
type: decision
tags: [postgres, operations]
---

# Migration decision
```

Tag precedence is deliberate:

1. Body frontmatter `tags`.
2. First-class `tags` supplied by the API, MCP tool, or CLI.
3. Tags inside the explicit `frontmatter` object.

The effective tags are mirrored into `frontmatter.tags`, and a caller's title
remains the display title even if the body has a `title` metadata key. Invalid
body YAML does not fail the write: the body is preserved and the response
contains a `warnings` array. Warnings are response-only and are not persisted.

REST accepts the metadata object directly:

```json
{
  "title": "Migration decision",
  "body": "---\ntype: decision\n---\n...",
  "frontmatter": {"owner": "agent"},
  "tags": ["postgres"]
}
```

The CLI mirrors the same field:

```bash
engram write -title "Migration decision" -frontmatter '{"owner":"agent"}' -body-file decision.md
```

The web editor exposes the explicit metadata object as JSON. YAML frontmatter
that belongs to the note itself remains in the markdown body.

## Dependencies

- `jackc/pgx` and `pgvector/pgvector-go` — Postgres driver and vector types.
- `yuin/goldmark` with GFM — markdown rendering.
- `modelcontextprotocol/go-sdk` — MCP server.
- stdlib `net/http` (1.22 method-pattern mux) — routing.

## Layout

| Path | What |
|------|------|
| `cmd/engram` | entrypoint (HTTP or `-stdio`) |
| `internal/core` | domain model, `Store`/`Embedder` interfaces, engine |
| `internal/store` | Postgres + pgvector implementation |
| `internal/embed` | OpenAI-compatible embeddings client |
| `internal/mcp` | MCP adapter |
| `internal/rest` | REST adapter |
| `internal/web` | web UI and markdown rendering |
| `internal/complete` | completion (summarization) client |
| `internal/cliclient` | CLI REST client for the agent |
| `compose/`, `kube/` | the declared container stack |

## Notes

- If you change the embedding model to a different width, you must migrate
  the `vector(N)` column and re-embed all notes (`POST /api/reembed?full=1`).
  Re-embedding without `full=1` backfills notes that have no vector or whose
  vector was produced by an older embedding model/generation. It also repairs
  notes whose heading-aware chunk index is missing or stale.
- The `pgdata` volume is the backup unit. The whole vault lives there.

## AI usage

This project was created with a combination of online Claude Code and
offline [gemma-4-12B](https://huggingface.co/google/gemma-4-12B).

## Development

```bash
go test ./...                                   # unit tests (no container needed)
go test -tags=integration ./internal/store/...  # store tests (spins up pgvector via testcontainers; needs Docker/Podman)
golangci-lint run                               # lint (version pinned in tools/go.mod)
gofmt -l .                                      # format check
```

`tools/go.mod` holds the CI/release tool binaries (golangci-lint,
actionlint, kubeconform, govulncheck, gotestsum, and go-test-coverage) as Go
1.24+ `tool` directives, so Dependabot's `gomod` ecosystem bumps them like
any other dependency. Run them with `go tool -modfile=tools/go.mod <tool>`,
e.g. `go tool -modfile=tools/go.mod golangci-lint run ./...`
(or `make lint`). `make coverage` runs the same test and coverage gates as
CI; `make smoke` runs the Hurl end-to-end test against a running instance.

The CI workflow (`.github/workflows/ci.yml`) runs on every push and pull
request. It uses reusable steps and tools for linting, vulnerability checks,
asset drift, compose/Kubernetes validation, tests, coverage, and a real
compose deployment smoke test.

## Releases

Releases use [release-please](https://github.com/googleapis/release-please).
Write commits on `live` with the [Conventional
Commits](https://www.conventionalcommits.org/) format (`feat:`, `fix:`,
`feat!:`, and so on). A push to `live` updates a release PR with the next
version and changelog. Merging that PR is the release approval.

Squash-merge commits are what release-please reads, so PR titles must be
Conventional Commits; `.github/workflows/pr-title.yml` enforces this. For a
forced version, add a `Release-As: X.Y.Z` footer to a commit on `live`.

Merging the release PR creates a draft GitHub release and a `vX.Y.Z` tag.
The tag triggers `.github/workflows/release.yml`, which:

1. Runs the same CI workflow against the tagged commit.
2. Builds and attests both multi-arch images.
3. Smoke-tests the exact versioned image pair.
4. Runs GoReleaser to attach binaries, checksums, SBOMs, and deploy artifacts
   to the existing draft, then publishes it.
5. Promotes those tested images to `latest` and marks the GitHub release as
   latest, but only when the tag is the newest release tag. An older re-run
   cannot move `latest` backwards.

If any step fails, `latest` is left at the previous published release. The
versioned images may still exist in GHCR before the release is published.

The images are:

- `ghcr.io/davasorus/engram` — the service.
- `ghcr.io/davasorus/engram-migrate` — Liquibase and the schema changelog.
  Run this image before engram to apply migrations. See
  [docs/MIGRATIONS.md](docs/MIGRATIONS.md).

```bash
podman pull ghcr.io/davasorus/engram:7.1.0
podman pull ghcr.io/davasorus/engram-migrate:7.1.0
```

To upgrade a running deployment to a new release, see
[docs/UPGRADING.md](docs/UPGRADING.md).
