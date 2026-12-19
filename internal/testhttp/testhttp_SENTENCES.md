# A test's HTTP client (`testhttp.go`, `scan.go`)

- TH-OWNER — No line of a short test file talks to a server on the process's shared HTTP transport (production code's own defaults are outside this scan): each is on its server's own transport (Client) or one of its own (Own), unless the shared transport is its subject and the line says so (testhttp:shared). Breaks: a parallel test's server closing drops another test's request in flight ("CloseIdleConnections called") and Tests fails on a run where zcp has no bug.
