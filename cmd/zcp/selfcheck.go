package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
)

// selfcheckDeps are the two reads zcp selfcheck --mate makes; it writes nothing (loader design C10,
// revision 7 D10: the planner owns pairs, so no floor or contract is checked here).
type selfcheckDeps struct {
	state    func() (loader.State, error)
	envStore func() error
}

func liveSelfcheckDeps() selfcheckDeps {
	return selfcheckDeps{
		state: loader.Container().ReadState,
		envStore: func() error {
			_, err := mate.LoadLiveEnv(mate.LiveEnvStorePath)
			return err
		},
	}
}

// mateSelfcheck answers what zcp alone needs to run in this container: state.json readable at
// schema 1 and the live environment store readable.
func mateSelfcheck(d selfcheckDeps) error {
	if _, err := d.state(); errors.Is(err, loader.ErrNotCrossed) {
		return errors.New("the release loader does not own this container (no state.json)")
	} else if err != nil {
		return err
	}
	if err := d.envStore(); err != nil {
		return fmt.Errorf("live environment store: %w", err)
	}
	return nil
}

func runSelfcheckCmd(args []string, stderr io.Writer, d selfcheckDeps) int {
	if len(args) != 1 || args[0] != "--mate" {
		fmt.Fprintln(stderr, "usage: zcp selfcheck --mate")
		return 2
	}
	if err := mateSelfcheck(d); err != nil {
		fmt.Fprintf(stderr, "selfcheck: %v\n", err)
		return 1
	}
	return 0
}
