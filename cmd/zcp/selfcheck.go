package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
)

// selfcheckDeps are the three reads zcp selfcheck --mate makes; it writes
// nothing (loader design C10).
type selfcheckDeps struct {
	state        func() (loader.State, error)
	mateContract func(version string) (int, error)
	envStore     func() error
}

func liveSelfcheckDeps() selfcheckDeps {
	store := loader.Container()
	return selfcheckDeps{
		state:        store.ReadState,
		mateContract: store.MateContract,
		envStore: func() error {
			_, err := mate.LoadLiveEnv(mate.LiveEnvStorePath)
			return err
		},
	}
}

// mateSelfcheck answers the loader's question whether this zcp runs beside
// the committed Mate: state.json readable at schema 1, the committed Mate at or
// above zcp's floor and its contract one zcp drives, the live environment
// store readable.
func mateSelfcheck(d selfcheckDeps) error {
	st, err := d.state()
	if errors.Is(err, loader.ErrNotCrossed) {
		return errors.New("the release loader does not own this container (no state.json)")
	}
	if err != nil {
		return err
	}
	v := st.Committed[loader.ComponentMate].Version
	if v == "" {
		return errors.New("state.json commits no Mate")
	}
	if mate.BelowFloor(v) {
		return fmt.Errorf("committed Mate %s is below this zcp's floor %s", v, mate.MinimumMateVersion)
	}
	c, err := d.mateContract(v)
	if err != nil {
		return fmt.Errorf("committed Mate %s: %w", v, err)
	}
	if c != mate.SupportedContract {
		return fmt.Errorf("committed Mate %s declares contract %d, this zcp drives contract %d", v, c, mate.SupportedContract)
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
