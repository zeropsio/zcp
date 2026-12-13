# zcp's requests to the release loader (`loader_cmd.go`)

- LCMD-REQUESTID — `zcp mate update --request <id>` asks the loader under the caller's id, so a retry after a lost answer finds the same request. Breaks: a person's retried Update queues a second update and the page never settles on its receipt.
- LCMD-AUTOMATIC — `zcp mate update --automatic` in a crossed container writes no request and only wakes the loader. Breaks: the loader's own timer turns into a person's Update that drains past the organisation's hold.
- LCMD-TARGETS — An update naming only some components moves only those; naming none moves both. Breaks: a zcp-only Update restarts the Mate, or a full Update leaves zcp behind.
- LCMD-DEVZCP — `zcp update <file>` in a crossed container is a dev request carrying the file's absolute path, and a release version is an update of zcp to it. Breaks: bench push's dev zcp is read as a version, or a release is placed as a dev build.
- LCMD-STATUS — `zcp mate status` in a crossed container reads the updater key from the loader's projection: an attempt in flight is updating, a component left waiting is postponed with its reason, the newest receipt's failed component is rolled back. Breaks: the Mate's page shows idle while an update fails or waits.
