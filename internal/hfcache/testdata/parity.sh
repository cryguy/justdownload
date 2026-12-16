#!/bin/bash
# Writes a cache and a --local-dir with hfcache, then reads them with
# huggingface_hub itself, offline: once with symlinks, once without.
# Needs a python with huggingface_hub installed; not part of go test.
#
# Usage: internal/hfcache/testdata/parity.sh <python>   (from the repo root)
set -euo pipefail
py=${1:?usage: parity.sh <python with huggingface_hub>}
here=$(cd "$(dirname "$0")" && pwd)
status=0
for disable in 0 1; do
	work=$(mktemp -d)
	if command -v cygpath >/dev/null; then work=$(cygpath -m "$work"); fi
	echo "== symlinks disabled: $disable, in $work"
	HFCACHE_PARITY_DIR=$work HFCACHE_PARITY_DISABLE_SYMLINKS=$disable \
		go test -count=1 -run '^TestParityFixture$' ./internal/hfcache >/dev/null
	"$py" -I "$here/parity.py" "$work" || status=1
	rm -rf "$work"
done
exit $status
