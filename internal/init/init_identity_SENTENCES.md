# The Mate's environment written atomically (`init_mate.go`)

- INIT-ENV-ATOMIC — the Mate's environment is written to a private temporary file (0600) and renamed over the old one, leaving no temporary file. Breaks: a reader sees half an environment, or the identity is readable by others.
