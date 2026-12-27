package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// recipePassDoneFile keeps how the Mate's last whole recipe pass ended,
// beside its lock: a name with a dash, which no hostname has.
const recipePassDoneFile = "group-recipe-pass.json"

// recipePassDone is a pass that composed and proposed: when it ended, the
// pairs' records it composed from (recipePairRecords), and what it said.
type recipePassDone struct {
	Ended    time.Time `json:"ended"`
	Pairs    string    `json:"pairs"`
	Line     string    `json:"line,omitempty"`
	Unread   []string  `json:"unread,omitempty"`
	Required []string  `json:"required,omitempty"`
}

// recipePassWaitedFor is the result of the pass a call asked at asked waited
// for, as its own: one that ended since then read the project and HQ moments
// ago, and composing again from the same pairs says the same. None when no
// pass ended since (an agent that starts a session starts develop while zcp's
// start still runs its pass), when a pair's record moved, or when that pass
// ended before it proposed — one a person's decline stopped, or one with a
// pair still to wire.
func recipePassWaitedFor(stateDir string, asked time.Time, pairs string) (recipeOutcome, bool) {
	data, err := os.ReadFile(filepath.Join(stateDir, hqStateDir, recipePassDoneFile))
	if err != nil {
		return recipeOutcome{}, false
	}
	var done recipePassDone
	if json.Unmarshal(data, &done) != nil || done.Ended.Before(asked) || done.Pairs != pairs {
		return recipeOutcome{}, false
	}
	return recipeOutcome{Line: done.Line, Unread: done.Unread, Required: done.Required}, true
}

// writeRecipePassDone keeps done. Best-effort: one that cannot be written
// costs a waiting pass its own turn.
func writeRecipePassDone(stateDir string, done recipePassDone) {
	data, err := json.Marshal(done)
	if err != nil {
		return
	}
	if err := os.WriteFile(filepath.Join(stateDir, hqStateDir, recipePassDoneFile), data, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: group recipe pass: %v\n", err)
	}
}
