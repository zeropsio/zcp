# How serve ends (`server.go`)

- SE-1 — When the session ends, serve stops the server's own work and exits only once what still runs off a caller's path ended, or once a bound passed that lets a lease caller's reservation in flight finish and record. Breaks: zcp exits between a caller's reservation and its record, leaving a container reserved that no record names, or a stuck pass holds the exit for ever.
- SE-2 — A call that handed its processes back is the server's work until its last step: serve's exit waits for it, and what watches the tool calls (telemetry, the group's recipe, the repository list) is told when it ended, never at the hand-over. Breaks: the steps after a change are cut off when the session ends, or the recipe follows a change that has not happened yet.
