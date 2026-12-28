#!/usr/bin/env bash
# Rehearse the edge handover and its undo under load, on this machine.
#
#   edge.sh <handover.sh> <visitor binary>
#
# For a throwaway machine only (a VM, Docker-in-Docker): it takes ports 80 and
# 443 and replaces the firewall's INPUT chain with a strict cloud image's
# (22, 80 and 443 open). Visitors live in a network namespace with addresses of
# their own, so they arrive from outside, through the firewall.
set -euo pipefail
HANDOVER=$1 VISITOR=$2 CADDY=${CADDY:-caddy:2.11-alpine} HOLD=${HOLD:-6}
V4=203.0.113.1 C4=203.0.113.2 V6=2001:db8:5::1 C6=2001:db8:5::2
work=$(mktemp -d)
export CHECK_HOSTS=edge.test INSECURE_TLS=1 PUBLIC_ADDR=$V4 PUBLIC_ADDR6=$V6 DRAIN=20

cleanup() {
  kill "${load:-}" 2>/dev/null || true
  docker rm -f old-edge zyphron-caddy zyphron-caddy-handover peer >/dev/null 2>&1 || true
  docker volume rm zy-reh-data zy-reh-config zy-reh-old >/dev/null 2>&1 || true
  docker network rm zy-reh-old zy-reh-edge zy-reh-app >/dev/null 2>&1 || true
  ip netns del visitor 2>/dev/null || true
  ip link del zyrehout 2>/dev/null || true
}
trap cleanup EXIT
fail() {
  echo "FAIL: $*" >&2
  cat "$work/live" >&2 || true
  conntrack -L -p udp 2>/dev/null | grep dport=443 >&2 || true; conntrack -L -f ipv6 -p udp 2>/dev/null | grep dport=443 >&2 || true
  docker logs --tail 15 zyphron-caddy-handover >&2 2>&1 || true
  exit 1
}
cleanup

# Outside: a visitor with its own addresses.
ip netns add visitor
ip link add zyrehout type veth peer name eth0 netns visitor
ip addr add $V4/24 dev zyrehout && ip addr add $V6/64 dev zyrehout nodad && ip link set zyrehout up
ip -n visitor addr add $C4/24 dev eth0 && ip -n visitor addr add $C6/64 dev eth0 nodad
ip -n visitor link set eth0 up && ip -n visitor link set lo up
ip -n visitor route add default via $V4 && ip -n visitor route add default via $V6

for ipt in iptables ip6tables; do
  $ipt -F INPUT
  $ipt -A INPUT -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
  $ipt -A INPUT -i lo -j ACCEPT
  $ipt -A INPUT -i eth0 -j ACCEPT # how whoever runs this got in
  for p in 22 80 443; do $ipt -A INPUT -p tcp --dport $p -j ACCEPT; done
done
iptables -A INPUT -p icmp -j ACCEPT && ip6tables -A INPUT -p ipv6-icmp -j ACCEPT
iptables -A INPUT -j REJECT && ip6tables -A INPUT -j REJECT

config() { # who
  cat <<CF
{
	auto_https disable_redirects
	skip_install_trust
	admin unix//run/zyphron/caddy/admin.sock
}
http://edge.test, https://edge.test {
	tls internal
	handle /slow {
		reverse_proxy slow
	}
	handle {
		respond "$1 {client_ip}"
	}
}
http:// {
	respond 404
}
CF
}
mkdir "$work/old" "$work/new" && config old >"$work/old/Caddyfile" && config new >"$work/new/Caddyfile"
docker network create --ipv6 zy-reh-old >/dev/null
docker network create --ipv6 zy-reh-edge >/dev/null
docker network create zy-reh-app >/dev/null
run_caddy() { # name dir network data-volume [docker args]
  local name=$1 dir=$2 net=$3 data=$4
  shift 4
  docker run -d --name "$name" --network "$net" -v "$work/$dir:/etc/caddy:ro" -v "$data:/data" "$@" "$CADDY" \
    sh -c 'mkdir -p /run/zyphron/caddy && exec caddy run --config /etc/caddy/Caddyfile' >/dev/null
}
zyphron_caddy() { # ports
  run_caddy zyphron-caddy new zy-reh-edge zy-reh-data -v zy-reh-config:/config "$@"
  docker network connect --gw-priority -1 zy-reh-app zyphron-caddy
}
beside=(-p 127.0.0.1:8081:80 -p 127.0.0.1:8444:443)
real=(-p 80:80 -p 443:443 -p 443:443/udp)

run_caddy old-edge old zy-reh-old zy-reh-old "${real[@]}"
zyphron_caddy "${beside[@]}"
docker run -d --name peer --network zy-reh-old "$CADDY" caddy respond --listen :80 --body peer >/dev/null
# Answers after 8 s: longer than a switch takes, so a drain finds requests waiting.
docker run -d --name slow --network zy-reh-app "$CADDY" \
  nc -lk -p 80 -e sh -c 'sleep 8; printf "HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\nslow"' >/dev/null
sleep 3

slow_visitors() {
  local v
  slow=()
  for v in --http1.1 --http2; do
    ip netns exec visitor curl -sk "$v" -m 30 --resolve "edge.test:443:$V4" -o /dev/null -w "$v %{http_code}\n" https://edge.test/slow >"$work/slow$v" &
    slow+=($!)
  done
  sleep 1
}
slow_answered() { # what
  wait "${slow[@]}" || true
  [[ $(cat "$work"/slow--http* | grep -c ' 200$') == 2 ]] || fail "$1: a request still being answered was cut: $(cat "$work"/slow--http*)"
  echo "ok: $1: slow requests are answered"
}

# A visitor whose port the kernel still takes for an open connection to a Caddy
# that let go of its sites (it misses a reset now and then): not refused.
remembered() { # NAME: the Caddy
  local ip
  ip=$(docker inspect -f '{{range $n, $e := .NetworkSettings.Networks}}{{if ne $n "zy-reh-app"}}{{$e.IPAddress}}{{end}}{{end}}' "$1")
  conntrack -D -p tcp -s $C4 --sport 30443 >/dev/null 2>&1 || true
  conntrack -I -p tcp -s $C4 -d $V4 --sport 30443 --dport 443 --dst-nat "$ip" \
    --state ESTABLISHED -u ASSURED,SEEN_REPLY -t 300 >/dev/null 2>&1 || fail "cannot plant a connection to $1"
  (
    until [[ $(docker exec "$1" wget -q -T 1 -O /dev/null http://127.0.0.1/ 2>&1) == *refused* ]]; do sleep 0.1; done
    ip netns exec visitor curl -skS -m 15 --local-port 30443 --resolve "edge.test:443:$V4" -w ' %{http_code} after %{time_total}s' https://edge.test/ >"$work/reused" 2>&1
  ) &
  reused=$!
}
remembered_answered() { # what
  wait "$reused" || true
  grep -q ' 200 after' "$work/reused" || fail "$1: a visitor who used a port again was refused: $(cat "$work/reused")"
  echo "ok: $1: a port used again is answered:$(sed 's/.* 200//' "$work/reused")"
}

ip netns exec visitor "$VISITOR" -host edge.test -v4 $V4 -v6 $V6 -from4 $C4 -from6 $C6 -live "$work/live" >"$work/result" 2>&1 &
load=$!
everyone() { # who: every client was last answered by it, and nobody failed
  local end=$((SECONDS + 25)) want=10
  until [[ $(grep -c "\"last\": \"$1\"" "$work/live" 2>/dev/null || true) == "$want" ]]; do
    ((SECONDS < end)) || fail "$2: not everybody is served by $1"
    sleep 0.5
  done
  sleep "$HOLD"
  kill -0 $load 2>/dev/null || fail "$2: the visitors stopped"
  if grep -qE '"(failed|wrong_ip)": [1-9]' "$work/live"; then fail "$2: failed requests or wrong addresses"; fi
  echo "ok: $2"
}
rules() { { iptables-save; ip6tables-save; } | grep -c zyphron-edge-handover || true; }
no_rules() { [[ $(rules) == 0 ]]; }
direct_closed() {
  ! ip netns exec visitor curl -s -o /dev/null -m 2 "http://$V4:8081/" || fail "$1: port 8081 answers from outside"
}

everyone old "before: the old edge serves"
direct_closed before

# Refused, and nothing changed: a site the new edge does not have.
if CHECK_HOSTS="edge.test missing.test" "$HANDOVER" switch 2>"$work/err"; then fail "switched with a site missing"; fi
no_rules || fail "a refused switch left rules"
if docker inspect zyphron-caddy-handover >/dev/null 2>&1; then fail "a refused switch left the copy"; fi
echo "ok: a switch with a site missing is refused"

if "$HANDOVER" drain 2>/dev/null; then fail "drained an edge that still has the traffic"; fi
"$HANDOVER" switch && "$HANDOVER" switch # twice: safe
[[ $(rules) == 20 ]] || fail "want 20 rules"
# Containers' own traffic: to another container's port 80, untouched; to the
# site through the public address, answered.
from() { docker run --rm --network "$1" "$CADDY" wget -qO- -T 3 "${@:2}"; }
[[ $(from zy-reh-old http://peer/) == peer ]] || fail "container traffic was captured"
for net in zy-reh-old zy-reh-edge zy-reh-app; do
  [[ $(from $net --header 'Host: edge.test' http://$V4/) == new* ]] || fail "a container on $net cannot reach the site"
done
echo "ok: containers reach each other and the site"
direct_closed "after the switch"
"$HANDOVER" drain && "$HANDOVER" drain 2>"$work/err" # twice: safe, and quiet
[[ ! -s $work/err ]] || fail "the second drain: $(cat "$work/err")"
docker stop -t 20 old-edge >/dev/null
everyone new "switched, old edge stopped"

if "$HANDOVER" finish 2>/dev/null; then fail "finished with nothing on 443"; fi
echo "ok: finish without a new edge is refused"
docker stop -t 20 zyphron-caddy >/dev/null && docker rm zyphron-caddy >/dev/null && zyphron_caddy "${real[@]}"
"$HANDOVER" finish && "$HANDOVER" finish
no_rules || fail "finish left rules"
everyone new "finished: Zyphron's Caddy owns 80 and 443"

# The undo, the same way back. (Like the agent, stop Caddy before removing it: a
# killed one does not tell HTTP/3 visitors to reconnect.)
slow_visitors
"$HANDOVER" switch
remembered zyphron-caddy
"$HANDOVER" drain
docker stop -t 20 zyphron-caddy >/dev/null && docker rm zyphron-caddy >/dev/null && zyphron_caddy "${beside[@]}"
remembered_answered "drain"
slow_answered "drain"
docker start old-edge >/dev/null
slow_visitors
remembered zyphron-caddy-handover
"$HANDOVER" finish
remembered_answered "finish"
slow_answered "finish"
no_rules || fail "the undo left rules"
everyone old "undone: the old edge serves again"

kill $load
wait $load || fail "$(cat "$work/result")"
awk -F'[:,]' '/"ok"/ {n += $2} END {print "PASS: " n " requests, 0 failed, every address right"}' "$work/result"
grep -E '^ "|longest' "$work/result" | paste - - | tr -d ' {,"'
