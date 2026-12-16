#!/bin/sh
# Builds the release artifacts of justdownload-hf VERSION into dist/:
#   justdownload-hf-<os>-<arch>[.exe]   the CLIs
#   SHA256SUMS                          over the CLIs
# VERSION becomes main.version.
set -eu

if [ $# -ne 1 ]; then
	echo "usage: scripts/build.sh VERSION" >&2
	exit 2
fi
version=$1
case $version in
'' | [.-]* | *[!A-Za-z0-9_.-]*)
	echo "build.sh: VERSION must match [A-Za-z0-9_][A-Za-z0-9_.-]*, got '$version'" >&2
	exit 2
	;;
esac

cd "$(dirname "$0")/.."
ldflags="-s -w -X main.version=$version"

rm -rf dist
mkdir -p dist

for os in windows darwin linux; do
	for arch in amd64 arm64; do
		out=dist/justdownload-hf-$os-$arch
		if [ "$os" = windows ]; then
			out=$out.exe
		fi
		CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "$ldflags" -o "$out" ./cmd/justdownload-hf
	done
done

(cd dist && sha256sum justdownload-hf-* >SHA256SUMS)

for f in dist/justdownload-hf-* dist/SHA256SUMS; do
	printf '%10d  %s\n' "$(wc -c <"$f")" "$f"
done
