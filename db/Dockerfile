# engram database migrations — Liquibase + the changelog, baked into one image.
#
# This is the SINGLE SOURCE OF TRUTH for the schema at deploy time: both
# compose (the `migrate` service) and kube (the `migrate` initContainer)
# reference this image, so the changelog is never duplicated or hand-copied
# into a ConfigMap. Built and published alongside the engram image.
#
#   Build:  podman build -f db/Dockerfile -t ghcr.io/davasorus/engram-migrate:dev .
#   Run:    podman run --rm --network host ghcr.io/davasorus/engram-migrate:dev \
#             --url=jdbc:postgresql://localhost:5432/engram \
#             --username=engram --password=... \
#             update -Ddims=768
FROM docker.io/liquibase/liquibase:4.29@sha256:b940077d0581d7d425e1eb27a5a0c8b1e92398bc592868539db1c8e30ce9c75b

# The changelog lives at the Liquibase default search path (/liquibase/changelog).
# Callers pass --changelog-file=changelog/changelog-master.yaml along with the
# connection flags (see compose/compose.yml and kube/engram.yaml).
COPY db/changelog/ /liquibase/changelog/
