#!/usr/bin/env bash
# Makes the Go code of proto/ again: make proto. A build does not need this, as the code is checked in.
# protoc and its two plugins are pinned, and kept in ~/.cache/upkeep. protoc is checked against the SHA-256 that it had
# when it was pinned here.
set -euo pipefail
cd "$(dirname "$0")/.."

protoc_version=37.0
declare -A protoc_sha256=(
	[x86_64]=afa8f4004b4c8f446c03359258f6819d57bf061e6a92d5d52b42949a28c6ba88
	[aarch_64]=65c266336ad9eaa4ba9eea385ba33f226286dedb04f299bc428f359bafa78460
)
go_version=v1.36.11  # google.golang.org/protobuf, as in go.mod
grpc_version=v1.6.2  # google.golang.org/grpc/cmd/protoc-gen-go-grpc

arch=$(uname -m)
[ "$arch" = aarch64 ] && arch=aarch_64
[ -n "${protoc_sha256[$arch]:-}" ] || { echo "no protoc for $arch here" >&2; exit 1; }
dir=${XDG_CACHE_HOME:-$HOME/.cache}/upkeep/protoc-$protoc_version-$arch
if [ ! -x "$dir/bin/protoc" ]; then
	tmp=$(mktemp -d)
	trap 'rm -rf -- "$tmp"' EXIT
	zip=protoc-$protoc_version-linux-$arch.zip
	curl -fsSL -o "$tmp/$zip" "https://github.com/protocolbuffers/protobuf/releases/download/v$protoc_version/$zip"
	echo "${protoc_sha256[$arch]}  $tmp/$zip" | sha256sum -c --quiet
	mkdir -p "$dir"
	python3 -I -c 'import sys, zipfile; zipfile.ZipFile(sys.argv[1]).extractall(sys.argv[2])' "$tmp/$zip" "$dir"
	chmod +x "$dir/bin/protoc"
fi
GOBIN="$dir/bin" go install "google.golang.org/protobuf/cmd/protoc-gen-go@$go_version"
GOBIN="$dir/bin" go install "google.golang.org/grpc/cmd/protoc-gen-go-grpc@$grpc_version"

PATH="$dir/bin:$PATH" protoc -I proto \
	--go_out=. --go_opt=module=github.com/kabsdk/upkeep \
	--go-grpc_out=. --go-grpc_opt=module=github.com/kabsdk/upkeep \
	proto/upkeep/v1/upkeep.proto
