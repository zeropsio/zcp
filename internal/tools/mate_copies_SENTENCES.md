# Mate-wide copies (`mate_copies.go`, `hq_change.go`)

- MC-CLASSIC — A non-pool dev half appears in the Mate status file with its checked-out branch, while a pool does not appear as a classic dev half.
- MC-LEASELIFE — A clean copy at the settled head is released at HQ's terminal state even while the conversation that took it stays open; unsaved work keeps it.
- MC-PREVIEW — Opening a held Draft returns its pool's runnable preview server's address once it runs, starts it when stopped, and reports a failed start without an address; copy-forward listener ports are not servers.
- MC-PREVIEW-STATE — Opening a held Draft reports its pool's runnable preview server's state to the Mate, read from its supervisor's status where the supervisor lacks the copy-state capability, so an older pool image never leaves a running Draft unknown and never reports a copy-forward listener as its server.
- MC-WAIT — Replacing the status file without changing a copy's state keeps its single existing supervisor wait.
- MC-WATCH-LOSS — When service metadata watch events are lost, the Mate copy list catches up with created and removed dev services without waiting for another metadata write.
- MC-WRITE — When a state answer could not be written, its next transition still has one held wait.
- MC-BOOT — Boot publishes a newly discovered or previously held classic copy as unknown, preserving a newer report.
- MC-BOOT-ASLEEP — Boot records a held Draft whose pool's service is stopped as parked, also when the sleep that stopped it was cut before it recorded so; one whose running pool's orchestrator does not answer stays unknown. Breaks: after zcp's exit cuts a sweep, a sleeping pool's copies stay unknown and each boot reports them as failures.
- MC-BOOT-LEASE-SERVERS — Boot refreshes a held Draft's dev-server statuses and preview address from a successful supervisor read, so an older Draft whose server is running has its address in Sites.
- MC-REREAD — A held copy whose state is unknown is read again until a read answers, also after a read that failed or found no platform client: at once, then after 10 s, 30 s and 90 s, then every five minutes. Breaks: a running Draft whose one read failed (a restart's boot read, a dropped wait) stays unknown with no address while it serves.
- MC-REREAD-SERVES — The read that returns an unknown held Draft to running stores its servers with their address, though its own state report makes the observer stop reading the copy. Breaks: after a lost link a serving Draft comes back running with no address, its servers read on a cancelled call.
- MC-ADDRESS-KEPT — A read of a held Draft that could not get a server's address (a platform read it needs failed) keeps the address stored for that server, while one that found none, the pool's subdomain switched off, takes it away; the observer's reads and a held wait's answer alike. Breaks: one failed platform call during a read wipes a serving Draft's address until its next transition.
- MC-PARKED — Opening a parked Draft wakes its container as `zerops_lease action=unpark` does and goes on to its preview server's address; a wake that fails answers failed with its reason. Breaks: a person opening a Draft whose container was parked gets a refusal they cannot act on, or a failed wake says nothing of why.
- MC-ENDED — Opening a lease whose recorded identity no longer matches the Draft reports that the Draft ended.
- MC-BRANCH — Opening a classic dev half refuses a Draft whose branch is no longer checked out there.
