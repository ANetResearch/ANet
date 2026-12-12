#!/usr/bin/env bash
# Build the bench report in English and Chinese and publish it to the
# gh-pages branch of ANetResearch/ANet, served at
# https://anetresearch.github.io/ANet/netbench/.
#
# The branch holds only generated files; each publish replaces it with a
# single commit. The token is read from a file and handed to git through a
# credential helper; it is never written to the repository or the remote URL.
#
#   GH_TOKEN_FILE=/path/to/token tools/netbench/site/publish.sh
#
# Environment: SPHINX (default: python3 -m sphinx), REPO, GH_TOKEN_FILE.
# BUILD_ONLY=1 builds into $OUT (default: a temporary directory) and stops.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../../.." && pwd)"
REPO="${REPO:-https://github.com/ANetResearch/ANet.git}"
SPHINX="${SPHINX:-python3 -m sphinx}"
OUT="${OUT:-$(mktemp -d)}"
[ -n "${BUILD_ONLY:-}" ] || : "${GH_TOKEN_FILE:?set GH_TOKEN_FILE to a file holding a GitHub token with contents write access}"

for lang in en zh_CN; do
  SPHINX_LANGUAGE=$lang $SPHINX -q -W -b html -c "$ROOT/tools/netbench/site" "$ROOT/docs" "$OUT/netbench/$lang"
  rm -rf "$OUT/netbench/$lang/.doctrees" "$OUT/netbench/$lang/.buildinfo"
done
redirect() {
  cat > "$1" <<HTML
<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<title>$2</title>
<meta http-equiv="refresh" content="0; url=$3">
<link rel="canonical" href="$3">
</head><body><p><a href="$3">$2</a></p></body></html>
HTML
}
redirect "$OUT/netbench/index.html" "ANet-Network-Bench" "en/topics/network-bench.html"
redirect "$OUT/index.html" "ANet documentation" "https://docs.agentnetwork.org.cn/docs/en/latest/"
touch "$OUT/.nojekyll"
echo "built $OUT"
[ -z "${BUILD_ONLY:-}" ] || exit 0

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
cp -a "$OUT/." "$WORK/"
cd "$WORK"
git init -q -b gh-pages
git add -A
git -c user.name="${GIT_AUTHOR_NAME:-Agent Network Research}" \
    -c user.email="${GIT_AUTHOR_EMAIL:-hi@anet0.com}" \
    commit -q -m "Bench report $(date -u +%Y-%m-%dT%H:%MZ)"
git -c credential.helper= \
    -c credential.helper="!f() { echo username=x-access-token; echo \"password=\$(cat '$GH_TOKEN_FILE')\"; }; f" \
    push -q --force "$REPO" gh-pages:gh-pages
echo "published $(git rev-parse --short HEAD) to gh-pages"
