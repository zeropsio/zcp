# Pool-migrate bundle and fingerprint (`pool_migrate_bundle.go`)

- PM-STATDIRTY — A tree whose index holds stale stat data (a tracked file rewritten with the same bytes) is fingerprinted and bundled as clean, and the checkout's own index is not written. Breaks: `git stash create` on the stale copy exits 1 with nothing said, every try of the tree fails, and the retire stops on "git stash create of the tracked changes".
- PM-ONDISK — A bundle counts as written only once the disk holds its bytes and its name; when a sync is refused there is no bundle, so nothing is deleted. Breaks: a power cut right after the delete takes the only copy of a person's unpushed commits and stashes.
