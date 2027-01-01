#!/bin/sh
# Puts the gateway's own page into the binary: the Gateway pages of Orbit, built there and kept
# here gzipped, so that `go build` needs no Node. Usage: scripts/ui.sh ../orbit
set -eu
orbit=${1:?the folder of the orbit repository}
here=$(cd "$(dirname "$0")/.." && pwd)
(cd "$orbit/web" && pnpm install --frozen-lockfile && pnpm build:gateway)
out="$here/internal/ui/dist"
rm -rf "$out"
mkdir -p "$out"
cp -R "$orbit/web/dist-gateway/." "$out/"
# -n leaves the time out, so the same page gives the same bytes.
find "$out" -type f -exec gzip -9n {} \;
git -C "$orbit" rev-parse HEAD > "$here/internal/ui/source.txt"
