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

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// visitorVerb prints the line that a person reads when they open a shell in a
// Mate's server (docs/spec-mate.md §9). zcp's shell file calls it, and it is
// silent wherever the line would not be true.
const visitorVerb = "visitor"

// visitorBudget bounds the reads of the owner: the visitor's prompt waits for them.
const visitorBudget = 1500 * time.Millisecond

// visitorDeps is what the line is made of.
type visitorDeps struct {
	mate bool
	// watched is whether the watcher that tells the owner of a visit runs.
	watched func(context.Context) bool
	// owner is the user id of the Mate's owner in HQ now, "" for none.
	owner func() (string, error)
	// name is that person's name in Zerops.
	name func(ctx context.Context, userID string) (string, error)
}

func liveVisitorDeps() visitorDeps {
	getenv := mate.LiveLookup(mate.LiveEnvStorePath)
	rt := runtime.DetectFrom(getenv)
	return visitorDeps{
		mate: rt.MateEnabled,
		watched: func(ctx context.Context) bool {
			return exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", "mate-watch.service").Run() == nil
		},
		owner: func() (string, error) { return mate.HQIdentity(getenv).ReadMate(hq.MatePartChief).Owner() },
		name: func(ctx context.Context, userID string) (string, error) {
			creds, err := auth.ResolveCredentials()
			if err != nil {
				return "", err
			}
			client, err := platform.NewKeyedProjectClient(ctx, creds.Key, creds.APIHost, rt.ProjectID)
			if err != nil {
				return "", err
			}
			return client.MemberName(ctx, userID)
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

// visitorLine is the line, "" where nobody would see the visit: outside a
// Mate, without its watcher, or in a Mate that has no owner. An owner whose
// name does not arrive before ctx ends is not named.
func visitorLine(ctx context.Context, d visitorDeps) string {
	if !d.mate || !d.watched(ctx) {
		return ""
	}
	type answer struct {
		none bool
		name string
	}
	read := make(chan answer, 1)
	go func() {
		id, err := d.owner()
		if err != nil || id == "" {
			read <- answer{none: err == nil}
			return
		}
		name, err := d.name(ctx, id)
		if err != nil {
			name = ""
		}
		read <- answer{name: strings.TrimSpace(name)}
	}()
	whose := "a Mate's"
	select {
	case a := <-read:
		if a.none {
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
