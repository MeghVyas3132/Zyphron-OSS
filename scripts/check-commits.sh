#!/usr/bin/env bash
# Every commit between BASE and HEAD is signed off by its author (the DCO).
#   scripts/check-commits.sh BASE HEAD
set -euo pipefail
bad=0
while read -r c; do
  email=$(git show -s --format=%ae "$c")
  case $email in *'[bot]@users.noreply.github.com') continue ;; esac
  if ! grep -qiF "<$email>" <<<"$(git show -s --format='%(trailers:key=Signed-off-by,valueonly)' "$c")"; then
    echo "::error title=Not signed off::$(git show -s --format='%h %s' "$c" | tr -d '\r%')"
    bad=1
  fi
done < <(git rev-list --no-merges "$1..$2")
if ((bad)); then
  echo "Sign your commits off with your author address: git rebase --signoff $1 && git push --force-with-lease" >&2
  exit 1
fi
