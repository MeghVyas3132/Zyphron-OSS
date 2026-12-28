#!/usr/bin/env bash
# caddy-tag.sh: the tag of the Caddy image this source describes, from what it
# is made of (deploy/caddy/embed.go computes the same one).
set -euo pipefail
export LC_ALL=C
cd "$(dirname "$0")/../deploy/caddy"
echo "c$(cat Dockerfile ./*.patch | openssl dgst -sha256 -r | cut -c1-12)"
