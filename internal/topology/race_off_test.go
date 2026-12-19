//go:build !race

package topology_test

// raceEnabled: this layer may not import internal/testrace (depguard), so it
// keeps its own copy of testrace.Enabled.
const raceEnabled = false
