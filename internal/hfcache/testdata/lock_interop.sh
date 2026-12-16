#!/bin/bash
# Lock interop between Python's filelock (hf's lock) and hfcache.Lock, both
# ways. Builds the hfcache test binary as the Go side; needs a python with
# filelock (and, optionally, huggingface_hub). Not part of go test.
#
# Usage: internal/hfcache/testdata/lock_interop.sh <python>   (from the repo root)
set -euo pipefail
py=${1:?usage: lock_interop.sh <python with filelock>}
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
if command -v cygpath >/dev/null; then work=$(cygpath -m "$work"); fi
bin=$work/hfcache.test$(go env GOEXE)
go test -c -o "$bin" ./internal/hfcache
status=0
"$py" "$here/lock_interop.py" "$bin" "$work/.locks/models--org--name/abc.lock" || status=1
rm -rf "$work"
exit $status
