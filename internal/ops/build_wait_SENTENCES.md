# Waiting for a build or a process

- BW-OWN — A deploy's wait follows only a version its push made: an app version older than the deploy, the previous ACTIVE one above all, is never reported as the deploy's build. Breaks: a deploy reads the old ACTIVE version and answers DEPLOYED while its own build still runs or has failed.
- BW-PUSH — A wait reads again only when the project's pushes wake it, never on a timer, and reads once more when its time is up. Breaks: every waiting call reads the platform every few seconds whether anything changed or not, the cost growing with every Mate that waits.
