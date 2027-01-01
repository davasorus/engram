# Upgrading engram

engram ships as two versioned, multi-arch images, published together on
each release tag:

- `ghcr.io/davasorus/engram:<version>` — the service.
- `ghcr.io/davasorus/engram-migrate:<version>` — Liquibase and the schema
  changelog (see [MIGRATIONS.md](MIGRATIONS.md)).

Both images carry the tag `X.Y.Z` (no leading `v`). Deploy them as a
matched pair, so the schema version always matches the app version.

## Production upgrade (compose, pulling published images)

Production pulls images; it never builds them. The base
`compose/compose.yml` file has no build stanzas. It references the images
by `ENGRAM_VERSION`.

```bash
cd compose

# 1. Point at the new version.
${EDITOR} .env            # set ENGRAM_VERSION=X.Y.Z  (pin it; don't ride :latest)

# 2. Pull the new engram and engram-migrate images.
podman-compose -f compose.yml pull

# 3. Recreate the stack.
podman-compose -f compose.yml down
podman-compose -f compose.yml up -d
```

On `up`, the `migrate` service runs `liquibase update`. This step applies
any new changesets to your existing database; your data in the `pgdata`
volume stays intact. Then engram starts and verifies the schema.

### Why you must run `down` before `up`

When a container of the same name already exists, `podman-compose` 1.0.6
does not recreate it from the new image. Instead, it silently runs
`podman start` on the old container, so the upgrade appears to succeed
while the previous version keeps running. Always run `down` first (or run
`podman rm -f engram engram-migrate engram-db`), so `up` creates fresh
containers from the pulled images.

`down` removes containers but keeps the `pgdata` volume, so notes and
schema survive the upgrade.

### Verify the upgrade

```bash
podman inspect engram --format '{{.Image}}'      # should be the new image id
curl -s localhost:8088/api/health                # {"status":"ok"}
podman logs engram-migrate                        # Liquibase "Update successful"
```

### Change the embedding width

Set `ENGRAM_DIMS` to the new output width before you run `up`, and set
`ENGRAM_CONFIRM_DIMS_CHANGE=1` for the migration step when the database
already has vectors. The migration changes the `vector(N)` column and clears
the existing vectors. It keeps the notes and their metadata. Unset
`ENGRAM_CONFIRM_DIMS_CHANGE` after the migration. Set
`ENGRAM_EMBED_DIMENSIONS` to the same value when the provider supports the
`dimensions` request field.

Migration 004 also records embedding-model provenance. A same-width model
swap cannot be detected from the `vector(N)` type, so engram stores the model
name and a generation number. Existing vectors receive generation `0` and are
excluded from semantic search until re-embedded; new vectors use the current
generation. The first write or search under the configured model initializes
the generation automatically. A later model change advances it.

After the upgrade, run a full re-embed:

```bash
curl -X POST 'http://localhost:8088/api/reembed?full=1'
# Or: engram reembed -full
```

## Upgrading to revision history

Migration `005-revisions.yaml` adds `note_revisions` and
`note_tombstones`. It creates new tables and does not alter or backfill
existing note rows. Running the new engram image against a database that
has not applied the migration fails fast: the startup schema check
requires both tables.

Existing notes keep their current content. They do not acquire a
retroactive revision stream unless they are exported and re-imported as
history. Their next mutation starts the stream normally. Deletes after
the migration leave a tombstone and a final delete revision; deletes
before the migration have no history to recover.

Revision history is retained until an operator purges it. To delete old
revisions while preserving each note's newest revision and every
tombstone revision:

```bash
engram purge-history -before 2025-01-01T00:00:00Z
# Or: curl -X POST 'http://localhost:8088/api/revisions/purge' \
#      -H 'content-type: application/json' \
#      -d '{"before":"2025-01-01T00:00:00Z"}'
```

Purging is irreversible. History exports can contain deleted and
superseded content, so store them with the same controls as the database
backup.

Before the purge, you can count eligible revisions and confirm the
operation explicitly:

```bash
engram purge-history -dry-run -before 2025-01-01T00:00:00Z
engram purge-history -yes -before 2025-01-01T00:00:00Z
# REST dry run:
curl -X POST 'http://localhost:8088/api/revisions/purge' \
  -H 'content-type: application/json' \
  -d '{"before":"2025-01-01T00:00:00Z","dry_run":true}'
```

On a terminal, `purge-history` and `delete` ask for confirmation unless
`-yes` is supplied. Non-interactive invocations proceed without prompting.

## Development upgrade (build from source)

When you work on engram itself, use the dev overlay to build both images
locally instead of pulling them. Note the capital-C filename:
`Compose.dev.yml`.

The dev stack keeps its database in its own volume (`pgdata-dev`), separate
from your real notes. A draft migration that reaches a real database leaves a
checksum that the released migration does not match, and later upgrades then
fail. Do not run a locally built migration image against data you keep. The
dev database starts empty; to work with realistic data, restore a dump into it.

```bash
cd /path/to/engram

# Rebuild both images from source.
podman build -f Dockerfile    -t engram:local         .
podman build -f db/Dockerfile -t engram-migrate:local .

# Recreate the stack (run down first; the same podman-compose caveat applies).
podman-compose -f compose/compose.yml -f compose/Compose.dev.yml down
podman-compose -f compose/compose.yml -f compose/Compose.dev.yml up -d

# Return to the released stack and your real database.
podman-compose -f compose/compose.yml -f compose/Compose.dev.yml down
podman-compose -f compose/compose.yml up -d
```

If you changed baked-in assets, such as templates, static files, or the
changelog, add `--no-cache` to the relevant `podman build` command. This
flag prevents a cached layer from serving stale content.

`podman-compose` 1.0.6 has a build-context bug with per-service
`build: { context: .., dockerfile: X }` settings
(`Dockerfile not found in ..`). Build the images manually, as shown above,
then run `up` without the `--build` flag.

## Kubernetes upgrade

Bump the image tags in `kube/engram.yaml`, for both the engram container
and the `migrate` initContainer, to the new version. Then re-apply the
manifest:

```bash
kubectl apply -f kube/engram.yaml     # real cluster
# or: podman play kube kube/engram.yaml
```

The `migrate` initContainer runs `liquibase update` before engram starts
on every rollout, so schema changes apply automatically. Unlike
`podman-compose`, Kubernetes honors init-container ordering: engram does
not start until migrations succeed.

## Rolling back

- **App only:** point `ENGRAM_VERSION` back to the previous tag and repeat
  the compose upgrade steps. This rollback is safe as long as the older
  app works with the current schema.
- **Schema:** Liquibase changesets carry `rollback` blocks. To undo the
  last migration, run the migration image with `rollbackCount 1` (or
  `rollback <tag>`) instead of `update`. Roll the app back first, if the
  older app cannot work without the newer schema. Note that additive,
  nullable changes, such as the project column, generally do not need a
  schema rollback when you revert the app.

## Backups

The `pgdata` Postgres volume is the unit of backup. Before a significant
upgrade, run:

```bash
podman exec engram-db pg_dump -U engram -p 55432 engram > engram-backup.sql
```
