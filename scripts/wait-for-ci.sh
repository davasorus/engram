#!/usr/bin/env bash
# wait-for-ci.sh waits for a successful run of ci.yml for one exact commit.
#
# Usage: scripts/wait-for-ci.sh <full-commit-sha> [timeout-seconds]
# Requires: gh, jq, GH_TOKEN or an existing gh auth session.
set -euo pipefail

sha="${1:-}"
timeout="${2:-900}"
if [[ -z "$sha" ]]; then
  echo "usage: $0 <full-commit-sha> [timeout-seconds]" >&2
  exit 2
fi
if [[ ! "$sha" =~ ^[0-9a-f]{40}$ ]]; then
  echo "expected a full 40-character commit SHA, got: $sha" >&2
  exit 2
fi
repo="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
interval="${CI_WAIT_INTERVAL:-20}"
deadline=$((SECONDS + timeout))
last_status=""

while (( SECONDS < deadline )); do
  # Do not restrict to status=completed: a queued/in-progress run must keep us
  # waiting even when an earlier attempt for the same SHA failed.
  runs="$(gh api --method GET "repos/${repo}/actions/workflows/ci.yml/runs" \
    -f head_sha="$sha" -f per_page=100)"

  if jq -e '[.workflow_runs[] | select(.status == "completed" and .conclusion == "success")] | length > 0' \
    <<<"$runs" >/dev/null; then
    echo "CI passed for ${sha}"
    exit 0
  fi

  active="$(jq '[.workflow_runs[] | select(.status != "completed")] | length' <<<"$runs")"
  if (( active > 0 )); then
    status="$(jq -r '[.workflow_runs[] | .status] | unique | join(",")' <<<"$runs")"
    if [[ "$status" != "$last_status" ]]; then
      echo "waiting for CI on ${sha} (runs: ${status:-none})"
      last_status="$status"
    fi
    sleep "$interval"
    continue
  fi

  # No successful run and nothing active: if anything ran, it finished
  # unsuccessfully. Otherwise keep waiting for the push/PR run to appear.
  count="$(jq '.workflow_runs | length' <<<"$runs")"
  if (( count > 0 )); then
    conclusions="$(jq -r '[.workflow_runs[].conclusion] | unique | join(",")' <<<"$runs")"
    echo "CI finished unsuccessfully for ${sha}: ${conclusions}" >&2
    exit 1
  fi
  if [[ "$last_status" != "none" ]]; then
    echo "waiting for a CI run for ${sha}"
    last_status="none"
  fi
  sleep "$interval"
done

echo "timed out after ${timeout}s waiting for CI on ${sha}" >&2
exit 1