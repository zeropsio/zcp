# Pool-migrate bundle and fingerprint (`pool_migrate_bundle.go`)

- PM-STATDIRTY — A tree whose index holds stale stat data (a tracked file rewritten with the same bytes) is fingerprinted and bundled as clean, and the checkout's own index is not written. Breaks: `git stash create` on the stale copy exits 1 with nothing said, every try of the tree fails, and the retire stops on "git stash create of the tracked changes".
