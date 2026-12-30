# Wiring engram into the Go agent

This document gives the rollout order, the decisions already made, and the
exact config and prompt blocks to add to the agent. Do these steps in
order. Each step proves one layer, so a later failure can only come from
the newest layer.

## Memory Management

Follow these rules when writing notes to engram.

- Start every note name with the repository name.
- Add the repository name as a tag for each note.
- Use the `source:agent` tag to mark agent-written notes.
- Keep titles short. Use noun phrases.
- Include 1 to 3 topical tags per note.
- Use `[[wikilinks]]` in bodies to connect related notes.

## 0. Prerequisites (once)

- An embedding model that is reachable at the URL set in
  `ENGRAM_EMBED_URL`. Set `ENGRAM_DIMS` to the model's output width. Set
  `ENGRAM_EMBED_DIMENSIONS` to the same value when the provider supports the
  `dimensions` request field. Set `ENGRAM_API_KEY` when the provider requires
  Bearer authentication. Use `ENGRAM_EMBED_API_KEY` or
  `ENGRAM_COMPLETE_API_KEY` when the endpoints use different credentials.

## 1. Deploy

```bash
cp compose/.env.example compose/.env
# Set EMBED_URL to the host where the embedding model runs.
# Default (localhost:1234) works when the model runs locally.
sed -i '/^ENGRAM_EMBED_URL=/d' compose/.env
echo "ENGRAM_EMBED_URL=http://localhost:1234" >> compose/.env
podman-compose -f compose/compose.yml up -d   # pulls ghcr.io/davasorus/engram:${ENGRAM_VERSION}
```

The default `.env.example` sets `ENGRAM_MCP_TOOLS=mem_search,mem_read,mem_write`.
This is the reduced tool surface intended for the agent.

## 2. Run the smoke test (before the agent uses engram)

```bash
ENGRAM_URL=http://localhost:8088 \
  hurl --test --variable token="$ENGRAM_AUTH_TOKEN" tests/smoke.hurl
```

All steps must report PASS, including `embedder reachable`. Then check
persistence: run `podman-compose -f compose/compose.yml restart` and run
the smoke test again. Note counts must survive, because state lives in the
`pgdata` volume.

## 3. Degraded mode

engram stays useful when LM Studio is down.

- **Writes succeed** without a vector. The system logs this and the note
  stays keyword-searchable.
- **Semantic search falls back** to keyword search automatically.
- `GET /api/health` is a cheap liveness probe returning only
  `{"status":"ok"}`. `GET /api/stats` reports `notes_missing_vector`.
- `POST /api/reembed` backfills missing vectors once LM Studio comes back.
  Add `?full=1` to re-embed every note; use this only after you change the
  embedding model.

Practical habit: when LM Studio comes back up, run `curl -X POST
http://localhost:8088/api/reembed`.

## 4. Configure the agent (`~/.agent/config.json`)

Use streamable HTTP, not stdio. engram runs as a long-lived shared service:
memory persists across agent sessions, and the web UI and REST share the
same store. It is not a per-session subprocess. Add this block to the MCP
servers section. Adapt the field names to match the agent's schema.

```json
{
  "mcpServers": {
    "engram": {
      "type": "http",
      "url": "http://localhost:8088/mcp"
    }
  }
}
```

With the allowlist above, the agent sees exactly three tools:

| tool         | use                                        |
|--------------|--------------------------------------------|
| `mem_search` | semantic/keyword lookup, returns ranked notes |
| `mem_read`   | fetch full note body by id                 |
| `mem_write`  | create/update a note (upsert by slug id); accepts body YAML and optional `frontmatter` metadata |

`mem_write` stores the markdown body verbatim. A leading YAML block is parsed
into `frontmatter`; body keys win over keys in the optional `frontmatter`
argument. Body `tags` wins over the first-class `tags` argument, which in turn
wins over explicit frontmatter tags. Invalid body YAML returns a `warnings`
entry but does not fail the write. To avoid overwriting a concurrent edit,
pass `if_hash` with the `content_hash` returned by `mem_read`; a stale hash
returns a conflict. On update, omitting `tags` or `frontmatter` preserves the
stored value; pass an empty value to clear it.

`mem_patch`, `mem_list`, `mem_links`, `mem_delete`, `mem_suggest_links`,
`mem_summarize`, `mem_stats`, `mem_history`, `mem_restore`, and
`mem_tombstones` are omitted from this reduced agent allowlist. They remain
available when the allowlist is widened, and the history operations have
REST and CLI equivalents. The web UI exposes history for live notes.
These are human and maintenance operations. `mem_summarize` also needs a
configured chat-completion endpoint (`ENGRAM_COMPLETE_URL`); without it,
engram returns 501 for summary requests.
Smaller models, such as Gemma-12B-class models, call tools more reliably
when they have fewer tools to choose from.

For larger agent toolsets, `mem_search` and `mem_list` accept `project`,
`tags` (all required), RFC3339 time bounds, and a `metadata` containment
object. `mem_list` supports keyset pagination: call it with
`paginate: true` for the first `{notes,next_cursor}` page, then pass the
returned `next_cursor` as `cursor` for each subsequent page. Omitting both
preserves the legacy array response.

## 5. Add a system prompt block (agent side)

Conventions matter more than plumbing. Use this block as a starting point:

```
MEMORY (engram tools):
- At the START of a task, mem_search for relevant prior notes before asking
  the user or re-deriving facts.
- mem_write durable knowledge only: decisions made, facts about this
  environment/project, solutions that took effort. Never write chatter,
  transient state, or step-by-step logs.
- Titles are short noun phrases ("Proj9 Liquibase bootstrap pattern");
  the note id is the slugified title, and writing the same title updates
  that note rather than creating a duplicate.
- Always include the tag "source:agent" plus 1-3 topical tags.
- Use [[wikilinks]] in bodies to connect related notes.
```

The `source:agent` tag is the cleanup lever. It keeps agent-written notes
distinguishable from human-written notes at all times. Adopting this tag
now costs much less than migrating tags later.

## 6. Verify the setup end to end

Give the agent a task such as: "Search your memory for notes about
Liquibase. If nothing is found, write a note titled 'Engram integration
test' tagged source:agent." Then confirm in the web UI
(http://localhost:8088) that the note exists with the tag. Run
`mem_search` again in a fresh session to confirm it finds the note.

## Security posture

By default, engram binds `127.0.0.1:8088` and keeps `/api/health` open for
local probes. To expose it to other machines, set `ENGRAM_ADDR` (or
`ENGRAM_BIND` in compose) and `ENGRAM_AUTH_TOKEN`; clients then send
`Authorization: Bearer <token>`. The server refuses a non-loopback listener
without a token unless `ENGRAM_ALLOW_UNAUTHENTICATED=1` is set explicitly.
`ENGRAM_ALLOWED_HOSTS` adds hostnames for a same-host reverse proxy. Do not
forward port 8088 to the public internet.
