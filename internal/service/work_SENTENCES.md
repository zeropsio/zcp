# zcp work (zcp-work.service)

- WORK-HOLD — held and not yet released, zcp work starts no side work and takes no lock, so a candidate zcp touches nothing before the loader commits it. Breaks: the hold is ignored.
- WORK-READY — zcp work tells systemd READY=1 before it waits for the release, so the loader can judge a held candidate. Breaks: ready is sent only after the release.
- WORK-RELEASED — once released, or when not held, zcp work takes the Mate's state lock and runs the side work until it is stopped. Breaks: a released or unheld worker never starts its side work.
