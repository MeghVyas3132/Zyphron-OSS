#!/usr/bin/env bash
# Refuse an image with a known high or critical vulnerability that has a fix.
#   scripts/scan-image.sh IMAGE
set -euo pipefail
docker run --rm -v /var/run/docker.sock:/var/run/docker.sock \
  anchore/grype:v0.124.0@sha256:4a04a5aa499cf7b31034a7a64adc098d642ab35b76535db878503dfacf8e9a77 \
  "docker:$1" --only-fixed --fail-on high
