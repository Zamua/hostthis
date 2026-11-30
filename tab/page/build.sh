#!/bin/sh
# Assembles the static site, out/site: the page, the unkernel SDK's browser
# build and the tab image (image/build.sh makes out/hostthis.erofs). Serve
# out/site from any static host with Range support.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
tab=$(dirname "$here")
out=${OUT:-$tab/out}
site=$out/site
[ -f "$out/hostthis.erofs" ] || { echo "no $out/hostthis.erofs: run image/build.sh first" >&2; exit 1; }
(cd "$tab" && [ -d node_modules/unkernel ] || npm ci --silent --no-audit --no-fund)

rm -rf "$site" && mkdir -p "$site/vendor/unkernel/_chunks" "$site/vendor/qrcode"
cp "$here/index.html" "$here/app.js" "$here/sw.js" "$site/"
# The look is hostthis's own man page (web/manpage.css, which the landing page
# carries inline), then this page's additions.
cat "$(dirname "$tab")/web/manpage.css" "$here/style.css" > "$site/style.css"
sdk=$tab/node_modules/unkernel/dist
# The browser entry and what it loads without GL or Vulkan.
cp "$sdk/web.mjs" "$sdk/unkernel.wasm" "$site/vendor/unkernel/"
for f in core client vk-host vk-shader; do cp "$sdk/_chunks/$f.mjs" "$site/vendor/unkernel/_chunks/"; done
cp "$tab/node_modules/unkernel/LICENSE" "$tab/node_modules/unkernel/LICENSE-MIT" "$site/vendor/unkernel/"
cp "$tab/node_modules/qrcode-generator/dist/qrcode.mjs" "$site/vendor/qrcode/"
cp "$out/hostthis.erofs" "$site/"
# The image's identity: the page caches it under this hash and checks it.
if command -v sha256sum >/dev/null; then sum=$(sha256sum "$site/hostthis.erofs"); else sum=$(shasum -a 256 "$site/hostthis.erofs"); fi
# version and docs (from image/build.sh) say what the image was built from.
inputs=$(cat "$out/hostthis.inputs" 2>/dev/null || printf '"version":"","docs":""')
printf '{"sha256":"%s","size":%s,%s}\n' "${sum%% *}" "$(wc -c < "$site/hostthis.erofs" | tr -d ' ')" "$inputs" > "$site/image.json"
echo "$site"
