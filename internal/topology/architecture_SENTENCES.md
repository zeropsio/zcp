# Architecture scans of zcp's Go source (`architecture_*_test.go`)

- AR-STATE-NS — Under the shared state root, authoring joins only its own namespaces (port, port-recipes) and core never joins one of them. Breaks: authoring and core read or overwrite each other's state files.
- AR-STDOUT — No package under internal/ writes to stdout outside the JSON-RPC path. Breaks: a stray write corrupts the MCP STDIO framing and the client drops the session.
- AR-USERDATA — The raw app-version userData read has one caller, ops.AppVersionEnvVars. Breaks: another caller re-reads the raw list and shows intrinsic variables or loses the Sensitive mark.
