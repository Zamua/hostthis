#!/bin/sh
# Builds the tab image, out/hostthis.erofs: the stock Alpine unkernel image
# plus hostthisd, celld and the Worker, started by init. Nothing installs at
# boot. Needs Go, Node 24+ and curl; the packing itself runs in an unkernel VM.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
tab=$(dirname "$here")
repo=$(dirname "$tab")
out=${OUT:-$tab/out}
work=$out/work
. "$here/pins.sh"

sha256() { if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1; }
fetch() { # URL SHA256 FILE
  if [ ! -f "$3" ] || [ "$(sha256 "$3")" != "$2" ]; then curl -fsSL "$1" -o "$3.part" && mv "$3.part" "$3"; fi
  got=$(sha256 "$3")
  [ "$got" = "$2" ] || { echo "sha256 mismatch for $1: got $got" >&2; exit 1; }
}

mkdir -p "$out/cache"
rm -rf "$work" && mkdir -p "$work"
fetch "$CELLD_URL" "$CELLD_SHA256" "$out/cache/celld.gz"
fetch "$LIBC6_URL" "$LIBC6_SHA256" "$out/cache/libc6.deb"
fetch "$LIBGCC_URL" "$LIBGCC_SHA256" "$out/cache/libgcc.deb"
cp "$out/cache/celld.gz" "$out/cache/libc6.deb" "$out/cache/libgcc.deb" "$work/"

(cd "$repo" && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o "$work/hostthisd" ./cmd/hostthisd)
make -C "$repo" --no-print-directory bundle >/dev/null
mkdir -p "$work/worker"
cp -R "$repo/worker/dist" "$work/worker/dist"
node "$here/wrangler-tab.mjs" "$repo/worker/wrangler.jsonc" > "$work/worker/wrangler.json"
cp -R "$here/rootfs" "$here/pack.sh" "$work/"
# The apex pages are hostthis's own templates; hostthis-run fills them in.
mkdir -p "$work/web"
cp "$repo/web/landing.html" "$repo/web/apps.html" "$repo/web/llms.txt" "$work/web/"
git -C "$repo" describe --tags --always --dirty > "$work/version"
# What the release check compares (page/build.sh puts it in image.json): the
# tree the image was built from, and a hash of the docs it carries.
printf '"version":"%s","docs":"%s"' "$(cat "$work/version")" \
  "$(cat "$repo/web/landing.html" "$repo/web/apps.html" "$repo/web/llms.txt" "$repo/web/manpage.css" | sha256 /dev/stdin)" > "$out/hostthis.inputs"

(cd "$tab" && [ -d node_modules/unkernel ] || npm ci --silent --no-audit --no-fund)
node "$here/pack.mjs" "$work"
mv "$work/hostthis.erofs" "$out/hostthis.erofs"
rm -rf "$work"
echo "$out/hostthis.erofs"
