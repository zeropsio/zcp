# Lease and pool decisions (`lease_ownership.go`, `lease_group.go`, `lease_park.go`, `pool_preview_ports.go`, `lease_warm_clone.go`, `lease_checkout.go`, `lease_supervisor.go`, `pool_memory.go`, `pool_sleep.go`)

- LP-HQ-REPO — A lease answers its recorded HQ application and repository after an address move. The wiring pass places an older lease only when its saved remote names a repository on the current HQ. Breaks: the Mate loses the change for its held copy after HQ moves.
- LP-MATE-ACQUIRE — A lease record adds its alias and branch to the Mate status file without exposing its credential, while retaining the other held leases.
- LP-MATE-RELEASE — Dropping a lease record replaces the Mate's lease set without the released lease and retains the other held leases.
- LP-ARCHIVEID — Release by agent lease ID affects only the matching holding, even if another lease shares its branch. A stale ID leaves the current holding alone. Breaks: archiving resets a copy that belongs to another conversation.

- LP-TASKBIND — A held lease takes the task the Mate tells it and carries it in its view. A lease of another part in the same group keeps its own binding. Breaks: a task's draft opens off task, or a sibling takes a task the Mate never told it.
- LP-TASKREPEAT — Telling the same task answers the holding without rewriting it or opening again. Breaks: retrying a tell sends a second open or changes the record.
- LP-TASKDIFFERS — A lease already bound to a different task refuses the tell as task_differs. Breaks: a second task overwrites the first task's work.
- LP-TASKMISSING — A missing or released holding refuses the tell as lease_not_found, even if its alias is held again. Breaks: a delayed tell binds the next lease of the container to the old task.
- LP-TASKREWRITE — A checkout update made from a read before the tell keeps the task written in the meantime. Breaks: a checkout forgets the task before its branch is opened.

- LP-START-OBVIOUS — Where the owner's default is to be asked, work the agent finds has nothing in common with any waiting change starts from main and asks nobody; work that touches a change's files still asks, and the owner's main or newest default still wins. Breaks: the person is asked a question with one sensible answer every time new work starts.
- LP-START-DECIDE — A new branch uses the explicit base, the owner's default, or the sole own Accepted version that merges by itself. Otherwise it offers all candidates with main. Breaks: unrelated work inherits another change without the owner's choice, or interrupts the owner after they decided.
- LP-START-CUT — A new branch and its sibling leases start at the Accepted commit from its kept version ref, and keep the base and every excluded candidate in their record. Reacquiring the held branch leaves its head alone. Breaks: a new branch inherits an unaccepted working head or loses where its work started.
- LP-START-MOVED — When a candidate's Accepted version moves while a lease is being reserved, acquire hands back every reservation before cutting the branch and asks the agent to get the choices again. Breaks: capacity stays tied up by a stale base.
- LP-START-COMBINE — Combining starts from main and takes each named open change's working head whole. A change that is settled or absent from this Mate's repository refuses the cut before reservation. Breaks: the combined branch drops a piece of work or absorbs a colleague's change.
- LP-START-OFFER — The offer exposes the current repository's candidates and a valid likely mark without reserving or cutting, and refuses a missing link or unanswered Git read. Breaks: the card offers a choice HQ did not give or takes capacity before a choice.

- LP-FULL — A full-pool Mate refusal names the Draft and crew work holding places. It offers unforced release of the person's checked, unused copy with nothing to save or push. A busy, dirty, unpushed or unread copy gets no release offer.
- LP-FULLVOICE — A full-pool refusal in a Mate tells the agent what it can do, even without a Mate state reader. A reader alone does not select Mate guidance. The crew editor gets person-facing guidance from the same refusal.

- LP-RETAKEN — A lease the orchestrator answers unknown-lease for while it lists the container reserved is another holder's, lost, never ours.
- LP-STOPPED — A lease whose container the orchestrator renews while stopping or starting it (a park, an unpark) stays ours.
- LP-UNVERIFIED — A renew the orchestrator did not answer (any error that is not unknown-lease or container-not-found) is unverified: neither ours nor lost, so nothing reaches the container and its record stays.
- LP-DIRTY-BRANCH — Releasing a branch whose one lease holds uncommitted files or unpushed commits refuses the whole branch and releases none.
- LP-UNCHECKED-BRANCH — Releasing a branch where one lease could not be checked for unsaved work refuses the whole branch.
- LP-MAIN — No lease is ever acquired on the repository's default branch; any other branch is accepted.
- LP-GROUP-APP — Leases of two repositories of one application on one branch are one group: each lease's dev servers are wired to the other's container. Breaks: a part on the branch calls its own stage, or nothing, instead of the sibling in the application's other repository.
- LP-GROUP-APPS — Leases of two applications on one branch are two groups: neither lease's dev servers are wired to the other's container. Breaks: a part's dev servers reach another application's workspace.
- LP-DUP-POOL — A group acquire that names one pool twice is refused before any lock: a group holds one lease per pool.
- LP-PREVIEW-RAISE — A dev pool asked for more containers than its preview ports cover gets a shortfall naming each container past the block and its port; asked for exactly the block's count, none.
- LP-NO-RAISE — The same maxContainers again, or a lower one, is no raise; a higher one is.
- LP-PARKED — A reserved container that is stopped reads parked (as does one being stopped or started); a reserved running one does not.
- LP-UNKNOWN-POOL — An acquire naming a service that is not in the project, or not a Swarm pool, is refused naming that service, also when it passes no repo and none is recorded: it is never asked for a repo first.
- LP-WARM-HQ — In a Mate, the clone of a pool's repository on the Mate's HQ into a free warm container is handed to a zcp process of its own, which holds its relayed session until the clone ends; the process that warmed the container, which may end first (a zcp lease call, an MCP server), never runs it.
- LP-WARM-HELD — A held clone's process records what the clone did: done once it finished, skipped when it left the work dir alone (a checkout took it, or it held a repository), failed naming the clone's exit status, and failed — never tried again into a skip — when the session ended while the clone ran.
- LP-WARM-LOST — A held clone that still reads running past its bound never reported back (the process holding its session ended first, as at a restart): status says it failed, never that it runs and an acquire waits for it.
- LP-BRANCHREF — A checkout's branch is compared with its ref on origin, read through the git relay: no ref is unpublished, a ref at the checkout's head is current, one elsewhere counts what the checkout is ahead and behind or says its history is unknown, and a ref the relay does not answer, or answers for another branch, is not read. Breaks: an unpushed branch reads published and its copy is handed over or moved.
- LP-SUP-ACQUIRE — A fresh acquire with an older, idle supervisor installs the acquiring zcp's binary before ending it, so even an immediate platform restart runs and reports the acquiring release.
- LP-SUP-SAME — A fresh acquire whose supervisor is already on the acquiring zcp's version sends no binary and leaves the running supervisor in place.
- LP-SUP-HELD — A branch acquires its held lease again, even to finish an interrupted checkout, without delivering a supervisor or stopping the one that runs.
- LP-SUP-UNPARK — Unpark installs the acquiring zcp's supervisor before starting it on a parked lease and leaves an already running lease on its version.
- LP-SUP-WARM — An acquire's warm top-up leaves its new free container with the acquiring zcp's release binary.
- LP-SUP-FALLBACK — A missing release asset or a failed copy leaves a fresh lease held with its image supervisor and a note naming the failure.
- LP-SUP-ACTIVE — An answering supervisor with running declared servers is left in place, and the lease reports its version and why it was kept.
- LP-SUP-DEV — A development build leaves a new lease on its image supervisor without a version probe for delivery or a binary copy.
- LP-SUP-CHECKSUM — zcp holds only a companion binary verified by its exact release checksum, and an acquire can use those held bytes without fetching them again.
- LP-POOL-MEMORY — An acquire and its warm top-up raise a pool's lower `minRam` to 0.5 GB once, before the orchestrator is asked for a container, and keep its other bounds; a higher one is left alone, and a refused raise of a running pool asks for no container. Breaks: a newborn container is killed for memory and the pool is left failed.
- LP-POOLWAKE — In a Mate a use of a pool marks it used and, where its service is stopped, starts the service and brings each of its leases back: its ssh answers, it is mounted and its supervisor runs, with no orchestrator start and no reroute; a running pool is only marked, and outside a Mate nothing happens. Breaks: an agent's call on a sleeping pool fails, a woken lease has no mount or dev server, or a wake reroutes containers and stalls every slot's address.
- LP-ASLEEP — A lease check whose pool's service reads stopped or stopping says the pool sleeps and names it; one whose pool is starting, or whose running orchestrator does not answer, does not. Breaks: the boot reports every lease of a sleeping pool as a failure, or calls an unreachable orchestrator a sleeping pool.
- LP-SETTLED-WAKE — The release zcp makes itself at a settled branch's head neither marks a pool used nor wakes it; while one of the group's pools sleeps it is refused as asleep before anything is read. Breaks: a copy whose release keeps being refused marks its pool used at every pass, so the pool never sleeps, or every pass wakes a sleeping pool.
- LP-POOLSLEEP — The sweep's sleep of a pool unmounts each of its leases before it stops the service, and stops nothing when a call used the pool after the sweep read it. Breaks: whatever reads a lease's mount hangs on a stopped container, or a pool stops under a call that just began.
