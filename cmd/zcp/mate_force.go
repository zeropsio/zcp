package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
)

// forceDeps are what zcp mate force reads and does: the loader's state, the Mate's forced drain, the
// drain's cancel and the loader's wake.
type forceDeps struct {
	state  func() (loader.State, error)
	drain  func(ctx context.Context, version string) (mate.UpdateReadiness, error)
	cancel func(ctx context.Context) error
	wake   func(ctx context.Context) error
}

func liveForceDeps() forceDeps {
	return forceDeps{
		state: loader.Container().ReadState,
		drain: func(ctx context.Context, v string) (mate.UpdateReadiness, error) {
			return mate.DrainUpdate(ctx, v, false, true)
		},
		cancel: mate.OpenCommitted,
		wake:   loader.Wake,
	}
}

// busyPrefix starts the loader's one shape of a wait on a busy Mate in state.json's waiting.mate
// (loader waitBusy: a handover's, a restart's or the crossing's drain answered not now).
const busyPrefix = "busy: "

// waitingBusy is the wait the loader's last run left on a busy Mate, "" when none.
func waitingBusy(st loader.State) string {
	if why := st.Waiting[loader.ComponentMate]; strings.HasPrefix(why, busyPrefix) {
		return why
	}
	return ""
}

// forceVersion is the drain body's version: the committed Mate's (the Mate reads only the idle facts;
// the handover that follows names its own target).
func forceVersion(st loader.State) string { return st.Committed[loader.ComponentMate].Version }

// mateForce is zcp mate force: an operator's force is the Mate's own drain's (lead 12-14). It drains
// the Mate with force (overridable blockers pass, their sessions close; a running turn still holds),
// then wakes the loader, whose waiting handover drains the now idle Mate and switches. It refuses when
// no handover waits on a busy Mate, so no Mate is left drained without one; a wake that fails reopens
// the Mate. A drained Mate no handover follows reopens by itself after the drain's deadline.
func mateForce(ctx context.Context, d forceDeps) (string, error) {
	st, err := d.state()
	if err != nil {
		return "", err
	}
	busy := waitingBusy(st)
	if busy == "" {
		return "", fmt.Errorf("no update waits on a busy Mate (waiting: %q): nothing to force", st.Waiting[loader.ComponentMate])
	}
	ans, err := d.drain(ctx, forceVersion(st))
	if err != nil {
		if ans.Why != "" {
			return "", fmt.Errorf("the Mate stays busy even forced: %s", ans.Why)
		}
		return "", err
	}
	if err := d.wake(ctx); err != nil {
		if cerr := d.cancel(ctx); cerr != nil {
			return "", errors.Join(err, fmt.Errorf("the Mate stays drained until its deadline: %w", cerr))
		}
		return "", fmt.Errorf("%w; the Mate is open again", err)
	}
	return "forced past " + strings.TrimPrefix(busy, busyPrefix) + "; the loader is woken and its waiting update proceeds", nil
}

func runMateForce(args []string, stdout, stderr io.Writer, d forceDeps) int {
	const usage = "usage: zcp mate force"
	if len(args) > 0 {
		if isHelpArg(args[0]) {
			fmt.Fprintln(stdout, usage)
			return 0
		}
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if !loaderCrossed() {
		fmt.Fprintln(stderr, "mate force: acts only on a crossed container, whose release loader waits on a busy Mate; this one is not crossed")
		return 1
	}
	line, err := mateForce(context.Background(), d)
	if err != nil {
		fmt.Fprintf(stderr, "mate force: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, line)
	return 0
}
