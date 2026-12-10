package main

import (
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/zeropsio/zcp/internal/ops"
)

// `zcp self launch-token` prints the launch token staged on this service
// (docs/spec-workflows.md §10 P-LP-17) for a command to take it
// secret-to-secret — `_v=$(zcp self launch-token)` — so it never enters a
// conversation. A part keyed by its dev pool stages its launch token on
// zcp's own service, and the production Actions block's secret command
// reads it here (P-LP-21).
const selfLaunchTokenUsage = "usage: zcp self launch-token"

// runSelfCmd implements `zcp self`. args is everything after "self". lookup reads the container's
// live env store.
func runSelfCmd(args []string, stdout io.Writer, lookup func(string) string) int {
	if len(args) > 0 && args[0] == "launch-token" {
		return runSelfLaunchToken(args[1:], stdout, lookup)
	}
	if slices.ContainsFunc(args, isHelpArg) {
		_, _ = fmt.Fprintln(stdout, selfLaunchTokenUsage)
		return 0
	}
	_, _ = fmt.Fprintln(os.Stderr, selfLaunchTokenUsage)
	return 2
}

// runSelfLaunchToken implements `zcp self launch-token`: the staged token
// alone on stdout, no newline, exit 0. It reads the live env store (lookup),
// where a value staged after the container started lands — the process's
// own environment predates it. With none staged it writes nothing to stdout
// and exits 1, the reason on stderr. It builds no platform client and writes
// the token nowhere else.
func runSelfLaunchToken(args []string, stdout io.Writer, lookup func(string) string) int {
	if _, code, done := commandFlags(selfLaunchTokenUsage, args); done {
		return code
	}
	token := lookup(ops.LaunchTokenEnvKey)
	if token == "" {
		_, _ = fmt.Fprintf(os.Stderr, "self launch-token: no %s is staged on this service\n", ops.LaunchTokenEnvKey)
		return 1
	}
	_, _ = io.WriteString(stdout, token)
	return 0
}
