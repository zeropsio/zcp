# Stand-up verdict (`standup_verdict.go`)

- SV-READY — While a stage still builds and every pool is done, the headline is "ready", so the agent starts work on the pools instead of waiting for the stages.
- SV-DONE — Once every pool and every stage is done, the headline is "done", not "ready".
- SV-BUILDING — While a pool still builds, the headline is "building", never "ready", even when the stage is done.
- SV-F17 — With two pools where one failed and the other is done, the headline is "failed", never "done".
- SV-F6 — With the pools done and the stage failed, the headline is "failed", so the agent's turn starts to fix the stage.
- SV-POOL-DONE — A pool whose version is active and whose bearer reference resolves is "done", leasable.
- SV-F2 — A service still being created, with no version and no failure, is "building", never "done".
- SV-BEARER-WAIT — A pool whose version is active but whose bearer reference does not resolve yet is "building", not leasable from the active version alone.
- SV-STAGE-LEASE — A failed stage uses a branch lease for repairs only once its pool is done. Breaks: the agent tries to acquire a lease while the pool's bearer still does not resolve.
- SV-F10 — A pool whose bearer still does not resolve once the wait is over is "failed" and its cause names the variable `<pool>_LEASE_TOKEN`, never "restart zcp".
- SV-F4 — A refusal before any build is "failed" with class "refused" and the refusal's own words.
- SV-FIX — A refused row whose repair is known keeps the person's words in its cause and gives the agent that repair as its next step. Breaks: a person reads ports and setup names they cannot act on, or the agent is not told what to repair.
- SV-LOST — A deploy whose build request Zerops did not answer is said as one that may have started, a refused one as one that did not start, and the part never says of the first that nothing was built. Breaks: the agent deploys a second time over a build that runs.
- SV-F5 — A failed first pool build is one failed row with a build failure explanation, separate build evidence and identifiers, and a next step that repairs it on zcp's own container.
- SV-COMMIT-FLIGHT — A live build of the requested commit is joined; a different or unnamed build of that service is waited on before the requested commit is built.
- SV-COMMIT-NAME — A commit deploy names its version with the whole commit so distinct heads cannot share a name.
- SV-STAGE-MEMORY — A commit deploy of a stage below 0.5 GB waits for the floor to be applied before submitting the build. A failed raise prevents the deploy and a higher minimum is kept.
- SV-STAGE-CAUSE — A failed stage deploy with an out-of-memory alert explains the startup memory failure and points to raising memory. A deploy without that evidence names the startup failure. The explanation stays free of version, process and commit IDs.
