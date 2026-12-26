#!/usr/bin/env bash
# render-release-assets.sh renders deploy artifacts for a release without
# dirtying the Git working tree. GoReleaser uploads the rendered files.
#
# Usage: scripts/render-release-assets.sh <version> [output-dir]
#   <version> is the image tag without a leading v, e.g. 2.1.0.
set -euo pipefail

version="${1:-}"
out="${2:-.release-assets}"
if [[ -z "$version" ]]; then
  echo "usage: $0 <version> [output-dir]" >&2
  exit 2
fi
if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.-]+)?$ ]]; then
  echo "not a semver release version: $version" >&2
  exit 2
fi

mkdir -p "$out"
sed -E \
  -e "s#ghcr.io/davasorus/engram-migrate:[A-Za-z0-9_.-]+#ghcr.io/davasorus/engram-migrate:${version}#g" \
  -e "s#ghcr.io/davasorus/engram:[A-Za-z0-9_.-]+#ghcr.io/davasorus/engram:${version}#g" \
  kube/engram.yaml >"$out/engram-kube.yaml"

if grep -Fq -- ':latest' "$out/engram-kube.yaml"; then
  echo "rendered manifest still contains :latest" >&2
  exit 1
fi
for image in engram engram-migrate; do
  if ! grep -Fq -- "ghcr.io/davasorus/${image}:${version}" "$out/engram-kube.yaml"; then
    echo "rendered manifest is missing ${image}:${version}" >&2
    exit 1
  fi
done

cp compose/compose.yml "$out/compose.yml"
cp compose/.env.example "$out/env.example"
cp kube/secret.example.yaml "$out/secret.example.yaml"