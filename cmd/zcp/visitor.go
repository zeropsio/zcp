package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
)

// visitorVerb prints the line that a person reads when they open a shell in a
// Mate's server (docs/spec-mate.md §9). zcp's shell file calls it, and it is
// silent wherever the line would not be true.
const visitorVerb = "visitor"

// visitorBudget bounds the read of the Mate: the visitor's prompt waits for it.
const visitorBudget = 1500 * time.Millisecond

// visitorDeps is what the line is made of.
type visitorDeps struct {
	mate bool
	// watched is whether the watcher that tells the owner of a visit runs.
	watched func(context.Context) bool
	// read is the Mate's owner and the Mate's name in HQ now, "" for none.
	read func() (owner, name string, err error)
}

func liveVisitorDeps() visitorDeps {
	getenv := mate.LiveLookup(mate.LiveEnvStorePath)
	return visitorDeps{
		mate: runtime.DetectFrom(getenv).MateEnabled,
		watched: func(ctx context.Context) bool {
			return exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", "mate-watch.service").Run() == nil
		},
		read: func() (string, string, error) {
			state, err := mate.HQIdentity(getenv).ReadMate(hq.MatePartChief, hq.MatePartApp).State()
			if err != nil {
				return "", "", err
			}
			owner, err := state.Owner()
			if err != nil {
				return "", "", err
			}
			// Without a name the line still holds.
			name, _ := state.OwnName()
			return owner, name, nil
		},
	}
}

func runVisitorCmd(args []string, stdout io.Writer, d visitorDeps) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: zcp visitor")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), visitorBudget)
	defer cancel()
	if line := visitorLine(ctx, d); line != "" {
		fmt.Fprintln(stdout, line)
	}
	return 0
}

// visitorLine is the line, "" where no owner would see the visit: outside a
// Mate, without its watcher, in a Mate without an owner and in one that HQ
// refuses. If HQ does not serve before ctx ends, the line has no name.
func visitorLine(ctx context.Context, d visitorDeps) string {
	if !d.mate || !d.watched(ctx) {
		return ""
	}
	type answer struct {
		owner, name string
		err         error
	}
	read := make(chan answer, 1)
	go func() {
		owner, name, err := d.read()
		read <- answer{owner, strings.TrimSpace(name), err}
	}()
	whose := "a Mate's"
	select {
	case a := <-read:
		if a.err != nil && !hq.IsUnavailable(a.err) || a.err == nil && a.owner == "" {
			return ""
		}
		// A name with a control character could drive the visitor's terminal.
		if a.name != "" && !strings.ContainsFunc(a.name, func(r rune) bool { return !unicode.IsPrint(r) }) {
			whose = a.name + "'s"
		}
	case <-ctx.Done():
	}
	return "You're in " + whose + " server. Its owner sees when somebody comes in, and which way."
}
