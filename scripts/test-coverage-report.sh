#!/usr/bin/env bash
# Fixture tests for the CI coverage Markdown report.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

cat >"$WORK/linecov.tsv" <<'EOF'
DIR	cmd/engram	395	437	90.4
DIR	internal/config	131	131	100.0
DIR	internal/core	417	443	94.1
DIR	internal/embed	105	110	95.5
DIR	internal/low	849	1000	84.9
TOTAL	2342	2563	91.38
EOF

cat >"$WORK/expected.md" <<'EOF'
| Scope | Covered lines | Line Coverage | Status |
|-------|--------------:|--------------:|--------|
| **Total** | 2342 / 2563 | **91.38%** | ⚠️ OK |
| cmd/engram | 395 / 437 | 90.4% | ⚠️ |
| internal/config | 131 / 131 | 100.0% | 🌟 |
| internal/core | 417 / 443 | 94.1% | ⚠️ |
| internal/embed | 105 / 110 | 95.5% | ✅ |
| internal/low | 849 / 1000 | 84.9% | ❌ |
EOF

awk -F'\t' -v mn=85 -v tg=95 -v total_tier='⚠️ OK' \
  -f "$ROOT/scripts/coverage-report.awk" "$WORK/linecov.tsv" >"$WORK/actual.md"

if ! diff -u "$WORK/expected.md" "$WORK/actual.md"; then
  echo "coverage report fixture failed" >&2
  exit 1
fi

# Every rendered row must have exactly four cells; a stray pipe in a package
# path would otherwise create a malformed GitHub table.
awk -F'|' 'NF != 6 { printf "malformed row: %s\n", $0 > "/dev/stderr"; exit 1 }' "$WORK/actual.md"

echo "coverage report fixture passed"
