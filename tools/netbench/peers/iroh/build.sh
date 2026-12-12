#!/bin/sh
# Builds peer-iroh in release mode and installs it as
# "${NETBENCH_BIN:-<this directory>/../../bin}/peer-iroh".
# Honours CARGO_TARGET_DIR; without it the build output goes to ./target.
set -eu

here=$(dirname "$0")
bin_dir=${NETBENCH_BIN:-$(dirname "$0")/../../bin}
target_dir=${CARGO_TARGET_DIR:-$here/target}

if ! command -v cargo >/dev/null 2>&1 && [ -x "${HOME:-}/.cargo/bin/cargo" ]; then
    PATH=$HOME/.cargo/bin:$PATH
    export PATH
fi

cargo build --release --locked --manifest-path "$here/Cargo.toml" --target-dir "$target_dir"

mkdir -p "$bin_dir"
# Copy, then rename, so a running peer-iroh is never overwritten in place.
cp "$target_dir/release/peer-iroh" "$bin_dir/peer-iroh.tmp.$$"
mv -f "$bin_dir/peer-iroh.tmp.$$" "$bin_dir/peer-iroh"
echo "installed $bin_dir/peer-iroh"
