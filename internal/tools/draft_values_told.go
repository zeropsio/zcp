package tools

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
)

// What becomes of a variable at the merge differs by environment: one Stage
// holds a value of its own, another takes the change's, and Production runs
// without the service the value names. So the hand-over's answer is written
// from one row per variable, read environment by environment, and names only
// the variables a person has something to check or to set for.

// appEnvironment is one Stage or Production of the app, or the one still to be
// made where the app has none.
type appEnvironment struct {
	// tier is the import file of the tier it is made from.
	tier string
	// name is what the answer calls it, asks where Mate asks for its values.
	name, asks string
	// keys are the variables it holds by service, the project's under "";
	// nil where they were not read.
	keys map[string]bundle.HeldKeys
}

// appEnvironmentKinds are the environments an app has, in the order they are
// named.
var appEnvironmentKinds = []struct{ kind, tier, name string }{
	{ops.AppEnvironmentStage, hq.RecipeTierPaths[hq.RecipeTierStage], "Stage"},
	{ops.AppEnvironmentProduction, hq.RecipeTierPaths[hq.RecipeTierProduction], "Production"},
}

// namedEnvironments are the environments of list, each to be read. Beside
// another of its kind one goes by its own name too.
func namedEnvironments(list []ops.AppEnvironment) (environments []appEnvironment, projects []string) {
	for _, of := range appEnvironmentKinds {
		var made []ops.AppEnvironment
		for _, env := range list {
			if env.Kind == of.kind {
				made = append(made, env)
			}
		}
		if len(made) == 0 {
			made = []ops.AppEnvironment{{}}
		}
		for _, env := range made {
			name := of.name
			if len(made) > 1 {
				name = fmt.Sprintf("%s %q", of.name, env.Name)
			}
			asks := "on " + name
			if of.kind == ops.AppEnvironmentProduction {
				asks = "in the release review"
			}
			environments = append(environments, appEnvironment{tier: of.tier, name: name, asks: asks})
			projects = append(projects, env.ProjectID)
		}
	}
	return environments, projects
}

// toldValue is a variable the Draft brings, leaves for a person or corrects,
// as the tier's file on its branch then holds it.
type toldValue struct {
	entry branchEntry
	tier  string
	// unset: the tier carries no value of it, and a person sets one.
	unset bool
	// nothing: the tier carries none and nobody is asked for one.
	nothing bool
	// names is the service the value names and the tier does not run.
	names string
}

// absentInstead is what a variable naming a service an environment does not
// run takes there.
const absentInstead = "the address of what that environment uses instead (for a mail catcher, a real mail service with its own port and sign-in)"

// valueWords is what the person hears of values, "" where each environment
// just takes the change's.
func (c groupRecipeComposition) valueWords(values []toldValue) string {
	byEntry := map[branchEntry][]toldValue{}
	for _, value := range values {
		byEntry[value.entry] = append(byEntry[value.entry], value)
	}
	alike, naming := map[string][]string{}, map[string][]string{}
	for _, entry := range slices.SortedFunc(maps.Keys(byEntry), compareEntries) {
		row, names := c.valueRow(entry, byEntry[entry])
		if row == "" {
			continue
		}
		name := namedKeys([]string{entry.key})
		if entry.host != "" {
			name += " on " + entry.host
		}
		alike[row] = append(alike[row], name)
		if names != "" {
			naming[names] = append(naming[names], name)
		}
	}
	if len(alike) == 0 {
		return ""
	}
	rows := make([]string, 0, len(alike))
	for row, names := range alike {
		rows = append(rows, joinedNames(names)+": "+row+".")
	}
	slices.Sort(rows)
	for _, service := range slices.Sorted(maps.Keys(naming)) {
		rows = append(rows, fmt.Sprintf("Where %s does not run, %s %s.", service, joinedNames(naming[service])+plural(naming[service], " takes", " take"), absentInstead))
	}
	return "Of these variables tell the person only what to check or set and where, in three plain sentences at most, without the reasons: " + strings.Join(rows, " ")
}

// valueRow says what becomes of entry in each environment, "" where none keeps
// a value of its own and nobody is asked for one. names is the service its
// value names and an environment does not run.
func (c groupRecipeComposition) valueRow(entry branchEntry, values []toldValue) (said, names string) {
	var keeps, takes, lacks, asks []string
	for _, env := range c.environments {
		at := slices.IndexFunc(values, func(value toldValue) bool { return value.tier == env.tier })
		if at < 0 {
			continue
		}
		value := values[at]
		names = cmp.Or(names, value.names)
		// An empty one stays as it is too: HQ writes and asks only for a key the environment lacks.
		_, lists := bundle.EnvironmentLists(env.keys, entry.host, entry.key)
		switch {
		case lists:
			keeps = append(keeps, env.name)
		case value.unset:
			lacks, asks = append(lacks, env.name), append(asks, env.asks)
		case !value.nothing:
			takes = append(takes, env.name)
		}
	}
	if len(keeps)+len(lacks) == 0 {
		return "", ""
	}
	var row []string
	if len(keeps) > 0 {
		row = append(row, joinedNames(keeps)+plural(keeps, " keeps the value it has", " keep the values they have")+", to check there in Zerops")
	}
	if len(takes) > 0 {
		row = append(row, joinedNames(takes)+plural(takes, " gets", " get")+" this change's with the merge")
	}
	if len(lacks) > 0 {
		who := "Mate itself asks for it after the merge, " + joinedNames(asks)
		if entry.host != "" {
			who = fmt.Sprintf("you ask for it after the merge, once the service runs there, with zerops_propose_env secret=true scope=\"service\" service=%q key=%q", entry.host, entry.key)
		}
		row = append(row, joinedNames(lacks)+plural(lacks, " has", " have")+" none and it is not copied, so "+who)
	}
	return strings.Join(row, "; "), names
}

// joinedNames lists names as a sentence does.
func joinedNames(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// plural is one for a single name, more for several.
func plural(names []string, one, more string) string {
	if len(names) == 1 {
		return one
	}
	return more
}
