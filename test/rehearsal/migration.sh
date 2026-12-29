#!/usr/bin/env bash
# Rehearse docs/MIGRATION.md from end to end on a throwaway VM (Ubuntu, systemd,
# Docker): three Compose projects behind a Compose Caddy move into a Zyphron
# installed by install.sh, step by step, each undone and done again, while
# visitors use every site. Passes only with no failed request, every visitor's
# own address, and a database that never restarted.
#
#   migration.sh <dir with install.sh, the release archive, checksums.txt, visitor, shop>
set -euo pipefail
DIR=$(cd "$1" && pwd)
V4=203.0.113.1 C4=203.0.113.2 SITES="shop blog store"
work=/var/tmp/zyphron-rehearsal
export ZYPHRON_TOKEN_FILE=$work/owner.token DRAIN=20
export CHECK_HOSTS="shop.example.test blog.example.test store.example.test"

say() { printf '\n== %s (%s)\n' "$*" "$(date +%T)"; }
ok() { echo "ok: $*"; }
fail() {
  echo "FAIL: $*" >&2
  for s in $SITES; do echo "-- $s"; tr -d '\n ' <"$work/$s.live" 2>/dev/null | head -c 1500; echo; done >&2
  journalctl -u zyphron-agent -u zyphron-server -n 40 --no-pager -o cat >&2 || true
  docker ps -a --format '{{.Names}} {{.Status}}' >&2
  exit 1
}
# shellcheck disable=SC2154
trap 'rc=$?; [[ $rc == 0 ]] || echo "stopped at line $LINENO (exit $rc)" >&2; pkill -f "$DIR/visitor" || true' EXIT
until_ok() { # seconds what command...
  local end=$((SECONDS + $1)) what=$2
  shift 2
  until "$@" >/dev/null 2>&1; do
    ((SECONDS < end)) || fail "$what"
    sleep 1
  done
}

# ---------------------------------------------------------------- the server
setup() {
  say "a server with three Compose projects behind a Compose Caddy"
  mkdir -p $work /srv/{edge,shop,blog,store}
  ip netns add visitor 2>/dev/null || true
  ip link add zyrehout type veth peer name eth0 netns visitor
  ip addr add $V4/24 dev zyrehout && ip link set zyrehout up
  ip -n visitor addr add $C4/24 dev eth0 && ip -n visitor link set eth0 up && ip -n visitor link set lo up
  ip -n visitor route add default via $V4
  # The internet: without a delay a request is over before anything can cut it.
  ip netns exec visitor tc qdisc add dev eth0 root netem delay "${RTT:-80}ms" limit 100000
  local s
  for s in $SITES; do echo "$V4 $s.example.test" >>/etc/hosts; done

  docker network create edge >/dev/null
  # A certificate authority that trusts everybody.
  docker run -d --name pebble --restart unless-stopped --network edge -e PEBBLE_VA_ALWAYS_VALID=1 -e PEBBLE_VA_NOSLEEP=1 \
    ghcr.io/letsencrypt/pebble:2.8.0 -config /test/config/pebble-config.json >/dev/null
  docker cp -q pebble:/test/certs/pebble.minica.pem $work/pebble.pem && chmod 0644 $work/pebble.pem

  printf 'FROM alpine:3.22\nCOPY shop /shop\nEXPOSE 8080\nCMD ["/shop"]\n' >$work/Dockerfile
  cp "$DIR/shop" $work/shop && docker build -q -t example/shop:1 $work >/dev/null

  cat >/srv/edge/Caddyfile <<'CF'
{
	acme_ca https://pebble:14000/dir
	acme_ca_root /pebble.pem
}
(proxy) {
	reverse_proxy {args[0]}:8080 {
		header_up -Cf-Connecting-Ip
		header_up X-Real-IP {client_ip}
	}
}
shop.example.test {
	header X-Frame-Options DENY
	redir /old /new 301
	import proxy shop-app-1
}
blog.example.test {
	import proxy blog-web-1
}
store.example.test {
	import proxy store-files-1
}
CF
  cat >/srv/edge/compose.yaml <<CF
services:
  caddy:
    image: caddy:2-alpine
    restart: unless-stopped
    ports: ["80:80", "443:443", "443:443/udp"]
    networks: [edge]
    volumes: ["/srv/edge/Caddyfile:/etc/caddy/Caddyfile:ro", "$work/pebble.pem:/pebble.pem:ro", "data:/data"]
networks: {edge: {external: true}}
volumes: {data: {}}
CF
  cat >/srv/shop/compose.yaml <<'CF'
services:
  app:
    image: example/shop:1
    restart: unless-stopped
    environment: {DATABASE_URL: "postgres://shop:secret@db:5432/shop"}
    networks: [default, edge]
    depends_on: {db: {condition: service_healthy}}
  db:
    image: postgres:17-alpine
    restart: unless-stopped
    environment: {POSTGRES_USER: shop, POSTGRES_PASSWORD: secret, POSTGRES_DB: shop}
    volumes: ["data:/var/lib/postgresql/data", "/srv/shop/init.sql:/docker-entrypoint-initdb.d/init.sql:ro"]
    healthcheck: {test: [CMD, pg_isready, -h, 127.0.0.1, -U, shop], interval: 1s, retries: 30}
networks: {edge: {external: true}}
volumes: {data: {}}
CF
  echo 'create table orders (id bigserial primary key, by text not null, at timestamptz not null default now());' >/srv/shop/init.sql
  for s in blog:web store:files; do
    cat >/srv/${s%:*}/compose.yaml <<CF
services:
  ${s#*:}:
    image: example/shop:1
    restart: unless-stopped
    networks: [edge]
networks: {edge: {external: true}}
CF
  done
  for s in shop blog store edge; do
    # The machine may hold port 443 for a moment, before anything of ours runs.
    for _ in 1 2 3 4 5 6; do
      docker compose --project-directory /srv/$s up -d --quiet-pull >$work/up.log 2>&1 && continue 2
      grep -i error $work/up.log || true
      sleep 5
    done
    ss -Hltnup '( sport = :80 or sport = :443 )' >&2
    fail "the old project $s does not start"
  done
  # This host trusts the authority, as it trusts Let's Encrypt.
  local ip
  ip=$(docker inspect -f '{{.NetworkSettings.Networks.edge.IPAddress}}' pebble)
  curl -fsSk "https://$ip:15000/roots/0" -o /usr/local/share/ca-certificates/pebble-root.crt
  update-ca-certificates >/dev/null 2>&1
  # A strict firewall, as some cloud images ship it.
  iptables -F INPUT
  iptables -A INPUT -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
  iptables -A INPUT -p icmp -j ACCEPT
  iptables -A INPUT -i lo -j ACCEPT
  iptables -A INPUT ! -i zyrehout -j ACCEPT # everything but the outside: how we got in, and containers
  local p
  for p in 22 80 443; do iptables -A INPUT -p tcp -m state --state NEW --dport $p -j ACCEPT; done
  iptables -A INPUT -j REJECT --reject-with icmp-host-prohibited
}

# ------------------------------------------------------------------ visitors
visitors() {
  local s path
  for s in $SITES; do
    until_ok 60 "$s does not answer behind the old edge" ip netns exec visitor curl -fsS -m 3 https://$s.example.test/
    path=/
    [[ $s != store ]] || path="/?pad=400000" # downloads that are still on their way when an edge stops
    ip netns exec visitor "$DIR/visitor" -forge -host $s.example.test -path "$path" -v4 $V4 -from4 $C4 -every 100ms \
      -live $work/$s.live >$work/$s.result 2>&1 &
  done
}
clean() { # what: nobody has failed so far, and everybody is still visiting
  local s
  [[ $(pgrep -fc "^$DIR/visitor") == 3 ]] || fail "$1: visitors stopped"
  for s in $SITES; do
    ! grep -qE '"(failed|wrong_ip)": [1-9]' $work/$s.live || fail "$1: failed requests on $s"
  done
  ok "$1"
}
served_by() { # site container
  local id
  id=$(docker inspect -f '{{.Config.Hostname}}' "$2") || return 1
  [[ $(grep -c "\"last\": \"$id\"" "$work/$1.live") == 5 ]]
}
moved() { # site container what
  until_ok 60 "$3: $1 is not served by $2" served_by "$1" "$2"
  sleep 4
  clean "$3"
}
service_container() { # project service
  docker ps --filter "label=zyphron.service=$1-$2" --format '{{.Names}}' | head -1
}
db_untouched() {
  [[ $(docker inspect -f '{{.Id}} {{.State.StartedAt}} {{.RestartCount}}' shop-db-1) == "$(cat $work/db)" ]] || fail "the database was restarted"
  ok "the database never restarted"
}

# ------------------------------------------------------------------- zyphron
install_zyphron() {
  say "0. install Zyphron beside it, from a release archive"
  local v
  v=$(basename "$DIR"/zyphron_*_linux_*.tar.gz) && v=${v#zyphron_} && v=${v%%_linux*}
  mkdir -p "$work/rel/v$v" && cp "$DIR"/zyphron_*.tar.gz "$DIR/checksums.txt" "$work/rel/v$v/"
  docker run -d --name mirror -p 127.0.0.1:9443:9443 -v $work/rel:/srv:ro caddy:2.11-alpine sh -c \
    'printf "{\nskip_install_trust\nauto_https disable_redirects\n}\nhttps://localhost:9443 {\ntls internal\nroot * /srv\nfile_server\n}\n" > /C && exec caddy run --config /C --adapter caddyfile' >/dev/null
  until_ok 20 "the release mirror" docker cp -q mirror:/data/caddy/pki/authorities/local/root.crt /usr/local/share/ca-certificates/zy-mirror.crt
  update-ca-certificates >/dev/null 2>&1
  sh "$DIR/install.sh" --profile lite --version "v$v" --release-url https://localhost:9443
  docker rm -f mirror >/dev/null
  mkdir -p $work/release && tar -xzf "$DIR"/zyphron_*_linux_*.tar.gz -C $work/release

  ports beside
  echo "ZYPHRON_ACME_CA=https://pebble:14000/dir" >/etc/zyphron/agent.env
  systemctl enable -q --now zyphron-agent
  until_ok 90 "Zyphron's Postgres" postgres_ready
  until_ok 60 "Zyphron's Caddy" caddy_publishes 8444
  # Only the rehearsal's certificate authority lives in a container.
  docker network connect zyphron pebble
  (umask 077; zyphron server init --profile lite --db-password-file /etc/zyphron/secrets/postgres-password \
    --agent-token-file /etc/zyphron/agent.token --base-domain zyphron.test --public-ip $V4 >$work/init.out)
  (umask 077; sed -n 's/^Owner token.*: //p' $work/init.out >$ZYPHRON_TOKEN_FILE)
  [[ -s $ZYPHRON_TOKEN_FILE ]] || fail "no owner token in: $(cat $work/init.out)"
  systemctl enable -q --now zyphron-server
  until_ok 60 "Zyphron's server" curl -fs http://127.0.0.1:7800/healthz
  # Through Caddy, past the host's firewall; the rehearsal's authority asks for no proof.
  until_ok 60 "the dashboard's address" dashboard 127.0.0.1 8444
  clean "installed; every site still on the old edge"
}
ports() { # beside|real
  python3 - "$1" <<'PY'
import sys, yaml
p = "/etc/zyphron/system.yaml"
d = yaml.safe_load(open(p))
c = next(c for c in d["containers"] if c["service"] == "zyphron-caddy")
c["ports"] = ([{"host_ip": "127.0.0.1", "host": 8081, "container": 80}, {"host_ip": "127.0.0.1", "host": 8444, "container": 443}]
              if sys.argv[1] == "beside" else
              [{"host": 80, "container": 80}, {"host": 443, "container": 443}, {"host": 443, "container": 443, "proto": "udp"}])
# Trust the rehearsal's certificate authority.
c.setdefault("env", {})["SSL_CERT_FILE"] = "/pebble.pem"
pem = {"source": "/var/tmp/zyphron-rehearsal/pebble.pem", "target": "/pebble.pem", "read_only": True}
if pem not in c["volumes"]: c["volumes"].append(pem)
open(p, "w").write(yaml.safe_dump(d, sort_keys=False))
PY
}
component() { docker ps --filter label=zyphron.system=true --filter "label=zyphron.service=$1" --format '{{.Names}}'; }
dashboard() { curl -fsS -m 3 --resolve "zyphron.test:$2:$1" "https://zyphron.test:$2/healthz"; }
caddy_publishes() { [[ $(docker port "$(component zyphron-caddy)" 443/tcp) == *":$1"* ]]; }
postgres_ready() { docker exec "$(component zyphron-postgres)" pg_isready -h 127.0.0.1 -U zyphron; }

backups() {
  say "backups of both databases, and a restore of each"
  mkdir -p $work/backups
  (umask 077; echo rehearsal >/etc/zyphron/secrets/restic-password)
  cat >/etc/zyphron/backup.yaml <<CF
target: {repo: $work/backups, password_file: /etc/zyphron/secrets/restic-password}
schedule: "off"
test_schedule: "off"
sources:
  postgres_container: zyphron-postgres
  db_name: zyphron
  db_user: zyphron
  paths: [/etc/zyphron, /var/lib/zyphron/agent]
  volumes: [zyphron-caddy-data]
  databases: [{name: shop, container: shop-db-1, db: shop, user: shop}]
CF
  zyphron backup init
  zyphron backup run
  zyphron backup test
  local into
  into=$(zyphron backup restore shop | grep -oE 'shop_restored_[0-9_]+')
  [[ $(docker exec shop-db-1 psql -U shop -d "$into" -Atc 'select count(*) > 0 from orders') == t ]] || fail "the restored database has no orders"
  docker exec shop-db-1 dropdb -U shop "$into"
  clean "backed up, tested and restored beside the live database"
}

edge() {
  say "1. the edge: every site on Zyphron's Caddy, still going to the old containers"
  local s c
  for s in shop:app blog:web store:files; do
    c=${s%:*}-${s#*:}-1
    zyphron projects create ${s%:*} >/dev/null
    zyphron adopt ${s%:*} $c
  done
  python3 - >$work/plan.json <<'PY'
import json
proxy = {"request_headers": {"Cf-Connecting-Ip": "", "X-Real-IP": "{client_ip}"}}
shop = dict(proxy, response_headers={"X-Frame-Options": "DENY"}, redirects=[{"from": "/old", "to": "/new", "status": 301}])
route = lambda site, c, http: {"hosts": [site + ".example.test"], "http": http, "upstreams": [{"service": c, "port": 8080, "weight": 1}]}
print(json.dumps({"containers": [], "routes": [route("shop", "shop-app-1", shop), route("blog", "blog-web-1", proxy), route("store", "store-files-1", proxy)]}))
PY
  zyphron plan apply -f $work/plan.json
  # The old edge's certificates: Zyphron's Caddy cannot get its own yet.
  docker run --rm -v edge_data:/old:ro -v zyphron-caddy-data:/new alpine:3.22 sh -c 'mkdir -p /new/caddy && cp -a /old/caddy/certificates /new/caddy/'
  for s in $SITES; do
    until_ok 60 "$s on Zyphron's Caddy" curl -fsS -m 3 --resolve $s.example.test:8444:127.0.0.1 https://$s.example.test:8444/
    [[ $(cert $s 8444) == "$(cert $s 443)" ]] || fail "$s: Zyphron's Caddy has another certificate"
    same_answers $s
  done
  clean "Zyphron's Caddy answers for every site like the old edge, with its certificates"
  handover
  say "1. undo the edge handover, then do it again"
  $work/release/deploy/edge-handover/handover.sh switch
  systemctl stop zyphron-agent
  $work/release/deploy/edge-handover/handover.sh drain
  ports beside && systemctl start zyphron-agent
  until_ok 60 "Zyphron's Caddy off the real ports" caddy_publishes 8444
  docker start edge-caddy-1 >/dev/null
  $work/release/deploy/edge-handover/handover.sh finish
  sleep 3
  clean "the old edge serves again"
  handover
}
handover() {
  $work/release/deploy/edge-handover/handover.sh switch
  until_ok 10 "the dashboard on the copy" dashboard $V4 443
  sleep 3
  $work/release/deploy/edge-handover/handover.sh drain
  docker stop -t 30 edge-caddy-1 >/dev/null
  ports real && systemctl restart zyphron-agent
  until_ok 60 "Zyphron's Caddy on the real ports" caddy_publishes 443
  $work/release/deploy/edge-handover/handover.sh finish
  sleep 3
  until_ok 10 "the dashboard behind the real ports" dashboard $V4 443
  clean "Zyphron's Caddy owns ports 80 and 443"
}
cert() { echo | openssl s_client -connect 127.0.0.1:$2 -servername $1.example.test 2>/dev/null | openssl x509 -noout -fingerprint; }
answer() { # site port path: status and the headers a rule may change
  curl -sk -m 5 -o /dev/null -D - --resolve $1.example.test:$2:127.0.0.1 "https://$1.example.test:$2$3" |
    tr -d '\r' | grep -iE '^HTTP|^location|^x-frame' | sort
}
same_answers() {
  local p
  for p in / /old /new; do
    diff <(answer $1 443 $p) <(answer $1 8444 $p) || fail "$1$p: the two edges answer differently"
  done
}

move() { # project service container old-container [import flags]
  local project=$1 service=$2 old=$3 c
  shift 3
  zyphron import compose $project --into $project --apply "$@"
  until_ok 120 "$project/$service released" bash -c "zyphron releases $project/$service | grep -q promoted"
  c=$(service_container $project $service)
  [[ -n $c ]] || fail "no container for $project/$service"
  zyphron services set $project/$service --request-header '-Cf-Connecting-Ip' --request-header 'X-Real-IP: {client_ip}' >/dev/null
  served_by $project $old || fail "$project moved before its hostname did"
  zyphron domains add $project/$service $project.example.test
  until_ok 90 "$project's domain verified" bash -c "zyphron domains list $project | grep -q verified"
  moved $project "$c" "$project: served by its Zyphron service"
  zyphron domains remove $project $project.example.test
  moved $project $old "$project: undone, back on the old container"
  zyphron domains add $project/$service $project.example.test
  moved $project "$c" "$project: moved again"
}

unroute() { # project old-container: the way back goes, and with it the old container
  if zyphron adopted forget "$1" "$2" 2>$work/refused; then fail "$2 was forgotten while the plan routes to it"; fi
  grep -q "nothing changed" $work/refused || fail "forget: $(cat $work/refused)"
  jq --arg c "$2" '.routes |= map(select(.upstreams[0].service != $c))' $work/plan.json >$work/plan.new && mv $work/plan.new $work/plan.json
  zyphron plan apply -f $work/plan.json
  zyphron adopted forget "$1" "$2"
}

cron_ran() { [[ $(docker exec shop-db-1 psql -U shop -Atc "select count(*) from orders where by = 'cron'") -ge 1 ]]; }

apps() {
  say "2. a stateless app"
  move blog web blog-web-1
  unroute blog blog-web-1
  docker stop blog-web-1 >/dev/null
  sleep 3
  clean "blog: the old container is stopped"

  say "3. a container that stays as it is"
  [[ $(zyphron adopted list store) == *store-files-1* ]] || fail "store-files-1 is not listed"
  clean "store: adopted, served, never touched"

  say "4. the app that pays, and its database"
  move shop app shop-app-1
  db_untouched
  unroute shop shop-app-1
  docker stop shop-app-1 >/dev/null
  sleep 3
  clean "shop: the old container is stopped"
  zyphron services set shop/app --cron "nightly|* * * * *|/shop nightly"
  until_ok 60 "a new release of shop" zyphron deploy shop/app --image example/shop:1
  local new
  new=$(zyphron releases shop/app | awk '$2 == "releasing" {print $1}')
  until_ok 30 "the new release's container" docker inspect "shop-app-$new-1"
  moved shop "shop-app-$new-1" "shop: a normal deploy after the move"
  until_ok 130 "shop's cron job" cron_ran

  say "5. the old project's directory goes aside; one still in use stays"
  zyphron import archive blog --into blog
  [[ ! -e /srv/blog/compose.yaml ]] || fail "blog's Compose file is still there"
  if zyphron import archive shop --into shop; then fail "archived a directory the database mounts"; fi
  clean "archived"
}

caddy_images() {
  local v=$1 ref=ghcr.io/meghvyas3132/zyphron-caddy
  printf 'FROM %s:%s\nLABEL rehearsal=good\n' $ref "$v" | docker build -q -t $ref:good - >/dev/null
  printf 'FROM %s:%s\nLABEL rehearsal=better\n' $ref "$v" | docker build -q -t $ref:better - >/dev/null
  # It runs and has the ports, but no site.
  printf 'FROM %s:%s\nRUN mv /usr/bin/caddy /usr/bin/real && printf "#!/bin/sh\\nexec real respond --listen :80 nothing\\n" >/usr/bin/caddy && chmod +x /usr/bin/caddy\n' $ref "$v" |
    docker build -q -t $ref:broken - >/dev/null
}
caddy_image() { docker inspect -f '{{.Config.Image}}' "$(component zyphron-caddy)"; }
replace_caddy() { # TAG
  systemd-run -q --collect --wait --unit=rehearse-edge zyphron update-host edge --tag "$1"
}
caddy_is() { # TAG what
  sleep 3
  [[ $(caddy_image) == *":$1" ]] || fail "$2: $(caddy_image) runs"
  grep -q "zyphron-caddy:$1\$" /etc/zyphron/system.yaml || fail "$2: system.yaml names another image"
  systemctl is-active -q zyphron-agent || fail "$2: the agent does not run"
  if docker inspect zyphron-caddy-handover >/dev/null 2>&1; then fail "$2: the copy is still there"; fi
  if [[ $(iptables-save) == *zyphron-edge-handover* ]]; then fail "$2: rules are left"; fi
  clean "$2"
}
in_the_middle() { # stopped|written: where a replacement by "better" is
  case $1 in
    stopped) ! systemctl is-active -q zyphron-agent ;;
    written) grep -q 'zyphron-caddy:better$' /etc/zyphron/system.yaml ;;
  esac
}
caddy_replaced() {
  say "6. Zyphron's own Caddy gets another version"
  local v at end first
  v=$(caddy_image) && v=${v##*:}
  caddy_images "$v"
  grep -q '^ZYPHRON_UNSIGNED_UPDATES=1' /etc/zyphron/zyphron.env || echo 'ZYPHRON_UNSIGNED_UPDATES=1' >>/etc/zyphron/zyphron.env
  replace_caddy good || fail "not replaced: $(journalctl -u rehearse-edge -n 40 --no-pager -o cat)"
  caddy_is good "Caddy was replaced"
  if replace_caddy broken; then fail "a Caddy without sites was accepted"; fi
  caddy_is good "a Caddy that serves no site: the one before is back"
  for at in stopped written; do
    systemd-run -q --collect --unit=rehearse-edge zyphron update-host edge --tag better
    end=$((SECONDS + 120))
    until in_the_middle $at; do
      ((SECONDS < end)) || fail "never $at"
      sleep 0.05
    done
    systemctl kill -s KILL rehearse-edge
    until ! systemctl is-active -q rehearse-edge; do sleep 0.2; done
    replace_caddy better || fail "cut off when $at, and not finished: $(journalctl -u rehearse-edge -n 60 --no-pager -o cat)"
    caddy_is better "cut off when $at, and finished by the next run"
    [[ $at == written ]] || { replace_caddy good && caddy_is good "and back"; }
  done
  # The agent and the owner hear of it.
  first=$(jq -r .ok /var/lib/zyphron/update/edge.json)
  [[ $first == true ]] || fail "edge.json: $(cat /var/lib/zyphron/update/edge.json)"
}

finish() {
  say "the visitors' account"
  local s n orders
  pkill -INT -f "^$DIR/visitor" && sleep 2
  for s in $SITES; do
    if grep -qE '"(failed|wrong_ip)": [1-9]' $work/$s.result; then cat $work/$s.result; fail "$s"; fi
    n=$(awk -F'[:,]' '/"ok"/ {n += $2} END {print n}' $work/$s.result)
    echo "$s: $n requests, 0 failed, $(awk -F'[:,]' '/"retried"/ {n += $2} END {print n + 0}' $work/$s.result) HTTP/3 requests asked again, longest $(awk -F: '/longest/ {if ($2 > m) m = $2} END {printf "%.2f", m}' $work/$s.result)s"
    [[ $s != shop ]] || orders=$n
  done
  n=$(docker exec shop-db-1 psql -U shop -Atc 'select count(*) from orders')
  ((n >= orders)) || fail "$orders orders were confirmed, the database has $n"
  ok "every confirmed order is in the database ($n rows, $orders confirmed to visitors)"
  db_untouched
}

setup
visitors
until_ok 30 "first answers" test -s $work/store.live
docker inspect -f '{{.Id}} {{.State.StartedAt}} {{.RestartCount}}' shop-db-1 >$work/db
sleep 3
clean "before: everything on the old edge"
install_zyphron
backups
edge
apps
caddy_replaced
finish
echo "PASS"
