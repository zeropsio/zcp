package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
)

// selfcheckDeps are the three reads zcp selfcheck --mate makes; it writes
// nothing (loader design C10).
type selfcheckDeps struct {
	state        func() (loader.State, error)
	mateContract func(version string) (int, error)
	envStore     func() error
	// smokeMate is MATE_LOADER_SMOKE_MATE: the Mate the loader will run this zcp beside (C12a).
	smokeMate func() string
}

// SmokeMateEnv names the Mate the loader smokes this zcp against (C12a): the pair's candidate at a
// birth or a together step, else the committed one.
const SmokeMateEnv = "MATE_LOADER_SMOKE_MATE"

func liveSelfcheckDeps() selfcheckDeps {
	store := loader.Container()
	return selfcheckDeps{
		state:        store.ReadState,
		mateContract: store.MateContract,
		envStore: func() error {
			_, err := mate.LoadLiveEnv(mate.LiveEnvStorePath)
			return err
		},
		smokeMate: func() string { return os.Getenv(SmokeMateEnv) },
	}
}

// mateSelfcheck answers the loader's question whether this zcp runs beside
// its Mate (the one MATE_LOADER_SMOKE_MATE names, else the committed one): state.json readable at schema 1, the committed Mate at or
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
	which, v := "committed", st.Committed[loader.ComponentMate].Version
	if named := smokeMateOf(d); named != "" {
		which, v = "smoked", named
	}
	if v == "" {
		return errors.New("state.json commits no Mate and " + SmokeMateEnv + " names none")
	}
	if mate.BelowFloor(v) {
		return fmt.Errorf("%s Mate %s is below this zcp's floor %s", which, v, mate.MinimumMateVersion)
	}
	c, err := d.mateContract(v)
	if err != nil {
		return fmt.Errorf("%s Mate %s: %w", which, v, err)
	}
	if c != mate.SupportedContract {
		return fmt.Errorf("%s Mate %s declares contract %d, this zcp drives contract %d", which, v, c, mate.SupportedContract)
	}
	if err := d.envStore(); err != nil {
		return fmt.Errorf("live environment store: %w", err)
	}
	return nil
}

// smokeMateOf is the Mate the loader names for this smoke, "" when it names none.
func smokeMateOf(d selfcheckDeps) string {
	if d.smokeMate == nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(d.smokeMate()), "v")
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
