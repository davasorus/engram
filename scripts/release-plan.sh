#!/usr/bin/env bash
# Build one release plan and use it for both version selection and notes.
#
# Git history alone cannot see the original commits of a squash-merged PR:
# only the squash wrapper is reachable from the target branch. This script
# recovers those commits through the GitHub API. Normal merges, rebases, and
# direct pushes are read from git history. The same analyzer feeds
# prepare-release and the GoReleaser notes, so the bump reason and the
# changelog cannot disagree.
#
# Subcommands:
#   analyze  Emit a JSON release plan on stdout.
#   notes    Read a plan on stdin and render the release changelog.
#   summary  Read a plan on stdin and render an Actions job summary.
#
# analyze flags:
#   --previous TAG     Previous release tag (default: highest semver tag
#                      reachable from --current, excluding --current itself)
#   --current REV      Release revision or tag (default: HEAD)
#   --repo OWNER/REPO  GitHub repository (default: GITHUB_REPOSITORY)
#   --branch NAME      Target branch for merged PRs (default: live)
#   --offline          Use git history only; never call the GitHub API
#   --require-api      Fail instead of falling back to git-only analysis
#   --no-api           Alias for --offline

set -euo pipefail

usage() {
  sed -n '2,24p' "$0"
}

die() {
  echo "release-plan: $*" >&2
  exit 1
}

have() {
  command -v "$1" >/dev/null 2>&1
}

normalize_subject() {
  sed -E 's/[[:space:]]+\(#[0-9]+\)$//' <<<"$1"
}

is_release_subject() {
  [[ "$1" =~ ^chore\(release\): ]]
}

next_version() {
  local previous="$1" bump="$2"
  local major=0 minor=0 patch=0

  if [[ "$previous" =~ ^v([0-9]+)\.([0-9]+)\.([0-9]+)$ ]]; then
    major=$((10#${BASH_REMATCH[1]}))
    minor=$((10#${BASH_REMATCH[2]}))
    patch=$((10#${BASH_REMATCH[3]}))
  elif [[ -n "$previous" ]]; then
    die "unsupported previous release tag: $previous"
  fi

  case "$bump" in
    major) major=$((major + 1)); minor=0; patch=0 ;;
    minor) minor=$((minor + 1)); patch=0 ;;
    patch) patch=$((patch + 1)) ;;
    none) printf ''; return 0 ;;
    *) die "unknown bump: $bump" ;;
  esac

  printf 'v%d.%d.%d' "$major" "$minor" "$patch"
}

# These predicates mirror svu's Conventional Commit matching rules so the
# analyzer's bump agrees with the behavior this workflow used previously.
readonly SVU_PREDICATES='''
def is_breaking:
  (((.body // "") | test("BREAKING[ -]CHANGE:")) or
   ((.subject // "") | test(".*[a-z0-9_]+([(].*[)])?!:.*"; "i")));
def is_feature: ((.subject // "") | test(".*feat([(].*[)])?:.*"; "i"));
def is_fix: ((.subject // "") | test(".*fix([(].*[)])?:.*"; "i"));
def bump_rank:
  if is_breaking then 3
  elif is_feature then 2
  elif is_fix then 1
  else 0 end;
'''

analyze() {
  local previous="" current="HEAD" repo="${GITHUB_REPOSITORY:-}" branch="live"
  local offline=false require_api=false

  while (($#)); do
    case "$1" in
      --previous) previous="${2:-}"; shift 2 ;;
      --current) current="${2:-}"; shift 2 ;;
      --repo) repo="${2:-}"; shift 2 ;;
      --branch) branch="${2:-}"; shift 2 ;;
      --offline|--no-api) offline=true; shift ;;
      --require-api) require_api=true; shift ;;
      -h|--help) usage; exit 0 ;;
      *) die "unknown analyze argument: $1" ;;
    esac
  done

  have git || die "git is required"
  have jq || die "jq is required"
  git rev-parse --verify "${current}^{commit}" >/dev/null 2>&1 ||
    die "unknown revision: $current"

  if [[ "$offline" == true && "$require_api" == true ]]; then
    die "--offline and --require-api cannot be used together"
  fi

  local use_api=false
  if [[ "$offline" == false ]]; then
    if have gh; then
      if [[ -n "${GH_TOKEN:-}${GITHUB_TOKEN:-}" ]] || gh auth status >/dev/null 2>&1; then
        use_api=true
      else
        echo "release-plan: gh is not authenticated; using git history only" >&2
      fi
    else
      echo "release-plan: gh is not installed; using git history only" >&2
    fi
  fi
  if [[ "$require_api" == true && "$use_api" == false ]]; then
    die "GitHub API access is required for this release analysis"
  fi

  if [[ "$use_api" == true && -z "$repo" ]]; then
    repo="$(gh repo view --json nameWithOwner --jq '.nameWithOwner' 2>/dev/null || true)"
  fi
  if [[ "$use_api" == true && -z "$repo" ]]; then
    local remote
    remote="$(git remote get-url origin 2>/dev/null || true)"
    repo="$(sed -E 's#^git@github.com:##; s#^https://github.com/##; s#\.git$##' <<<"$remote")"
  fi
  if [[ "$use_api" == true && -z "$repo" ]]; then
    die "could not determine GitHub repository; pass --repo"
  fi

  # When --current is a tag (the release workflow), do not select that same
  # tag as the previous release. At a plain HEAD (prepare-release), a tag that
  # happens to point at HEAD remains a valid baseline for an empty range.
  local current_tag=""
  if git rev-parse -q --verify "refs/tags/${current}" >/dev/null 2>&1; then
    current_tag="$current"
  fi

  if [[ -z "$previous" ]]; then
    local candidate
    while IFS= read -r candidate; do
      [[ -n "$candidate" ]] || continue
      [[ "$candidate" == "$current_tag" ]] && continue
      [[ "$candidate" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || continue
      previous="$candidate"
      break
    done < <(git tag --merged "$current" --list 'v[0-9]*' --sort=-v:refname)
  fi
  if [[ -n "$previous" ]]; then
    git rev-parse --verify "${previous}^{commit}" >/dev/null 2>&1 ||
      die "unknown previous revision: $previous"
  fi

  local -a rev_range
  if [[ -n "$previous" ]]; then
    rev_range=("${previous}..${current}")
  else
    rev_range=("$current")
  fi

  local tmp
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' RETURN

  : >"$tmp/analysis.jsonl"
  : >"$tmp/notes.jsonl"
  : >"$tmp/excluded-shas"
  : >"$tmp/range-shas"
  : >"$tmp/range-subjects.jsonl"

  add_entry() {
    local file="$1" sha="$2" subject="$3" body="$4" source="$5" pr="$6"
    jq -cn \
      --arg sha "$sha" \
      --arg subject "$subject" \
      --arg body "$body" \
      --arg source "$source" \
      --argjson pr "${pr:-null}" \
      '{sha:$sha, subject:$subject, body:$body, source:$source, pr:$pr}' \
      >>"$file"
  }

  # Read all ordinary commits in the range. For a normal merge this already
  # includes the PR's original commits; for a squash it contains only the
  # wrapper. Merge commit bodies are kept for analysis only, matching svu's
  # historical handling of BREAKING CHANGE footers.
  local -a range_commits=()
  mapfile -t range_commits < <(git rev-list --no-merges --reverse "${rev_range[@]}")

  local sha subject body
  for sha in "${range_commits[@]}"; do
    printf '%s\n' "$sha" >>"$tmp/range-shas"
    subject="$(git show -s --format=%s "$sha")"
    is_release_subject "$subject" && continue
    body="$(git show -s --format=%b "$sha")"
    add_entry "$tmp/analysis.jsonl" "$sha" "$subject" "$body" commit null
    add_entry "$tmp/notes.jsonl" "$sha" "$subject" "$body" commit null
    jq -cn --arg sha "$sha" --arg norm "$(normalize_subject "$subject")" \
      '{sha:$sha, norm:$norm}' >>"$tmp/range-subjects.jsonl"
  done

  local -a merge_commits=()
  mapfile -t merge_commits < <(git rev-list --merges --reverse "${rev_range[@]}")
  for sha in "${merge_commits[@]}"; do
    subject="$(git show -s --format=%s "$sha")"
    is_release_subject "$subject" && continue
    body="$(git show -s --format=%b "$sha")"
    add_entry "$tmp/analysis.jsonl" "$sha" "$subject" "$body" merge null
  done

  # First-parent, non-merge commits are the possible squash wrappers. A
  # normal merge is represented by its merge commit and its branch commits
  # are already in the range, so it needs no expansion.
  local -a first_parents=()
  mapfile -t first_parents < <(
    git rev-list --first-parent --no-merges --reverse "${rev_range[@]}"
  )

  declare -A pr_for_wrapper=()
  declare -A pr_file_for_number=()
  declare -A pr_for_sha=()

  fetch_pr() {
    local number="$1" file="$2" err="${2}.err"
    [[ -f "$file" ]] && return 0
    if gh api "repos/${repo}/pulls/${number}" >"$file" 2>"$err"; then
      return 0
    fi
    if grep -Fq -- 'HTTP 404' "$err"; then
      return 1
    fi
    if [[ "$require_api" == true ]]; then
      cat "$err" >&2
      die "failed to read PR #${number}"
    fi
    echo "release-plan: warning: failed to read PR #${number}; treating commit as direct" >&2
    return 1
  }

  fetch_pr_commits() {
    local number="$1" file="$2" err="${2}.err" raw="${2}.raw"
    [[ -f "$file" ]] && return 0
    if gh api --paginate "repos/${repo}/pulls/${number}/commits?per_page=100" \
      >"$raw" 2>"$err" && jq -s 'add // []' "$raw" >"$file"; then
      return 0
    fi
    if [[ "$require_api" == true ]]; then
      cat "$err" >&2
      die "failed to list commits for PR #${number}"
    fi
    echo "release-plan: warning: failed to list commits for PR #${number}; using git history only" >&2
    return 1
  }

  local number candidate pr_file pulls_json
  for sha in "${first_parents[@]}"; do
    subject="$(git show -s --format=%s "$sha")"
    is_release_subject "$subject" && continue
    number=""
    pr_file=""

    if [[ "$use_api" == true && "$subject" =~ \(#([0-9]+)\)$ ]]; then
      candidate="${BASH_REMATCH[1]}"
      pr_file="$tmp/pr-${candidate}.json"
      if fetch_pr "$candidate" "$pr_file" && jq -e \
        --arg sha "$sha" --arg branch "$branch" \
        '.merged_at != null and .base.ref == $branch and .merge_commit_sha == $sha' \
        "$pr_file" >/dev/null; then
        number="$candidate"
      else
        pr_file=""
      fi
    fi

    # Custom squash-merge titles have no (#123) suffix. Ask GitHub whether
    # this commit is the merge/squash commit for a PR merged into the target
    # branch. Requiring merge_commit_sha == sha avoids treating every branch
    # commit as a separate squash wrapper.
    if [[ -z "$number" && "$use_api" == true ]]; then
      if pulls_json="$(gh api "repos/${repo}/commits/${sha}/pulls?per_page=100" \
        2>"$tmp/pulls.err")"; then
        number="$(jq -r --arg sha "$sha" --arg branch "$branch" '
          [.[] | select(
            .merged_at != null and
            .base.ref == $branch and
            .merge_commit_sha == $sha
          )] | .[0].number // empty
        ' <<<"$pulls_json")"
      else
        if [[ "$require_api" == true ]]; then
          cat "$tmp/pulls.err" >&2
          die "failed to look up pull requests for ${sha}"
        fi
        echo "release-plan: warning: failed to look up pull requests for ${sha}" >&2
      fi
      if [[ -n "$number" ]]; then
        pr_file="$tmp/pr-${number}.json"
        fetch_pr "$number" "$pr_file" || { number=""; pr_file=""; }
      fi
    fi

    if [[ -n "$number" ]]; then
      pr_for_wrapper["$sha"]="$number"
      pr_file_for_number["$number"]="$pr_file"
      pr_for_sha["$sha"]="$number"
    fi
  done

  if [[ "$use_api" == true ]]; then
    local -a pr_numbers=()
    if ((${#pr_for_wrapper[@]})); then
      mapfile -t pr_numbers < <(
        printf '%s\n' "${pr_for_wrapper[@]}" | sort -n -u
      )
    fi

    local pr_commits originals original_count
    local wrapper_rank max_pr_rank
    local -a range_norms=() original_norms=()
    local norm represented all_subjects_present original_subject original_sha

    for number in "${pr_numbers[@]}"; do
      # Locate the first-parent wrapper for this PR.
      sha=""
      for candidate in "${first_parents[@]}"; do
        if [[ "${pr_for_wrapper[$candidate]:-}" == "$number" ]]; then
          sha="$candidate"
          break
        fi
      done
      [[ -n "$sha" ]] || continue
      [[ "$(git show -s --format=%P "$sha" | wc -w)" -eq 1 ]] || continue
      pr_file="${pr_file_for_number[$number]}"

      # Re-check that this is actually the squash commit. Suffix-looking
      # issue references must not cause expansion of an unrelated PR.
      [[ "$(jq -r '.merge_commit_sha // empty' "$pr_file")" == "$sha" ]] || continue

      pr_commits="$tmp/pr-${number}-commits.json"
      fetch_pr_commits "$number" "$pr_commits" || continue
      originals="$tmp/pr-${number}-originals.json"
      jq '[.[] | select((.parents | length) <= 1)]' "$pr_commits" >"$originals"
      original_count="$(jq 'length' "$originals")"
      [[ "$original_count" -gt 0 ]] || continue

      # If every original commit is already reachable in the range this is a
      # normal merge: the branch commits are already present, so adding them
      # again would duplicate analysis and notes. If only some are present
      # (for example, a commit was cherry-picked separately), add only the
      # missing original commits below.
      represented=true
      while IFS= read -r original_sha; do
        [[ -n "$original_sha" ]] || continue
        if ! grep -Fxq "$original_sha" "$tmp/range-shas"; then
          represented=false
          break
        fi
      done < <(jq -r '.[].sha' "$originals")
      [[ "$represented" == false ]] || continue

      mapfile -t original_norms < <(
        while IFS= read -r original_subject; do
          normalize_subject "$original_subject"
        done < <(jq -r '.[].commit.message | split("\n")[0]' "$originals")
      )

      # Rebase-and-merge rewrites SHAs but preserves messages. If every PR
      # commit subject already appears in the range under a different SHA,
      # this is not a squash and must not be expanded. Include the current
      # wrapper in this comparison: for a multi-commit rebase the PR's
      # merge_commit_sha is one of the rebased commits, and excluding it
      # would make its own subject look missing.
      mapfile -t range_norms < <(
        jq -r '.norm' "$tmp/range-subjects.jsonl"
      )
      all_subjects_present=true
      if ((${#range_norms[@]} == 0)); then
        all_subjects_present=false
      else
        # A here-string avoids piping into grep -q under pipefail: grep can
        # exit on the first match and SIGPIPE the writer.
        printf -v range_norms_text '%s\n' "${range_norms[@]}"
        for norm in "${original_norms[@]}"; do
          if ! grep -Fxq -- "$norm" <<<"$range_norms_text"; then
            all_subjects_present=false
            break
          fi
        done
      fi
      [[ "$all_subjects_present" == false ]] || continue

      # Analyze every non-merge original PR commit, including bodies where a
      # BREAKING CHANGE footer may be present. Merge commits internal to the
      # PR are branch mechanics, not release changes, and must not trigger a
      # bump. Commits already reachable in the range were handled above.
      while IFS= read -r original_sha; do
        [[ -n "$original_sha" ]] || continue
        grep -Fxq "$original_sha" "$tmp/range-shas" && continue
        original_subject="$(jq -r --arg sha "$original_sha" \
          '.[] | select(.sha == $sha) | .commit.message | split("\n")[0]' \
          "$originals")"
        body="$(jq -r --arg sha "$original_sha" \
          '.[] | select(.sha == $sha) | .commit.message | split("\n")[1:] | join("\n")' \
          "$originals")"
        add_entry "$tmp/analysis.jsonl" "$original_sha" "$original_subject" \
          "$body" pr "$number"
      done < <(jq -r '.[].sha' "$originals")

      # Decide whether the wrapper or the original commits should appear in
      # the notes. If the wrapper has a stronger release signal (for example
      # a conventional PR title over non-conventional branch commits), keep
      # it; otherwise use the original PR commits.
      wrapper_rank="$(jq -rn --argjson entry \
        "$(jq -c --arg sha "$sha" 'select(.sha == $sha)' "$tmp/notes.jsonl" | head -n1)" \
        "$SVU_PREDICATES"'$entry | bump_rank')"
      max_pr_rank="$(jq -r "$SVU_PREDICATES"'
        [.[] | .commit.message as $m |
          {subject:($m | split("\n")[0]), body:($m | split("\n")[1:] | join("\n"))}
          | bump_rank] | max // 0
      ' "$originals")"

      if [[ "$wrapper_rank" -le "$max_pr_rank" ]]; then
        printf '%s\n' "$sha" >>"$tmp/excluded-shas"
        while IFS= read -r original_sha; do
          [[ -n "$original_sha" ]] || continue
          grep -Fxq "$original_sha" "$tmp/range-shas" && continue
          original_subject="$(jq -r --arg sha "$original_sha" \
            '.[] | select(.sha == $sha) | .commit.message | split("\n")[0]' \
            "$originals")"
          body="$(jq -r --arg sha "$original_sha" \
            '.[] | select(.sha == $sha) | .commit.message | split("\n")[1:] | join("\n")' \
            "$originals")"
          add_entry "$tmp/notes.jsonl" "$original_sha" "$original_subject" \
            "$body" pr "$number"
        done < <(jq -r '.[].sha' "$originals")
      fi
    done
  fi

  # Annotate squash wrappers with their PR number. Original PR commits were
  # already added with their PR number.
  local pr_map_json='{}'
  if ((${#pr_for_sha[@]})); then
    pr_map_json="$(for sha in "${!pr_for_sha[@]}"; do
      jq -cn --arg sha "$sha" --argjson pr "${pr_for_sha[$sha]}" '{($sha):$pr}'
    done | jq -s -c 'add // {}')"
  fi

  jq -s --argjson map "$pr_map_json" '
    def unique_by_sha:
      reduce .[] as $entry ([];
        if any(.[]; .sha == $entry.sha) then . else . + [$entry] end);
    map(. + {pr: ($map[.sha] // .pr // null)}) | unique_by_sha
  ' "$tmp/analysis.jsonl" >"$tmp/analysis-annotated.jsonl"
  jq -s --argjson map "$pr_map_json" '
    def unique_by_sha:
      reduce .[] as $entry ([];
        if any(.[]; .sha == $entry.sha) then . else . + [$entry] end);
    map(. + {pr: ($map[.sha] // .pr // null)}) | unique_by_sha
  ' "$tmp/notes.jsonl" >"$tmp/notes-annotated.jsonl"

  jq --rawfile excluded "$tmp/excluded-shas" '
    def unique_by_sha:
      reduce .[] as $entry ([];
        if any(.[]; .sha == $entry.sha) then . else . + [$entry] end);
    ($excluded | split("\n") | map(select(length > 0))) as $drop
    | map(select(.sha as $sha | $drop | index($sha) | not))
    | unique_by_sha
  ' "$tmp/analysis-annotated.jsonl" >"$tmp/analysis.json"
  jq --rawfile excluded "$tmp/excluded-shas" '
    def unique_by_sha:
      reduce .[] as $entry ([];
        if any(.[]; .sha == $entry.sha) then . else . + [$entry] end);
    ($excluded | split("\n") | map(select(length > 0))) as $drop
    | map(select(.sha as $sha | $drop | index($sha) | not))
    | unique_by_sha
  ' "$tmp/notes-annotated.jsonl" >"$tmp/notes.json"

  local bump
  bump="$(jq -r "$SVU_PREDICATES"'
    [.[] | bump_rank] as $ranks
    | if any($ranks[]; . == 3) then "major"
      elif any($ranks[]; . == 2) then "minor"
      elif any($ranks[]; . == 1) then "patch"
      else "none" end
  ' "$tmp/analysis.json")"

  local tag
  tag="$(next_version "$previous" "$bump")"

  jq -n \
    --arg previous "$previous" \
    --arg current "$current" \
    --arg range "${rev_range[*]}" \
    --arg tag "$tag" \
    --slurpfile commits "$tmp/notes.json" \
    --slurpfile analysis "$tmp/analysis.json" \
    "$SVU_PREDICATES"'
    def describe:
      "\(.sha[0:7]) \(.subject | sub(" \\(#[0-9]+\\)$"; ""))" +
      (if .pr == null or ((.subject | test("\\(#[0-9]+\\)$")) and (.pr | tostring) == ((.subject | capture("\\((?<n>#[0-9]+)\\)$").n[1:]))) then "" else " (PR #\(.pr))" end);
      ($analysis[0] | map(. + {rank: bump_rank})) as $ranked
      | ($ranked | map(select(.rank == 3)) | .[0]) as $major
      | ($ranked | map(select(.rank == 2)) | .[0]) as $minor
      | ($ranked | map(select(.rank == 1)) | .[0]) as $patch
      | (if $major != null then {bump:"major", trigger:$major}
         elif $minor != null then {bump:"minor", trigger:$minor}
         elif $patch != null then {bump:"patch", trigger:$patch}
         else {bump:"none", trigger:null} end) as $decision
      | {
          previous: $previous,
          current: $current,
          range: $range,
          tag: $tag,
          bump: $decision.bump,
          trigger: $decision.trigger,
          reason: (if $decision.trigger != null
            then "\($decision.bump): \($decision.trigger | describe)"
            else "no feat, fix, or breaking changes in \($ranked | length) analyzed commits since \(if $previous == "" then "the beginning" else $previous end)"
            end),
          analysis_count: ($ranked | length),
          commit_count: ($commits[0] | length),
          commits: $commits[0],
          analysis: $ranked
        }
    '
}

notes() {
  have jq || die "jq is required"
  jq -r '
    def group_index:
      if ((.body // "" | test("BREAKING[ -]CHANGE:")) or
          (.subject | test("^[a-z]+([(].+[)])?!:.+$"; "i"))) then 0
      elif (.subject | test("^.*?feat([(].+[)])?:.+$"; "i")) then 1
      elif (.subject | test("^.*?fix([(].+[)])?:.+$"; "i")) then 2
      elif (.subject | test("^.*?(migrations?|schema|db)([(].+[)])?:.+$"; "i")) then 3
      elif (.subject | test("^.*?perf([(].+[)])?:.+$"; "i")) then 4
      elif (.subject | test("^.*?refactor([(].+[)])?:.+$"; "i")) then 5
      elif (.subject | test("^.*?docs([(].+[)])?:.+$"; "i")) then 6
      elif (.subject | test("^.*?test([(].+[)])?:.+$"; "i")) then 7
      elif (.subject | test("^.*?(build|ci|deps|chore)([(].+[)])?:.+$"; "i")) then 8
      else 9 end;
    def excluded:
      (.subject | test("^wip"; "i")) or
      (.subject | test("^Merge branch")) or
      (.subject | test("^Merge pull request")) or
      (.subject | test("^chore[(]release[)]"));
    def titles: [
      "Breaking changes", "Features", "Bug fixes", "Schema / migrations",
      "Performance", "Refactors", "Documentation", "Tests",
      "Build / CI / deps", "Other changes"
    ];
    def note_line:
      "* \(.sha[0:7]) \(.subject | sub(" \\(#[0-9]+\\)$"; ""))" +
      (if .pr == null or ((.subject | test("\\(#[0-9]+\\)$")) and (.pr | tostring) == ((.subject | capture("\\((?<n>#[0-9]+)\\)$").n[1:]))) then "" else " (#\(.pr))" end);
    "## Changelog",
    ([.commits[] | select(excluded | not)] | sort_by(.subject) as $entries
      | [range(0; 10) as $i
          | {title: titles[$i], entries: [$entries[] | select(group_index == $i)]}
          | select(.entries | length > 0)]
      | .[]
      | "### \(.title)",
        (.entries[] | note_line))
  '
}

summary() {
  have jq || die "jq is required"
  jq -r --arg tag "${TAG:-}" '
    def source_label:
      if .pr != null then "PR #\(.pr)"
      elif .source == "merge" then "merge commit"
      else "commit" end;
    def cell: gsub("\\|"; "\\|");
    (if .bump == "none" then
       if $tag == "" then "### No release proposed"
       else "### Proposed release: \($tag) (manual override)"
       end
     elif $tag == "" then "### Proposed release: \(.tag) (\(.bump))"
     elif .current == $tag then "### Release: \($tag) (\(.bump))"
     else "### Proposed release: \($tag) (\(.bump))"
     end),
    "",
    "**Reason:** \(if .bump == "none" and $tag != "" and .current != $tag then "manual version override; automatic analysis found no release-worthy changes" else .reason end)",
    "",
    (if .bump != "none" and $tag != "" and $tag != .tag and .current != $tag
     then "**Version override:** automatic analysis proposed \(.tag); using \($tag) instead.",
          ""
     else empty end),
    "- **Range:** `\(.range)`",
    "- **Analyzed commits:** \(.analysis_count)",
    "",
    (if ((.commits | length) == 0) then "_No release-note entries._" else
      "| Commit | Source | Subject |",
      "|---|---|---|",
      (.commits[] | "| `\(.sha[0:7])` | \(source_label) | \(.subject | cell) |")
    end)
  '
}

case "${1:-}" in
  analyze) shift; analyze "$@" ;;
  notes) shift; notes "$@" ;;
  summary) shift; summary "$@" ;;
  -h|--help|"") usage ;;
  *) die "unknown subcommand: $1" ;;
esac