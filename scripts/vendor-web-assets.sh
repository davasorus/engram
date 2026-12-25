#!/bin/sh
# Vendor the browser dependencies into internal/web/static so the UI works
# offline and the CSP can stay 'self'-only. Run after `npm ci` and commit
# the refreshed files; package.json is the version manifest.
set -eu
cd "$(dirname "$0")/.."

static=internal/web/static
mkdir -p "$static/katex/fonts"

cp node_modules/htmx.org/dist/htmx.min.js "$static/htmx.min.js"
cp node_modules/alpinejs/dist/cdn.min.js "$static/alpine.min.js"
cp node_modules/mermaid/dist/mermaid.min.js "$static/mermaid.min.js"
cp node_modules/katex/dist/katex.min.js "$static/katex/katex.min.js"
cp node_modules/katex/dist/katex.min.css "$static/katex/katex.min.css"
cp node_modules/katex/dist/fonts/* "$static/katex/fonts/"

echo "vendored htmx, alpine, mermaid, and katex into $static"