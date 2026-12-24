package workflow

import (
	"fmt"
	"slices"
)

// DropInterruptedBootstraps drops the interrupted bootstraps a new start of
// targets takes over: each that recorded no plan, and each whose plan names a
// hostname of targets, with the incomplete records it left. The start births
// the same parts again, and what already stands stands. An interrupted
// bootstrap of other hostnames stays, as does every running one.
func DropInterruptedBootstraps(stateDir string, targets []BootstrapTarget) error {
	planned := make([]string, 0, 2*len(targets))
	for _, t := range targets {
		planned = append(planned, targetHostnames(t)...)
	}
	for _, s := range InterruptedBootstraps(stateDir) {
		state, err := LoadSessionByID(stateDir, s.SessionID)
		if err != nil {
			return fmt.Errorf("read interrupted bootstrap %s: %w", s.SessionID, err)
		}
		if plan := state.Bootstrap.Plan; plan != nil && !slices.ContainsFunc(plan.Targets, func(t BootstrapTarget) bool {
			return slices.ContainsFunc(targetHostnames(t), func(h string) bool { return slices.Contains(planned, h) })
		}) {
			continue
		}
		if err := ResetSessionByID(stateDir, s.SessionID); err != nil {
			return fmt.Errorf("drop interrupted bootstrap: %w", err)
		}
		cleanIncompleteMetasForSession(stateDir, s.SessionID)
	}
	return nil
}
