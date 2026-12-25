#!/usr/bin/env bash
# Fail when any package's line coverage is below the hard minimum.
#
# Usage: check-coverage.sh <linecov.tsv> <min-percent> <total-percent>
#
# linecov.tsv is the output of scripts/linecov.awk. Both the total and every
# package must meet the minimum. Keeping this check in a fixture-tested script
# prevents the CI gate from drifting back to total-only coverage.
set -euo pipefail

if [ "$#" -ne 3 ]; then
  echo "usage: $0 <linecov.tsv> <min-percent> <total-percent>" >&2
  exit 2
fi

file=$1
min=$2
total=$3

if awk -v c="$total" -v mn="$min" 'BEGIN { exit !(c + 0 >= mn + 0) }'; then
  :
else
  echo "total coverage ${total}% is below minimum ${min}%" >&2
  exit 1
fi

failed=0
while IFS=$'\t' read -r kind pkg covered lines pct; do
  [ "$kind" = "DIR" ] || continue
  if ! awk -v c="$pct" -v mn="$min" 'BEGIN { exit !(c + 0 >= mn + 0) }'; then
    printf 'package %s coverage %s%% is below minimum %s%% (%s/%s lines)\n' \
      "$pkg" "$pct" "$min" "$covered" "$lines" >&2
    failed=1
  fi
done <"$file"

exit "$failed"