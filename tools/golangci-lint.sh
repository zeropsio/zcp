#!/bin/bash
# Runs the golangci-lint version .golangci.yaml needs (v2; a v1 binary rejects
# the config). Resolution: this checkout's bin/, then the main checkout's bin/
# (a linked worktree shares its git common dir and has no gitignored bin/),
# else the pinned version is installed into this checkout's bin/. PATH is never
# consulted: a stray v1 there is what breaks the hooks. Keep VERSION equal to
# the golangci-lint-action version in .github/workflows/ci.yml.
#
# golangci-lint keys its analysis cache by each file's absolute path, so every worktree
# re-lints from nothing (a range lint: about 70 s and 5 GB in a fresh worktree, under 2 s
# from a warm cache). So a run lints this checkout through one path per repository,
# <git common dir>/lint/<repo>, a symlink repointed here under an exclusive lock held for
# the whole run: worktrees share one cache keyed by file content, and one lint per
# repository runs at a time instead of several stacking on one machine.
set -euo pipefail

VERSION=2.8.0
ROOT=$(cd "$(dirname "$0")/.." && pwd -P)
COMMON=$(git -C "$ROOT" rev-parse --path-format=absolute --git-common-dir)

# The Go every lint reads the standard library of: golangci-lint v2.8 cannot read what Go 1.26 and
# later compile, so it lints against the release go.mod's go line names as zcp's floor, which no
# code may use more of (vet's stdversion); builds and govulncheck use go.mod's toolchain. Raising
# the go line past 1.25 fails here until golangci-lint moves (v2.14 reads Go 1.27). Keep it equal to
# the lint job's Go in .github/workflows/ci.yml.
export GOTOOLCHAIN=go1.25.12

pinned() {
	[ -x "$1" ] && [ "$("$1" version --short 2>/dev/null)" = "$VERSION" ]
}

if [ -z "${ZCP_LINT_LOCKED:-}" ]; then
	mkdir -p "$COMMON/lint"
	# The lock's descriptor stays open across exec ($^F), so it is held until the lint ends.
	ZCP_LINT_LOCKED=1 exec perl -MFcntl=:flock -e \
		'$^F = 255; open(my $l, ">>", shift) or die "lint lock: $!\n"; flock($l, LOCK_EX) or die "lint lock: $!\n"; exec @ARGV or die "lint: $!\n"' \
		"$COMMON/lint/.lock" "$0" "$@"
fi
STABLE="$COMMON/lint/$(basename "$(dirname "$COMMON")")"
HERE=$(pwd -P)
ln -sfn "$ROOT" "$STABLE"
case "$HERE/" in
"$ROOT"/*) cd "$STABLE${HERE#"$ROOT"}" ;;
esac

for lint in "$ROOT/bin/golangci-lint" "$(dirname "$COMMON")/bin/golangci-lint"; do
	pinned "$lint" && exec "$lint" "$@"
done

echo "golangci-lint: installing v$VERSION into $ROOT/bin" >&2
GOBIN="$ROOT/bin" go install "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v$VERSION" >&2
exec "$ROOT/bin/golangci-lint" "$@"
