#!/bin/sh
# Builds the EasyTier bench peer (peer-easytier) and fetches the pinned
# EasyTier release (easytier-core, easytier-cli) into the same directory.
#
#   tools/netbench/peers/easytier/build.sh     (POSIX sh; netbench build runs it with sh)
#
# Environment:
#   NETBENCH_BIN      output directory (default: tools/netbench/bin)
#   GO                Go command (default: go on PATH, else /usr/local/go/bin/go)
#   NETBENCH_UPX      "keep" leaves the release binaries UPX-packed
#   NETBENCH_FETCH    "0" builds the adapter only
#
# The release binaries are UPX-packed. They are unpacked with `upx -d` (the
# upx on PATH, else a pinned upx release fetched for the purpose and deleted
# afterwards) because a packed easytier-core spends about 1.1 s decompressing
# itself at every start and holds about 10 MB more resident memory.
set -eu

ET_VERSION=v2.7.1
ET_ZIP=easytier-linux-x86_64-${ET_VERSION}.zip
ET_URL=https://github.com/EasyTier/EasyTier/releases/download/${ET_VERSION}/${ET_ZIP}
ET_ZIP_SHA256=8dc4f8576c7a4978c1f000630014b75ec88d172f6cb10935e72092ddd5ec7a9a
# SHA-256 of the binaries after `upx -d` (the unpacking is deterministic).
ET_CORE_SHA256=9ea227031c56c7ea49caf3f6984d38267b8a6c5f09ca90b8a56b58941c0f668e
ET_CLI_SHA256=b42ae53b91edbc87644390eb4f067dd3c576f3d4768e3a44d2ed90407e80246f

UPX_VERSION=5.3.0
UPX_TAR=upx-${UPX_VERSION}-amd64_linux.tar.xz
UPX_URL=https://github.com/upx/upx/releases/download/v${UPX_VERSION}/${UPX_TAR}
UPX_SHA256=79cea8a50b6fa102d10c7b79a419cd77dead3cc2d78661de2dc5e5815dc505c1

here=$(cd "$(dirname "$0")" && pwd)
bin=${NETBENCH_BIN:-$here/../../bin}
mkdir -p "$bin"
bin=$(cd "$bin" && pwd)

say() { printf 'build.sh: %s\n' "$*" >&2; }
die() { say "$*"; exit 1; }

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d' ' -f1
	else
		shasum -a 256 "$1" | cut -d' ' -f1
	fi
}

# 1. The adapter.
go_cmd=${GO:-}
if [ -z "$go_cmd" ]; then
	if command -v go >/dev/null 2>&1; then go_cmd=go; else go_cmd=/usr/local/go/bin/go; fi
fi
say "building peer-easytier with $(cd "$here" && "$go_cmd" version)"
(cd "$here" && CGO_ENABLED=0 "$go_cmd" build -trimpath -ldflags "-s -w" -o "$bin/peer-easytier" .)

if [ "${NETBENCH_FETCH:-1}" = "0" ]; then
	say "NETBENCH_FETCH=0: EasyTier not fetched"
	exit 0
fi

# 2. The EasyTier release.
case "$(uname -s)/$(uname -m)" in
Linux/x86_64) ;;
*) die "the pinned EasyTier release is for Linux x86_64; set EASYTIER_CORE and EASYTIER_CLI to a build for this host" ;;
esac

stamp="$bin/easytier.version"
want_stamp="$ET_VERSION $ET_ZIP_SHA256"
if [ -f "$stamp" ] && [ -x "$bin/easytier-core" ] && [ -x "$bin/easytier-cli" ] &&
	[ "$(head -n1 "$stamp")" = "$want_stamp" ]; then
	say "EasyTier $ET_VERSION already in $bin ($(sed -n 2p "$stamp"))"
	exit 0
fi

work=$(mktemp -d "${TMPDIR:-/tmp}/easytier-fetch.XXXXXX")
trap 'rm -rf "$work"' EXIT

say "fetching $ET_URL"
curl -fsSL --retry 3 -o "$work/$ET_ZIP" "$ET_URL"
got=$(sha256 "$work/$ET_ZIP")
[ "$got" = "$ET_ZIP_SHA256" ] || die "SHA-256 mismatch for $ET_ZIP: $got"

mkdir "$work/x"
if command -v unzip >/dev/null 2>&1; then
	unzip -q -j "$work/$ET_ZIP" 'easytier-linux-x86_64/easytier-core' 'easytier-linux-x86_64/easytier-cli' -d "$work/x"
elif command -v python3 >/dev/null 2>&1; then
	python3 -I -c '
import os, sys, zipfile
z = zipfile.ZipFile(sys.argv[1])
for n in ("easytier-core", "easytier-cli"):
    with open(os.path.join(sys.argv[2], n), "wb") as f:
        f.write(z.read("easytier-linux-x86_64/" + n))
' "$work/$ET_ZIP" "$work/x"
else
	die "neither unzip nor python3 is available to open $ET_ZIP"
fi
chmod 0755 "$work/x/easytier-core" "$work/x/easytier-cli"

packing=packed
if [ "${NETBENCH_UPX:-}" = "keep" ]; then
	say "NETBENCH_UPX=keep: binaries stay UPX-packed (about 1.1 s more per start)"
else
	upx_cmd=$(command -v upx || true)
	if [ -z "$upx_cmd" ]; then
		say "fetching $UPX_URL to unpack the binaries"
		if curl -fsSL --retry 3 -o "$work/$UPX_TAR" "$UPX_URL" &&
			[ "$(sha256 "$work/$UPX_TAR")" = "$UPX_SHA256" ] &&
			tar -xJf "$work/$UPX_TAR" -C "$work" "upx-${UPX_VERSION}-amd64_linux/upx"; then
			upx_cmd="$work/upx-${UPX_VERSION}-amd64_linux/upx"
		else
			say "upx could not be fetched or verified: binaries stay packed (about 1.1 s more per start)"
		fi
	fi
	if [ -n "$upx_cmd" ]; then
		"$upx_cmd" -q -q -d "$work/x/easytier-core" "$work/x/easytier-cli" >/dev/null
		[ "$(sha256 "$work/x/easytier-core")" = "$ET_CORE_SHA256" ] || die "unpacked easytier-core has an unexpected SHA-256"
		[ "$(sha256 "$work/x/easytier-cli")" = "$ET_CLI_SHA256" ] || die "unpacked easytier-cli has an unexpected SHA-256"
		packing=unpacked
	fi
fi

mv -f "$work/x/easytier-core" "$bin/easytier-core"
mv -f "$work/x/easytier-cli" "$bin/easytier-cli"
printf '%s\n%s\n' "$want_stamp" "$packing" >"$stamp"
say "EasyTier $ET_VERSION ($packing) and peer-easytier are in $bin"
"$bin/easytier-core" --version >&2
