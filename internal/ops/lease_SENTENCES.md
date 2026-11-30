# Lease and pool decisions (`lease_ownership.go`, `lease_group.go`, `lease_park.go`, `pool_preview_ports.go`, `lease_warm_clone.go`, `lease_checkout.go`, `lease_supervisor.go`, `pool_memory.go`)

- LP-MATE-ACQUIRE — A lease record adds its alias and branch to the Mate status file without exposing its credential, while retaining the other held leases.
- LP-MATE-RELEASE — Dropping a lease record replaces the Mate's lease set without the released lease and retains the other held leases.

- LP-TASKBIND — A held lease takes the task the Mate tells it and carries it in its view. A lease of another part in the same group keeps its own binding. Breaks: a task's draft opens off task, or a sibling takes a task the Mate never told it.
- LP-TASKREPEAT — Telling the same task answers the holding without rewriting it or opening again. Breaks: retrying a tell sends a second open or changes the record.
- LP-TASKDIFFERS — A lease already bound to a different task refuses the tell as task_differs. Breaks: a second task overwrites the first task's work.
- LP-TASKMISSING — A missing or released holding refuses the tell as lease_not_found, even if its alias is held again. Breaks: a delayed tell binds the next lease of the container to the old task.
- LP-TASKREWRITE — A checkout update made from a read before the tell keeps the task written in the meantime. Breaks: a checkout forgets the task before its branch is opened.

- LP-START-DECIDE — A new branch uses the explicit base, the owner's default, or the sole own Accepted version that merges by itself. Otherwise it offers all candidates with main. Breaks: unrelated work inherits another change without the owner's choice, or interrupts the owner after they decided.
- LP-START-CUT — A new branch and its sibling leases start at the Accepted commit from its kept version ref, and keep the base and every excluded candidate in their record. Reacquiring the held branch leaves its head alone. Breaks: a new branch inherits an unaccepted working head or loses where its work started.
- LP-START-MOVED — When a candidate's Accepted version moves while a lease is being reserved, acquire hands back every reservation before cutting the branch and asks the agent to get the choices again. Breaks: capacity stays tied up by a stale base.
- LP-START-COMBINE — Combining starts from main and takes each named open change's working head whole. A change that is settled or absent from this Mate's repository refuses the cut before reservation. Breaks: the combined branch drops a piece of work or absorbs a colleague's change.
- LP-START-OFFER — The offer exposes the current repository's candidates and a valid likely mark without reserving or cutting, and refuses a missing link or unanswered Git read. Breaks: the card offers a choice HQ did not give or takes capacity before a choice.

- LP-RUN-REQUEST — A repeated run request returns the recorded run even after it ends; a new request cannot start a second run for the same person without naming the active run to replace.
- LP-RUN-CAPACITY — A run requires a place in every requested pool; a full pool names its holders and refuses before any run is replaced, counting only the named predecessor's places as available to the replacement.
- LP-RUN-HOLDER — Lease status and a full-pool working-copy refusal identify a reserved run's place by its run ID. A reservation with neither record still reads as unknown in status.
- LP-RUN-STOP — A stop by ID returns the addressed run if it already ended, even when a successor runs in the same chat; an archive stops the run of its own chat.
- LP-RUN-PHASE — A run can serve only after place, checkout and install have finished and its dev servers answer; a stop is terminal even if a start result arrives later.
- LP-RUN-PLACE — A two-part version checks out the pinned commit detached in each part, gets two addresses and never registers either alias as a working copy; stopping clears the row and resets both places.
- LP-RUN-PENDING-STOP — Stop removes a starting version from status and returns its known places while reservation or install is outstanding; a late receipt is returned and a late install cannot revive the run.
- LP-RUN-RESERVATIONS — An Apply on one branch can reserve a place while another branch on the same pool is still waiting for its reservation.
- LP-RUN-LAST-PLACE — If a working copy takes the last place after run admission, the run refuses with that pool's holders, returns any places it already reserved and leaves no run behind, so the same request may try again.
- LP-RUN-TREE — A missing kept ref or a different tree refuses with tree_missing before taking a place.
- LP-RUN-POOL — A version whose servers have no dev pool to run on is refused with the one fact that is missing: no dev pool on this Mate, a server naming none among several, or a server naming a service that is not one. A server naming none runs on the only pool.
- LP-RUN-RESERVED — A version run admits a pool with a usable preview server even if another declaration uses a reserved port. A pool whose only listener uses a reserved port cannot run the version. Breaks: a leaked server blocks a usable version or lands on another copy's public port.
- LP-RUN-LOST — A lost acquire reply fails the run with the unknown-holder outcome, returns every known place and replays the failed run for the same request.
- LP-RUN-PREFLIGHT — A launch whose Git or pool read fails before admission answers a failed run and records none, so a retry of the same request reads again instead of replaying the failure.
- LP-RUN-BOUND — Recording a run removes the person's older ended runs and keeps their latest ended run, every active run and every run still holding places.
- LP-RUN-ARCHIVE — An archive's stop by origin that arrives while a launch from that chat is still reading its tree waits for the launch's record and stops that run.
- LP-RUN-CHECK — The read-only check sends today's typed environment snapshot with an opaque vault digest and no vault names or values.

- LP-RETAKEN — A lease the orchestrator answers unknown-lease for while it lists the container reserved is another holder's, lost, never ours.
- LP-STOPPED — A lease whose container the orchestrator renews while stopping or starting it (a park, an unpark) stays ours.
- LP-UNVERIFIED — A renew the orchestrator did not answer (any error that is not unknown-lease or container-not-found) is unverified: neither ours nor lost, so nothing reaches the container and its record stays.
- LP-DIRTY-BRANCH — Releasing a branch whose one lease holds uncommitted files or unpushed commits refuses the whole branch and releases none.
- LP-UNCHECKED-BRANCH — Releasing a branch where one lease could not be checked for unsaved work refuses the whole branch.
- LP-MAIN — No lease is ever acquired on the repository's default branch; any other branch is accepted.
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
