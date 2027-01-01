package tools

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/held"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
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
	// projectID is "" for the one still to be made, and for one of unlisted: a
	// list of the app's environments nobody could read.
	projectID string
	unlisted  bool
	// answers are HQ's on the names asked about there (observedApp.answered);
	// one it does not hold is not known.
	answers held.Answers
	// readAt is when the read behind answers began.
	readAt time.Time
}

func (e appEnvironment) made() bool { return e.projectID != "" || e.unlisted }

func (e appEnvironment) answer(entry branchEntry) held.Answer {
	return e.answers[held.Name{Service: entry.host, Key: entry.key}]
}

// openThere is entry of the Mate's own (unbrought) as env names it: a stage
// half runs there under its tier's name.
func (c groupRecipeComposition) openThere(env appEnvironment, entry branchEntry) branchEntry {
	return branchEntry{tierHostname(c.tierHosts, env.tier, entry.host), entry.key}
}

// valueNames are the names valueRow and standing need answered in env.
func (c groupRecipeComposition) valueNames(env appEnvironment, told []toldValue, open map[branchEntry]bool) []held.Name {
	var names []held.Name
	for _, value := range told {
		if value.tier == env.tier {
			names = append(names, held.Name{Service: value.entry.host, Key: value.entry.key})
		}
	}
	for entry := range open {
		there := c.openThere(env, entry)
		names = append(names, held.Name{Service: there.host, Key: there.key})
	}
	return names
}

// appEnvironmentKinds are the environments an app has, in the order they are
// named.
var appEnvironmentKinds = []struct{ kind, tier, name string }{
	{ops.AppEnvironmentStage, hq.RecipeTierPaths[hq.RecipeTierStage], "Stage"},
	{ops.AppEnvironmentProduction, hq.RecipeTierPaths[hq.RecipeTierProduction], "Production"},
}

// namedEnvironments are the environments of list. Beside another of its kind
// one goes by its own name too.
func namedEnvironments(list []ops.AppEnvironment) (environments []appEnvironment) {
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
			environments = append(environments, appEnvironment{tier: of.tier, name: name, asks: asks, projectID: env.ProjectID})
		}
	}
	return environments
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

// valueRow reports what each environment does with entry and any declined request.
// It omits the row if nobody needs to check or supply a value and no request was declined.
// names is the service the value names that an environment does not run.
func (c groupRecipeComposition) valueRow(entry branchEntry, values []toldValue) (said, names string) {
	var keeps, takes, lacks, asks, declined, unread []string
	for _, env := range c.environments {
		at := slices.IndexFunc(values, func(value toldValue) bool { return value.tier == env.tier })
		if at < 0 {
			continue
		}
		value := values[at]
		names = cmp.Or(names, value.names)
		there := env.answer(entry)
		switch {
		case there.Held():
			keeps = append(keeps, env.name)
			ops.EndServiceDeclineOfHeld(c.stateDir, env.projectID, entry.host, entry.key, env.readAt)
		case there.LeftEmpty() && !there.LeftEmptyByRecipe():
			// A person said it stays empty: nothing to check, and nobody is asked.
		case value.unset && there.LeftEmpty() && there.Shared():
			// The service reads Shared's, which main's recipe leaves empty on purpose.
		case value.nothing:
		case env.made() && !there.Known():
			unread = append(unread, env.name)
		case there.Lacks() && !there.AsksPerson() && !there.RecipeBrings():
			// A name no person can set.
		// HQ writes no value over an empty variable, so a person gives it.
		case value.unset, there.StandsEmpty():
			if ops.ServiceAskDeclined(c.stateDir, env.projectID, entry.host, entry.key) {
				declined = append(declined, env.name)
				continue
			}
			lacks, asks = append(lacks, env.name), append(asks, env.asks)
		default:
			takes = append(takes, env.name)
		}
	}
	if len(keeps)+len(lacks)+len(declined)+len(unread) == 0 {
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
	if len(declined) > 0 {
		row = append(row, "the person declined it for "+joinedNames(declined))
	}
	if len(unread) > 0 {
		row = append(row, held.Unread(unread...)+", so whether "+plural(unread, "it needs", "they need")+" a value there is not known: never say that "+plural(unread, "it does", "they do"))
	}
	return strings.Join(row, "; "), names
}

// standing says what the app's environments have under a name nothing brings
// them: lacking are the ones without it, said what the others are, after one
// space.
func (c groupRecipeComposition) standing(entry branchEntry) (lacking []string, said string) {
	var holding, empty, unread []string
	for _, env := range c.environments {
		switch there := env.answer(c.openThere(env, entry)); {
		case !env.made(), there.Lacks():
			lacking = append(lacking, env.name)
		case there.Held():
			holding = append(holding, env.name)
		case there.LeftEmpty():
			empty = append(empty, env.name)
		default:
			unread = append(unread, env.name)
		}
	}
	if len(holding) > 0 {
		said += " " + joinedNames(holding) + plural(holding, " holds", " hold") + " it already."
	}
	if len(empty) > 0 {
		said += " In " + joinedNames(empty) + " it stays empty on purpose."
	}
	if len(unread) > 0 {
		said += " " + held.Unread(unread...) + ", so whether " + plural(unread, "it lacks", "they lack") + " it is not known."
	}
	return lacking, said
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
