#!/usr/bin/env bash
# Add up the coverage of every test part and refuse a fall below the floor.
#   scripts/coverage.sh FLOOR DIR...   each with a coverage.txt
set -euo pipefail
cd "$(dirname "$0")/.."
floor=$1
shift
all=$(mktemp)
trap 'rm -f "$all"' EXIT
echo "mode: atomic" >"$all"
for d in "$@"; do
  [[ -s $d/coverage.txt ]] || { echo "no coverage in $d" >&2; exit 1; }
  tail -n +2 "$d/coverage.txt" >>"$all"
done
total=$(go tool cover -func="$all" | awk '/^total:/ {sub("%", "", $3); print $3}')
{
  echo "### Test coverage: $total% (floor $floor%)"
  printf '\n<details><summary>By package</summary>\n\n| Package | Statements covered |\n|---|---|\n'
  # The same block appears once per part: covered if any part ran it.
  tail -n +2 "$all" | awk '
    {n[$1] = $2; if ($3 > 0) hit[$1] = 1}
    END {for (b in n) {p = b; sub(/\/[^\/]*$/, "", p); sub(/^github.com\/[^\/]*\/[^\/]*\//, "", p); all[p] += n[b]; if (b in hit) c[p] += n[b]}
         for (p in all) printf "| %s | %.1f%% |\n", p, 100 * c[p] / all[p]}' | sort
  printf '\n</details>\n'
} >>"${GITHUB_STEP_SUMMARY:-/dev/stdout}"
awk -v t="$total" -v f="$floor" 'BEGIN {exit !(t >= f)}' || { echo "::error::coverage $total% is below $floor%"; exit 1; }
