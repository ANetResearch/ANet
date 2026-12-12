#!/bin/sh
# Builds the anet bench peer into $NETBENCH_BIN (default: tools/netbench/bin),
# together with the two programs it runs:
#
#   anet      the daemon, from this ANet checkout (or ANET_SRC)
#   anet-hub  the hub, from an ANetHub checkout: ANETHUB_SRC, default
#             ../ANetHub beside this repository
#
# ANETHUB_SRC=- keeps an anet-hub already in $NETBENCH_BIN. Both are built
# with CGO_ENABLED=0 as the releases are; GOFLAGS and GOWORK pass through, so
# a workspace that pins ANetCore applies to both builds.
#
# Both are built with the tag netbench (NETBENCH_TAGS, default netbench;
# connectivity v2, 8.3 and 4.3.2): from ANet 0.4.0 on it sets the node's
# first-redemption delay of relay admission to 0, so that a dial need not
# wait 10 to 60 minutes, and compiles the test federation key into the hub.
# anet 0.3.x and anet-hub 0.3.x have no code under the tag. Binaries built
# this way are for the lab only and are never released.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
bin=${NETBENCH_BIN:-$here/../../bin}
mkdir -p "$bin"
bin=$(cd "$bin" && pwd)
anet_src=${ANET_SRC:-$(cd "$here/../../../.." && pwd)}
hub_src=${ANETHUB_SRC:-$(cd "$anet_src/.." && pwd)/ANetHub}
tags=${NETBENCH_TAGS-netbench}

build() { # dir package output [tags]
  ( cd "$1" && CGO_ENABLED=0 go build -trimpath -tags "${4:-}" -o "$3.tmp.$$" "$2" ) && mv -f "$3.tmp.$$" "$3"
}

build "$here" . "$bin/peer-anet"
echo "$bin/peer-anet"
build "$anet_src" ./cmd/anet "$bin/anet" "$tags"
echo "$bin/anet ($(cd "$anet_src" && git describe --always --dirty 2>/dev/null || echo unknown))"
if [ "$hub_src" = "-" ]; then
  [ -x "$bin/anet-hub" ] || { echo "ANETHUB_SRC=- but there is no $bin/anet-hub" >&2; exit 1; }
  echo "$bin/anet-hub (kept)"
elif [ -d "$hub_src/cmd/anet-hub" ]; then
  build "$hub_src" ./cmd/anet-hub "$bin/anet-hub" "$tags"
  echo "$bin/anet-hub ($(cd "$hub_src" && git describe --always --dirty 2>/dev/null || echo unknown))"
else
  echo "no ANetHub checkout at $hub_src: set ANETHUB_SRC" >&2
  exit 1
fi
