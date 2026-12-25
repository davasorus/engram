#!/usr/bin/env bash
# Smoke test against a RUNNING engram instance. Exercises the full loop:
# health -> write -> read -> semantic search -> keyword search -> backlinks
# -> reembed -> delete. Run after `podman-compose up` and before pointing
# the agent at it.
#
#   ENGRAM_URL=http://localhost:8088 ./scripts/smoke.sh
#   ENGRAM_AUTH_TOKEN=secret ENGRAM_URL=http://host:8088 ./scripts/smoke.sh
#
# Exit 0 = every step passed. Uses python3 for JSON parsing (no jq needed).
set -u
URL="${ENGRAM_URL:-http://localhost:8088}"
# Optional bearer token for servers that require one (health stays open).
CURL=(curl -sf)
if [ -n "${ENGRAM_AUTH_TOKEN:-}" ]; then
	CURL+=(-H "Authorization: Bearer $ENGRAM_AUTH_TOKEN")
fi
pass=0; fail=0

check() { # check <name> <expression result: 0/1>
	if [ "$2" -eq 0 ]; then echo "PASS  $1"; pass=$((pass+1)); else echo "FAIL  $1"; fail=$((fail+1)); fi
}

json() { python3 -c "import sys,json;d=json.load(sys.stdin);print(d$1)" 2>/dev/null; }

echo "== engram smoke @ $URL =="

# 1. Health + vector backlog
h=$("${CURL[@]}" "$URL/api/health")
check "health endpoint"        $?
echo "      $h"
st=$("${CURL[@]}" "$URL/api/stats")
check "stats endpoint"         $?
missing=$(echo "$st" | json "['notes_missing_vector']")
echo "      notes_missing_vector=$missing"

# 2. Write
w=$("${CURL[@]}" -X POST "$URL/api/notes" -H 'Content-Type: application/json' \
	-d '{"title":"Smoke Test Note","body":"engram smoke test: pg_dump WAL archiving [[Smoke Link Target]]","tags":["smoke","source:agent"]}')
check "write note" $?
id=$(echo "$w" | json "['id']")
if [ "$id" = "smoke-test-note" ]; then rc=0; else rc=1; fi
check "slug id ($id)" "$rc"

# 3. Read back
r=$("${CURL[@]}" "$URL/api/notes/$id")
check "read note" $?
title=$(echo "$r" | json "['title']")
if [ "$title" = "Smoke Test Note" ]; then rc=0; else rc=1; fi
check "roundtrip title" "$rc"

# 4. Semantic search (falls back to keyword if embedder is down)
s=$("${CURL[@]}" "$URL/api/search?q=postgres+backup+archiving&limit=3")
check "semantic search request" $?
kind=$(echo "$s" | json "[0]['kind']")
found=$(echo "$s" | python3 -c "import sys,json;hits=json.load(sys.stdin);print(0 if any(h['note']['id']=='smoke-test-note' for h in hits) else 1)" 2>/dev/null)
check "search finds the note (kind=$kind)" "${found:-1}"

# 5. Keyword search explicitly
k=$("${CURL[@]}" "$URL/api/search?q=pg_dump&kind=keyword")
found=$(echo "$k" | python3 -c "import sys,json;hits=json.load(sys.stdin);print(0 if any(h['note']['id']=='smoke-test-note' for h in hits) else 1)" 2>/dev/null)
check "keyword search" "${found:-1}"

# 6. Backlinks (wikilink parsed at write time)
"${CURL[@]}" -X POST "$URL/api/notes" -H 'Content-Type: application/json' \
	-d '{"title":"Smoke Link Target","body":"target of the smoke link"}' > /dev/null
b=$("${CURL[@]}" "$URL/api/notes/smoke-link-target/links")
found=$(echo "$b" | python3 -c "import sys,json;bl=json.load(sys.stdin);print(0 if any(x['id']=='smoke-test-note' for x in bl) else 1)" 2>/dev/null)
check "backlinks" "${found:-1}"

# 7. Reembed (missing-only backfill; 0 reembedded is fine when healthy)
re=$("${CURL[@]}" -X POST "$URL/api/reembed")
check "reembed endpoint" $?
echo "      $re"

# 8. Cleanup
"${CURL[@]}" -X DELETE "$URL/api/notes/$id" > /dev/null;               check "delete note" $?
"${CURL[@]}" -X DELETE "$URL/api/notes/smoke-link-target" > /dev/null; check "delete link target" $?

# 9. Final health
h=$("${CURL[@]}" "$URL/api/health")
check "final health" $?
echo "      $h"

echo "== $pass passed, $fail failed =="
[ "$fail" -eq 0 ]