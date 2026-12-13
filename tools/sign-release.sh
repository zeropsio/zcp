#!/usr/bin/env bash
# Signs a zcp release's binaries (C8): <asset>.manifest.json for every zcp binary in <dir>, each for
# its os and arch, and manifest.json (the linux/amd64 one, the loader's index entry). The tool is the
# loader repository's mate-release at the version internal/crossing/loader-version pins. With no
# loader pinned nothing is signed and the release is as before; with one pinned the key is required,
# since a zcp that carries the root takes only signed releases.
#   tools/sign-release.sh <tag> <dir>
# Key: ZCP_RELEASE_KEY (an Actions secret), or ZCP_RELEASE_KEY_FILE for a test kit. MATE_RELEASE names a
# built mate-release instead of installing the pinned one.
set -euo pipefail
tag="$1"
dir="$2"
here="$(cd "$(dirname "$0")/.." && pwd)"
loader="$(tr -d '[:space:]' < "$here/internal/crossing/loader-version")"
if [ -z "$loader" ]; then
	echo "sign-release: no loader pinned; nothing signed"
	exit 0
fi
if [ -n "${ZCP_RELEASE_KEY_FILE:-}" ]; then
	key=(--key-file "$ZCP_RELEASE_KEY_FILE")
elif [ -n "${ZCP_RELEASE_KEY:-}" ]; then
	key=(--key-env ZCP_RELEASE_KEY)
else
	echo "sign-release: loader v$loader is pinned but ZCP_RELEASE_KEY is not set" >&2
	exit 1
fi
tool="${MATE_RELEASE:-}"
if [ -z "$tool" ]; then
	bin="$(mktemp -d)"
	GOBIN="$bin" go install "github.com/zeropsio/mate-loader/cmd/mate-release@v$loader"
	tool="$bin/mate-release"
fi
version="${tag#v}"
# A prerelease (RELEASE-CHANNEL) is signed dev, which no stable zcp or loader takes.
channel=stable
if grep -qx prerelease "$here/RELEASE-CHANNEL" 2>/dev/null; then
	channel=dev
fi
floor="$(sed -n 's/^[[:space:]]*MinimumMateVersion = "\(.*\)"/\1/p' "$here/internal/mate/manifest.go")"
[ -n "$floor" ] || { echo "sign-release: MinimumMateVersion not found" >&2; exit 1; }
caps=()
while IFS= read -r c; do caps+=(--capability "$c"); done < <("$dir/zcp-linux-amd64" capabilities --json | jq -r '.capabilities[]')
for pair in zcp-linux-amd64:linux:amd64 zcp-darwin-amd64:darwin:amd64 zcp-darwin-arm64:darwin:arm64 zcp-win-x64.exe:windows:amd64; do
	IFS=: read -r asset os arch <<< "$pair"
	[ -f "$dir/$asset" ] || { echo "sign-release: $asset missing in $dir" >&2; exit 1; }
	"$tool" sign-manifest "${key[@]}" --repository zeropsio/zcp --component zcp --version "$version" --channel "$channel" \
		--file "$dir/$asset" --asset "$asset" --os "$os" --arch "$arch" --floor "mate=$floor" "${caps[@]}" > "$dir/$asset.manifest.json"
done
cp "$dir/zcp-linux-amd64.manifest.json" "$dir/manifest.json"
echo "sign-release: zcp $version ($channel) signed for 4 platforms"
