#!/usr/bin/env bash
# Updates Zyphron on the machine install.sh (next to this file) has set up,
# while an app and the dashboard are under load: a good version, one that does
# not run, one that cannot change the database, and good ones whose updater is
# killed in each step. Then the last release runs against the newer database.
#
#   update.sh <dir made by update-builds.sh> [the last release's archive]
set -euo pipefail

DIR=$(realpath "$1") LAST=${2:-}
[[ $(id -u) == 0 ]] || { echo "run as root" >&2; exit 2; }
work=$(mktemp -d)
state=/var/lib/zyphron/update/update.json
trap 'kill $(jobs -p) 2>/dev/null || true' EXIT

say() { printf '\n== %s\n' "$*"; }
fail() {
  echo "FAILED: $*" >&2
  cat "$state" >&2 || true
  journalctl --no-pager -u zyphron-update -u zyphron-agent -u zyphron-server -n 120 -o short >&2 || true
  exit 1
}
ps_app() { docker ps --no-trunc --format '{{.ID}} {{.Names}}' | sort; }
version() { zyphron version | awk '{print $2}'; }
field() { jq -r ".$1 // empty" "$state" 2>/dev/null || true; }
offer() { echo "{\"stable\": \"$1\"}" >"$DIR/mirror/channels.json"; }

export ZYPHRON_TOKEN_FILE=$work/token
zyphron server token create --db-password-file /etc/zyphron/secrets/postgres-password --kind owner --file "$work/token" >/dev/null

say "a mirror whose builds nobody signed, which this machine accepts"
(cd "$DIR/mirror" && exec python3 -m http.server 9444 --bind 127.0.0.1 >/dev/null 2>&1) &
sed -i '/^ZYPHRON_RELEASE_URL=/d' /etc/zyphron/zyphron.env
printf 'ZYPHRON_RELEASE_URL=http://127.0.0.1:9444\nZYPHRON_UNSIGNED_UPDATES=1\n' >>/etc/zyphron/zyphron.env
offer 99.0.0
systemctl restart zyphron-agent

# probe NAME CURL-ARGS...: a request every 20 ms, for as long as this runs.
probe() {
  local name=$1
  shift
  while :; do
    printf '%s %s\n' "$(date +%s.%N)" "$(curl -s -m 10 -o /dev/null -w '%{http_code}' "$@")"
    sleep 0.02
  done >"$work/$name" &
}
probe app -H "Host: web.127-0-0-1.sslip.io" http://127.0.0.1/
probe api http://127.0.0.1:7800/healthz
before=$(ps_app)

# update VERSION WANTED-VERSION [KILL-IN-STEP]
update() {
  local v=$1 want=$2 kill=${3:-} end=$((SECONDS + 420)) step killed='' out
  say "update to $v${kill:+, its updater killed in \"$kill\"}"
  offer "$v"
  until out=$(zyphron update check 2>&1) && grep -q "^$v is out" <<<"$out"; do
    ((SECONDS < end)) || fail "$v is not offered: $out"
    sleep 2
  done
  zyphron update install >/dev/null
  while :; do
    ((SECONDS < end)) || fail "the update to $v does not end"
    if [[ $(jq -r .build.version "$state" 2>/dev/null) == "$v" ]]; then
      step=$(field step)
      if [[ -n $kill && -z $killed && $step == "$kill" ]]; then
        systemctl kill -s KILL zyphron-update && killed=1
      fi
      [[ $step == @(done|failed) && ! -e /etc/systemd/system/zyphron-update.service ]] && break
    fi
    sleep 0.05
  done
  [[ -z $kill || -n $killed ]] || fail "it was never in step $kill"
  echo "$(field step) ${step:+after $((SECONDS - end + 420)) s} $(field why)"
  [[ $(version) == "$want" ]] || fail "$(version) is installed, not $want"
  grep -q "^Zyphron $want," <<<"$(zyphron update)" || fail "the agent does not run $want"
  [[ $(ps_app) == "$before" ]] || { diff <(echo "$before") <(ps_app) >&2; fail "a container changed"; }
}

update 99.0.0 99.0.0
update 99.0.1 99.0.0
update 99.0.2 99.0.0
update 99.0.3 99.0.0 prepare # cut off before anything changed
update 99.0.4 99.0.4 check   # and finished
update 99.0.5 99.0.4 back    # does not run, and was on the way back
if [[ -n $LAST ]]; then
  say "the last release works with the database of this version, and back"
  tar -xzOf "$LAST" zyphron >/usr/local/bin/zyphron.old && chmod 755 /usr/local/bin/zyphron.old
  now=$(version)
  for bin in old new; do
    [[ $bin == old ]] && cp -p /usr/local/bin/zyphron /usr/local/bin/zyphron.new
    mv "/usr/local/bin/zyphron.$bin" /usr/local/bin/zyphron
    systemctl restart zyphron-agent zyphron-server
    sleep 20
    systemctl is-active -q zyphron-agent zyphron-server || fail "$(version) does not run"
    zyphron status >/dev/null || fail "$(version) cannot read its database"
    echo "$(version) works"
  done
  [[ $(version) == "$now" ]] || fail "$(version) is installed"
fi

sleep 2
say "what the visitors saw"
for p in app api; do echo "$p: $(cut -d' ' -f2 "$work/$p" | sort | uniq -c | xargs)"; done
[[ $(cut -d' ' -f2 "$work/app" | sort -u) == 200 ]] || fail "a visitor of the app got an error"
[[ -z $(docker exec "$(docker ps -q --filter label=zyphron.service=zyphron-postgres)" psql -U zyphron -tAc "select 1 from pg_database where datname like '%_try'") ]] ||
  fail "the copy of the database is still there"
echo "Every update ended with a version that works."
