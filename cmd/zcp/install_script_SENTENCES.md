# install.sh

- INSTALL-LOADER-BORN — install.sh on a container whose release loader has a state.json downloads nothing and leaves /usr/local/bin/zcp as it is, also on a container born under the loader with no ~/.zcp/zcp/last-good. Breaks: a container's initCommands replace the zcp the loader committed with releases/latest.
