#!/usr/bin/env bash
# The UI demo is the server's own page on a made-up API (decision 64): copy the page, and put demo.js before its script.
set -euo pipefail
cd "$(dirname "$0")/.."
from=internal/server/page to=website/demo
script='<script src="page.js" defer></script>'
grep -qxF "$script" "$from"/index.html || { echo "tools/demo.sh: $from/index.html has no line $script" >&2; exit 1; }
cp "$from"/page.js "$from"/page.css "$from"/manrope.woff2 "$from"/manrope-LICENSE.txt "$to"/
sed "s#^$script\$#<script src=\"demo.js\" defer></script>\n&#" "$from"/index.html >"$to"/index.html
