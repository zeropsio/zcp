# How serve ends (`server.go`)

- SE-1 — When the session ends, serve stops the server's own work and exits only once what still runs off a caller's path ended, or once a bound passed that lets a lease caller's reservation in flight finish and record. Breaks: zcp exits between a caller's reservation and its record, leaving a container reserved that no record names, or a stuck pass holds the exit for ever.
