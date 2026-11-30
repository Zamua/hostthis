#!/bin/sh
# Copies web/manpage.css into web/landing.html's <style> block, which must
# stay inline (the landing page is one file with no external assets).
# cmd/hostthisd's tests fail while the two differ.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
node - "$root/web/manpage.css" "$root/web/landing.html" <<'JS'
const fs = require("node:fs");
const [css, page] = process.argv.slice(2);
const html = fs.readFileSync(page, "utf8");
const out = html.replace(/<style>\n[\s\S]*?<\/style>/, () => `<style>\n${fs.readFileSync(css, "utf8")}</style>`);
if (out === html) process.exit(0);
fs.writeFileSync(page, out);
console.log(`${page}: style updated from ${css}`);
JS
