#!/bin/sh
# Copyright (c) 2026 Zerops s.r.o. All rights reserved. MIT license.
#
# Canonical install command:
#   curl -sSfL https://zerops.io/zcp/install.sh | sh
#
# Install specific version:
#   curl -sSfL https://zerops.io/zcp/install.sh | sh -s v0.1.0
#
# Zerops initCommands (HOME=/, needs sudo for /usr/local/bin; copies the host's zcp, see below):
#   curl -sSfL https://zerops.io/zcp/install.sh | sudo sh

set -e

# The whole install is one function called on the last line, so a download of this script that is cut
# short runs nothing.
main() {
  # A Mate container keeps its committed zcp: the release loader (state.json there) or today's in-place
  # updater (last-good there) alone replaces /usr/local/bin/zcp, after judging the new one
  # (docs/mate-contract.md). Absolute paths, since initCommands run this as root with HOME=/;
  # ZCP_INSTALL_ROOT prefixes them only in tests.
  root="${ZCP_INSTALL_ROOT:-}"
  if [ -e "${root}/var/lib/mate-loader/state.json" ]; then
    echo "zcp: nothing was installed, because the release loader updates zcp in this container" >&2
    exit 0
  fi
  if [ -e "${root}/home/zerops/.zcp/zcp/last-good" ]; then
    echo "zcp: nothing was installed, because the in-place updater updates zcp in this container" >&2
    exit 0
  fi

  case $(uname -sm) in
  "Darwin x86_64") target="darwin-amd64" ;;
  "Darwin arm64") target="darwin-arm64" ;;
  "Linux x86_64") target="linux-amd64" ;;
  *)
    echo "zcp: nothing was installed, because zcp has no binary for $(uname -sm). It has one for Linux x86_64, macOS x86_64 and macOS arm64." >&2
    exit 1
    ;;
  esac

  releases="https://get.zerops.io/zcp/releases"
  if [ $# -eq 0 ]; then
    zcp_uri="${releases}/latest/download/zcp-${target}"
  else
    zcp_uri="${releases}/download/${1}/zcp-${target}"
  fi

  # Determine install directory.
  # - Root (sudo): /usr/local/bin — system-wide, visible to all users.
  # - Normal user with valid HOME: $HOME/.local/bin — per-user install.
  # - HOME unset or "/" (Zerops initCommands): /usr/local/bin fallback.
  bin_dir_existed=1
  if [ "$(id -u)" = "0" ]; then
    bin_dir="/usr/local/bin"
  elif [ -n "$HOME" ] && [ "$HOME" != "/" ]; then
    bin_dir="$HOME/.local/bin"
    if [ ! -d "$bin_dir" ]; then
      if mkdir -p "$bin_dir" 2>/dev/null; then
        bin_dir_existed=0
        # Reload profile so newly-created ~/.local/bin lands in PATH.
        if [ "$(uname -s)" = "Linux" ]; then
          if [ -f "$HOME/.bash_profile" ]; then
            . "$HOME/.bash_profile"
          elif [ -f "$HOME/.profile" ]; then
            . "$HOME/.profile"
          fi
        fi
      else
        bin_dir="/usr/local/bin"
      fi
    fi
  else
    bin_dir="/usr/local/bin"
  fi
  bin_path="$bin_dir/zcp"

  # Download the binary with retries: a transient 5xx, a connection dropped
  # mid-stream or an empty 200 is retried, not fatal. It goes to a temp file and
  # is moved into place only once a non-empty file arrived, so a failed attempt
  # never clobbers a working binary or leaves a half-written one behind.
  tmp_path="$bin_path.$$.download"
  trap 'rm -f "$tmp_path" "$tmp_path.zst"' EXIT

  # Zerops keeps the newest release on every host and shows it read-only in each container: with no
  # version named it is copied from there, not downloaded. A copy, not a link: the host's file changes
  # with every release, this one only when install.sh runs.
  host="${root}/opt/zerops/bin/zcp"
  got=0
  if [ $# -eq 0 ] && [ -x "$host" ]; then
    cp "$host" "$tmp_path" && got=1
  fi

  # The release's zstd form is a quarter of the binary (zcp-<target>.zst, zstd --long=27): taken when
  # zstd is here and it decodes (its frame checksum checks the bytes), else the plain binary below.
  if [ "$got" = 0 ] && command -v zstd >/dev/null 2>&1; then
    if curl --fail --location --silent --connect-timeout 30 \
      --speed-limit 1024 --speed-time 30 --output "$tmp_path.zst" "$zcp_uri.zst" 2>/dev/null &&
      zstd -d -q -f --long=27 "$tmp_path.zst" -o "$tmp_path" && [ -s "$tmp_path" ]; then
      got=1
    else
      rm -f "$tmp_path"
    fi
    rm -f "$tmp_path.zst"
  fi

  attempt=1
  max_attempts=6
  while [ "$got" = 0 ]; do
    # --connect-timeout bounds a hung connect; --speed-limit/--speed-time abort
    # a wedged transfer (sustained <1 KB/s for 30s) so the retry can take over.
    # A slow-but-progressing link stays above that floor and is never cut off.
    # The trailing [ -s ] retries an empty 200 instead of installing 0 bytes.
    curl --fail --location --connect-timeout 30 \
      --speed-limit 1024 --speed-time 30 --progress-bar \
      --output "$tmp_path" "$zcp_uri" && [ -s "$tmp_path" ] && break
    status=$?
    if [ "$attempt" -ge "$max_attempts" ]; then
      echo "zcp download failed after $max_attempts attempts (exit $status)." >&2
      echo "  url: $zcp_uri" >&2
      echo "  This is usually a transient network error; re-run the install in a moment." >&2
      exit "$status"
    fi
    delay=$((attempt * 2))
    echo "zcp download attempt $attempt/$max_attempts failed (exit $status); retrying in ${delay}s..." >&2
    sleep "$delay"
    attempt=$((attempt + 1))
  done

  chmod +x "$tmp_path"
  mv -f "$tmp_path" "$bin_path"
  trap - EXIT

  # If installed to /usr/local/bin (root) and ~/.local/bin exists, ensure
  # a symlink there so PATH preference doesn't shadow the system binary.
  if [ "$bin_dir" = "/usr/local/bin" ] && [ -n "$HOME" ] && [ "$HOME" != "/" ]; then
    user_bin="$HOME/.local/bin/zcp"
    if [ -f "$user_bin" ] && [ ! -L "$user_bin" ]; then
      rm -f "$user_bin"
      ln -s "$bin_path" "$user_bin"
      echo "Replaced $user_bin (stale copy) with symlink → $bin_path"
    elif [ -d "$HOME/.local/bin" ] && [ ! -e "$user_bin" ]; then
      ln -s "$bin_path" "$user_bin"
    fi
  fi

  echo
  echo "zcp was installed successfully to '$bin_path'"

  if command -v zcp >/dev/null; then
    echo "Run 'zcp --help' to get started"
    if [ "$bin_dir_existed" = 0 ]; then
      echo "You may need to relaunch your shell."
    fi
  else
    if [ "$(uname -s)" = "Darwin" ]; then
      echo 'Add the following line to /etc/paths and relaunch your shell:'
      echo "  $HOME/.local/bin"
      echo
      echo 'You can do so by running:'
      echo "sudo sh -c 'echo \"$HOME/.local/bin\" >> /etc/paths'"
    else
      echo "Manually add the directory to your '\$HOME/.profile' (or similar) and relaunch your shell."
      echo '  export PATH="$HOME/.local/bin:$PATH"'
    fi
    echo
    echo "Run '$bin_path --help' to get started"
  fi

  echo
  echo "Stuck? Join our Discord https://discord.com/invite/WDvCZ54"
}

{ main "$@"; }
