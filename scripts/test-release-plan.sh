#!/usr/bin/env bash
# Fixture tests for release-plan.sh.
#
# Each scenario builds a throwaway git repo plus a fake `gh` executable that
# serves GitHub API responses, then asserts the analyzer's version, bump
# reason, and notes. No network access is needed.

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SCRIPT="$ROOT/scripts/release-plan.sh"
JQ_BIN="${JQ_BIN:-$(command -v jq || true)}"

if [[ ! -x "$SCRIPT" ]]; then
  echo "missing executable: $SCRIPT" >&2
  exit 1
fi
if [[ -z "$JQ_BIN" ]]; then
  echo "jq is required to run these tests" >&2
  exit 1
fi

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

pass=0
fail=0

new_repo() {
  local name="$1"
  local repo="$WORK/$name"
  mkdir -p "$repo"
  git -C "$repo" init -q -b live
  git -C "$repo" config user.name "Release Test"
  git -C "$repo" config user.email "release-test@example.invalid"
  git -C "$repo" config commit.gpgsign false
  printf 'base\n' >"$repo/file.txt"
  git -C "$repo" add file.txt
  git -C "$repo" commit -q -m "chore: initial"
  git -C "$repo" tag -a v1.0.0 -m "Release v1.0.0"
  echo "$repo"
}

commit_file() {
  local repo="$1" subject="$2" body="${3:-}" file="${4:-file.txt}"
  printf '%s\n' "$subject" >>"$repo/$file"
  git -C "$repo" add "$file"
  if [[ -n "$body" ]]; then
    git -C "$repo" commit -q -m "$subject" -m "$body"
  else
    git -C "$repo" commit -q -m "$subject"
  fi
}

# Fake gh: serves only the endpoints the analyzer calls. PR fixtures are
# plain JSON files under $GH_FIXTURE_DIR, and the script maps API paths to
# them instead of making network calls.
install_fake_gh() {
  mkdir -p "$WORK/bin"
  cat >"$WORK/bin/gh" <<'GH'
#!/usr/bin/env bash
set -euo pipefail
[[ "${1:-}" == "api" ]] || { echo "unexpected gh call: $*" >&2; exit 2; }
shift
endpoint=""
paginate=false
while (($#)); do
  case "$1" in
    --paginate) paginate=true; shift ;;
    -H|--header) shift 2 ;;
    --jq) shift 2 ;;
    repos/*) endpoint="$1"; shift ;;
    *) shift ;;
  esac
done
[[ -n "$endpoint" ]] || { echo "missing gh api endpoint" >&2; exit 2; }
dir="${GH_FIXTURE_DIR:?}"
case "$endpoint" in
  repos/*/pulls/*/commits*)
    n="${endpoint#repos/*/pulls/}"; n="${n%%/*}"
    cat "$dir/pr-$n-commits.json"
    ;;
  repos/*/pulls/*)
    n="${endpoint#repos/*/pulls/}"
    cat "$dir/pr-$n.json"
    ;;
  repos/*/commits/*/pulls*)
    sha="${endpoint#repos/*/commits/}"; sha="${sha%%/*}"
    if [[ -f "$dir/commit-$sha-pulls.json" ]]; then
      cat "$dir/commit-$sha-pulls.json"
    else
      echo '[]'
    fi
    ;;
  *) echo "unhandled gh endpoint: $endpoint" >&2; exit 2 ;;
esac
GH
  chmod +x "$WORK/bin/gh"
}

write_pr() {
  local dir="$1" number="$2" merge_sha="$3" title="$4"
  shift 4
  jq -n --argjson number "$number" --arg sha "$merge_sha" --arg title "$title" \
    '{number:$number, title:$title, merged_at:"2026-01-01T00:00:00Z", base:{ref:"live"}, merge_commit_sha:$sha}' \
    >"$dir/pr-$number.json"

  local commits="$dir/pr-$number-commits.json"
  : >"$commits.tmp"
  local spec original_sha original_subject original_body
  for spec in "$@"; do
    original_sha="${spec%%|*}"
    spec="${spec#*|}"
    original_subject="${spec%%|*}"
    original_body="${spec#*|}"
    [[ "$original_body" != "$original_subject" ]] || original_body=""
    jq -n --arg sha "$original_sha" --arg subject "$original_subject" \
      --arg body "$original_body" \
      '{sha:$sha, parents:[{sha:"p"}], commit:{message:($subject + (if $body == "" then "" else "\n\n" + $body end))}}' \
      >>"$commits.tmp"
  done
  jq -s '.' "$commits.tmp" >"$commits"
  rm -f "$commits.tmp"
}

run_plan() {
  local repo="$1" dir="$2"
  shift 2
  (
    cd "$repo"
    PATH="$WORK/bin:$PATH" GH_FIXTURE_DIR="$dir" GH_TOKEN=test \
      bash "$SCRIPT" analyze --repo acme/widgets --branch live "$@"
  )
}

run_notes() {
  local repo="$1"
  (
    cd "$repo"
    PATH="$WORK/bin:$PATH" bash "$SCRIPT" notes
  )
}

run_summary() {
  local repo="$1"
  (
    cd "$repo"
    PATH="$WORK/bin:$PATH" bash "$SCRIPT" summary
  )
}

assert_eq() {
  local name="$1" expected="$2" actual="$3"
  if [[ "$actual" != "$expected" ]]; then
    echo "FAIL $name: expected '$expected', got '$actual'" >&2
    fail=$((fail + 1))
  else
    pass=$((pass + 1))
  fi
}

assert_contains() {
  local name="$1" haystack="$2" needle="$3"
  if [[ "$haystack" != *"$needle"* ]]; then
    echo "FAIL $name: output does not contain '$needle'" >&2
    fail=$((fail + 1))
  else
    pass=$((pass + 1))
  fi
}

assert_not_contains() {
  local name="$1" haystack="$2" needle="$3"
  if [[ "$haystack" == *"$needle"* ]]; then
    echo "FAIL $name: output unexpectedly contains '$needle'" >&2
    fail=$((fail + 1))
  else
    pass=$((pass + 1))
  fi
}

install_fake_gh

# ---- Scenario: squash merge of multiple commits. ----
repo="$(new_repo squash)"
git -C "$repo" switch -q -c feature
commit_file "$repo" "fix(api): validate body"
commit_file "$repo" "feat(api): add widget"
commit_file "$repo" "docs: explain widget"
git -C "$repo" switch -q live
mkdir -p "$WORK/squash-fixtures"
squash_sha="$(git -C "$repo" commit-tree "$(git -C "$repo" rev-parse 'feature^{tree}')" \
  -p "$(git -C "$repo" rev-parse live)" \
  -m "feat(api): add widget endpoint (#7)" \
  -m "* fix(api): validate body

* feat(api): add widget

* docs: explain widget")"
git -C "$repo" reset -q --hard "$squash_sha"
write_pr "$WORK/squash-fixtures" 7 "$squash_sha" "feat(api): add widget endpoint (#7)" \
  "1111111111111111111111111111111111111111|fix(api): validate body|" \
  "2222222222222222222222222222222222222222|feat(api): add widget|" \
  "3333333333333333333333333333333333333333|docs: explain widget|"
plan="$(run_plan "$repo" "$WORK/squash-fixtures" --previous v1.0.0 --current HEAD)"
assert_eq "squash bump" "minor" "$(jq -r '.bump' <<<"$plan")"
assert_eq "squash next tag" "v1.1.0" "$(jq -r '.tag' <<<"$plan")"
assert_contains "squash reason names original feat" "$(jq -r '.reason' <<<"$plan")" "feat(api): add widget"
assert_contains "squash trigger PR" "$(jq -r '.reason' <<<"$plan")" "(PR #7)"
notes="$(run_notes "$repo" <<<"$plan")"
assert_contains "squash notes include original fix" "$notes" "fix(api): validate body"
assert_contains "squash notes include original feat" "$notes" "feat(api): add widget"
assert_not_contains "squash notes omit wrapper" "$notes" "add widget endpoint"

# ---- Scenario: normal merge. Original commits and merge commit are in the
# range. The PR must not be expanded or duplicated.
repo="$(new_repo normal-merge)"
git -C "$repo" switch -q -c feature
commit_file "$repo" "fix(ui): keep focus"
commit_file "$repo" "feat(ui): add panel"
git -C "$repo" switch -q live
git -C "$repo" merge -q --no-ff feature -m "Merge pull request #8 from acme/feature"
mkdir -p "$WORK/merge-fixtures"
write_pr "$WORK/merge-fixtures" 8 "$(git -C "$repo" rev-parse HEAD)" \
  "Merge pull request #8 from acme/feature" \
  "4444444444444444444444444444444444444444|fix(ui): keep focus|" \
  "5555555555555555555555555555555555555555|feat(ui): add panel|"
plan="$(run_plan "$repo" "$WORK/merge-fixtures" --previous v1.0.0 --current HEAD)"
assert_eq "merge bump" "minor" "$(jq -r '.bump' <<<"$plan")"
assert_eq "merge analysis count" "3" "$(jq -r '.analysis_count' <<<"$plan")"
notes="$(run_notes "$repo" <<<"$plan")"
assert_contains "merge notes include fix" "$notes" "fix(ui): keep focus"
assert_contains "merge notes include feat" "$notes" "feat(ui): add panel"
assert_eq "merge notes do not duplicate feat" "1" "$(grep -c 'feat(ui): add panel' <<<"$notes")"

# ---- Scenario: rebase-and-merge. SHAs change but subjects stay identical,
# so no PR expansion is needed.
repo="$(new_repo rebase-merge)"
git -C "$repo" switch -q -c feature
commit_file "$repo" "fix(store): preserve vectors"
commit_file "$repo" "feat(store): add batch upsert"
first_original="$(git -C "$repo" rev-parse HEAD~1)"
second_original="$(git -C "$repo" rev-parse HEAD)"
git -C "$repo" switch -q live
# Simulate GitHub's rebase merge: new SHAs, same messages.
git -C "$repo" cherry-pick "$first_original" "$second_original"
new_second="$(git -C "$repo" rev-parse HEAD)"
mkdir -p "$WORK/rebase-fixtures"
# GitHub reports the last rebased commit as the PR merge commit. Make the
# fake PR fixtures point at it, and expose it via the commit->pulls endpoint
# to exercise the no-suffix lookup path too.
write_pr "$WORK/rebase-fixtures" 9 "$new_second" "feat(store): add batch upsert" \
  "$first_original|fix(store): preserve vectors|" \
  "$second_original|feat(store): add batch upsert|"
jq -n --arg sha "$new_second" --argjson number 9 \
  '[{number:$number, title:"feat(store): add batch upsert", merged_at:"2026-01-01T00:00:00Z", base:{ref:"live"}, merge_commit_sha:$sha}]' \
  >"$WORK/rebase-fixtures/commit-$new_second-pulls.json"
plan="$(run_plan "$repo" "$WORK/rebase-fixtures" --previous v1.0.0 --current HEAD)"
assert_eq "rebase bump" "minor" "$(jq -r '.bump' <<<"$plan")"
assert_eq "rebase analysis count" "2" "$(jq -r '.analysis_count' <<<"$plan")"
assert_eq "rebase notes count" "2" "$(jq -r '.commit_count' <<<"$plan")"
notes="$(run_notes "$repo" <<<"$plan")"
assert_contains "rebase notes include fix" "$notes" "fix(store): preserve vectors"
assert_eq "rebase notes do not duplicate feat" "1" "$(grep -c 'feat(store): add batch upsert' <<<"$notes")"

# ---- Scenario: direct commits, no GitHub PR. ----
repo="$(new_repo direct)"
commit_file "$repo" "fix(cli): handle empty config" ""
plan="$(run_plan "$repo" "$WORK/squash-fixtures" --previous v1.0.0 --current HEAD)"
assert_eq "direct bump" "patch" "$(jq -r '.bump' <<<"$plan")"
assert_eq "direct tag" "v1.0.1" "$(jq -r '.tag' <<<"$plan")"

# ---- Scenario: only non-release commits -> no release. ----
repo="$(new_repo no-release)"
commit_file "$repo" "docs: clarify usage"
commit_file "$repo" "chore(deps): bump something"
plan="$(run_plan "$repo" "$WORK/squash-fixtures" --previous v1.0.0 --current HEAD)"
assert_eq "no-release bump" "none" "$(jq -r '.bump' <<<"$plan")"
assert_eq "no-release tag empty" "" "$(jq -r '.tag' <<<"$plan")"
assert_contains "no-release reason" "$(jq -r '.reason' <<<"$plan")" "no feat, fix, or breaking changes"
summary="$(run_summary "$repo" <<<"$plan")"
assert_contains "no-release summary" "$summary" "No release proposed"

# ---- Scenario: breaking change in an original commit of a squash. ----
repo="$(new_repo squash-breaking)"
git -C "$repo" switch -q -c feature
commit_file "$repo" "feat(api)!: rename endpoint"
commit_file "$repo" "fix(api): trim trailing slash"
git -C "$repo" switch -q live
mkdir -p "$WORK/breaking-fixtures"
squash_sha="$(git -C "$repo" commit-tree "$(git -C "$repo" rev-parse 'feature^{tree}')" \
  -p "$(git -C "$repo" rev-parse live)" -m "feat(api): add v2 endpoint (#10)")"
git -C "$repo" reset -q --hard "$squash_sha"
write_pr "$WORK/breaking-fixtures" 10 "$squash_sha" "feat(api): add v2 endpoint (#10)" \
  "6666666666666666666666666666666666666666|feat(api)!: rename endpoint|" \
  "7777777777777777777777777777777777777777|fix(api): trim trailing slash|"
plan="$(run_plan "$repo" "$WORK/breaking-fixtures" --previous v1.0.0 --current HEAD)"
assert_eq "breaking squash bump" "major" "$(jq -r '.bump' <<<"$plan")"
assert_eq "breaking squash tag" "v2.0.0" "$(jq -r '.tag' <<<"$plan")"
assert_contains "breaking reason" "$(jq -r '.reason' <<<"$plan")" "feat(api)!: rename endpoint"

# ---- Scenario: a PR that contains an internal merge commit. The squash
# wrapper is still expanded, but the PR-internal merge must not contribute a
# bump or a changelog entry.
repo="$(new_repo internal-merge)"
git -C "$repo" switch -q -c feature
commit_file "$repo" "feat(api): internal merged feature"
git -C "$repo" switch -q live
mkdir -p "$WORK/internal-merge-fixtures"
squash_sha="$(git -C "$repo" commit-tree "$(git -C "$repo" rev-parse 'feature^{tree}')" \
  -p "$(git -C "$repo" rev-parse live)" -m "feat(api): add widget (#12)")"
git -C "$repo" reset -q --hard "$squash_sha"
write_pr "$WORK/internal-merge-fixtures" 12 "$squash_sha" "feat(api): add widget (#12)" \
  "9999999999999999999999999999999999999999|feat(api): internal merged feature|"
# Add a merge commit to the PR fixture. Its body contains a BREAKING CHANGE
# marker, but it is PR-internal mechanics and must not trigger a major bump.
jq '. + [{
  sha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  parents: [{sha:"9999999999999999999999999999999999999999"}, {sha:"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}],
  commit: {message: "Merge branch '\''feature'\'' into topic\n\nBREAKING CHANGE: not a release change"}
}]' "$WORK/internal-merge-fixtures/pr-12-commits.json" \
  >"$WORK/internal-merge-fixtures/pr-12-commits.json.tmp"
mv "$WORK/internal-merge-fixtures/pr-12-commits.json.tmp" \
  "$WORK/internal-merge-fixtures/pr-12-commits.json"
plan="$(run_plan "$repo" "$WORK/internal-merge-fixtures" --previous v1.0.0 --current HEAD)"
assert_eq "internal merge bump" "minor" "$(jq -r '.bump' <<<"$plan")"
assert_eq "internal merge analysis count" "1" "$(jq -r '.analysis_count' <<<"$plan")"
notes="$(run_notes "$repo" <<<"$plan")"
assert_not_contains "internal merge omitted from notes" "$notes" "Merge branch"
assert_not_contains "internal merge breaking footer ignored" "$notes" "BREAKING CHANGE"

# ---- Scenario: explicit previous tag that does not exist must fail rather
# than silently producing a no-release plan.
repo="$(new_repo bad-range)"
commit_file "$repo" "feat(api): something"
if run_plan "$repo" "$WORK/squash-fixtures" --previous v9.9.9 --current HEAD >/dev/null 2>&1; then
  echo "FAIL bad previous tag should fail" >&2
  fail=$((fail + 1))
else
  pass=$((pass + 1))
fi

# ---- Scenario: a non-conventional direct commit on live must not force a
# spurious patch release.
repo="$(new_repo direct-no-release)"
commit_file "$repo" "Refactor release documentation"
plan="$(run_plan "$repo" "$WORK/squash-fixtures" --previous v1.0.0 --current HEAD)"
assert_eq "direct non-conventional bump" "none" "$(jq -r '.bump' <<<"$plan")"

# ---- Scenario: a custom squash title has no (#N) suffix. The analyzer finds
# the PR through the commit->pulls endpoint.
repo="$(new_repo custom-squash-title)"
git -C "$repo" switch -q -c feature
commit_file "$repo" "feat(core): custom title feature"
git -C "$repo" switch -q live
mkdir -p "$WORK/custom-title-fixtures"
squash_sha="$(git -C "$repo" commit-tree "$(git -C "$repo" rev-parse 'feature^{tree}')" \
  -p "$(git -C "$repo" rev-parse live)" -m "feat(core): custom title feature")"
git -C "$repo" reset -q --hard "$squash_sha"
write_pr "$WORK/custom-title-fixtures" 13 "$squash_sha" "Custom squash title" \
  "cccccccccccccccccccccccccccccccccccccccc|feat(core): custom title feature|"
jq -n --arg sha "$squash_sha" --argjson number 13 \
  '[{number:$number, title:"Custom squash title", merged_at:"2026-01-01T00:00:00Z", base:{ref:"live"}, merge_commit_sha:$sha}]' \
  >"$WORK/custom-title-fixtures/commit-$squash_sha-pulls.json"
plan="$(run_plan "$repo" "$WORK/custom-title-fixtures" --previous v1.0.0 --current HEAD)"
assert_eq "custom title bump" "minor" "$(jq -r '.bump' <<<"$plan")"
assert_contains "custom title reason" "$(jq -r '.reason' <<<"$plan")" "PR #13"
notes="$(run_notes "$repo" <<<"$plan")"
assert_contains "custom title notes" "$notes" "feat(core): custom title feature"

# ---- Scenario: one-commit squash whose wrapper has the same subject as the
# original. It must be analyzed and listed only once.
repo="$(new_repo one-commit-squash)"
git -C "$repo" switch -q -c feature
commit_file "$repo" "feat(core): single commit"
git -C "$repo" switch -q live
mkdir -p "$WORK/one-commit-fixtures"
squash_sha="$(git -C "$repo" commit-tree "$(git -C "$repo" rev-parse 'feature^{tree}')" \
  -p "$(git -C "$repo" rev-parse live)" -m "feat(core): single commit (#14)")"
git -C "$repo" reset -q --hard "$squash_sha"
write_pr "$WORK/one-commit-fixtures" 14 "$squash_sha" "feat(core): single commit (#14)" \
  "dddddddddddddddddddddddddddddddddddddddd|feat(core): single commit|"
plan="$(run_plan "$repo" "$WORK/one-commit-fixtures" --previous v1.0.0 --current HEAD)"
assert_eq "one-commit bump" "minor" "$(jq -r '.bump' <<<"$plan")"
assert_eq "one-commit analysis count" "1" "$(jq -r '.analysis_count' <<<"$plan")"
assert_eq "one-commit notes count" "1" "$(jq -r '.commit_count' <<<"$plan")"

# ---- Scenario: a non-conventional wrapper over a conventional original
# commit. The original supplies both bump and notes.
repo="$(new_repo weak-wrapper)"
git -C "$repo" switch -q -c feature
commit_file "$repo" "feat(api): actual feature"
git -C "$repo" switch -q live
mkdir -p "$WORK/weak-wrapper-fixtures"
squash_sha="$(git -C "$repo" commit-tree "$(git -C "$repo" rev-parse 'feature^{tree}')" \
  -p "$(git -C "$repo" rev-parse live)" -m "Update API (#15)")"
git -C "$repo" reset -q --hard "$squash_sha"
write_pr "$WORK/weak-wrapper-fixtures" 15 "$squash_sha" "Update API (#15)" \
  "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee|feat(api): actual feature|"
plan="$(run_plan "$repo" "$WORK/weak-wrapper-fixtures" --previous v1.0.0 --current HEAD)"
assert_eq "weak wrapper bump" "minor" "$(jq -r '.bump' <<<"$plan")"
assert_contains "weak wrapper original reason" "$(jq -r '.reason' <<<"$plan")" "feat(api): actual feature"
notes="$(run_notes "$repo" <<<"$plan")"
assert_contains "weak wrapper uses original notes" "$notes" "feat(api): actual feature"
assert_not_contains "weak wrapper omits wrapper notes" "$notes" "Update API"

# ---- Scenario: a conventional wrapper is stronger than the non-conventional
# branch commits. Keep the wrapper as the changelog entry.
repo="$(new_repo strong-wrapper)"
git -C "$repo" switch -q -c feature
commit_file "$repo" "wip"
git -C "$repo" switch -q live
mkdir -p "$WORK/strong-wrapper-fixtures"
squash_sha="$(git -C "$repo" commit-tree "$(git -C "$repo" rev-parse 'feature^{tree}')" \
  -p "$(git -C "$repo" rev-parse live)" -m "fix(api): handle empty widget (#16)")"
git -C "$repo" reset -q --hard "$squash_sha"
write_pr "$WORK/strong-wrapper-fixtures" 16 "$squash_sha" "fix(api): handle empty widget (#16)" \
  "ffffffffffffffffffffffffffffffffffffffff|wip|"
plan="$(run_plan "$repo" "$WORK/strong-wrapper-fixtures" --previous v1.0.0 --current HEAD)"
assert_eq "strong wrapper bump" "patch" "$(jq -r '.bump' <<<"$plan")"
assert_eq "strong wrapper notes count" "1" "$(jq -r '.commit_count' <<<"$plan")"
notes="$(run_notes "$repo" <<<"$plan")"
assert_contains "strong wrapper kept in notes" "$notes" "fix(api): handle empty widget"
assert_not_contains "strong wrapper omits original wip" "$notes" "wip"

# ---- Scenario: release commits are ignored by both analysis and notes.
repo="$(new_repo release-commit)"
commit_file "$repo" "chore(release): v1.0.1"
commit_file "$repo" "feat(cli): new command"
plan="$(run_plan "$repo" "$WORK/squash-fixtures" --previous v1.0.0 --current HEAD)"
assert_eq "release commit bump" "minor" "$(jq -r '.bump' <<<"$plan")"
assert_eq "release commit analysis count" "1" "$(jq -r '.analysis_count' <<<"$plan")"
notes="$(run_notes "$repo" <<<"$plan")"
assert_not_contains "release commit omitted" "$notes" "chore(release)"

printf '\n%d passed, %d failed\n' "$pass" "$fail"
[[ "$fail" -eq 0 ]]