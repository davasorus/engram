#!/usr/bin/env bash
# Fixture tests for scripts/check-coverage.sh.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

cat >"$WORK/pass.tsv" <<'EOF'
TOTAL	100	110	90.91
DIR	cmd/engram	90	100	90.0
DIR	internal/core	10	10	100.0
EOF

cat >"$WORK/package-fail.tsv" <<'EOF'
TOTAL	100	110	90.91
DIR	cmd/engram	84	100	84.0
DIR	internal/core	16	16	100.0
EOF

cat >"$WORK/total-fail.tsv" <<'EOF'
TOTAL	80	100	80.0
DIR	cmd/engram	80	100	80.0
EOF

bash "$ROOT/scripts/check-coverage.sh" "$WORK/pass.tsv" 85 90.91
if bash "$ROOT/scripts/check-coverage.sh" "$WORK/package-fail.tsv" 85 90.91; then
  echo "package below minimum unexpectedly passed" >&2
  exit 1
fi
if bash "$ROOT/scripts/check-coverage.sh" "$WORK/total-fail.tsv" 85 80.0; then
  echo "total below minimum unexpectedly passed" >&2
  exit 1
fi

echo "coverage gate fixture passed"