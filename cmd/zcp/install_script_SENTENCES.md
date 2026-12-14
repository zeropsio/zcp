# install.sh

- INSTALL-LOADER-BORN — install.sh on a container whose release loader has a state.json downloads nothing and leaves /usr/local/bin/zcp as it is, also on a container born under the loader with no ~/.zcp/zcp/last-good. Breaks: a container's initCommands replace the zcp the loader committed with releases/latest.
- INSTALL-PACKED — with zstd at hand install.sh downloads the release's zcp-<target>.zst, decodes it (--long=27) and installs that; the plain binary is not downloaded. Breaks: every install downloads four times the bytes.
- INSTALL-PACKED-FALLBACK — a .zst that is absent (a release before packing) or does not decode leaves install.sh downloading and installing the plain binary. Breaks: install.sh fails on older releases or a bad .zst.
