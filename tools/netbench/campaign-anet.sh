#!/bin/sh
# The anet stack's campaign in the namespace lab (connectivity v2, 8.3):
# ANet end to end on the configuration the binaries in bin/ carry. Today
# that is the hub path of anet 0.3.9 and anet-hub 0.3.3, the baseline of
# ANet 0.4.0. Results go to $CAMPAIGN_OUT (default results/) as anet-*.json,
# which site/tables.py reads ("tables.py <dir> anet").
#
# Parts (CAMPAIGN_PARTS, default "flat idle loss nat throughput soak"), each
# one lab session of less than an hour:
#   flat   push, failover, failover-3hub and a short failover-7h on flat
#   idle   idle-hub with 1, 4 and 16 identities on flat
#   loss   loss-dial on loss1, loss5 and loss20
#   nat    p2p-matrix on the four NAT topologies, relay-blackhole on cone-cone
#   throughput  peer-throughput (8.4, rev 5) on flat and cone-cone: the 4 MiB
#          call with a binary attachment, the go-iroh baseline B, the verdict
#   soak   a short soak on cone-cone with network changes and a hub restart
#
# Every lab is brought up with its uplinks shaped to LAB_RATE (default
# 100mbit, as 8.4 requires; empty for unshaped links) in each direction;
# `lab up` measures the shaped rate and refuses a lab where it does not
# hold. bin/ must hold peer-goiroh for the throughput part (netbench build
# goiroh).
#
# Timing is meaningful only on a quiet host: before each part the script
# waits, up to CAMPAIGN_WAIT minutes (default 30), until the 1-minute load
# average is below CAMPAIGN_MAX_LOAD (default 4), and stops with status 3
# when it does not get there. On a shared host set NETBENCH_LAB_LOCK to the
# lab's lock file: each part holds it (flock) while its lab is up.
#
# Environment: ANET_OPTS (stack options JSON, default {}), HUB_IDLE (idle-hub
# window, default 10m), LONG_OUTAGE (failover-7h outage, default 10m),
# LONG_PROBE (default 1m), SOAK (default 30m), SOAK_CHANGE (default 10m).
set -u
cd "$(dirname "$0")"
NB=./bin/netbench
OUT=${CAMPAIGN_OUT:-results}
OPTS=${ANET_OPTS:-'{}'}
RATE=${LAB_RATE-100mbit}
MAXLOAD=${CAMPAIGN_MAX_LOAD:-4}
WAITMIN=${CAMPAIGN_WAIT:-30}
mkdir -p "$OUT"

quiet() { awk -v m="$MAXLOAD" '{ exit !($1 < m) }' /proc/loadavg; }
wait_quiet() {
  i=0
  until quiet; do
    [ "$i" -ge "$WAITMIN" ] && return 1
    [ "$i" = 0 ] && echo "load $(cut -d' ' -f1 /proc/loadavg) is not below $MAXLOAD: waiting (up to $WAITMIN min)"
    i=$((i + 1)); sleep 60
  done
}
lock() { [ -z "${NETBENCH_LAB_LOCK:-}" ] && return 0; exec 9>"$NETBENCH_LAB_LOCK" && flock 9; }
unlock() { [ -z "${NETBENCH_LAB_LOCK:-}" ] && return 0; exec 9>&-; }
# part <name> <topology> <run arguments...>: one scenario set in one lab session.
part() {
  name=$1; topo=$2; shift 2
  wait_quiet || { echo "campaign deferred before $name: the host is not quiet"; exit 3; }
  lock
  echo "== $name on $topo (load $(cut -d' ' -f1 /proc/loadavg))"
  if [ -n "$RATE" ]; then
    $NB lab up "$topo" -rate "$RATE" || { unlock; exit 1; }
  else
    $NB lab up "$topo" || { unlock; exit 1; }
  fi
  $NB run -lab "$topo" -stacks anet -opts "$OPTS" -out "$OUT/anet-$name.json" "$@"
  rc=$?
  $NB lab down
  unlock
  return $rc
}

PARTS=${CAMPAIGN_PARTS:-"flat idle loss nat throughput soak"}
for p in $PARTS; do
  case $p in
    flat)
      part flat flat -scenarios push,failover,failover-3hub,failover-7h \
        -outage 1m -long-outage "${LONG_OUTAGE:-10m}" -probe "${LONG_PROBE:-1m}" ;;
    idle)
      part idle flat -scenarios idle-hub -identities 1,4,16 -hub-idle "${HUB_IDLE:-10m}" ;;
    loss)
      for t in loss1 loss5 loss20; do part "$t" "$t" -scenarios loss-dial -dials 30; done ;;
    nat)
      for t in cone-cone cone-sym sym-sym pub-sym; do part "$t" "$t" -scenarios p2p-matrix -pairs 5 -pair-messages 5; done
      part blackhole cone-cone -scenarios relay-blackhole -pairs 2 ;;
    throughput)
      for t in flat cone-cone; do part "tp-$t" "$t" -scenarios peer-throughput -tp-runs "${TP_RUNS:-3}"; done ;;
    soak)
      part soak cone-cone -scenarios soak -soak "${SOAK:-30m}" -soak-every 1m -soak-change "${SOAK_CHANGE:-10m}" ;;
    *) echo "unknown part $p"; exit 2 ;;
  esac
done
echo "campaign finished: $OUT/anet-*.json"
