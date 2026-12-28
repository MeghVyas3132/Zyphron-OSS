#!/usr/bin/env bash
# main-version.sh NUMBER: the version of a build of main. It is newer than the
# last release and every earlier build, and older than the next release:
# v0.3.0 (or v0.3.0-rc.1) and run 57 make 0.3.1-main.57.
set -euo pipefail
last=$(git describe --tags --abbrev=0 --match 'v[0-9]*' HEAD)
last=${last#v}
IFS=. read -r major minor patch <<<"${last%%-*}"
echo "$major.$minor.$((patch + 1))-main.${1:?which number}"
