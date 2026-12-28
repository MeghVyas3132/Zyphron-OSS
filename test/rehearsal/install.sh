#!/usr/bin/env bash
# Installs Zyphron with every part on a fresh machine from release archives, as
# a stranger would, then builds an image and puts an app online. It changes the
# machine: run it on one you throw away.
#
#   install.sh <dir with the release archives and checksums.txt> <the install.sh to test>
set -euo pipefail

DIR=$(realpath "$1")
INSTALL=$(realpath "$2")
[[ $(id -u) == 0 ]] || { echo "run as root" >&2; exit 2; }
[[ ! -e /etc/zyphron ]] || { echo "Zyphron is already on this machine" >&2; exit 2; }
work=$(mktemp -d)

say() { printf '\n== %s\n' "$*"; }
fail() {
  echo "FAILED: $*" >&2
  systemctl --no-pager status zyphron-agent zyphron-server 2>&1 | tail -30 >&2 || true
  journalctl --no-pager -u zyphron-agent -u zyphron-server -n 60 -o cat >&2 || true
  docker ps -a >&2
  ss -lntup >&2
  exit 1
}
until_ok() { # seconds what command...
  local end=$((SECONDS + $1)) what=$2
  shift 2
  until "$@" >/dev/null 2>&1; do
    ((SECONDS < end)) || fail "$what"
    sleep 1
  done
}
part() { docker ps --filter label=zyphron.system=true --filter "label=zyphron.service=$1" --format '{{.Names}}' | grep .; }
answers() { [[ $(curl -fs --max-time 3 -H "Host: web.127-0-0-1.sslip.io" http://127.0.0.1/) == *'Caddy works'* ]]; }

arch=$(dpkg --print-architecture)
archive=$(basename "$DIR"/zyphron_*_linux_"$arch".tar.gz)
v=${archive#zyphron_} && v=${v%%_linux*}

say "serve $archive as a release"
mkdir -p "$work/rel/v$v" && cp "$DIR/$archive" "$DIR/checksums.txt" "$work/rel/v$v/"
chmod -R a+rX "$work"
docker run -d --name mirror -p 127.0.0.1:9443:9443 -v "$work/rel:/srv:ro" caddy:2.11-alpine sh -c \
  'printf "{\nskip_install_trust\nauto_https disable_redirects\n}\nhttps://localhost:9443 {\ntls internal\nroot * /srv\nfile_server\n}\n" > /C && exec caddy run --config /C --adapter caddyfile' >/dev/null
until_ok 20 "the release mirror" docker cp -q mirror:/data/caddy/pki/authorities/local/root.crt /usr/local/share/ca-certificates/zyphron-mirror.crt
update-ca-certificates >/dev/null 2>&1
# This version's Caddy image is not published yet; the plain one serves as well here.
tar -xzOf "$DIR/$archive" zyphron >"$work/zyphron" && chmod 755 "$work/zyphron"
docker tag caddy:2.11-alpine "ghcr.io/meghvyas3132/zyphron-caddy:$("$work/zyphron" update-host caddy-tag)"

for time in first second; do
  say "install.sh, the $time time"
  sh "$INSTALL" --version "v$v" --release-url https://localhost:9443 | tee "$work/out"
  grep -q '^done\.' "$work/out" || fail "install.sh stopped half way"
done
docker rm -f mirror >/dev/null
systemctl reload apparmor || fail "the host's AppArmor profiles do not load any more"

say "start it"
# Nobody can get a certificate for 127.0.0.1, so sites are plain HTTP here.
echo 'ZYPHRON_AGENT_FLAGS=--caddy-https=false' >/etc/zyphron/agent.env
# GitHub's machines keep something of their own on 127.0.0.2:443.
sed -i -E 's/host: 443\b/host: 8443/' /etc/zyphron/system.yaml
[[ $(grep -c 'host: 8443' /etc/zyphron/system.yaml) == 2 ]] || fail "Caddy's HTTPS port is not where it was in system.yaml"
systemctl enable -q --now zyphron-agent
until_ok 180 "Zyphron's Postgres" sh -c 'docker exec "$(docker ps -q --filter label=zyphron.service=zyphron-postgres)" pg_isready -h 127.0.0.1 -U zyphron'
(umask 077; zyphron server init --db-password-file /etc/zyphron/secrets/postgres-password \
  --agent-token-file /etc/zyphron/agent.token --quick-start --public-ip 127.0.0.1 >"$work/init"
  sed -n 's/^Owner token.*: //p' "$work/init" >"$work/token")
[[ -s $work/token ]] || fail "no owner token"
export ZYPHRON_TOKEN_FILE=$work/token
systemctl enable -q --now zyphron-server
until_ok 60 "Zyphron's server" curl -fs http://127.0.0.1:7800/healthz
for p in zyphron-caddy zyphron-registry zyphron-buildkit; do until_ok 240 "$p" part "$p"; done

say "build an image"
# shellcheck disable=SC2016 # for the container's shell
build='mkdir -p /tmp/b && printf "FROM alpine:3.22\nRUN id\n" >/tmp/b/Dockerfile &&
  buildctl --addr unix:///run/zyphron/buildkit/buildkitd.sock build --frontend dockerfile.v0 --local context=/tmp/b --local dockerfile=/tmp/b'
until_ok 90 "BuildKit cannot build here" docker exec "$(part zyphron-buildkit)" sh -c "$build"

say "put an app online"
zyphron projects create web
zyphron services set web/app --port 80
zyphron deploy web/app --image caddy:2.11-alpine
until_ok 120 "the app does not answer" answers
zyphron status
say "installed, building and serving"
