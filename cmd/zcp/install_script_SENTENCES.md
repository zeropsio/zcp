# install.sh

- INSTALL-LOADER-BORN — install.sh on a container whose release loader has a state.json downloads nothing and leaves /usr/local/bin/zcp as it is, also on a container born under the loader with no ~/.zcp/zcp/last-good. Breaks: a container's initCommands replace the zcp the loader committed with releases/latest.
- INSTALL-HOST — in a container whose Zerops host keeps a zcp (/opt/zerops/bin/zcp) install.sh with no version named installs a copy of it and downloads nothing. Breaks: every start of a Cloud IDE without a Mate downloads 75 MB.
- INSTALL-HOST-NAMED — a version named to install.sh is downloaded from get.zerops.io also where the host keeps a zcp. Breaks: a person asks for one version and gets the host's.
- INSTALL-PACKED — with zstd at hand install.sh downloads the release's zcp-<target>.zst from get.zerops.io, decodes it (--long=27) and installs that; the plain binary is not downloaded. Breaks: every install downloads four times the bytes.
- INSTALL-PACKED-FALLBACK — a .zst that is absent (a release before packing) or does not decode leaves install.sh downloading and installing the plain binary from get.zerops.io. Breaks: install.sh fails on older releases or a bad .zst.
- INSTALL-ARCH — on a system no release has a binary for, install.sh names that system and the ones that have one, exits with an error and leaves the installed zcp as it is. Breaks: an arm64 Linux gets the amd64 binary with "installed successfully", and zcp does not start.
- INSTALL-CUT — an install.sh cut short anywhere, inside its last line too, runs nothing. Breaks: a dropped download of the script leaves a half-done install.
