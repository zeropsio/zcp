# zcp work (zcp-work.service)

- WORK-READY — zcp work tells systemd READY=1 only once constructed: the Mate's state lock taken and the side work set up; it then runs until stopped. Breaks: READY before construction, so the loader's start of zcp-work proves nothing.
- WORK-PANIC — a panic in any keeper of zcp work ends the process by a signal, with the panic and its stack on stderr, so systemd starts the work again (exit 2, a panic's own status, it would not). Breaks: a crashed keeper stays dead until the next release and nobody knows.
- WORK-SSH — every ssh of zcp work, and of the zcp commands it starts, runs on a master connection of its own, never the one the container's other ssh commands share. Breaks: the end of zcp work, a crash or a new zcp, cuts the ssh command an agent is running.
- WORK-LOCK — a state lock held by another process ends zcp work with an error, before any side work and without READY. Breaks: two side workers run on one Mate state.
