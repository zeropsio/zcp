# A browser call's wait for the container's one browser (`browser_lock_unix.go`, `browser_call.go`)

- BQ-WAIT — A browser call that waited for another call's turn says in its result how long it waited (`queuedMs`) and the tool calls it waited behind by their ids (`queuedBehind`), apart from its own walk's `durationMs`; a call that took the browser at once carries neither. Breaks: an agent reads minutes spent queued behind its own parallel calls as a slow page and lengthens its waits.
