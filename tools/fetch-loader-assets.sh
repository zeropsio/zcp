#!/usr/bin/env bash
# Fetches the release loader's files a linux/amd64 zcp carries for the crossing (C10, C12) into
# internal/crossing/assets/: mate-boot-linux-amd64, mate-loader-linux-amd64 and the loader release's
# release.json. internal/crossing/loader-version pins the release and internal/crossing/loader-release.sha256
# the sha256 of its release.json; each binary must then have the size and sha256 that release.json
# names. An empty loader-version fetches nothing, and that zcp stays on today's updater.
set -euo pipefail
here="$(cd "$(dirname "$0")/.." && pwd)"
version="$(tr -d '[:space:]' < "$here/internal/crossing/loader-version")"
pin="$(tr -d '[:space:]' < "$here/internal/crossing/loader-release.sha256")"
dest="$here/internal/crossing/assets"
if [ -z "$version" ]; then
	echo "fetch-loader-assets: no loader version pinned; this zcp carries no loader"
	exit 0
fi
if [ -z "$pin" ]; then
	echo "fetch-loader-assets: loader v$version is pinned but loader-release.sha256 is empty" >&2
	exit 1
fi
sha() { if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi; }
base="${LOADER_RELEASE_BASE:-https://github.com/zeropsio/mate-loader/releases/download}/v$version"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
curl -fsSL --retry 3 -o "$work/release.json" "$base/release.json"
got="$(sha "$work/release.json")"
if [ "$got" != "$pin" ]; then
	echo "fetch-loader-assets: release.json of v$version has sha256 $got, pinned $pin" >&2
	exit 1
fi
for f in mate-boot-linux-amd64 mate-loader-linux-amd64; do
	want_sha="$(jq -r --arg n "$f" '.assets[] | select(.name == $n) | .sha256' "$work/release.json")"
	want_size="$(jq -r --arg n "$f" '.assets[] | select(.name == $n) | .size' "$work/release.json")"
	[ -n "$want_sha" ] || { echo "fetch-loader-assets: release.json of v$version names no $f" >&2; exit 1; }
	curl -fsSL --retry 3 -o "$work/$f" "$base/$f"
	size="$(wc -c < "$work/$f" | tr -d ' ')"
	if [ "$(sha "$work/$f")" != "$want_sha" ] || [ "$size" != "$want_size" ]; then
		echo "fetch-loader-assets: $f of v$version is not the one its release.json names" >&2
		exit 1
	fi
done
mv "$work/mate-boot-linux-amd64" "$work/mate-loader-linux-amd64" "$work/release.json" "$dest/"
echo "fetch-loader-assets: loader v$version: mate-boot, mate-loader and release.json carried"
