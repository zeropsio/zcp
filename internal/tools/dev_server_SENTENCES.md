# Dev-server tool (`dev_server.go`)

- DST-LEASE-PREVIEW — On a lease, a server without the preview forward names the Draft’s one address and carries no public-access claim; a start cannot use a pool preview port reserved for a copy.
- DST-LEASE-RUNTIME — When a lease's pool already declares its Preview server, the first start of another undeclared server creates supervisor runtime state in that container and leaves the repository's dev-server declaration byte-for-byte unchanged; later starts reuse that runtime state, and a supervisor that does not advertise the complete run contract is refused before either state changes. Without a declared Preview server, the start declares the server under its pool so every lease and version run can find it.
