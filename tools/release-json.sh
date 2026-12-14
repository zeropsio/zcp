#!/usr/bin/env bash
# Writes a zcp release's release.json (loader design C8) into <dir>, beside the binaries it names:
# zcp-linux-amd64, zcp-darwin-amd64, zcp-darwin-arm64 and zcp-win-x64.exe, each with its size and
# sha256, the Mate floor and zcp's capabilities. The tool is the loader repository's mate-release
# release-json at the version internal/crossing/loader-version pins (MATE_RELEASE names a built one);
# with no loader pinned the release publishes no release.json, as before. Nothing is signed.
#   tools/release-json.sh <tag> <dir>
set -euo pipefail
tag="$1"
dir="$(cd "$2" && pwd)"
here="$(cd "$(dirname "$0")/.." && pwd)"
loader="$(tr -d '[:space:]' < "$here/internal/crossing/loader-version")"
tool="${MATE_RELEASE:-}"
if [ -z "$tool" ] && [ -z "$loader" ]; then
	echo "release-json: no loader pinned; no release.json"
	exit 0
fi
if [ -z "$tool" ]; then
	bin="$(mktemp -d)"
	GOBIN="$bin" go install "github.com/zeropsio/mate-loader/cmd/mate-release@v$loader"
	tool="$bin/mate-release"
fi
# A prerelease (RELEASE-CHANNEL) is channel dev, which no standalone zcp or loader takes.
channel=stable
if grep -qx prerelease "$here/RELEASE-CHANNEL" 2>/dev/null; then
	channel=dev
fi
floor="$(sed -n 's/^[[:space:]]*MinimumMateVersion = "\(.*\)"/\1/p' "$here/internal/mate/manifest.go")"
[ -n "$floor" ] || { echo "release-json: MinimumMateVersion not found" >&2; exit 1; }
args=()
for asset in zcp-linux-amd64 zcp-darwin-amd64 zcp-darwin-arm64 zcp-win-x64.exe; do
	[ -f "$dir/$asset" ] || { echo "release-json: $asset missing in $dir" >&2; exit 1; }
	args+=(--asset "$asset")
	# its zstd form, named packed by mate-release >= 1.4.0 (encoding zstd, of $asset)
	if [ -f "$dir/$asset.zst" ]; then args+=(--asset "$asset.zst"); fi
done
while IFS= read -r c; do args+=(--capability "$c"); done < <("$dir/zcp-linux-amd64" capabilities --json | jq -r '.capabilities[]')
(cd "$dir" && "$tool" release-json --repository zeropsio/zcp --component zcp --version "${tag#v}" --channel "$channel" \
	--floor "mate=$floor" "${args[@]}") > "$dir/release.json.tmp"
mv "$dir/release.json.tmp" "$dir/release.json"
echo "release-json: zcp ${tag#v} ($channel): release.json written"
