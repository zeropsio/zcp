# Architecture scans of zcp's Go source (`architecture_*_test.go`)

- AR-IMPORTS — Each package under internal/ imports exactly the internal packages its line in allowedImports names, its tests included; the stores of internal/state share one line and none imports another. Breaks: a layer starts to depend on one above it and nobody sees it.
- AR-STATE-NS — Under the shared state root, authoring joins only its own namespaces (port, port-recipes) and core never joins one of them. Breaks: authoring and core read or overwrite each other's state files.
- AR-STATE-STORES — No store of internal/state but authoring's names a folder of authoring's. Breaks: core reads or overwrites the files of a port.
- AR-STDOUT — No package under internal/ writes to stdout outside the JSON-RPC path. Breaks: a stray write corrupts the MCP STDIO framing and the client drops the session.
- AR-USERDATA — The raw app-version userData read has one caller, ops.AppVersionEnvVars. Breaks: another caller re-reads the raw list and shows intrinsic variables or loses the Sensitive mark.
- AR-HANDLER-STATE — The MCP handler packages (tools, authoring publish, analyze and port) declare no zero-value package var. Breaks: one MCP call's data leaks into the next and the call no longer computes its envelope from scratch.
- AR-CLIENT-CALLS — tools, eval and cmd read services and their variables through ops, never by the client's ListServicesDirect, GetServiceEnv or GetProjectEnv. Breaks: a raw read hands a value on without its secret mark, or takes a failed read for an empty one.
- AR-ACTION-TAG — Every tool input's Action field is called `action` in JSON. Breaks: the telemetry of that tool's calls loses which action ran, with no error.
