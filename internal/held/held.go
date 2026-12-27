// Package held is HQ's answer on one question: does a place (Shared, or a service, of a Stage or Production) hold a
// value under a name, and who fills it. HQ alone works it out (zeropsio/mate-hq:internal/held); zcp decodes it and hands
// it on. It holds names and never a value.
package held

import (
	"encoding/json"
	"strings"
)

// Name is a variable's name asked about: Key on Service, "" for Shared.
type Name struct {
	Service string `json:"service,omitempty"`
	Key     string `json:"key"`
}

type state string

const (
	stateHeld      state = "held"
	stateLeftEmpty state = "left_empty"
	stateMissing   state = "missing"
)

type by string

const (
	byPerson    by = "person"
	byPlatform  by = "platform"
	byReference by = "reference"
	byRecipe    by = "recipe"
)

// Answer is made only from HQ's JSON. Its zero value is not known, which is never "missing".
type Answer struct {
	state     state
	by        by
	shared    bool
	empty     bool
	as        string
	noService bool
}

// UnmarshalJSON reads HQ's answer. A state or a filler a later HQ adds is not known here.
func (a *Answer) UnmarshalJSON(raw []byte) error {
	var in struct {
		State     state  `json:"state"`
		By        by     `json:"by"`
		Shared    bool   `json:"shared"`
		Empty     bool   `json:"empty"`
		As        string `json:"as"`
		NoService bool   `json:"noService"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return err
	}
	*a = Answer{}
	switch in.State {
	case stateHeld, stateLeftEmpty, stateMissing:
	default:
		return nil
	}
	switch in.By {
	case byPerson, byPlatform, byReference, byRecipe:
	default:
		return nil
	}
	*a = Answer{state: in.State, by: in.By, shared: in.Shared, empty: in.Empty, as: in.As, noService: in.NoService}
	return nil
}

// Known is false where HQ could not read the place: nobody is told that it lacks the name, and nobody is asked.
func (a Answer) Known() bool { return a.state != "" }

// Held is a value that stands there.
func (a Answer) Held() bool { return a.state == stateHeld }

// LeftEmpty is a variable that stays empty on purpose.
func (a Answer) LeftEmpty() bool { return a.state == stateLeftEmpty }

// LeftEmptyByRecipe is one that main's recipe states empty, and no person said so.
func (a Answer) LeftEmptyByRecipe() bool { return a.LeftEmpty() && a.by == byRecipe }

// AsksPerson is a value only a person can give, the one answer a person is asked on.
func (a Answer) AsksPerson() bool { return a.state == stateMissing && a.by == byPerson }

// RecipeBrings is a value HQ writes there from main's recipe with the next Update or release.
func (a Answer) RecipeBrings() bool { return a.state == stateMissing && a.by == byRecipe }

// Lacks is a place known to have no value under the name, whoever gives it.
func (a Answer) Lacks() bool { return a.state == stateMissing }

// StandsEmpty is a variable with nothing in it, which HQ writes no value over.
func (a Answer) StandsEmpty() bool { return a.empty }

// FromZeropsYAML is a value the service's deployed zerops.yaml gives it.
func (a Answer) FromZeropsYAML() bool { return a.Held() && a.by == byRecipe }

// Shared is a name asked for on a service that Shared answers.
func (a Answer) Shared() bool { return a.shared }

// As is the spelling the place holds the name under, "" for the one asked.
func (a Answer) As() string { return a.as }

// NoService is a service asked about that does not run there.
func (a Answer) NoService() bool { return a.noService }

// Answers are one environment's; a name it does not hold is not known.
type Answers map[Name]Answer

// Unread is what everybody reads of places HQ could not read. zeropsio/mate says the same (vaultUnreadWords).
func Unread(places ...string) string {
	last := len(places) - 1
	if last < 1 {
		return strings.Join(places, "") + "'s vault could not be read"
	}
	return strings.Join(places[:last], "'s, ") + "'s and " + places[last] + "'s vaults could not be read"
}
