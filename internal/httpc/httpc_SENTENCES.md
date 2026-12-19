# zcp's HTTP clients (`httpc.go`, `scan.go`)

- HC-OWNER — Every HTTP client zcp's production code talks through is httpc's, on the process's own transport, and says what bounds it (Within a request's time, ByContext its caller's deadline); a line that builds its own says so (httpc:own). Breaks: http.DefaultClient has no bound, so a request no one answers hangs its caller, and a test server's Close resets the shared default transport under a request in flight.
