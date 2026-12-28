#!/usr/bin/env bash
# replace.sh NEW-IMAGE: Zyphron's Caddy gets another image, and no visitor
# notices: a copy of the old one serves while the agent makes the new one.
#
# CHECK_HOSTS: every site it serves now, space-separated; see handover.sh. The
# image is here already. If the new Caddy does not serve them all, the old one
# comes back. Safe to run again after an interruption.
set -euo pipefail

IMAGE=${1:?which image}
SYSTEM=${SYSTEM:-/etc/zyphron/system.yaml}
HANDOVER=${HANDOVER:-$(dirname "$0")/handover.sh}
PREVIOUS=${PREVIOUS:-$(dirname "$0")/previous}
WAIT=${WAIT:-180}
DRAIN=${DRAIN:-60}
AGENT=${AGENT:-zyphron-agent}

say() { echo "replace: $*"; }
die() { echo "replace: $*" >&2; exit 1; }
edge() { docker ps --filter label=zyphron.system=true --filter label=zyphron.service=zyphron-caddy --format '{{.Names}}' | head -1; }
image_id() { docker image inspect -f '{{.Id}}' "$1"; }
runs() { # IMAGE-ID: Zyphron's Caddy runs it, on port 443
  local e
  e=$(edge)
  [[ -n $e && $(docker inspect -f '{{.Image}}' "$e") == "$1" && -n $(docker port "$e" 443/tcp 2>/dev/null) ]]
}
wait_runs() {
  local end=$((SECONDS + WAIT))
  until runs "$1"; do
    ((SECONDS < end)) || return 1
    sleep 1
  done
}
# set_image REF: in the one line of system.yaml that names Zyphron's Caddy.
set_image() {
  local tmp
  tmp=$(mktemp "$SYSTEM.XXXXXX") && chmod --reference="$SYSTEM" "$tmp" || return 1
  sed -E "s|^([[:space:]]*image:[[:space:]]*)[^[:space:]]+/zyphron-caddy:[^[:space:]]+|\1$1|" "$SYSTEM" >"$tmp" &&
    sync "$tmp" && mv "$tmp" "$SYSTEM"
}

for c in curl iptables docker systemctl; do command -v $c >/dev/null || die "$c is not installed; nothing changed"; done
[[ $(grep -cE '^[[:space:]]*image:[[:space:]]*[^[:space:]]+/zyphron-caddy:' "$SYSTEM") == 1 ]] ||
  die "$SYSTEM does not name Zyphron's Caddy once; nothing changed"
old=$(sed -nE 's|^[[:space:]]*image:[[:space:]]*([^[:space:]]+/zyphron-caddy:[^[:space:]]+).*|\1|p' "$SYSTEM")
new_id=$(image_id "$IMAGE") || die "$IMAGE is not here; nothing changed"

# What ran before an earlier, interrupted run had already written the new name.
if [[ $old == "$IMAGE" ]]; then old=$(cat "$PREVIOUS" 2>/dev/null || true); else echo "$old" >"$PREVIOUS"; fi

done_with() { rm -f "$PREVIOUS"; say "Caddy runs $IMAGE"; exit 0; }
swap_to() { # IMAGE: the agent makes a Caddy of it, on the real ports
  local e
  systemctl stop "$AGENT" || return 1
  e=$(edge)
  [[ -z $e ]] || docker stop -t "$DRAIN" "$e" >/dev/null || return 1
  set_image "$1" || return 1
  systemctl start "$AGENT" || return 1
  wait_runs "$(image_id "$1")" && "$HANDOVER" finish
}

# The agent runs again whatever happens.
trap 'systemctl start "$AGENT"' EXIT
if [[ $("$HANDOVER" status 2>/dev/null) == *"has the traffic"* ]]; then
  say "going on with an interrupted run"
else # after a reboot in the middle, the agent is only just starting Caddy
  systemctl start "$AGENT"
  end=$((SECONDS + WAIT))
  until [[ -n $(edge) ]]; do
    ((SECONDS < end)) || die "Zyphron's Caddy is not running; nothing changed"
    sleep 1
  done
fi
if runs "$new_id"; then # an earlier run got this far
  if "$HANDOVER" finish; then done_with; fi
else
  # No deploy from here on: it would reach only one of the two Caddys.
  systemctl stop "$AGENT"
  "$HANDOVER" switch
  "$HANDOVER" drain
  if swap_to "$IMAGE"; then done_with; fi
fi
[[ -n $old ]] || die "$IMAGE does not serve every site; a copy of the old Caddy does"
say "$IMAGE does not serve every site; going back to $old" >&2
swap_to "$old" || die "the old Caddy did not come back either; its copy serves the sites"
rm -f "$PREVIOUS"
die "$IMAGE does not serve every site; $old runs again"
