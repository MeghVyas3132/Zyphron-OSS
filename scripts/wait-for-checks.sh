#!/usr/bin/env bash
# wait-for-checks.sh WORKFLOW...: returns once every workflow has passed for the
# pushed commit; fails as soon as one has not. For .github/workflows/main.yml.
set -euo pipefail
: "${GITHUB_REPOSITORY:?}" "${GITHUB_SHA:?}"
end=$((SECONDS + ${WAIT_SECONDS:-4500}))
for w in "$@"; do
  while :; do
    read -r status conclusion < <(gh api "repos/$GITHUB_REPOSITORY/actions/workflows/$w/runs?head_sha=$GITHUB_SHA&event=push&per_page=1" \
      --jq '.workflow_runs[0] | "\(.status // "missing") \(.conclusion // "none")"' || echo "unknown none")
    if [[ $status == completed ]]; then
      [[ $conclusion == success ]] || { echo "::error::$w ended with $conclusion: this commit is not published"; exit 1; }
      echo "$w passed"
      break
    fi
    ((SECONDS < end)) || { echo "::error::$w is still $status"; exit 1; }
    sleep "${WAIT_EVERY:-20}"
  done
done
