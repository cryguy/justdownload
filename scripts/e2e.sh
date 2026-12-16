#!/bin/sh
# Downloads a real file from huggingface.co, kills the download as soon as
# its state file records progress, and runs it again: the second run must
# continue from the saved state, and the file must match its sha256. With
# HF set to an hf 2.x executable, hf must then find the file offline.
#
# usage: scripts/e2e.sh [REPO FILE]
# Needs Go and network access. The default file is 1.5 GB, so that the
# first progress save (after 5 s) comes before the end even on a fast line;
# it lands in a temporary folder that is removed at the end.
set -eu

repo=${1:-openai-community/gpt2-medium}
file=${2:-model.safetensors}

cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export HF_HOME="$work/home"
# Progress events go to stderr even in agent mode, where the resume line is.
export HF_HUB_DISABLE_PROGRESS_BARS=0
bin="$work/justdownload"
go build -o "$bin" ./cmd/justdownload

done_bytes() {
	state=$(ls "$HF_HOME"/hub/*/blobs/*.partial.state 2>/dev/null | head -n 1)
	if [ -z "$state" ]; then
		echo 0
		return
	fi
	tr -d ' \n' <"$state" | sed 's/.*"done":\[//' | grep -o '\[[0-9]*,[0-9]*\]' |
		awk -F'[][,]' '{s += $3 - $2} END {print s + 0}'
}

size=$(curl -sI -H 'Accept-Encoding: identity' "https://huggingface.co/$repo/resolve/main/$file" |
	tr -d '\r' | awk -F': ' 'tolower($1) == "x-linked-size" {print $2}')
if [ -z "$size" ]; then
	echo "e2e: could not read the size of $repo/$file" >&2
	exit 1
fi
echo "e2e: $repo $file, $size bytes; killing the first run at its first saved progress"

"$bin" "$repo" "$file" --format agent >"$work/out1" 2>"$work/err1" &
pid=$!
deadline=$(($(date +%s) + 600))
while :; do
	if ! kill -0 "$pid" 2>/dev/null; then
		echo "e2e: the first run ended before it saved progress; pick a bigger file" >&2
		cat "$work/err1" >&2
		exit 1
	fi
	got=$(done_bytes)
	if [ "$got" -gt 0 ]; then
		break
	fi
	if [ "$(date +%s)" -ge "$deadline" ]; then
		echo "e2e: no progress was saved within 10 minutes" >&2
		exit 1
	fi
	sleep 1
done
kill "$pid"
wait "$pid" 2>/dev/null || true
saved=$(done_bytes)
echo "e2e: first run killed with $saved bytes saved"

"$bin" "$repo" "$file" --format agent >"$work/out2" 2>"$work/err2"
path=$(sed -n 's/^path=//p' "$work/out2" | tr -d '\r')
grep 'Resuming' "$work/err2" || {
	echo "e2e: the second run did not resume" >&2
	cat "$work/err2" >&2
	exit 1
}
sum=$(sha256sum <"$path" | cut -d' ' -f1)
etag=$(ls "$HF_HOME"/hub/*/blobs/ | grep -v '\.' | head -n 1)
if [ "$sum" != "$etag" ]; then
	echo "e2e: sha256 $sum does not match the etag $etag" >&2
	exit 1
fi
echo "e2e: resumed and complete, sha256 $sum"

if [ -n "${HF:-}" ]; then
	hfpath=$(HF_HUB_OFFLINE=1 "$HF" download "$repo" "$file" --format quiet | tr -d '\r')
	if [ "$hfpath" != "$path" ]; then
		echo "e2e: hf found '$hfpath', we wrote '$path'" >&2
		exit 1
	fi
	echo "e2e: hf finds the file offline"
fi
echo "e2e: ok"
