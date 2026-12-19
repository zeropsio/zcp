# Pair-keyed metas (`service_meta.go`)

- PK-INDEX — No code in workflow or tools indexes metas by StageHostname inline; it calls ManagedRuntimeIndex. Breaks: a hand-built index misses a pair's other half and scope, auto-close or deploy acts on the wrong service.
