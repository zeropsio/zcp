# One supervisor per state dir (`run_lock_unix.go`)

- RL-ONE — A second `zcp-devsup run` on a state dir another one holds waits, silent, until that one exits and then runs: one supervisor at a time by construction, and never an exit that zenv answers by rerunning run.start every 3 s. Breaks: a pool container whose run.start zenv reruns beside the supervisor zcp started on the lease logs "another zcp-devsup is running" about 1,100 times an hour (a Mate's gallerypool, 2026-12-11).
