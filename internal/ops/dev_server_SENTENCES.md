# Dev-server answers (`dev_server.go`, `dev_server_supervisor.go`)

- DS-COPY-EVENTS — A supervisor report changes only its still-held lease and cannot replace a newer report, so a previous holder or delayed wait cannot change another Draft.
- DS-COPY-LINK — A lost supervisor wait leaves the Draft unknown until a writer reports it, while a supervisor without copy-state capability, which holds no wait, leaves the reported state as it is.
- DS-COPY-BOOT — At observer boot a held copy becomes unknown and only a later supervisor snapshot reports its state; an older boot event cannot overwrite a newer report.
- DS-COPY-BOOT-RECORD — Boot projects newly discovered leases as unknown and never republishes an older held state as current before a new report.
- DS-COPY-WRITE — If publishing a supervisor answer fails, the observer can wait for the next transition from that answer without retrying the write.
- DS-COPY-WAKE — Waking a parked copy records the lost link until its supervisor reports, while an already-running copy keeps its state.
- DS-COPY-WAIT — A supervisor's waited answer refreshes the matching copy's dev server statuses and read time along with its copy state, so a lease or dev service shows a listener becoming ready, stopping or crashing without another tool call. Other sections are preserved.

- DS-WAIT-BOUND — How long a call waits is decided once: a start or restart 15 s unless asked, a status not at all unless asked, at most 300 s where the supervisor lists `wait` and does the waiting, and without it a start at most 45 s by zcp's own probe and a status never. Breaks: a status blocks a turn nobody asked it to, or an older supervisor is sent a verb its ctl fails on.
- DS-WAIT-ANSWER — A call whose supervisor did the waiting answers what the supervisor reports when its wait ends: running with its address, crashed with its exit and log, or still starting with the call that waits again. Breaks: a server that crashed during the wait is answered as still starting, or a compiling one as a failed start.
- DS-ACTION-NO-SUP — After the initial supervisor read succeeds, a waited status that loses the supervisor on both its wait and fallback read answers no_supervisor; a missing-supervisor error from start, restart, stop or logs stays an error for that action's caller. Breaks: a start gets a result asking it to start again instead of the error its recovery uses.
- DS-NO-PREVIEW — A status without a server name on a part with no declared or running servers says no preview server is declared, while an invalid declaration or an unknown explicit name is not mistaken for an empty part.
- DS-STARTING — A start, restart or status of a server the supervisor reports starting with its start under way or its port still awaited answers `starting` with when to read it again, never a failed start, so an agent waits for a dev server that compiles for 90 s instead of restarting it.
- DS-STALLED — A server whose listen wait the supervisor reports run out with its healthPath never answering answers `start_stalled` with the run's log, to fix and restart, never "check again": the supervisor waits for its answer no more, so the wait would never end.
- DS-LISTENED — A status of a server whose healthPath answered since its start and whose port refuses now probes it as a running one and answers what the probe found, never `starting`: a server whose watcher outlived its crashed child is no start to wait for.
- DS-PORT-ELSEWHERE — A server whose port is still awaited while its process listens on other ports only answers `port_elsewhere`, naming those ports, so a wrong declared port is fixed at once instead of waited for until the listen wait runs out.
- DS-NEWLOG — A status carries at most 40 of the lines a server's log gained, at most 30 of them error lines put first, so an error under a burst of hot-reload lines is never cut off and the newest lines — a watcher's recovery — always have room, and it counts the lines it leaves out.
- DS-ERROR-SHAPE — A log line is an error line only in an error's shape, never because a file name holds the word or a test summary counts none failed, so a designer editing FormErrors.tsx is never told of errors.
- DS-NEWLOG-RUN — A status carries only the lines of the server's current run; the lines an earlier run wrote since the previous status are counted as omitted, so an error a restart already fixed never reads as current.
- DS-UNSAVED — A status of a lease carries what releasing the lease would lose, so the person sees that the Preview holds work no change has yet.
- DS-READ-NOSTART — Reading a lease's dev servers for orientation never starts its missing supervisor, so an agent's message cannot change the container.
- DS-READ-NORELOAD — Reading dev servers for orientation leaves an undeclared running server alone, so an agent's message cannot stop a person's process.
- DS-READ-EMPTY — An answering supervisor with no servers is distinct from one that did not answer, so an agent never reads an unread supervisor as empty.
- DS-READ-SAFE — A malformed supervisor answer cannot expose its environment in the reason the agent reads.
