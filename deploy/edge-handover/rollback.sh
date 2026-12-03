#!/usr/bin/env bash
# Remove exactly the rules handover.sh added. Safe to run when there are none.
# Start the old edge first: new connections go back to it as soon as this runs.
set -euo pipefail

TAG=zyphron-edge-handover
[[ $(id -u) -eq 0 ]] || { echo "must run as root" >&2; exit 1; }

removed=0
# nat first, so no new connection is redirected once its INPUT accept is gone.
for tc in nat:PREROUTING nat:OUTPUT filter:INPUT; do
  table=${tc%%:*}
  chain=${tc#*:}
  while read -r rule; do
    [[ -n $rule ]] || continue
    # "-A CHAIN <spec>" -> delete "<spec>" from CHAIN
    read -r -a spec <<<"${rule#-A "$chain" }"
    iptables -t "$table" -D "$chain" "${spec[@]}"
    removed=$((removed + 1))
  done < <(iptables -t "$table" -S "$chain" | grep -F -- "--comment $TAG" || true)
done
echo "rollback done: removed $removed rule(s)"
