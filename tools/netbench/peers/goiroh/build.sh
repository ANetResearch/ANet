#!/bin/sh
# Builds the go-iroh bench peer into $NETBENCH_BIN (default: tools/netbench/bin).
# go.mod pins github.com/tmc/go-iroh v0.6.1; go.sum fixes its checksums.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
bin=${NETBENCH_BIN:-$here/../../bin}
mkdir -p "$bin"
bin=$(cd "$bin" && pwd)

cd "$here"
# Build to a temporary name, then rename, so a running peer is never
# overwritten in place.
go build -trimpath -ldflags "-s -w" -o "$bin/peer-goiroh.tmp.$$" .
mv -f "$bin/peer-goiroh.tmp.$$" "$bin/peer-goiroh"
echo "$bin/peer-goiroh"
