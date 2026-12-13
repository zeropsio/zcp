#!/usr/bin/env bash
# Fetches the release loader's files a linux/amd64 zcp carries for the crossing (C10, C12) into
# internal/crossing/assets/. The version comes from internal/crossing/loader-version; an empty file
# fetches nothing, and that zcp stays on today's updater. The crossing verifies every file under the
# carried root before it installs anything, so a wrong download refuses to cross.
set -euo pipefail
here="$(cd "$(dirname "$0")/.." && pwd)"
version="$(tr -d '[:space:]' < "$here/internal/crossing/loader-version")"
dest="$here/internal/crossing/assets"
if [ -z "$version" ]; then
	echo "fetch-loader-assets: no loader version pinned; this zcp carries no loader"
	exit 0
fi
base="https://github.com/zeropsio/mate-loader/releases/download/v$version"
files=(mate-boot-linux-amd64 mate-boot-linux-amd64.manifest.json mate-loader-linux-amd64 mate-loader-linux-amd64.manifest.json root.json)
# --root-only: every other binary carries the root alone, under which a standalone zcp takes only a
# signed release (internal/update/signed.go).
if [ "${1:-}" = "--root-only" ]; then
	files=(root.json)
fi
for f in "${files[@]}"; do
	curl -fsSL --retry 3 -o "$dest/$f" "$base/$f"
done
echo "fetch-loader-assets: loader v$version: ${files[*]} carried"
