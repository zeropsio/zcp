# Mate-wide copies (`mate_copies.go`, `hq_change.go`)

- MC-CLASSIC — A non-pool dev half appears in the Mate status file with its checked-out branch, while a pool does not appear as a classic dev half.
- MC-LEASELIFE — Accept keeps the branch copy available. Merge and Drop release a clean copy once no live turn uses it; one used by a running turn stays until that turn ends, then the Mate's retry releases it. Breaks: accepted work loses its workspace, a turn loses the copy underneath it, or settled changes exhaust the pool.
- MC-PREVIEW — Opening a held Draft returns its pool's runnable preview server's address once it runs, starts it when stopped, and reports a failed start without an address; copy-forward listener ports are not servers.
- MC-PREVIEW-STATE — Opening a held Draft reports its pool's runnable preview server's state to the Mate, read from its supervisor's status where the supervisor lacks the copy-state capability, so an older pool image never leaves a running Draft unknown and never reports a copy-forward listener as its server.
- MC-WAIT — Replacing the status file without changing a copy's state keeps its single existing supervisor wait.
- MC-WATCH-LOSS — When service metadata watch events are lost, the Mate copy list catches up with created and removed dev services without waiting for another metadata write.
- MC-WRITE — When a state answer could not be written, its next transition still has one held wait.
- MC-BOOT — Boot publishes a newly discovered or previously held classic copy as unknown, preserving a newer report.
- MC-BOOT-LEASE-SERVERS — Boot refreshes a held Draft's dev-server statuses and preview address from a successful supervisor read, so an older Draft whose server is running has its address in Sites.
- MC-ENDED — Opening a lease whose recorded identity no longer matches the Draft reports that the Draft ended.
- MC-BRANCH — Opening a classic dev half refuses a Draft whose branch is no longer checked out there.
