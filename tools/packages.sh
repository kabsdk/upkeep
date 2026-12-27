#!/usr/bin/env bash
# Makes the .rpm and .deb packages from the programs in bin/: make packages. nfpm makes them from dist/packages/, so
# this needs neither rpmbuild nor Debian's tools. It is pinned, and kept in ~/.cache/upkeep.
#   BIN              where the programs are: bin
#   OUT              where the packages go: bin/packages, which is emptied of Upkeep's packages first
#   PACKAGE_VERSION  a release's, such as 0.1.0. Without one, the time and the commit: 0~20261220163711.870c47a, so that
#                    a later commit is a newer package, and any release is newer than all of them
#   UNCOMMITTED      yes: also a release of what is not committed, as the install test makes them
# The same commit gives the same packages: their files have the commit's time.
set -euo pipefail
cd "$(dirname "$0")/.."

nfpm_version=v2.49.2
BIN=${BIN:-bin}
OUT=${OUT:-bin/packages}
[ $# = 0 ] || { echo "usage: $0 (make packages)" >&2; exit 2; }
# The version is how an operator tells what is installed, so the programs must be of the one that the package says.
commit=$(bash tools/version.sh)
if [[ $commit = *-dirty && -n ${PACKAGE_VERSION:-} && ${UNCOMMITTED:-} != yes ]]; then
	echo "$PACKAGE_VERSION would have what is not in the commit: see git status, and commit it or take it away" >&2
	exit 1
fi
built=${PACKAGE_VERSION:-$commit}
native=$([ "$(go env GOARCH)" != "$(go env GOHOSTARCH)" ] || echo yes) # programs for another architecture do not run here
for program in upkeep-agent upkeep-connect upkeep-metrics upkeep-server upkeepctl; do
	[ -x "$BIN/$program" ] || { echo "$BIN/$program is missing: make packages builds it" >&2; exit 1; }
	[ "$native" = yes ] || continue
	says=$("$BIN/$program" version) || { echo "$BIN/$program does not run here" >&2; exit 1; }
	[ "${says##* }" = "$built" ] || { echo "$BIN/$program is version ${says##* }, and this makes packages of $built. Run make packages, and for a release make packages PACKAGE_VERSION=0.1.0" >&2; exit 1; }
done

SOURCE_DATE_EPOCH=$(git log -1 --format=%ct)
if [ -z "${PACKAGE_VERSION:-}" ]; then
	PACKAGE_VERSION=0~$(date -u -d "@$SOURCE_DATE_EPOCH" +%Y%m%d%H%M%S).$(git rev-parse --short HEAD)
	[[ $built != *-dirty ]] || PACKAGE_VERSION+=.dirty
fi
[[ $PACKAGE_VERSION =~ ^[0-9][A-Za-z0-9.~+]*$ ]] ||
	{ echo "PACKAGE_VERSION=$PACKAGE_VERSION: give a version such as 0.1.0: digits, letters, and . ~ +" >&2; exit 2; }
PACKAGE_ARCH=$(go env GOARCH)

# What is linked into the programs asks for its licence and notices to go with them. Go's own is golang.org/x/net's too.
notices=$(mktemp -d)
trap 'rm -rf -- "$notices"' EXIT
NOTICES=$notices/copyright
{
	echo "Upkeep, https://github.com/kabsdk/upkeep"
	echo
	cat LICENSE
	echo
	echo "upkeep-server also has the font of its web interface, Manrope: its licence is the last one below."
	echo
	echo "The programs also contain the Go standard library, which has the same licence as golang.org/x/net below, and these:"
	go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/... | sort -u | grep . |
		while read -r module version dir; do
			files=$(find "$dir" -maxdepth 1 -type f \( -iname 'licen[cs]e*' -o -iname 'copying*' -o -iname 'notice*' -o -iname 'patents*' \) | sort)
			[ -n "$files" ] || { echo "$module $version has no licence file in $dir" >&2; exit 1; }
			while read -r file; do printf '\n==== %s %s: %s\n\n' "$module" "$version" "$(basename "$file")"; cat "$file"; done <<<"$files"
		done
	printf '\n==== Manrope, the font of the web interface of upkeep-server\n\n'
	cat internal/server/page/manrope-LICENSE.txt
} >"$NOTICES"

dir=${XDG_CACHE_HOME:-$HOME/.cache}/upkeep/nfpm-$nfpm_version
[ -x "$dir/nfpm" ] || env -u GOOS -u GOARCH GOBIN="$dir" go install "github.com/goreleaser/nfpm/v2/cmd/nfpm@$nfpm_version"

mkdir -p "$OUT"
rm -f -- "$OUT"/upkeep*.rpm "$OUT"/upkeep*.deb
export BIN NOTICES PACKAGE_VERSION PACKAGE_ARCH SOURCE_DATE_EPOCH
for package in upkeep-agent upkeep-server upkeepctl; do
	for format in rpm deb; do
		"$dir/nfpm" package --config "dist/packages/$package.yaml" --packager "$format" --target "$OUT/" >/dev/null
	done
done
ls -1 "$OUT"/upkeep*.rpm "$OUT"/upkeep*.deb
