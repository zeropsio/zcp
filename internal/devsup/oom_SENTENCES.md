# Out-of-memory kills (`oom.go`, `proc_linux.go`, `supervisor_unix.go`)

- OM-KILLED — A server's exit is an out-of-memory kill when it is a SIGKILL and the oom_kill count of the nearest cgroup up from the supervisor's with a memory.events file rose between the start and the exit, both read; any other exit, or a count not read, is not. Breaks: a dev server the kernel killed for memory reads as a plain crash, and the agent looks for a bug in its code.
