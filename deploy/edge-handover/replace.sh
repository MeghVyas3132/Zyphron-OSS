#!/usr/bin/env bash
# replace.sh NEW-IMAGE: Zyphron's Caddy gets another image, and no visitor
# notices: a copy of the old one serves while the agent makes the new one.
#
# CHECK_HOSTS, AGENT_HOSTS: the sites it serves now; see handover.sh. The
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
RETRY=${RETRY:-3600} # seconds to go on trying to take the traffic off the copy
PAUSE=${PAUSE:-20}   # between two tries

say() { echo "replace: $*"; }
die() { echo "replace: $*" >&2; exit 1; }
edge() { docker ps --filter label=zyphron.system=true --filter label=zyphron.service=zyphron-caddy --format '{{.Names}}' | head -1; }
image_id() { docker image inspect -f '{{.Id}}' "$1"; }
# has_443 NAME: visitors come to it. Beside another edge it has 127.0.0.1:8444.
has_443() { [[ $(docker port "$1" 443/tcp 2>/dev/null) =~ :443($|[[:space:]]) ]]; }
on_copy() { [[ $("$HANDOVER" status 2>/dev/null) == *"has the traffic"* ]]; }
runs() { # IMAGE-ID: Zyphron's Caddy runs it, on port 443
  local e
  e=$(edge)
  [[ -n $e && $(docker inspect -f '{{.Image}}' "$e") == "$1" ]] && has_443 "$e"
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

# Written before the traffic moves, and gone once it is back: with it, an
# earlier run of this script was cut off; without, somebody moves it by hand.
ours=
[[ ! -s $PREVIOUS ]] || ours=1
# That run may have written the new name already.
[[ $old != "$IMAGE" ]] || old=$(cat "$PREVIOUS" 2>/dev/null || true)
if on_copy && [[ -z $ours ]]; then
  die "a handover by hand is not finished; nothing changed. Finish it (handover.sh finish), then: sudo zyphron update-host edge"
fi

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
trap 'systemctl start "$AGENT"; on_copy || rm -f "$PREVIOUS"' EXIT
if on_copy; then
  say "going on with an interrupted run"
else # after a reboot in the middle, the agent is only just starting Caddy
  systemctl start "$AGENT"
  end=$((SECONDS + WAIT))
  until [[ -n $(edge) ]]; do
    ((SECONDS < end)) || die "Zyphron's Caddy is not running; nothing changed"
    sleep 1
  done
  # The copy would take the traffic of whatever does have the port.
  has_443 "$(edge)" || die "another edge proxy has port 443, and Zyphron's Caddy runs beside it; nothing changed. To give it $IMAGE, which stops it for some seconds: write that name in $SYSTEM and restart $AGENT"
fi
if runs "$new_id"; then # an earlier run got this far
  if "$HANDOVER" finish; then done_with; fi
else
  # No deploy from here on: it would reach only one of the two Caddys.
  systemctl stop "$AGENT"
  [[ -z $old ]] || echo "$old" >"$PREVIOUS"
  on_copy || "$HANDOVER" switch
  "$HANDOVER" drain
  if swap_to "$IMAGE"; then done_with; fi
fi
# The copy has the traffic, with the sites as they were: a deploy does not reach
# it, and it would send visitors to containers that are gone. So it must not
# stay, whatever is wrong.
until_finished() {
  local end=$((SECONDS + RETRY))
  until "$HANDOVER" finish; do
    ((SECONDS < end)) || die "visitors are still served by a copy of the old Caddy, which no deploy reaches. Once every site works, run: sudo zyphron update-host edge"
    sleep "$PAUSE"
  done
}
if [[ -n $old ]]; then
  say "$IMAGE does not serve every site; going back to $old" >&2
  swap_to "$old" || { systemctl start "$AGENT"; until_finished; }
  die "$IMAGE does not serve every site; $old runs again"
fi
until_finished
done_with
