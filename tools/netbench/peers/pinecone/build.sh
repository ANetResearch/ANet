#!/bin/sh
# Builds the pinecone bench peer into ${NETBENCH_BIN:-<this directory>/../../bin}/peer-pinecone.
# GO selects the Go command (default: go on PATH, else /usr/local/go/bin/go).
set -eu

here=$(cd "$(dirname "$0")" && pwd)
bin=${NETBENCH_BIN:-$(dirname "$0")/../../bin}
mkdir -p "$bin"
bin=$(cd "$bin" && pwd)

if [ -z "${GO:-}" ]; then
	if command -v go >/dev/null 2>&1; then
		GO=go
	else
		GO=/usr/local/go/bin/go
	fi
fi

cd "$here"
"$GO" build -trimpath -o "$bin/peer-pinecone" .
echo "built $bin/peer-pinecone"
