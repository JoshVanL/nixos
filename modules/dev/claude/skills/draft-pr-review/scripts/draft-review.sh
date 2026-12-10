#!/usr/bin/env bash
# Create a PENDING (draft) GitHub pull request review from a directory of comment files.
#
# Usage:
#   draft-review.sh <owner/repo> <pr-number> <comments-dir>
#
# comments-dir layout:
#   body.md      review summary in markdown (optional)
#   *.md         one inline comment per file, processed in sorted filename order:
#                  line 1:  path/in/repo.go:LINE   (LINE on the new side of the diff)
#                           or path/in/repo.go:START-END for a range in one hunk
#                  line 2:  blank
#                  rest:    comment body in GitHub markdown
#
# Environment:
#   DRY_RUN=1    print the review JSON and exit without touching GitHub
#
# The request never includes an "event", so GitHub stores the review as PENDING.
# It is visible only to the authenticated user until they submit it on the website.
set -euo pipefail

usage() { sed -n '2,17p' "$0" >&2; exit 2; }
[[ $# -eq 3 ]] || usage

REPO=$1
PR=$2
DIR=$3

for tool in gh jq awk; do
  command -v "$tool" >/dev/null || { echo "missing required tool: $tool" >&2; exit 1; }
done
[[ -d "$DIR" ]] || { echo "comments dir not found: $DIR" >&2; exit 1; }

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

SHA=$(gh pr view "$PR" --repo "$REPO" --json headRefOid -q .headRefOid)

# Every path:line on the new side of the PR diff, one per line, followed by
# the number of the hunk it is in: a range must stay within one hunk.
gh pr diff "$PR" --repo "$REPO" | awk '
  /^\+\+\+ /  { f = substr($0, 7); if (f == "/dev/null") f = ""; next }
  /^--- /     { next }
  /^@@ /      { match($0, /\+[0-9]+/); n = substr($0, RSTART + 1, RLENGTH - 1) + 0; h++; next }
  /^\+/       { if (f != "") print f ":" n " " h; n++; next }
  /^ /        { if (f != "") print f ":" n " " h; n++; next }
  /^$/        { if (f != "") print f ":" n " " h; n++; next }
' | sort -u > "$TMP/diff-lines"

# hunk_of path:line prints the hunk that line is in, or nothing.
hunk_of() { awk -v t="$1" '{ k = $0; sub(/ [0-9]+$/, "", k); if (k == t) { print $NF; exit } }' "$TMP/diff-lines"; }

COMMENTS="$TMP/comments.json"
echo '[]' > "$COMMENTS"
bad=0
count=0

for f in "$DIR"/*.md; do
  [[ "$(basename "$f")" == "body.md" ]] && continue
  # The reviewer's notes for the user (actionable-pr-review writes them
  # here): never posted, and no comment.
  [[ "$(basename "$f")" == "NOTES.md" ]] && continue
  target=$(head -n1 "$f")
  path=${target%:*}
  line=${target##*:}
  start=""
  if [[ "$line" =~ ^([0-9]+)-([0-9]+)$ ]]; then
    start=${BASH_REMATCH[1]}
    line=${BASH_REMATCH[2]}
  fi
  if [[ -z "$path" || ! "$line" =~ ^[0-9]+$ ]]; then
    echo "$(basename "$f"): first line must be path:LINE or path:START-END, got '$target'" >&2
    bad=1; continue
  fi
  hunk=$(hunk_of "$path:$line")
  if [[ -z "$hunk" ]]; then
    echo "$(basename "$f"): $path:$line is not on the new side of the PR diff" >&2
    bad=1; continue
  fi
  if [[ -n "$start" ]]; then
    if (( start >= line )); then
      echo "$(basename "$f"): range $start-$line must run from a lower line to a higher one" >&2
      bad=1; continue
    fi
    if [[ "$(hunk_of "$path:$start")" != "$hunk" ]]; then
      echo "$(basename "$f"): $path:$start-$line is not within one hunk of the PR diff" >&2
      bad=1; continue
    fi
  fi
  tail -n +2 "$f" | sed '1{/^$/d;}' > "$TMP/body.txt"
  jq --arg p "$path" --argjson l "$line" --arg s "$start" --rawfile b "$TMP/body.txt" \
    '. + [{path:$p, line:$l, side:"RIGHT", body:$b} + (if $s == "" then {} else {start_line:($s|tonumber), start_side:"RIGHT"} end)]' "$COMMENTS" > "$COMMENTS.new"
  mv "$COMMENTS.new" "$COMMENTS"
  count=$((count + 1))
done

[[ $bad -eq 0 ]] || { echo "fix the targets above; nothing was created" >&2; exit 1; }
[[ $count -gt 0 ]] || { echo "no comment files found in $DIR" >&2; exit 1; }

if [[ -f "$DIR/body.md" ]]; then
  jq -n --arg sha "$SHA" --rawfile body "$DIR/body.md" --slurpfile c "$COMMENTS" \
    '{commit_id:$sha, body:$body, comments:$c[0]}' > "$TMP/review.json"
else
  jq -n --arg sha "$SHA" --slurpfile c "$COMMENTS" \
    '{commit_id:$sha, comments:$c[0]}' > "$TMP/review.json"
fi

if [[ "${DRY_RUN:-0}" == "1" ]]; then
  cat "$TMP/review.json"
  echo "dry run: $count comments validated against $SHA; nothing created" >&2
  exit 0
fi

pending=$(gh api "repos/$REPO/pulls/$PR/reviews" --jq '[.[] | select(.state=="PENDING")] | length')
if [[ "$pending" != "0" ]]; then
  cat >&2 <<EOF
You already have a pending review on this PR. GitHub allows one draft per user.
Finish or discard it on the website, or delete it with:
  gh api repos/$REPO/pulls/$PR/reviews --jq '.[] | select(.state=="PENDING") | .id'
  gh api -X DELETE repos/$REPO/pulls/$PR/reviews/<id>
EOF
  exit 1
fi

gh api -X POST "repos/$REPO/pulls/$PR/reviews" --input "$TMP/review.json" \
  --jq '"draft review \(.id) created (state: \(.state))"'
echo "$count inline comments staged. Inspect at https://github.com/$REPO/pull/$PR/files and press 'Finish your review' to submit." >&2
