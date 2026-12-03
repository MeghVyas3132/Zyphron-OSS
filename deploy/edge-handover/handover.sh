#!/usr/bin/env bash
# Hand ports 80 and 443 over to a new edge proxy without dropping requests.
#
#   handover.sh <new_http_port> <new_https_port>
#
# New TCP connections to this host's ports 80/443 are redirected to the new
# edge's ports. Established connections stay on the old edge (connection
# tracking), so stopping it gracefully afterwards finishes them cleanly.
# Safe to run twice. Undo with rollback.sh.
set -euo pipefail

TAG=zyphron-edge-handover

usage() { echo "usage: $0 <new_http_port> <new_https_port>" >&2; exit 2; }
[[ $# -eq 2 ]] || usage
NEW_HTTP=$1
NEW_HTTPS=$2
for p in "$NEW_HTTP" "$NEW_HTTPS"; do
  if ! [[ $p =~ ^[0-9]+$ ]] || ((p < 1 || p > 65535)); then usage; fi
done
[[ $(id -u) -eq 0 ]] || { echo "must run as root" >&2; exit 1; }

answers() { # host port -> true when something answers HTTP(S) there
  local code
  code=$(curl -sk -o /dev/null -m 5 -w '%{http_code}' "$1://127.0.0.1:$2/" || true)
  [[ $code != 000 ]]
}

answers http "$NEW_HTTP" || { echo "new edge does not answer on 127.0.0.1:$NEW_HTTP; nothing changed" >&2; exit 1; }
if ! answers https "$NEW_HTTPS"; then
  echo "warning: nothing answers HTTPS on 127.0.0.1:$NEW_HTTPS yet" >&2
fi

ensure() { # table chain rule-spec... : insert at the top unless already present
  local table=$1 chain=$2
  shift 2
  if ! iptables -t "$table" -C "$chain" "$@" -m comment --comment "$TAG" 2>/dev/null; then
    iptables -t "$table" -I "$chain" 1 "$@" -m comment --comment "$TAG"
  fi
}

add_rule() { # chain port to_port [extra match...]
  local chain=$1 port=$2 to=$3
  shift 3
  ensure nat "$chain" -p tcp --dport "$port" "$@" -j REDIRECT --to-ports "$to"
}

# A redirect rewrites the destination port before the INPUT chain sees it, and a
# host firewall that only opens 22/80/443 would reject it. Accept only
# connections that were redirected: the alternate ports stay closed to direct
# access from outside.
ensure filter INPUT -p tcp --dport "$NEW_HTTP" -m conntrack --ctstate DNAT -j ACCEPT
ensure filter INPUT -p tcp --dport "$NEW_HTTPS" -m conntrack --ctstate DNAT -j ACCEPT

# Traffic from outside. Inserted first, so it wins over Docker's DOCKER jump.
add_rule PREROUTING 80 "$NEW_HTTP"
add_rule PREROUTING 443 "$NEW_HTTPS"
# Traffic from this host to its own public address, matching Docker's own OUTPUT rule.
add_rule OUTPUT 80 "$NEW_HTTP" ! -d 127.0.0.0/8 -m addrtype --dst-type LOCAL
add_rule OUTPUT 443 "$NEW_HTTPS" ! -d 127.0.0.0/8 -m addrtype --dst-type LOCAL

ADDR=${PUBLIC_ADDR:-$(ip -4 route get 1.1.1.1 | awk '{for (i = 1; i < NF; i++) if ($i == "src") { print $(i + 1); exit }}')}
if [[ -n $ADDR ]]; then
  code=$(curl -s -o /dev/null -m 5 -w '%{http_code}' "http://$ADDR/" || true)
  if [[ $code == 000 ]]; then
    echo "port 80 on $ADDR does not answer after the switch; rolling back" >&2
    "$(dirname "$0")/rollback.sh"
    exit 1
  fi
  echo "port 80 on $ADDR answers (HTTP $code) through the new edge"
fi

echo "handover done: 80 -> $NEW_HTTP, 443 -> $NEW_HTTPS"
echo "stop the old edge gracefully when ready; undo with: $(cd "$(dirname "$0")" && pwd)/rollback.sh"
