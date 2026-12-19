//go:build !race

// Package testrace tells a test whether its binary runs under the race
// detector. A whole-repository text scan has no concurrency for -race to
// check and costs some 50 times more under it (regexp instrumented: the
// atom corpus scan 0.9 s plain, 44 s under -race), so a scan that T1 runs
// plain skips itself in the -race run of every test.
package testrace

// Enabled reports whether the test binary was built with -race.
const Enabled = false
