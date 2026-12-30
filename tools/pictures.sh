#!/usr/bin/env bash
# The README's pictures are the guide's own: take them from its first page, with its colours, once for a light and once for a dark
# page. GitHub shows an SVG as an image, and that can load no style sheet and no font, so the colours are in the file.
set -euo pipefail
cd "$(dirname "$0")/.."
page=website/index.html css=website/guide.css to=docs/pictures
font='svg{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","Noto Sans",Helvetica,Arial,sans-serif}'
mkdir -p "$to"
style=$(sed -n '/^:root{/,/}$/p; /^\.seq/p' "$css")
case $style in ':root{'*'}'*'.seq{'*) ;; *) echo "tools/pictures.sh: $css has no colours in :root{, or no lines that begin with .seq" >&2; exit 1 ;; esac
picture() { # the id of its section, the name of its files
  local svg
  svg=$(sed -n "/<div class=\"sub\" id=\"$1\"/,/^  <\/div>/{/^<svg /,/^<\/svg>/p}" "$page")
  case $svg in '<svg '*'</svg>') ;; *) echo "tools/pictures.sh: $page has no picture under #$1" >&2; exit 1 ;; esac
  for scheme in light:1 dark:2; do
    {
      sed -n '1s/^<svg /<svg xmlns="http:\/\/www.w3.org\/2000\/svg" /p' <<<"$svg"
      printf '<style>\n%s\n%s\n</style>\n' "$(sed "s/light-dark(\([^,]*\),\([^)]*\))/\\${scheme#*:}/g; s/color-scheme:light dark;//" <<<"$style")" "$font"
      sed 1d <<<"$svg"
    } >"$to/$2-${scheme%:*}.svg"
  done
}
picture why one-after-the-other
picture a-failure a-check-fails
