#!/bin/bash
# mate dev push — deliver dev builds to a zcp container by hand, no release.
#
# Unreleased mate work ships nothing while it is built: the modified zcp binary
# and the forked mate server are copied into the target container over VPN +
# ssh and handed to zcp's in-place updater, the one owner of which build runs
# (docs/spec-mate.md §2.1a): every mode first places the dev pin, then
# `zcp update <binary>` / `zcp mate update <tarball>` place the build and
# request it, and the updater drains, reloads, judges and commits it. The build
# stays while the pin is active; once it ends the updater's next run replaces it
# with the newest release. A redeploy replaces the container and loses both.
#
# Usage:
#   ./eval/scripts/mate-dev-push.sh          # zcp (default)
#   ./eval/scripts/mate-dev-push.sh zcp      # build zcp → zcp update <binary> → wait for the commit
#   ./eval/scripts/mate-dev-push.sh mate     # build fork → pack → zcp mate update <tarball> → wait for the commit
#   ./eval/scripts/mate-dev-push.sh all      # both
#
# Environment:
#   EVAL_REMOTE_HOST  ssh host (default: zcp — resolves inside whichever project VPN is up)
#   EVAL_SSH_OPTS     ssh/scp options replacing the unchecked-host-key default
#   MATE_REPO           fork checkout (default: ../z3 next to this repo)
#   MATE_DEV_BASE_VERSION  optional canonical MAJOR.MINOR.PATCH of an official
#                     fetched release whose validated source is an ancestor of HEAD;
#                     needed when static package version is below zcp's runtime floor
#   MATE_PREFIX         npm prefix on the container mate lives under (default:
#                     /home/zerops/.zcp/mate); a node-pty prebuild is taken from it
#   MATE_COMMIT_WAIT    seconds to wait for the updater's commit (default: 600)
#   MATE_SKIP_WEB=1     reuse apps/web/dist instead of rebuilding the web client
#   MATE_BASE_PATH      public path prefix baked into the web bundle (default: /mate,
#                     what a release bakes in per spec-mate C-6; empty = root-served)
#   MATE_NODE_PTY_PREBUILD  directory holding a linux-x64 pty.node to bundle (default:
#                     taken from an install on the container, else built in Docker)
#   MATE_HOSTED_APP_CHANNEL  REMOVED — the container bundle no longer claims to be the hosted app
#   MATE_DEV_PIN        how long the dev builds stay pinned, a Go duration of at
#                     most 168h (default: 24h)
#   MATE_DEV_PIN_REASON why they are pinned (default: dev push <mode> <zcp branch>@<short sha>)

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_DIR="$(cd "$SCRIPT_DIR/../.." && pwd)"
REMOTE_HOST="${EVAL_REMOTE_HOST:-zcp}"
MATE_REPO="${MATE_REPO:-$(cd "$PROJECT_DIR/.." && pwd)/z3}"
MATE_PREFIX="${MATE_PREFIX:-/home/zerops/.zcp/mate}"
COMMIT_WAIT="${MATE_COMMIT_WAIT:-600}"
WHAT="${1:-zcp}"

# Container host keys rotate on every recreate: unchecked unless EVAL_SSH_OPTS
# (a word-split option list) supplies the options.
# shellcheck disable=SC2206
SSH_OPTS=(${EVAL_SSH_OPTS:--o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR})
remote() { ssh "${SSH_OPTS[@]}" "$REMOTE_HOST" "$@"; }

# node-pty ships no Linux prebuild and a container has no compiler, so a release
# tarball carries its own pty.node (the fork's bundleNodePty.ts); a dev tarball
# must too, or `npm install` dies in node-gyp. Prints the directory holding it.
node_pty_prebuild() {
  if [ -n "${MATE_NODE_PTY_PREBUILD:-}" ]; then echo "$MATE_NODE_PTY_PREBUILD"; return; fi
  local version cache found
  version="$(node -p "require('$MATE_REPO/apps/server/node_modules/node-pty/package.json').version")"
  cache="$MATE_REPO/builds/node-pty-linux-x64/$version"
  if [ -f "$cache/pty.node" ]; then echo "$cache"; return; fi
  mkdir -p "$cache"
  # Any release installed on the container bundles one; take it when the version matches.
  found="$(remote "for d in '$MATE_PREFIX'/versions/*/node_modules/zerops-mate/node_modules/node-pty; do
      [ -f \"\$d/prebuilds/linux-x64/pty.node\" ] && grep -q '\"version\": \"$version\"' \"\$d/package.json\" &&
        { echo \"\$d/prebuilds/linux-x64/pty.node\"; break; }
    done" || true)"
  if [ -n "$found" ]; then
    echo "==> node-pty $version linux-x64 prebuild from $REMOTE_HOST:$found" >&2
    scp "${SSH_OPTS[@]}" "$REMOTE_HOST:$found" "$cache/pty.node" >&2
  elif command -v docker >/dev/null 2>&1; then
    # The release workflow's recipe; amd64 even on an arm Mac, the container's platform.
    echo "==> Building node-pty $version for linux-x64 in Docker..." >&2
    docker run --rm --platform linux/amd64 -v "$cache:/out" -e "NODE_PTY_VERSION=$version" node:22-bullseye bash -ec '
      mkdir /w && cd /w && npm init -y >/dev/null
      npm install --no-audit --no-fund "node-pty@${NODE_PTY_VERSION}" >/dev/null
      cp node_modules/node-pty/build/Release/pty.node /out/pty.node
    ' >&2
  else
    echo "No linux-x64 pty.node for node-pty $version: no install on $REMOTE_HOST bundles it and Docker is missing." >&2
    echo "Set MATE_NODE_PTY_PREBUILD to a directory holding one." >&2
    exit 1
  fi
  echo "$cache"
}

# hand_over copies a build to the container and hands it to the updater: `zcp $1 <path>` places
# it under the pinned version it reads and requests it, and shows zcp's answer.
hand_over() {
  local verb="$1" artifact="$2" tmp out
  tmp="$(remote 'mktemp /tmp/mate-dev-push.XXXXXX')"
  [[ "$tmp" =~ ^/tmp/mate-dev-push\.[A-Za-z0-9]+$ ]] || { echo "invalid upload path: $tmp" >&2; exit 1; }
  scp "${SSH_OPTS[@]}" "$artifact" "$REMOTE_HOST:$tmp" >&2
  out="$(remote "chmod 0755 $(shell_quote "$tmp") && $verb $(shell_quote "$tmp"); rc=\$?; rm -f $(shell_quote "$tmp"); exit \$rc")" || { echo "$verb failed: $out" >&2; exit 1; }
  echo "$out" >&2
}

# wait_for runs $2 on the container until it prints $1 or COMMIT_WAIT seconds pass: the updater
# commits a requested build after its drain, reload and judgement.
wait_for() {
  local want="$1" probe="$2" got="" end=$((SECONDS + COMMIT_WAIT))
  while [ $SECONDS -lt $end ]; do
    got="$(remote "$probe" 2>/dev/null || true)"
    [ "$got" = "$want" ] && { echo "==> committed: $want"; return; }
    sleep 5
  done
  echo "the updater did not commit $want within ${COMMIT_WAIT}s (runs: $got); read zcp mate status and journalctl -u zcp-update" >&2
  exit 1
}

push_zcp() {
  echo "### zcp binary → $REMOTE_HOST"
  local version
  # A dev zcp never carries a release's name (`zcp update <binary>` refuses one).
  version="$(git -C "$PROJECT_DIR" describe --tags --always --dirty)-dev.$(git -C "$PROJECT_DIR" rev-parse --short HEAD)"
  (cd "$PROJECT_DIR" && make linux-amd VERSION="$version")
  hand_over "zcp update" "$PROJECT_DIR/builds/zcp-linux-amd64"
  wait_for "$version" "readlink ~/.zcp/zcp/last-good | sed 's|^versions/||'"
}

push_mate() {
  echo "### mate server (fork) → $REMOTE_HOST:$MATE_PREFIX"
  [ -d "$MATE_REPO/apps/server" ] || { echo "fork not found at $MATE_REPO (set MATE_REPO)"; exit 1; }

  local version="$1" tarball prebuild

  # vp is the fork's toolchain CLI; a shell without it on PATH uses the
  # fork's own copy from its dependencies.
  local vp
  vp="$(command -v vp 2>/dev/null || true)"
  if [ -z "$vp" ]; then
    vp="$MATE_REPO/node_modules/.bin/vp"
    [ -x "$vp" ] || { echo "vp not found: not on PATH, nor at $vp (install the fork's dependencies once, or put vp on PATH)"; exit 1; }
  fi

  local original_dir="$PWD"
  cd "$MATE_REPO"
  # Upstream moves daily and brings new dependencies; a rebase without a
  # reinstall fails the web build on an unresolved import. Fast when current.
  echo "==> Syncing dependencies (vp install --frozen-lockfile)..."
  "$vp" install --frozen-lockfile
  prebuild="$(node_pty_prebuild)"
  if [ "${MATE_SKIP_WEB:-0}" != "1" ]; then
    echo "==> Building web client (base path: ${MATE_BASE_PATH-/mate})..."
    # No VITE_HOSTED_APP_CHANNEL: the container bundle is NOT the hosted app. It used to claim it
    # was, because otherwise the client booted in local-server mode and /mate/ redirected to /pair
    # (S7-3, 2026-08-29) — the lie also mislabelled the stage "Latest" and emptied the connection
    # source. W4-F6-DOOR removed the need: a requires-auth gate advertising zerops-identity is a
    # Zerops door, so /mate/ renders the Zerops sign-in, and the honest hosted-static answer (false)
    # is what lets the container register its own primary environment.
    VITE_BASE_PATH="${MATE_BASE_PATH-/mate}" "$vp" run --filter @t3tools/web build
  fi
  # The server embeds its package version at build time, as in a release.
  # Keep the validated artifact version scoped to build + pack, restoring bytes
  # on normal completion, failures, and signals sent to this script or its group.
  local manifest="$PWD/apps/server/package.json" manifest_backup
  manifest_backup="$(mktemp)"
  cp "$manifest" "$manifest_backup"
  trap "$(printf 'cp %q %q && rm -f %q' "$manifest_backup" "$manifest" "$manifest_backup")" EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM
  node - "$manifest" "$version" <<'NODE'
const fs = require("node:fs");
const manifest = process.argv[2];
const pkg = JSON.parse(fs.readFileSync(manifest, "utf8"));
pkg.version = process.argv[3];
fs.writeFileSync(manifest, JSON.stringify(pkg, null, 2) + "\n");
NODE
  echo "==> Building server bundle + client copy..."
  node apps/server/scripts/cli.ts build
  echo "==> Packing zerops-mate@$version..."
  rm -rf builds/mate && mkdir -p builds/mate
  node apps/server/scripts/cli.ts pack --out builds/mate --app-version "$version" --node-pty-prebuild "$prebuild"
  cp "$manifest_backup" "$manifest"
  rm -f "$manifest_backup"
  trap - EXIT HUP INT TERM
  cd "$original_dir"
  tarball="$(ls "$MATE_REPO"/builds/mate/*.tgz | head -n 1)"
  echo "==> Tarball: $tarball ($(du -h "$tarball" | cut -f1))"
  # A Mate that declares no mate.contract is one the release loader never starts: an uncrossed Mate
  # container cannot cross with it, and the zcp without an in-place updater would never replace it.
  if ! tar -xzOf "$tarball" package/package.json | node -e 'let s="";process.stdin.on("data",d=>s+=d).on("end",()=>process.exit((JSON.parse(s).mate?.contract ?? 0) >= 1 ? 0 : 1))'; then
    echo "$tarball declares no mate.contract (package/package.json): rebase the Mate onto a release that declares one; nothing was pushed" >&2
    exit 1
  fi

  hand_over "zcp mate update" "$tarball"
  wait_for "$version" "readlink '$MATE_PREFIX/last-good' | sed 's|^versions/||'"
}

# The dev pin goes in before any build lands: without it `zcp update <binary>`
# and `zcp mate update <tarball>` refuse, and the updater replaces a dev build
# with the newest release at its next run.
place_pin() {
  local pin="${MATE_DEV_PIN:-24h}" reason="${MATE_DEV_PIN_REASON:-}"
  if [ -z "$reason" ]; then
    reason="dev push $WHAT $(git -C "$PROJECT_DIR" rev-parse --abbrev-ref HEAD)@$(git -C "$PROJECT_DIR" rev-parse --short HEAD)"
  fi
  echo "==> Pinning the dev builds on $REMOTE_HOST for $pin..."
  if remote "zcp mate pin --for $(shell_quote "$pin") --reason $(shell_quote "$reason")"; then
    return
  fi
  if remote "zcp mate pin --help" >/dev/null 2>&1; then
    echo "placing the dev pin on $REMOTE_HOST failed (above); nothing was pushed" >&2
  else
    echo "the zcp on $REMOTE_HOST does not pin dev builds; restart the container to get the current release, then push again" >&2
  fi
  exit 1
}

# shell_quote prints $1 as one single-quoted word for the remote shell, any
# single quote in it closed, escaped and reopened.
shell_quote() {
  local q="'\\''"
  printf "'%s'" "${1//\'/$q}"
}

case "$WHAT" in
  zcp) place_pin; push_zcp ;;
  mate|all)
    # Reject an unsupported base before even the zcp half of an all push.
    version="$(node "$SCRIPT_DIR/mate-dev-version.mjs" "$MATE_REPO")"
    place_pin
    if [ "$WHAT" = "all" ]; then push_zcp; fi
    push_mate "$version"
    ;;
  *) echo "usage: $0 [zcp|mate|all]"; exit 2 ;;
esac

echo "### done"
