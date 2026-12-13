#!/usr/bin/env bash
# hubpool-bench.sh — the hub pool's targets of connectivity v2 8.3 and 8.4, against a local hub.
#
#   bash scripts/hubpool-bench.sh idle-hub [-n 1,4,16] [-d 3600]
#   bash scripts/hubpool-bench.sh failover | failover-7h
#
# idle-hub: for each identity count, one node whose identities are registered at a local anet-hub
# (each count with its own hub, node and work directory, run side by side) is left idle for the
# duration once every identity is up over push; a counting proxy in front of the hub (counttap.py)
# measures the HTTP requests (by route), the bytes, and the WebSocket connections and their bytes.
# One JSON line per count is printed and written to $W/idle-<n>.json. The acceptance rows of 8.4:
# at most 12 HTTP requests per idle node per hour with 1 and with 16 identities (plus one WebSocket
# per mailbox hub), at most 150 pings per hour each way and 60 KB per hour per idle connection.
#
# failover, failover-7h: two roster hubs, the home hub stopped by its recorded PID (8.3). A roster
# names its hubs by https DNS names on port 443 and is signed by a federation key both binaries
# compile in (built with -tags netbench, 8.3); this tree cannot build such a pair yet, so these
# targets say what they need and exit with status 3.
#
# Environment:
#   W        work directory (default /tmp/hubpool-bench-<uid>); it must be this user's
#   BIN      directory with anet and anet-hub (default: built into $W/bin from this checkout and
#            HUB_SRC)
#   HUB_SRC  ANetHub checkout to build anet-hub from (default ../ANetHub beside this repository)
#
# Every process this script starts is recorded by PID and only those are signalled. The nodes run
# with ANET_SUPERVISOR=none, their own HOME, ANET_HOME and XDG_RUNTIME_DIR: no service unit is
# installed and no daemon of this user is touched.
set -uo pipefail
umask 077
export NO_PROXY=127.0.0.1,localhost no_proxy=127.0.0.1,localhost
SCRIPTS=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$SCRIPTS/.." && pwd -P)
W=${W:-/tmp/hubpool-bench-$(id -u)}
die(){ printf 'hubpool-bench: %s\n' "$*" >&2; exit 2; }

target=${1:-}; shift || true
case "$target" in
  idle-hub) ;;
  failover|failover-7h)
    cat >&2 <<'EOF'
hubpool-bench: this target needs a roster lab, which this tree cannot build yet:
  - anet-hub and anet built with -tags netbench, compiling a test federation key and the lab hubs
    as seeds (8.3); ANetHub has no such tag yet;
  - two hubs named by https DNS names on port 443 (roster rule), reachable from the nodes and from
    each other (lab name resolution and TLS in front of each hub);
  - a roster listing both hubs with the role mailbox, signed with the test key and published to
    both (anet-hub roster sign, roster publish), and federation "peers": "roster".
The client side it measures is tested against fake roster hubs (internal/hubpool, internal/daemon).
EOF
    exit 3 ;;
  *) die "usage: hubpool-bench.sh idle-hub [-n 1,4,16] [-d seconds] | failover | failover-7h" ;;
esac

COUNTS=1,4,16; DUR=3600
while [ $# -gt 0 ]; do
  case "$1" in
    -n) COUNTS=$2; shift 2 ;;
    -d) DUR=$2; shift 2 ;;
    *) die "unknown argument $1" ;;
  esac
done

mkdir -p "$W" || die "cannot create $W"
[ -O "$W" ] || die "$W is not this user's"
if [ -z "${BIN:-}" ]; then
  BIN=$W/bin; mkdir -p "$BIN"
  HUB_SRC=${HUB_SRC:-$ROOT/../ANetHub}
  [ -d "$HUB_SRC/cmd/anet-hub" ] || die "ANetHub not found at $HUB_SRC (set HUB_SRC or BIN)"
  go build -C "$ROOT" -o "$BIN/anet" ./cmd/anet || die "build anet failed"
  go build -C "$HUB_SRC" -o "$BIN/anet-hub" ./cmd/anet-hub || die "build anet-hub failed"
fi
[ -x "$BIN/anet" ] && [ -x "$BIN/anet-hub" ] || die "no anet or anet-hub in $BIN"

free_port(){ python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1]);s.close()'; }
jq_py(){ python3 -c "import sys,json;d=json.load(sys.stdin);print(eval(sys.argv[1]))" "$1" 2>/dev/null; }

# idle_one <n>: one hub, one tap, one node with n identities; prints the JSON line.
idle_one(){
  local n=$1 d="$W/idle-$1" hp tp hub_pid tap_pid node_pid i name ok t0 s0 s1
  rm -rf "$d"; mkdir -p "$d/hub" "$d/home" "$d/xdg"
  hp=$(free_port); tp=$(free_port)
  local tapurl="http://127.0.0.1:$tp"
  # Every identity joins from the same address: the per-address /register bucket must hold them all.
  "$BIN/anet-hub" -addr "127.0.0.1:$hp" -data "$d/hub" -public-url "$tapurl" -register-burst $((2 * n + 4)) \
    >"$d/hub.log" 2>&1 </dev/null &
  hub_pid=$!
  python3 "$SCRIPTS/hubpool/counttap.py" --listen "127.0.0.1:$tp" --upstream "127.0.0.1:$hp" --stats "$d/tap.json" \
    >"$d/tap.log" 2>&1 </dev/null &
  tap_pid=$!
  stop_all(){
    an stop --all >/dev/null 2>&1
    [ -n "${node_pid:-}" ] && for ((i = 0; i < 40; i++)); do kill -0 "$node_pid" 2>/dev/null || break; sleep 0.25; done
    [ -n "${node_pid:-}" ] && kill -0 "$node_pid" 2>/dev/null && kill -TERM "$node_pid"
    kill -TERM "$tap_pid" "$hub_pid" 2>/dev/null; wait "$tap_pid" "$hub_pid" 2>/dev/null
  }
  an(){ env -i PATH="$PATH" HOME="$d/home" ANET_HOME="$d/home" XDG_RUNTIME_DIR="$d/xdg" \
          XDG_CONFIG_HOME="$d/home/.config" ANET_LANG=en ANET_SUPERVISOR=none NO_PROXY="$NO_PROXY" \
          "$BIN/anet" "$@" </dev/null; }
  for ((i = 0; i < 80; i++)); do curl -sf -m 1 "http://127.0.0.1:$hp/hub/identity" >/dev/null && break; sleep 0.25; done
  "$BIN/anet-hub" -data "$d/hub" admit --window 2h --max $((n + 4)) >"$d/admit.log" 2>&1 || { stop_all; die "admit failed: $(tail -2 "$d/admit.log")"; }
  an up >"$d/up.log" 2>&1 || { stop_all; die "anet up failed: $(tail -3 "$d/up.log")"; }
  for ((i = 2; i <= n; i++)); do an --id default up "id$i" >>"$d/up.log" 2>&1 || { stop_all; die "anet up id$i failed"; }; done
  node_pid=$(an node status --json | jq_py 'd["pid"]')
  for ((i = 1; i <= n; i++)); do
    name=default; [ "$i" -gt 1 ] && name=id$i
    an --id "$name" hub-register "$tapurl" --name "idle $i" --passphrase-later >"$d/reg-$i.log" 2>&1 \
      || { stop_all; die "hub-register $name failed: $(tail -3 "$d/reg-$i.log")"; }
  done
  # Every identity registered, and its home hub up over push.
  for ((t0 = 0; t0 < 240; t0++)); do
    ok=0
    for ((i = 1; i <= n; i++)); do
      name=default; [ "$i" -gt 1 ] && name=id$i
      [ "$(an --id "$name" status --json | jq_py 'd["hub"]["state"]+" "+[h for h in d.get("hubs",[]) if h.get("role")=="home"][0]["transport"]+" "+[h for h in d.get("hubs",[]) if h.get("role")=="home"][0]["state"]')" = "registered push up" ] && ok=$((ok + 1))
    done
    [ "$ok" = "$n" ] && break
    sleep 0.5
  done
  [ "$ok" = "$n" ] || { stop_all; die "$n identities: only $ok up over push"; }
  sleep 5   # the joins' own requests settle
  s0=$(cat "$d/tap.json")
  sleep "$DUR"
  s1=$(cat "$d/tap.json")
  stop_all
  python3 - "$n" "$DUR" "$s0" "$s1" <<'PY' | tee "$d.json"
import json, sys
n, dur, a, b = int(sys.argv[1]), float(sys.argv[2]), json.loads(sys.argv[3]), json.loads(sys.argv[4])
h = 3600.0 / dur
routes = {k: v - a["by_route"].get(k, 0) for k, v in b["by_route"].items() if v - a["by_route"].get(k, 0)}
out = {"target": "idle-hub", "identities": n, "seconds": dur,
       "http_requests": b["requests"] - a["requests"],
       "http_requests_per_hour": round((b["requests"] - a["requests"]) * h, 1),
       "routes": routes,
       "connections_opened": b["connections"] - a["connections"],
       "websockets_opened": b["websockets"],
       "bytes_per_hour_up": round((b["bytes_up"] - a["bytes_up"]) * h),
       "bytes_per_hour_down": round((b["bytes_down"] - a["bytes_down"]) * h),
       "ws_bytes_per_hour_up": round((b["ws_bytes_up"] - a["ws_bytes_up"]) * h),
       "ws_bytes_per_hour_down": round((b["ws_bytes_down"] - a["ws_bytes_down"]) * h)}
print(json.dumps(out, sort_keys=True))
PY
}

pids=()
for n in ${COUNTS//,/ }; do
  idle_one "$n" > "$W/idle-$n.out" 2>&1 &
  pids+=($!)
done
rc=0
for p in "${pids[@]}"; do wait "$p" || rc=1; done
for n in ${COUNTS//,/ }; do tail -1 "$W/idle-$n.out"; done
exit $rc
