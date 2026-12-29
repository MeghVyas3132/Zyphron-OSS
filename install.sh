#!/bin/sh
# Zyphron installer.
#
#   curl -fsSLO https://raw.githubusercontent.com/MeghVyas3132/Zyphron-OSS/main/install.sh && sh install.sh
#   sh install.sh --dry-run            # print every step, change nothing
#   sh install.sh --version v0.2.1     # a specific release
#   sh install.sh --version main       # the newest change that passed every check, not a release
#   sh install.sh --profile lite       # deploys images only: no BuildKit, no registry (default: full)
#   sh install.sh --require-signature  # refuse unsigned releases now and on every agent upgrade (needs cosign)
#   sh install.sh --prefix ~/bin       # the CLI only, there
#   sh install.sh --release-url <url>  # a mirror: releases at <url>/<version>/<file>, also used by upgrades
#
# Linux (amd64/arm64): installs the binary, the agent's systemd unit and
# /etc/zyphron. macOS and other systems: installs the CLI only.
# Every step is also documented in docs/INSTALL.md for people who don't
# pipe to a shell.
set -eu

REPO="MeghVyas3132/Zyphron-OSS"
VERSION=""
DRY_RUN=0
PREFIX="/usr/local/bin"
PROFILE=""
REQUIRE_SIG=0
RELEASE_URL="${ZYPHRON_RELEASE_URL:-}"

say() { printf '%s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
run() {
  if [ "$DRY_RUN" -eq 1 ]; then
    say "  would run: $*"
  else
    "$@"
  fi
}

while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY_RUN=1 ;;
    --version) [ $# -ge 2 ] || die "--version needs a value"; VERSION=$2; shift ;;
    --prefix) [ $# -ge 2 ] || die "--prefix needs a value"; PREFIX=$2; shift ;;
    --profile) [ $# -ge 2 ] || die "--profile needs a value"; PROFILE=$2; shift ;;
    --require-signature) REQUIRE_SIG=1 ;;
    --release-url) [ $# -ge 2 ] || die "--release-url needs a value"; RELEASE_URL=${2%/}; shift ;;
    -h | --help) sed -n '2,17p' "$0"; exit 0 ;;
    *) die "unknown option: $1" ;;
  esac
  shift
done

# What is not given stays as an earlier run set it.
kept() {
  [ "$(uname -s)" = Linux ] && [ -e /etc/zyphron ] || return 0
  if [ -r /etc/zyphron/zyphron.env ]; then cat /etc/zyphron/zyphron.env; else sudo cat /etc/zyphron/zyphron.env 2>/dev/null; fi |
    sed -n "s/^$1=//p" | tail -n 1
}
PROFILE=${PROFILE:-$(kept ZYPHRON_PROFILE)}
PROFILE=${PROFILE:-full}
RELEASE_URL=${RELEASE_URL:-$(kept ZYPHRON_RELEASE_URL)}
RELEASE_URL=${RELEASE_URL:-https://github.com/$REPO/releases/download}
[ "$(kept ZYPHRON_REQUIRE_SIGNATURE)" != 1 ] || REQUIRE_SIG=1

case "$PROFILE" in
  lite | full) ;;
  *) die "--profile must be lite or full, not $PROFILE" ;;
esac

need() { command -v "$1" >/dev/null 2>&1 || die "$1 is required"; }
need uname
need tar

# 1. Platform.
os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in
  linux | darwin) ;;
  *) die "unsupported OS: $os (use the release archives on GitHub)" ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) die "unsupported architecture: $(uname -m)" ;;
esac
say "1. platform: $os/$arch"

if command -v curl >/dev/null 2>&1; then
  fetch() { curl -fsSL -o "$2" "$1"; }
  fetch_stdout() { curl -fsSL "$1"; }
elif command -v wget >/dev/null 2>&1; then
  fetch() { wget -qO "$2" "$1"; }
  fetch_stdout() { wget -qO- "$1"; }
else
  die "curl or wget is required"
fi

# 2. Version, the directory it is in, and the workflow that signs it.
dir=""
signer='release\.yml@refs/tags/v'
if [ -z "$VERSION" ]; then
  if [ "$DRY_RUN" -eq 1 ]; then
    VERSION="vX.Y.Z"
    say "2. version: latest release (looked up from GitHub when not a dry run)"
  else
    VERSION=$(fetch_stdout "https://api.github.com/repos/$REPO/releases/latest" |
      sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n 1)
    [ -n "$VERSION" ] || die "could not find the latest release; pass --version"
    say "2. version: $VERSION"
  fi
elif [ "$VERSION" = main ] && [ "$DRY_RUN" -eq 0 ]; then
  VERSION=v$(fetch_stdout "$RELEASE_URL/main-build/version.txt") || die "there is no build of main at $RELEASE_URL"
  printf '%s\n' "$VERSION" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+-main\.[0-9]+$' || die "main-build does not name a version"
  dir=main-build
  signer='main\.yml@refs/heads/main$'
  say "2. version: $VERSION, the newest build of main"
else
  say "2. version: $VERSION"
fi
num=${VERSION#v}
archive="zyphron_${num}_${os}_${arch}.tar.gz"
case "$RELEASE_URL" in
  https://*) ;;
  *) die "--release-url must be https://, not $RELEASE_URL" ;;
esac
base="$RELEASE_URL/${dir:-$VERSION}"
if [ "$REQUIRE_SIG" -eq 1 ] && ! command -v cosign >/dev/null 2>&1; then
  die "--require-signature needs cosign on the PATH: https://docs.sigstore.dev/cosign/system_config/installation/"
fi

# 3. Download and verify.
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM
say "3. download $base/$archive and checksums.txt"
run fetch "$base/$archive" "$tmp/$archive"
run fetch "$base/checksums.txt" "$tmp/checksums.txt"

say "4. verify the SHA-256 checksum"
if [ "$DRY_RUN" -eq 0 ]; then
  want=$(grep " $archive\$" "$tmp/checksums.txt" | cut -d ' ' -f 1)
  [ -n "$want" ] || die "$archive is not listed in checksums.txt"
  if command -v sha256sum >/dev/null 2>&1; then
    got=$(sha256sum "$tmp/$archive" | cut -d ' ' -f 1)
  else
    got=$(shasum -a 256 "$tmp/$archive" | cut -d ' ' -f 1)
  fi
  [ "$got" = "$want" ] || die "checksum mismatch for $archive"
  if command -v cosign >/dev/null 2>&1; then
    fetch "$base/checksums.txt.sigstore.json" "$tmp/checksums.txt.sigstore.json"
    cosign verify-blob --bundle "$tmp/checksums.txt.sigstore.json" \
      --certificate-identity-regexp "^https://github\\.com/$REPO/\\.github/workflows/$signer" \
      --certificate-oidc-issuer https://token.actions.githubusercontent.com \
      "$tmp/checksums.txt" >/dev/null 2>&1 || die "signature check failed for checksums.txt"
    say "   signature verified with cosign"
  else
    say "   (install cosign to also verify the release signature)"
  fi
fi

# 5. Install the binary.
sudo=""
if [ "$(id -u)" -ne 0 ]; then sudo="sudo"; fi
say "5. install zyphron to $PREFIX"
run tar -xzf "$tmp/$archive" -C "$tmp"
run $sudo install -m 0755 "$tmp/zyphron" "$PREFIX/zyphron"

if [ "$os" != linux ]; then
  say "done: the zyphron CLI is installed. Servers run on Linux (amd64 or arm64)."
  exit 0
fi

if [ "$PREFIX" != /usr/local/bin ]; then
  say "done: the zyphron CLI is in $PREFIX. The services run /usr/local/bin/zyphron: leave --prefix out to set up a server."
  exit 0
fi

# 6. Host setup (Linux).
if ! command -v docker >/dev/null 2>&1; then
  say "warning: Docker Engine is not installed. Install it (https://docs.docker.com/engine/install/) before starting the agent."
fi
if ! command -v systemctl >/dev/null 2>&1; then
  say "warning: systemd not found; run 'zyphron agent' under your own supervisor."
  exit 0
fi
say "6. write /etc/zyphron (kept if it exists) and the systemd unit"
run $sudo install -d -m 0700 /etc/zyphron /etc/zyphron/secrets /var/lib/zyphron /var/log/zyphron
run $sudo install -d -m 0755 /etc/zyphron/zot
if [ "$DRY_RUN" -eq 1 ] || [ ! -f /etc/zyphron/zot/config.json ]; then
  run $sudo install -m 0644 "$tmp/deploy/zot-config.json" /etc/zyphron/zot/config.json
fi
if [ "$DRY_RUN" -eq 1 ] || [ ! -f /etc/zyphron/system.yaml ]; then
  run $sudo install -m 0600 "$tmp/deploy/system.yaml" /etc/zyphron/system.yaml
  # Its image is named after what it is made of; releases up to 0.2.1 went by their number.
  caddy=$num
  [ "$DRY_RUN" -eq 1 ] || caddy=$("$tmp/zyphron" update-host caddy-tag 2>/dev/null) || caddy=$num
  run $sudo sed -i "s|image: caddy:2.11-alpine|image: ghcr.io/meghvyas3132/zyphron-caddy:$caddy|" /etc/zyphron/system.yaml
fi
if [ "$DRY_RUN" -eq 1 ]; then
  say "  would run: generate /etc/zyphron/secrets/postgres-password (32 random bytes, mode 0600) if missing"
elif [ ! -f /etc/zyphron/secrets/postgres-password ]; then
  (umask 077 && head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' |
    $sudo tee /etc/zyphron/secrets/postgres-password >/dev/null)
fi
# The profile and where upgrades come from go in the settings file both units
# (and `zyphron agent upgrade`) read; an existing one keeps its other lines.
# A signature requirement, once set, is never dropped by a later run.
if [ "$DRY_RUN" -eq 1 ]; then
  say "  would run: set ZYPHRON_PROFILE=$PROFILE ZYPHRON_RELEASE_URL=$RELEASE_URL in /etc/zyphron/zyphron.env"
  [ "$REQUIRE_SIG" -eq 0 ] || say "  would run: set ZYPHRON_REQUIRE_SIGNATURE=1 in /etc/zyphron/zyphron.env"
else
  {
    $sudo grep -v -e '^ZYPHRON_PROFILE=' -e '^ZYPHRON_RELEASE_URL=' /etc/zyphron/zyphron.env 2>/dev/null || true
    echo "ZYPHRON_PROFILE=$PROFILE"
    echo "ZYPHRON_RELEASE_URL=$RELEASE_URL"
    if [ "$REQUIRE_SIG" -eq 1 ] && ! $sudo grep -q '^ZYPHRON_REQUIRE_SIGNATURE=1$' /etc/zyphron/zyphron.env 2>/dev/null; then
      echo "ZYPHRON_REQUIRE_SIGNATURE=1"
    fi
  } >"$tmp/zyphron.env"
  $sudo install -m 0600 "$tmp/zyphron.env" /etc/zyphron/zyphron.env
fi
run $sudo install -m 0644 "$tmp/deploy/tmpfiles.d/zyphron.conf" /etc/tmpfiles.d/zyphron.conf
run $sudo systemd-tmpfiles --create /etc/tmpfiles.d/zyphron.conf
# Rootless BuildKit needs a user namespace; hosts that restrict them through
# AppArmor (Ubuntu 23.10+) get a profile that allows it, and BuildKit runs under it.
# AppArmor before 4.0 (Ubuntu 22.04, Debian 12) restricts none and cannot read the
# profile; one that v0.2.1 left there would make every later reload fail.
# The lite profile has no BuildKit; it gets this too, so that it can become a full one.
if [ "$DRY_RUN" -eq 0 ] && [ ! -e /etc/apparmor.d/abi/4.0 ]; then
  $sudo rm -f /etc/apparmor.d/zyphron-buildkit
elif [ "$DRY_RUN" -eq 1 ] || [ "$(cat /sys/module/apparmor/parameters/enabled 2>/dev/null)" = "Y" ]; then
  run $sudo install -m 0644 "$tmp/deploy/apparmor/zyphron-buildkit" /etc/apparmor.d/zyphron-buildkit
  run $sudo apparmor_parser -r /etc/apparmor.d/zyphron-buildkit
  run $sudo sed -i 's/apparmor=unconfined/apparmor=zyphron-buildkit/' /etc/zyphron/system.yaml
fi
run $sudo install -m 0644 "$tmp/deploy/systemd/zyphron-agent.service" /etc/systemd/system/zyphron-agent.service
run $sudo install -m 0644 "$tmp/deploy/systemd/zyphron-server.service" /etc/systemd/system/zyphron-server.service
run $sudo systemctl daemon-reload

say "done. Nothing is started yet. Next (check /etc/zyphron/system.yaml first: Caddy takes ports 80/443):"
say "  1. sudo systemctl enable --now zyphron-agent     (starts Postgres and Caddy; no token needed yet)"
say "  2. sudo zyphron server init --db-password-file /etc/zyphron/secrets/postgres-password --agent-token-file /etc/zyphron/agent.token \\"
say "       --base-domain <your-domain>                  (point <your-domain> and *.<your-domain> at this server)"
say "     or --quick-start --public-ip <this-server's-ip> (no DNS yet: <project>.<ip>.sslip.io)"
say "     (prints the owner token once; the agent picks its token up by itself)"
say "  3. sudo systemctl enable --now zyphron-server"
say "  4. sudo zyphron server passkey                    (a link that lets you into the dashboard)"
