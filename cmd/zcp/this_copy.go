package main

import (
	"fmt"
	"os"
	"syscall"

	"github.com/zeropsio/zcp/internal/platform"
)

// thisCopy is the lease alias of the pool container this process runs in, ""
// anywhere else; an unread hostname names no pool container.
func thisCopy() string {
	machine, err := os.Hostname()
	if err != nil {
		return ""
	}
	return platform.LeaseAliasOf(machine)
}

// runHere turns this process into argv, in the caller's folder and on its
// environment and streams. It goes through a shell because a builtin
// (`command -v`) is a command too, as over ssh. It returns only a failure.
func runHere(argv []string) error {
	return syscall.Exec("/bin/sh", append([]string{"sh", "-c", `"$@"`, "sh"}, argv...), os.Environ()) //nolint:gosec // the caller's own command, each argument passed as data
}

// ranHere runs argv in this container when host is the copy it runs in: an
// agent inside the copy, or a script that also runs in the Mate, names it as
// from outside. The copy holds no lease records, so nothing else may answer
// for its own alias. here is false for any other host.
func ranHere(host string, argv []string, d gitCmdDeps) (code int, here bool) {
	if host != d.self {
		return 0, false
	}
	if err := d.runHere(argv); err != nil {
		fmt.Fprintf(d.stderr, "zcp %s: start the command in %s: %v\n", d.hostVerb().name, host, err)
		return gitExitFailed, true
	}
	return 0, true
}
