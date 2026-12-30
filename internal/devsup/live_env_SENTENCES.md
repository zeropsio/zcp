# Server environment (`supervisor_unix.go`, `live_env.go`)

- LV-LIVE — A server starts with the service's variables as the live env store holds them at that start, over the environment run.start gave the supervisor, and the `ctl env` overlay over both, so a variable set on the service after the lease was taken reaches every server started or restarted after it. Breaks: a dev server started after `zerops_env set` runs without the variable and the app silently falls back (a Mate's Django on SQLite).
- LV-VITEHOSTS — A dev server starts with Vite told to answer the project's internal names (`.zerops`), so a page opened at a copy's own address is served and not refused; a value the service or the overlay sets for that variable stands in its place
