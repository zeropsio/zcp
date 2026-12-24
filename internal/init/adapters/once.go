package adapters

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// onceStep is the file in ~/.zcp/state that marks a step as done, so that no
// later start repeats it. It lies in the home, as the settings it speaks of do,
// because a person can run zcp init in any directory.
type onceStep string

func (env Env) once(step string) onceStep {
	return onceStep(filepath.Join(env.Home, ".zcp", "state", step+".done"))
}

// open reports whether the step is still to do. A mark that cannot be read
// counts as done: a repeated step could take away a person's choice.
func (s onceStep) open() bool {
	_, err := os.Stat(string(s))
	return errors.Is(err, os.ErrNotExist)
}

func (s onceStep) done() error {
	if !s.open() {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(string(s)), 0o755); err != nil {
		return fmt.Errorf("mark a step as done: %w", err)
	}
	if err := os.WriteFile(string(s), nil, 0o600); err != nil {
		return fmt.Errorf("mark a step as done: %w", err)
	}
	return nil
}

// reopenInMate opens the step again before a Mate's start sets what the step
// takes back once the Mate is turned off.
func (s onceStep) reopenInMate(env Env) error {
	if !env.RT.MateEnabled {
		return nil
	}
	if err := os.Remove(string(s)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("mark a step as open: %w", err)
	}
	return nil
}

func (s onceStep) doneOutsideMate(env Env) error {
	if env.RT.MateEnabled {
		return nil
	}
	return s.done()
}
