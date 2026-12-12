#!/bin/sh
# Builds the go-libp2p bench peer into $NETBENCH_BIN (default: tools/netbench/bin).
set -eu

here=$(cd "$(dirname "$0")" && pwd)
bin=${NETBENCH_BIN:-$here/../../bin}
mkdir -p "$bin"
bin=$(cd "$bin" && pwd)

cd "$here"
go build -trimpath -ldflags "-s -w" -o "$bin/peer-libp2p" .
echo "$bin/peer-libp2p"
