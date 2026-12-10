# Lease acquire answers (`lease.go`)

- LA-DRAFT-PORT — An acquire's nextActions name, for each lease it took that runs no preview server yet, its Draft address and the pool's preview ports its dev server must not take, telling it to start on the app's own port; a lease whose preview server already answers gets no such line. Breaks: the agent reads the pool's run.ports, starts its dev server on the first preview port and zcp refuses it.
