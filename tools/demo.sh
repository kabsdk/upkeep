#!/usr/bin/env bash
# The UI demo is the server's own page on a made-up API (decision 64): copy the page, and put demo.js before its script, and the
# server's policy into it, as no server sends that with the demo. Nothing goes out: connect-src and form-action are 'none'.
set -euo pipefail
cd "$(dirname "$0")/.."
from=internal/server/page to=website/demo
script='<script src="page.js" defer></script>' charset='<meta charset="utf-8">'
policy="default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'none'; base-uri 'none'; form-action 'none'"
for line in "$script" "$charset"; do
  grep -qxF "$line" "$from"/index.html || { echo "tools/demo.sh: $from/index.html has no line $line" >&2; exit 1; }
done
for file in "$from"/*; do
  case ${file##*/} in index.html | said.html) ;; *) cp "$file" "$to"/ ;; esac # said.html answers a sign-in, which the demo has none of
done
sed -e "s#^$charset\$#&\n<meta http-equiv=\"Content-Security-Policy\" content=\"$policy\">#" \
  -e "s#^$script\$#<script src=\"demo.js\" defer></script>\n&#" "$from"/index.html >"$to"/index.html
