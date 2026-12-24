# A call's progress (`keepalive.go`)

- KA-1 — A call's progress ends with its answer: one that handed its processes back goes on without telling any. Breaks: the client meets progress of a call it has closed, and Claude Code drops its connection to zcp.
