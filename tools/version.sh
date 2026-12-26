#!/usr/bin/env bash
# The version of what is in this checkout, as the programs report it: the commit, or its tag, and -dirty when what goes
# into the programs or the packages is not as committed. That is also a file that git does not know yet, which Go compiles.
cd "$(dirname "$0")/.." || exit 1
version=$(git describe --tags --always --dirty 2>/dev/null) || { echo dev; exit 0; }
if [[ $version != *-dirty ]] && [ -n "$(git status --porcelain --untracked-files=all -- cmd internal dist tools docs/agent.yaml monitoring/alerts.yml go.mod go.sum LICENSE)" ]; then
	version+=-dirty
fi
echo "$version"
