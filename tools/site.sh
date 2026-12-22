#!/usr/bin/env bash
# Puts the documentation site, as it is in a commit, on the local branch gh-pages: make site, or make site REF=v0.1.0.
# The branch has the files of website/ at its root, which is what GitHub Pages serves from a branch, and nothing else of
# the repository, its history neither. It pushes nothing: CONTRIBUTING.md says how the site is published.
set -euo pipefail
cd "$(dirname "$0")/.."

ref=${1:-HEAD}
branch=gh-pages
commit=$(git rev-parse --verify --quiet "$ref^{commit}") || { echo "$ref isn't a commit here" >&2; exit 2; }
if [ "$ref" = HEAD ] && [ -n "$(git status --porcelain --untracked-files=all -- website)" ]; then
	echo "website/ has changes that aren't committed: the site is made from a commit" >&2
	exit 1
fi
tree=$(git rev-parse --verify --quiet "$commit:website") || { echo "$ref has no website/" >&2; exit 1; }
# Without this file GitHub runs the site through Jekyll, which leaves files out.
git cat-file -e "$tree:.nojekyll" 2>/dev/null || { echo "website/.nojekyll is missing in $ref" >&2; exit 1; }

old=$(git rev-parse --verify --quiet "refs/heads/$branch" || true)
if [ -n "$old" ] && [ "$(git rev-parse "$old^{tree}")" = "$tree" ]; then
	echo "$branch already has the site of $ref"
	exit 0
fi
new=$(git commit-tree "$tree" ${old:+-p "$old"} -m "The documentation of Upkeep $(git describe --tags --always "$commit")")
git update-ref "refs/heads/$branch" "$new" "$old"
echo "$branch has the site of $ref: $(git ls-tree -r --name-only "$new" | wc -l) files. Nothing is pushed"
