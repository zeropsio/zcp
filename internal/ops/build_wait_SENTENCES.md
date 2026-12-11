# Waiting for a deploy's build

- BW-OWN — A deploy's wait follows only a version its push made: an app version older than the deploy, the previous ACTIVE one above all, is never reported as the deploy's build. Breaks: a deploy reads the old ACTIVE version and answers DEPLOYED while its own build still runs or has failed.
