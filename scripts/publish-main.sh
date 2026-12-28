#!/usr/bin/env bash
# publish-main.sh DIR VERSION: puts the build in DIR into the prerelease
# main-build. version.txt goes last: a server that reads it finds the rest. A
# server that looks in between gets an error, changes nothing and looks again.
set -euo pipefail
dir=$1 version=$2 tag=main-build
: "${GITHUB_REPOSITORY:?}" "${GITHUB_SHA:?}"
export GH_REPO=$GITHUB_REPOSITORY
gh release view "$tag" >/dev/null 2>&1 ||
  gh release create "$tag" --prerelease --latest=false --target "$GITHUB_SHA" --title "The newest build of main" \
    --notes "Every change that passed all checks, for servers that follow main. Everyone else: use a release."
old=$(gh release view "$tag" --json assets --jq '.assets[].name' | grep -E '^zyphron_' || true)
echo "$version" >"$dir/version.txt"
shopt -s nullglob
gh release upload "$tag" --clobber "$dir"/zyphron_*.tar.gz "$dir"/zyphron_*.zip
gh release upload "$tag" --clobber "$dir/checksums.txt" "$dir/checksums.txt.sigstore.json"
gh release upload "$tag" --clobber "$dir/version.txt"
gh api -X PATCH "repos/$GITHUB_REPOSITORY/git/refs/tags/$tag" -f sha="$GITHUB_SHA" -F force=true >/dev/null
while IFS= read -r name; do
  [[ -z $name || $name == *"_${version}_"* ]] || gh release delete-asset "$tag" "$name" --yes
done <<<"$old"
echo "Published $version" | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
