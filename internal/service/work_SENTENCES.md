# zcp work (zcp-work.service)

- WORK-READY — zcp work tells systemd READY=1 only once constructed: the Mate's state lock taken and the side work set up; it then runs until stopped. Breaks: READY before construction, so the loader's start of zcp-work proves nothing.
- WORK-LOCK — a state lock held by another process ends zcp work with an error, before any side work and without READY. Breaks: two side workers run on one Mate state.
