#!/usr/bin/env bash
# Run one part of the test suite the way CI does, and write what happened to
# the job's summary page.
#
#   scripts/test-ci.sh unit|core|server|e2e [SHARD/SHARDS]
#
# core and server are the integration tests of everything outside and inside
# internal/server; a new package is always in one of them. SHARD/SHARDS splits
# e2e by test, so that its long tests run on separate machines.
set -euo pipefail
cd "$(dirname "$0")/.."
part=${1:?which part: unit, core, server or e2e}
shard=${2:-1/1}
out=${TEST_OUT:-test-results}
mkdir -p "$out"

args=(-race -covermode=atomic "-coverprofile=$out/coverage.txt")
packages=()
add() { while IFS= read -r p; do packages+=("$p"); done; }
case $part in
  unit) packages=(./...) ;;
  core)
    add < <(go list -tags integration ./... | grep -v -e /internal/server/ -e /test/e2e)
    args+=(-tags integration -timeout 15m)
    ;;
  server)
    packages=(./internal/server/...)
    args+=(-tags integration -timeout 15m)
    ;;
  e2e)
    packages=(./test/e2e)
    args+=(-tags integration -timeout 20m -coverpkg=./internal/...)
    # Every test is in exactly one shard, new ones too.
    names=$(go test -tags integration -list '^Test' ./test/e2e | grep '^Test')
    mine=$(awk -v s="${shard%/*}" -v n="${shard#*/}" 'NR % n == s % n' <<<"$names" | paste -sd'|' -)
    [[ -n $mine ]] || { echo "shard $shard has no tests" >&2; exit 1; }
    args+=(-run "^($mine)\$")
    ;;
  *) echo "unknown part $part" >&2; exit 2 ;;
esac
((${#packages[@]})) || { echo "no packages" >&2; exit 1; }

format=pkgname
[[ -z ${GITHUB_ACTIONS:-} ]] || format=github-actions
status=0
go run gotest.tools/gotestsum@v1.13.0 --format "$format" --junitfile "$out/junit.xml" --jsonfile "$out/tests.json" -- \
  "${args[@]}" "${packages[@]}" || status=$?

# What failed, as annotations on the run and the pull request.
if [[ -n ${GITHUB_ACTIONS:-} && -s $out/tests.json ]]; then
  jq -r 'select(.Action == "fail" and .Test) | "::error title=\(.Test) failed::\(.Package)"' "$out/tests.json"
fi
if [[ -s $out/tests.json ]]; then
  {
    echo "### $part $([[ $shard == 1/1 ]] || echo "$shard ")on $(uname -m): $([[ $status == 0 ]] && echo passed || echo FAILED)"
    jq -rs '[.[] | select(.Test)] as $t | def n($a): [$t[] | select(.Action == $a)] | length;
      "\(n("pass")) passed, \(n("fail")) failed, \(n("skip")) skipped"' "$out/tests.json"
    jq -rs '[.[] | select(.Action == "fail" and .Test)] | if length > 0 then "\n**Failed**\n" + (map("- `\(.Test)` in \(.Package)") | join("\n")) else empty end' "$out/tests.json"
    printf '\n<details><summary>Slowest tests</summary>\n\n| Test | Seconds |\n|---|---|\n'
    jq -rs '[.[] | select(.Action == "pass" and .Test and (.Test | contains("/") | not))] | sort_by(-.Elapsed)[:10][] | "| `\(.Test)` | \(.Elapsed) |"' "$out/tests.json"
    printf '\n</details>\n\n'
  } >>"${GITHUB_STEP_SUMMARY:-/dev/stdout}"
fi
exit "$status"
