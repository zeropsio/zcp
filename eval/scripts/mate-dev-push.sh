#!/bin/bash
# mate dev push — deliver dev builds to a zcp container by hand, no release.
#
# Unreleased mate work ships nothing while it is built: the modified zcp binary
# and the forked mate server are copied into the target container over VPN +
# ssh and handed to its release loader, the one owner of which build runs
# (docs/mate-contract.md, The release loader): every mode first places the dev
# pin, then `zcp update --wait <binary>` / `zcp mate update --wait <tarball>`
# write a dev request and wait for the loader's receipt, after its drain and
# start. The build stays while the pin is active; once it ends the loader
# replaces it with the newest release. A redeploy replaces the container and
# loses both. The container must be crossed to the loader.
#
# Usage:
#   ./eval/scripts/mate-dev-push.sh          # zcp (default)
#   ./eval/scripts/mate-dev-push.sh zcp      # build zcp → zcp update --wait <binary> → the loader's receipt
#   ./eval/scripts/mate-dev-push.sh mate     # build fork → pack → the release's artifact (Docker) → zcp mate update --wait <artifact> → the loader's receipt
#   ./eval/scripts/mate-dev-push.sh all      # both
#
# Every build gets a version of its own, `-dev.g<sha>.<UTC build time>`: the loader refuses a dev build
# under its committed version, so a rebuild of the same commit (a dirty tree) needs a new name.
#
# The Mate goes to the loader as a release ships it: the fork's scripts/build-mate-artifact.sh turns
# the packed tarball into mate-<version>-linux-amd64.tgz (its dependency closure, an executable
# bin/mate) and smokes it, run in Docker on linux/amd64, the container's platform.
#
# Environment:
#   EVAL_REMOTE_HOST  ssh host (default: zcp — resolves inside whichever project VPN is up)
#   EVAL_SSH_OPTS     ssh/scp options replacing the unchecked-host-key default
#   MATE_REPO           fork checkout (default: ../z3 next to this repo)
#   MATE_ARTIFACT_IMAGE  Docker image the Mate artifact is built in (default: node:24-bookworm,
#                     the fork's engines.node)
#   MATE_DEV_BASE_VERSION  optional canonical MAJOR.MINOR.PATCH of an official
#                     fetched release whose validated source is an ancestor of HEAD;
#                     needed when static package version is below zcp's runtime floor
#   MATE_PREFIX         npm prefix on the container mate lives under (default:
#                     /home/zerops/.zcp/mate); a node-pty prebuild is taken from it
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
WHAT="${1:-zcp}"
# One build time for the whole push names every build in it (see the header).
BUILD_STAMP="$(date -u +%Y%m%d%H%M%S)"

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
  # Any release installed on the container bundles one (the loader's under versions/mate/<v>/package,
  # an uncrossed install's under MATE_PREFIX); take it when the version matches.
  found="$(remote "for d in /var/lib/mate-loader/versions/mate/*/package/node_modules/node-pty '$MATE_PREFIX'/versions/*/node_modules/zerops-mate/node_modules/node-pty; do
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

# hand_over copies a build to the container and hands it to the loader: `zcp $1 --wait <path>`
# writes a dev request for it and waits for its receipt. The upload keeps the artifact's .tgz suffix
# (the loader extracts only an archive so named). The loader reads the file when it stages, which a
# maintenance hold can defer past the wait's bound, and zcp exits 1 also for an accepted request whose
# wait broke (an unreadable state.json, a cancelled wait): only a committed receipt (0) removes it;
# any other answer leaves it in place and says where.
hand_over() {
  local verb="$1" artifact="$2" suffix="" tmp out rc
  case "$artifact" in *.tgz) suffix=".tgz" ;; esac
  tmp="$(remote "mktemp --suffix=$(shell_quote "$suffix") /tmp/mate-dev-push.XXXXXX")"
  [[ "$tmp" =~ ^/tmp/mate-dev-push\.[A-Za-z0-9]+(\.tgz)?$ ]] || { echo "invalid upload path: $tmp" >&2; exit 1; }
  scp "${SSH_OPTS[@]}" "$artifact" "$REMOTE_HOST:$tmp" >&2
  rc=0
  out="$(remote "chmod 0755 $(shell_quote "$tmp") && $verb --wait $(shell_quote "$tmp"); rc=\$?; [ \$rc -ne 0 ] || rm -f $(shell_quote "$tmp"); exit \$rc")" || rc=$?
  echo "$out" >&2
  case "$rc" in
    0) ;;
    3) echo "$verb is undecided after its wait (a hold or a long drain); the upload stays at $REMOTE_HOST:$tmp for the loader, read zcp mate status" >&2; exit 3 ;;
    *) echo "$verb failed or its wait broke (exit $rc); the upload stays at $REMOTE_HOST:$tmp, read zcp mate status" >&2; exit 1 ;;
  esac
}

# require_crossed refuses a container the release loader does not own yet: only the loader takes a
# dev build, and the zcp a container not crossed runs has no updater that would.
require_crossed() {
  local answer
  answer="$(remote 'if test -e /var/lib/mate-loader/state.json; then echo crossed; else echo uncrossed; fi')" ||
    { echo "cannot reach $REMOTE_HOST over ssh (VPN up?); nothing was pushed" >&2; exit 1; }
  [ "$answer" = crossed ] && return
  echo "$REMOTE_HOST is not crossed to the release loader; cross it first (sudo zcp cross-loader), then push again" >&2
  exit 1
}

push_zcp() {
  echo "### zcp binary → $REMOTE_HOST"
  local version
  # A dev zcp never carries a release's name (`zcp update <binary>` refuses one).
  version="$(git -C "$PROJECT_DIR" describe --tags --always --dirty)-dev.g$(git -C "$PROJECT_DIR" rev-parse --short HEAD).$BUILD_STAMP"
  (cd "$PROJECT_DIR" && make linux-amd VERSION="$version")
  hand_over "zcp update" "$PROJECT_DIR/builds/zcp-linux-amd64"
}

push_mate() {
  echo "### mate server (fork) → $REMOTE_HOST:$MATE_PREFIX"
  [ -d "$MATE_REPO/apps/server" ] || { echo "fork not found at $MATE_REPO (set MATE_REPO)"; exit 1; }

  local version="$1" tarball artifact prebuild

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
  # container cannot cross with it.
  if ! tar -xzOf "$tarball" package/package.json | node -e 'let s="";process.stdin.on("data",d=>s+=d).on("end",()=>process.exit((JSON.parse(s).mate?.contract ?? 0) >= 1 ? 0 : 1))'; then
    echo "$tarball declares no mate.contract (package/package.json): rebase the Mate onto a release that declares one; nothing was pushed" >&2
    exit 1
  fi

  echo "==> Building the loader artifact (scripts/build-mate-artifact.sh, linux/amd64 in Docker)..."
  # Each push builds into a directory of its own, made here by the caller, and the container runs as
  # the caller: on a Linux host a root container would leave files the next push cannot remove, and
  # two pushes from one checkout would delete each other's artifact.
  mkdir -p "$MATE_REPO/builds"
  out="$(mktemp -d "$MATE_REPO/builds/mate-artifact.XXXXXX")"
  # The checkout is mounted at its own path, so the build's absolute paths and its links resolve.
  artifact="$(docker run --rm --platform linux/amd64 --user "$(id -u):$(id -g)" -e HOME=/tmp \
      -v "$MATE_REPO:$MATE_REPO" -w "$MATE_REPO" "$MATE_ARTIFACT_IMAGE" \
      bash scripts/build-mate-artifact.sh "$tarball" "$version" "$out" |
    tee /dev/stderr | sed -n 's/^artifact=//p')"
  [ -f "$artifact" ] || { echo "build-mate-artifact.sh named no artifact; nothing was pushed" >&2; exit 1; }
  echo "==> Artifact: $artifact ($(du -h "$artifact" | cut -f1))"

  hand_over "zcp mate update" "$artifact"
  rm -rf "$out"
}

# require_docker refuses a Mate push before anything reaches the container when no Docker daemon answers
# or it does not share the fork's checkout (Colima shares only the home directory unless started with
# --mount).
require_docker() {
  if ! docker info >/dev/null 2>&1; then
    echo "a Mate push builds its artifact in Docker (linux/amd64) and no Docker daemon answers; nothing was pushed" >&2
    exit 1
  fi
  if ! docker image inspect "$MATE_ARTIFACT_IMAGE" >/dev/null 2>&1 &&
    ! docker pull --platform linux/amd64 "$MATE_ARTIFACT_IMAGE"; then
    echo "Docker cannot pull $MATE_ARTIFACT_IMAGE (above); nothing was pushed" >&2
    exit 1
  fi
  docker run --rm --platform linux/amd64 -v "$MATE_REPO:$MATE_REPO" "$MATE_ARTIFACT_IMAGE" \
    test -f "$MATE_REPO/scripts/build-mate-artifact.sh" && return
  echo "Docker does not share $MATE_REPO (or the fork there has no scripts/build-mate-artifact.sh); share it with the daemon; nothing was pushed" >&2
  exit 1
}

# The dev pin goes in before any build lands: without it the loader replaces a
# dev build with the newest release.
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
  zcp) require_crossed; place_pin; push_zcp ;;
  mate|all)
    # Docker mounts only absolute paths; a relative MATE_REPO (../z3) is resolved once here.
    MATE_REPO="$(cd "$MATE_REPO" && pwd)"
    MATE_ARTIFACT_IMAGE="${MATE_ARTIFACT_IMAGE:-node:24-bookworm}"
    # Reject an unsupported base before even the zcp half of an all push.
    version="$(node "$SCRIPT_DIR/mate-dev-version.mjs" "$MATE_REPO").$BUILD_STAMP"
    require_docker
    require_crossed
    place_pin
    if [ "$WHAT" = "all" ]; then push_zcp; fi
    push_mate "$version"
    ;;
  *) echo "usage: $0 [zcp|mate|all]"; exit 2 ;;
esac

echo "### done"
