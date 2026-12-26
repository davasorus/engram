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
FROM docker.io/liquibase/liquibase:5.0@sha256:215960c6d9530618ebd13d89fdd350df624b99c6f553d91a8ca4656baea2df1f

# Liquibase 5.0's entrypoint changes into /liquibase/changelog and injects
# --search-path=/liquibase/changelog for relative changelog paths. Pin the
# search path and working directory so the existing
# changelog/changelog-master.yaml path used by compose, kube, and CI resolves
# exactly as it did with Liquibase 4.x.
ENV SHOULD_CHANGE_DIR=false \
    LIQUIBASE_SEARCH_PATH=/liquibase

# Liquibase 5.0 no longer bundles database drivers. Install the PostgreSQL
# JDBC driver explicitly and verify it against a pinned digest.
ARG POSTGRES_JDBC_VERSION=42.7.14
ARG POSTGRES_JDBC_SHA256=73914527305a40cce504b0d3d90b23caf565136912d607ae8ae7c5895512332c
RUN set -eu; \
    curl -fsSL -o /liquibase/lib/postgresql.jar \
      "https://repo1.maven.org/maven2/org/postgresql/postgresql/${POSTGRES_JDBC_VERSION}/postgresql-${POSTGRES_JDBC_VERSION}.jar"; \
    echo "${POSTGRES_JDBC_SHA256}  /liquibase/lib/postgresql.jar" | sha256sum -c -

# Changelog files live under /liquibase/changelog. The search path and working
# directory are pinned above so callers can keep passing
# --changelog-file=changelog/changelog-master.yaml (see compose/compose.yml and
# kube/engram.yaml).
COPY db/changelog/ /liquibase/changelog/
