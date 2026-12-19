# The SDK's log (`sdk_log.go`)

- SL-1 — A client's server/discover before initialize is refused without a log line; any other method before initialize is still logged as the SDK's error. Breaks: every session of a Mate on Claude Code logs an error zcp never made, and a real one is lost among them.
