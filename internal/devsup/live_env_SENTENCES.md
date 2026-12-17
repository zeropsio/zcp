# Server environment (`supervisor_unix.go`, `live_env.go`)

- LV-LIVE — A server starts with the service's variables as the live env store holds them at that start, over the environment run.start gave the supervisor, and the `ctl env` overlay over both, so a variable set on the service after the lease was taken reaches every server started or restarted after it. Breaks: a dev server started after `zerops_env set` runs without the variable and the app silently falls back (a Mate's Django on SQLite).
