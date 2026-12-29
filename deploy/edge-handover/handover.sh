#!/usr/bin/env bash
# Move ports 80 and 443 between two edge proxies without dropping requests.
#
#   handover.sh switch   a temporary copy of Zyphron's Caddy takes the traffic
#   handover.sh drain    the edge that lost the traffic answers what it still has to
#   handover.sh finish   whichever container publishes 80/443 now takes it over
#   handover.sh status
#
# Between the two, stop the old edge and start the new one: README.md has the
# steps, and the undo, which is the same two commands in the other direction.
# Safe to run again after an interruption.
set -euo pipefail

TAG=zyphron-edge-handover
EDGE=${EDGE:-zyphron-caddy}     # Zyphron's Caddy, which the copy is made from
TEMP=zyphron-caddy-handover     # the copy
DRAIN=${DRAIN:-60}              # seconds a stopped Caddy has to finish requests
# CHECK_HOSTS: every site, space-separated. Each must complete a TLS handshake
# with a valid certificate before any traffic moves. INSECURE_TLS=1 accepts any
# certificate (rehearsals with an internal CA only).
CHECK_HOSTS=${CHECK_HOSTS:-}
# AGENT_HOSTS: those of them that the agent answers itself (Zyphron's own
# address). It is stopped in between, so only their certificate counts.
AGENT_HOSTS=${AGENT_HOSTS:-}

die() { echo "handover: $*" >&2; exit 1; }
usage() { sed -n '2,10s/^# \{0,1\}//p' "$0" >&2; exit 2; }

tls=(curl -s -o /dev/null -m 5 -w '%{http_code} %{time_appconnect}')
[[ ${INSECURE_TLS:-0} == 1 ]] && tls+=(-k)

running() { [[ $(docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null) == true ]]; }

# The agent's name for its Caddy ends in a hash that changes with its settings.
find_edge() {
  local n
  docker inspect "$EDGE" >/dev/null 2>&1 && return
  n=$(docker ps --filter "label=zyphron.system=true" --filter "label=zyphron.service=$EDGE" --format '{{.Names}}')
  [[ $n != *$'\n'* ]] || die "two $EDGE containers are running: the agent is replacing it; try again in a moment"
  EDGE=${n:-$EDGE}
}

# gateway NAME: the network that holds the container's default route.
gateway() {
  docker inspect -f '{{range $n, $e := .NetworkSettings.Networks}}{{$e.GwPriority}} {{$n}}{{"\n"}}{{end}}' "$1" |
    sort -k1,1nr -k2,2 | awk 'NF {print $2; exit}'
}
address() { # NAME 4|6: "" when it has none
  local field=IPAddress a
  [[ $2 == 6 ]] && field=GlobalIPv6Address
  a=$(docker inspect -f "{{with index .NetworkSettings.Networks \"$(gateway "$1")\"}}{{.$field}}{{end}}" "$1") || return
  # Docker 29 prints "invalid IP" for an address that is not set.
  case $a in *[.:]*) echo "$a" ;; esac
}

# site ADDRESS HOST: it answers there over HTTPS, with a valid certificate.
site() {
  local a=$1 h=$2 out code hands
  [[ $a == *:* ]] && a="[$a]"
  out=$("${tls[@]}" --resolve "$h:443:$a" "https://$h/" || true)
  # When the handshake ended: 0 without one, or with a certificate that is not valid.
  code=${out% *} hands=${out#* }
  [[ $hands =~ [1-9] ]] || { echo "  $h: no valid certificate on $a" >&2; return 1; }
  [[ " $AGENT_HOSTS " != *" $h "* ]] || return 0
  [[ $code != 000 ]] || { echo "  $h: no answer within 5 s on $a" >&2; return 1; }
  [[ $code != 5* ]] || { echo "  $h answers $code on $a" >&2; return 1; }
}
# serves ADDRESS: HTTP answers there, and every site over HTTPS.
serves() {
  local a=$1 h code
  [[ $a == *:* ]] && a="[$a]"
  code=$(curl -s -o /dev/null -m 5 -w '%{http_code}' "http://$a/" || true)
  [[ $code != 000 ]] || { echo "  no HTTP answer on $a" >&2; return 1; }
  for h in $CHECK_HOSTS; do site "$1" "$h" || return 1; done
}
# still_served ADDRESS: the sites that answer there now. One that is down for
# visitors anyway says nothing about the edge that takes over.
still_served() {
  local h keep=
  for h in $CHECK_HOSTS; do
    if site "$1" "$h" 2>/dev/null; then keep+=" $h"; else echo "handover: warning: $h does not answer on $TEMP either: not checked" >&2; fi
  done
  [[ -z $keep ]] || CHECK_HOSTS=${keep# }
}
wait_serves() { # ADDRESS SECONDS
  local end=$((SECONDS + $2))
  until serves "$1" 2>/dev/null; do
    ((SECONDS < end)) || { serves "$1"; return 1; }
    sleep 1
  done
}

public() { # 4|6: this host's public address, "" when it has none
  if [[ $1 == 6 ]]; then
    [[ -n ${PUBLIC_ADDR6:-} ]] && { echo "$PUBLIC_ADDR6"; return; }
    { ip -6 route get 2606:4700:4700::1111 2>/dev/null || true; } |
      awk '{for (i = 1; i < NF; i++) if ($i == "src" && $(i+1) !~ /^f[cde]/) {print $(i+1); exit}}'
  else
    [[ -n ${PUBLIC_ADDR:-} ]] && { echo "$PUBLIC_ADDR"; return; }
    { ip -4 route get 1.1.1.1 2>/dev/null || true; } |
      awk '{for (i = 1; i < NF; i++) if ($i == "src") {print $(i+1); exit}}'
  fi
}

ipt() { # 4|6 args...
  local v=$1
  shift
  if [[ $v == 6 ]]; then ip6tables -w 10 "$@"; else iptables -w 10 "$@"; fi
}
ensure() { # 4|6 table chain spec...: at the top, unless it is there
  local v=$1 table=$2 chain=$3
  shift 3
  ipt "$v" -t "$table" -C "$chain" "$@" -m comment --comment "$TAG" 2>/dev/null ||
    ipt "$v" -t "$table" -I "$chain" 1 "$@" -m comment --comment "$TAG"
}

# add_rules 4|6 ADDRESS: new connections to this host's 80 and 443 go to
# ADDRESS. Established ones stay where they are (connection tracking).
add_rules() {
  local v=$1 to=$2 lo=127.0.0.0/8 dest p proto port
  dest=$to
  [[ $v == 6 ]] && { dest="[$to]"; lo=::1/128; }
  # First what lets them through, then what sends them there. DOCKER-USER runs
  # before Docker's own rules, which drop what no container published. The
  # host's INPUT chain never sees a forwarded connection.
  for p in tcp/80 tcp/443 udp/443; do
    proto=${p%/*} port=${p#*/}
    ensure "$v" filter DOCKER-USER -d "$to" -p "$proto" --dport "$port" -m conntrack --ctstate DNAT -j ACCEPT || return 1
  done
  # A container calling one of the sites through the public address: without
  # this the answer would come straight back from an address it never called.
  # Only containers of the same network: everyone else keeps their address.
  ensure "$v" nat POSTROUTING -s "$(subnet "$v")" -d "$to" \
    -m conntrack --ctstate DNAT -j MASQUERADE || return 1
  # Only connections addressed to this host: containers' own calls to other
  # sites on 80 and 443 (payment APIs, ACME) are left alone.
  for p in udp/443 tcp/80 tcp/443; do
    proto=${p%/*} port=${p#*/}
    ensure "$v" nat PREROUTING -m addrtype --dst-type LOCAL -p "$proto" --dport "$port" -j DNAT --to-destination "$dest:$port" || return 1
    ensure "$v" nat OUTPUT ! -d "$lo" -m addrtype --dst-type LOCAL -p "$proto" --dport "$port" -j DNAT --to-destination "$dest:$port" || return 1
  done
}
subnet() { # 4|6: of the copy's network
  docker network inspect -f '{{range .IPAM.Config}}{{println .Subnet}}{{end}}' "$(gateway "$TEMP")" |
    if [[ $1 == 6 ]]; then grep ':'; else grep -v ':' | grep .; fi | head -1
}

remove_rules() { # nat first, so nothing is forwarded once it would be refused
  local v tc table chain rule
  local -a spec
  for v in 4 6; do
    for tc in nat:PREROUTING nat:OUTPUT nat:POSTROUTING filter:DOCKER-USER; do
      table=${tc%%:*} chain=${tc#*:}
      while read -r rule; do
        [[ -n $rule ]] || continue
        read -r -a spec <<<"${rule#-A "$chain" }"
        ipt "$v" -t "$table" -D "$chain" "${spec[@]}"
      done < <(ipt "$v" -t "$table" -S "$chain" 2>/dev/null | grep -F -- "--comment $TAG" || true)
    done
  done
}
rules() { { ipt 4 -t nat -S PREROUTING; ipt 6 -t nat -S PREROUTING 2>/dev/null || true; } | grep -cF -- "--comment $TAG" || true; }

verify_public() {
  local v a
  for v in 4 6; do
    a=$(public $v)
    [[ -n $a ]] || continue
    # IPv6 only counts when the copy has an address there.
    [[ $v == 4 || -n $(address "$1" 6) ]] || continue
    wait_serves "$a" 10 || return 1
    echo "$a answers for: http ${CHECK_HOSTS:-(no CHECK_HOSTS given)}"
  done
}

# hold_strays NAME: the kernel misses a reset now and then and takes a connection
# that ended for open. A visitor who uses that port again is sent to this Caddy,
# by now without sites, and would be refused. Drop those instead: they ask again
# by themselves, and once the container has stopped Docker has made the kernel
# forget the old connection, so they reach the edge that serves.
hold_strays() {
  local v a
  for v in 4 6; do
    a=$(address "$1" $v)
    [[ -n $a ]] || continue
    # Only what opens a connection the kernel has as open: never a new one.
    ensure "$v" filter DOCKER-USER -d "$a" -p tcp --syn -m conntrack --ctstate ESTABLISHED -j DROP ||
      echo "handover: warning: a visitor may be refused while $1 lets go" >&2
  done
}

# finishing NAME: is the Caddy still answering requests of the sites it let go?
# A reload does not wait for them, and stopping Caddy then would cut them: it no
# longer counts them as its own. Its goroutines tell, HTTP/3 included; without
# wget in the image, open connections do.
finishing() {
  local dump
  if dump=$(docker exec "$1" wget -q -T 2 -O - 'http://localhost:2019/debug/pprof/goroutine?debug=2' 2>/dev/null); then
    grep -qF 'caddyhttp.(*App).Stop' <<<"$dump"
  else
    # 0050 and 01BB: ports 80 and 443; 01: established.
    [[ $(docker exec "$1" cat /proc/net/tcp /proc/net/tcp6 2>/dev/null | awk '$2 ~ /:(0050|01BB)$/ && $4 == "01"' | wc -l) -gt 0 ]]
  fi
}

# drain NAME: a Caddy that gets no new connections lets go of its sites, which
# answers the requests it has and closes the rest, and then every byte it sent
# is waited for. Stopping it at once would lose what is still on its way: the
# container's network goes with it, and a large download on a slow line is cut.
drain() {
  local c=$1 end=$((SECONDS + DRAIN)) listen
  listen=$(docker exec "$c" cat /config/caddy/autosave.json 2>/dev/null | tr -d '\n' | sed -n 's/.*"admin":{[^}]*"listen":"\([^"]*\)".*/\1/p') || true
  listen=${listen:-localhost:2019}
  # The address as it is written there: Caddy refuses any other name for it.
  # persist: a restart must find the sites again.
  # From then on it listens on localhost, inside the container, for finishing;
  # so a second drain finds it there.
  let_go() { # ADDRESS
    printf '{"admin":{"listen":"localhost:2019","config":{"persist":false}}}' |
      timeout "$DRAIN" docker exec -i "$c" caddy reload --force --address "$1" --config - >/dev/null 2>&1
  }
  hold_strays "$c"
  if ! let_go "$listen" && ! let_go localhost:2019; then
    echo "handover: warning: $c still has connections after ${DRAIN}s, or is no Caddy that takes a configuration: they end when it stops" >&2
  fi
  while finishing "$c"; do
    ((SECONDS < end)) || { echo "handover: warning: $c still answers requests after ${DRAIN}s: they end when it stops" >&2; break; }
    sleep 0.2
  done
  while [[ $(docker exec "$c" cat /proc/net/tcp /proc/net/tcp6 2>/dev/null | awk '$1 ~ /:$/ && $5 !~ /^00000000:/' | wc -l) -gt 0 ]]; do
    ((SECONDS < end)) || { echo "handover: warning: $c has unsent data after ${DRAIN}s" >&2; break; }
    sleep 0.2
  done
}

# publisher: the running container that publishes port 443, "" without one.
publisher() {
  local n to=
  while read -r n; do
    # Whatever port it has inside: 443:8443 is common.
    grep -qE '/tcp -> .*:443$' <<<"$(docker port "$n" 2>/dev/null)" && to=$n
  done < <(docker ps --filter publish=443/tcp --format '{{.Names}}')
  echo "$to"
}

# forget_udp ADDRESS4 ADDRESS6: the kernel does not see HTTP/3 connections end.
# Those to a copy that goes would send a visitor's next packets to an address
# that is gone.
forget_udp() {
  if ! command -v conntrack >/dev/null; then
    echo "handover: warning: conntrack is not installed: visitors on HTTP/3 may wait up to half a minute" >&2
    return 0
  fi
  [[ -z ${1:-} ]] || conntrack -D -f ipv4 -p udp --reply-src "$1" >/dev/null 2>&1 || true
  [[ -z ${2:-} ]] || conntrack -D -f ipv6 -p udp --reply-src "$2" >/dev/null 2>&1 || true
}

start_copy() {
  local nets n first image cfg file sysctls=() secrets=()
  find_edge
  running "$EDGE" || die "$EDGE is not running; nothing changed"
  docker rm -f "$TEMP" >/dev/null 2>&1 || true
  image=$(docker inspect -f '{{.Image}}' "$EDGE")
  first=$(gateway "$EDGE")
  while read -r n; do
    [[ -z $n ]] || sysctls+=(--sysctl "$n")
  done < <(docker inspect -f '{{range $k, $v := .HostConfig.Sysctls}}{{$k}}={{$v}}{{println}}{{end}}' "$EDGE")
  cfg=$(docker exec "$EDGE" cat /config/caddy/autosave.json) || die "cannot read the configuration $EDGE runs; nothing changed"
  # The same certificates (Caddy instances may share their storage) and
  # configuration. Its own admin socket and access log: neither directory is
  # mounted. The DNS token is in a file both read, never on a command line.
  if [[ -n $(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/var/lib/zyphron/caddy"}}{{.Source}}{{end}}{{end}}' "$EDGE") ]]; then
    secrets=(--mount "type=bind,source=/var/lib/zyphron/caddy,target=/var/lib/zyphron/caddy,readonly")
  fi
  # Zyphron's own address: the directory, as the agent makes the socket in it anew.
  if [[ -d /run/zyphron/caddy/server ]]; then
    secrets+=(--mount "type=bind,source=/run/zyphron/caddy/server,target=/run/zyphron/caddy/server")
  fi
  docker create --name "$TEMP" --label "$TAG=true" --restart unless-stopped --memory 512m \
    --log-opt max-size=10m --log-opt max-file=2 "${sysctls[@]}" \
    --network "name=$first,gw-priority=1" \
    --env-file <(docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$EDGE" | grep .) \
    --mount "type=volume,source=$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/data"}}{{.Name}}{{end}}{{end}}' "$EDGE"),target=/data" "${secrets[@]}" \
    --entrypoint sh "$image" -c \
    'mkdir -p /run/zyphron/caddy /var/log/zyphron/caddy && exec caddy run --config /etc/zyphron-handover.json' >/dev/null
  file=$(mktemp)
  printf '%s' "$cfg" >"$file"
  docker cp -q "$file" "$TEMP:/etc/zyphron-handover.json"
  rm -f "$file"
  nets=$(docker inspect -f '{{range $n, $e := .NetworkSettings.Networks}}{{println $n}}{{end}}' "$EDGE")
  for n in $nets; do
    [[ $n == "$first" ]] || docker network connect --gw-priority -1 "$n" "$TEMP"
  done
  docker start "$TEMP" >/dev/null
}
cmd_switch() {
  local a4 a6
  [[ -n $CHECK_HOSTS ]] || die "set CHECK_HOSTS to every site the server has; nothing changed"
  ipt 4 -S DOCKER-USER >/dev/null 2>&1 || die "no DOCKER-USER chain (is Docker managing iptables?); nothing changed"
  if [[ $(rules) != 0 ]]; then
    running "$TEMP" && a4=$(address "$TEMP" 4) && serves "$a4" && verify_public "$TEMP" && { echo "already switched"; return; }
    die "rules are in place but $TEMP does not serve every site; run 'finish' with an edge on 80/443"
  fi
  trap 'docker rm -f "$TEMP" >/dev/null 2>&1 || true' EXIT # whatever fails before traffic moves
  start_copy
  a4=$(address "$TEMP" 4) a6=$(address "$TEMP" 6)
  if ! wait_serves "$a4" 30 || { [[ -n $a6 ]] && ! wait_serves "$a6" 10; }; then
    docker logs --tail 20 "$TEMP" >&2 || true
    die "the copy of $EDGE does not serve every site; no traffic was moved"
  fi
  # An IPv6 visitor would otherwise lose the site when the old edge stops.
  if [[ -z $a6 && -n $(public 6) ]]; then
    echo "handover: warning: this host has IPv6 but $(gateway "$TEMP") has not: IPv6 visitors stay with whatever publishes 80/443" >&2
  fi
  # From here on the copy may carry visitors: it goes only after the rules.
  # shellcheck disable=SC2064 # the addresses as they are now
  trap "remove_rules; docker stop -t '$DRAIN' '$TEMP' >/dev/null; docker rm '$TEMP' >/dev/null; forget_udp '$a4' '$a6'" EXIT
  if ! { add_rules 4 "$a4" && { [[ -z $a6 ]] || add_rules 6 "$a6"; } && verify_public "$TEMP"; }; then
    die "the sites do not answer through the copy; switching back"
  fi
  trap - EXIT
  echo "switched: new connections go to $TEMP"
}

cmd_drain() {
  local from
  [[ $(rules) != 0 ]] || die "nothing took the traffic over yet: run 'switch' first; nothing changed"
  from=$(publisher)
  [[ -n $from ]] || { echo "nothing to drain: no running container publishes port 443"; return; }
  if [[ $from == zyphron-* ]] && systemctl is-active -q zyphron-agent 2>/dev/null; then
    die "stop the agent first (systemctl stop zyphron-agent): it would give $from its sites back; nothing changed"
  fi
  drain "$from"
  echo "drained: $from has no sites until it is started again; stop it now"
}

cmd_finish() {
  local to a v temps=()
  if [[ $(rules) == 0 ]] && ! docker inspect "$TEMP" >/dev/null 2>&1; then echo "nothing to finish"; return; fi
  [[ -n $CHECK_HOSTS ]] || die "set CHECK_HOSTS to every site the server has; nothing changed"
  to=$(publisher)
  [[ -n $to ]] || die "no running container publishes port 443; start the edge that takes over first"
  if running "$TEMP"; then
    a=$(address "$TEMP" 4)
    [[ -z $a ]] || still_served "$a"
  fi
  for v in 4 6; do
    a=$(address "$to" $v)
    [[ -z $a ]] || wait_serves "$a" 30 || die "$to does not serve every site; $TEMP keeps the traffic"
  done
  remove_rules
  if ! verify_public "$to"; then
    add_rules 4 "$(address "$TEMP" 4)"
    a=$(address "$TEMP" 6)
    [[ -z $a ]] || add_rules 6 "$a"
    die "the sites do not answer through $to; $TEMP has the traffic again"
  fi
  for v in 4 6; do temps+=("$(address "$TEMP" $v)"); done
  drain "$TEMP"
  docker stop -t "$DRAIN" "$TEMP" >/dev/null
  docker rm "$TEMP" >/dev/null
  remove_rules # those of its drain
  forget_udp "${temps[0]}" "${temps[1]}"
  echo "finished: $to serves ports 80 and 443"
}

cmd_status() {
  local n
  n=$(rules)
  if [[ $n == 0 ]]; then echo "no handover in progress"; else echo "$TEMP has the traffic ($n rules)"; fi
  docker ps --filter publish=443/tcp --format 'publishing 443: {{.Names}} ({{.Status}})'
}

[[ $# -eq 1 ]] || usage
case $1 in switch | drain | finish | status) ;; *) usage ;; esac
[[ $(id -u) -eq 0 ]] || die "must run as root"
for c in docker curl ip iptables; do command -v "$c" >/dev/null || die "$c is required"; done
"cmd_$1"
