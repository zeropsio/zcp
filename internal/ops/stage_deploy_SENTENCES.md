# Stage deploys and the preview probe

- SL-PENDING — A stage writer waits for any live build or version deployment of that service, including one a previous writer's wait left running.
- SL-UNANSWERED — A deploy waiting for an earlier one of its service waits on when Zerops does not answer a read, and names that deploy's process if it never ends. Breaks: one lost read refuses a deploy that only had to wait.
- SL-BUILDLOST — An ordinary commit deploy whose build request lost its answer keeps the app version it may be building, joins the build where it runs, and is never sent again; a refused one removes the version. Breaks: zcp deletes the version of a build that is running, and the deploy fails or ends with no trace.
- SL-HEALTH — A preview's probe through its private hostname passes only with an HTTP 2xx or 3xx response from its readiness path. Breaks: a preview answering 404 passes its check.
- SL-VERSION — A preview's probe is unavailable when its candidate was not active throughout the request or its active version could not be read. Breaks: a check passes on another version than the one it built.
- SL-PRIVATE — A part with no HTTP port passes on its active candidate with no request. Breaks: a worker's preview fails for want of an address it never serves.
- SL-UPLOAD — Before creating a version, a taken Preview closes its matching unkept upload even if HQ keeps an earlier failure. It follows a build that wins during preparation or deletion. An earlier check's upload does not prevent creation, which deletes it in Zerops. A missing search name, an upload zcp did not name or an incomplete history does.
- SL-REPLACE — Only disappearance or the newest matching process's internal failure permits replacing a kept version. Cancellation and ordinary failure fail the part.
- SL-STOP — Stop retries unanswered reads and cancels pending work by process or a running build by version. Even after acceptance, it checks the same process, service, version and phase every five seconds and repeats eligible requests. A legacy upload needs a matching name. Active versions and unsupported phases stay untouched.
