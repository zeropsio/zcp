# Waiting for a build or a process

- BW-OWN — A deploy's wait follows only a version its push made: an app version older than the deploy, the previous ACTIVE one above all, is never reported as the deploy's build. Breaks: a deploy reads the old ACTIVE version and answers DEPLOYED while its own build still runs or has failed.
- BW-OUTCOME — A process status reads as one outcome: PENDING, RUNNING, ROLLBACKING and CANCELING running, FINISHED finished, FAILED failed, CANCELED canceled, and any other status unknown, which has not ended. Breaks: a failed or canceled process passes as done, or a status zcp does not know ends a wait or frees a busy service as if it were over.
- BW-PUSH — A wait reads again only when the project's pushes wake it, never on a timer, and reads once more when its time is up. Breaks: every waiting call reads the platform every few seconds whether anything changed or not, the cost growing with every Mate that waits.
