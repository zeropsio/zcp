# Conversations that share a lease

- CV-REUSE — A process that reuses its own lease keeps the first answer time only for that holding. Its record keeps the same JSON format and leaves another writer's temporary file alone. Breaks: release mistakes the acquirer for another conversation or misses a conversation sharing a later lease.
- CV-HOLDING — Conversations sort by the PID inside each readable record. Acquire discards other holdings and release forgets its own, leaving damaged files alone. Breaks: reusing an alias loses the conversations that still share the lease.
