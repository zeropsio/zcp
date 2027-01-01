package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/workflow"
)

// What becomes of each service the app's setup lists is HQ's answer alone: it
// holds main and decides what merges by itself. zcp says what it would write
// and what its project runs, and writes what HQ answers; without an answer it
// writes nothing.

// recipeTierNames are the setup's tiers in the order a person reads them.
var recipeTierNames = []string{hq.RecipeTierMate, hq.RecipeTierStage, hq.RecipeTierProduction}

// recipeFates is HQ's answer about the services of main's tiers.
type recipeFates []hq.ServiceFate

// errRecipeMoved is a main that moved since this Mate composed over it.
var errRecipeMoved = errors.New("main of the recipe repository moved meanwhile, so nothing was written")

// askRecipeFates asks HQ what becomes of each service on main while this Mate
// writes its tiers as t composed them, and, unless asked is "", a person wants
// asked out of the setup.
func askRecipeFates(ctx context.Context, comp groupRecipeComposition, t recipeTiers, asked string) (recipeFates, error) {
	answer, err := comp.hqc.SetupFates(ctx, recipeSetupAsk(comp, t, asked))
	var refused *hq.RefusedError
	switch {
	case err == nil && answer.Stop != nil && answer.Stop.Why == hq.StopUnread:
		return nil, fmt.Errorf("HQ has not read %s of the app's setup yet, so nothing was written", tierTitle(hq.RecipeTierPaths[answer.Stop.Tier]))
	case err == nil && answer.Stop != nil:
		return nil, fmt.Errorf("HQ cannot read %s of the app's setup (%s), so nothing was written until that file is corrected", tierTitle(hq.RecipeTierPaths[answer.Stop.Tier]), answer.Stop.Why)
	case err == nil:
		return answer.Services, nil
	case errors.As(err, &refused) && refused.Reason == "recipe_moved":
		return nil, errRecipeMoved
	case errors.As(err, &refused) && refused.Status == http.StatusNotFound:
		return nil, errors.New("HQ needs its update before it can say what stays in the app's setup, so nothing was written")
	}
	return nil, fmt.Errorf("HQ does not say what stays in the app's setup, so nothing was written (%w)", err)
}

// recipeSetupAsk is what this Mate tells HQ of its setup: its tiers as
// composed, before anything main alone has is kept in them.
func recipeSetupAsk(comp groupRecipeComposition, t recipeTiers, asked string) hq.SetupAsk {
	ask := hq.SetupAsk{Recipe: comp.main, Tiers: map[string]string{}, Runs: []hq.SetupRun{}, Variants: []hq.SetupVariant{}, Asked: asked}
	var held []bundle.HeldRuntime
	for _, name := range recipeTierNames {
		path := hq.RecipeTierPaths[name]
		for _, file := range t.composed {
			if file.Path == path {
				ask.Tiers[name] = file.Body
				held = append(held, bundle.HeldRuntimes(file.Body, t.place)...)
			}
		}
		held = append(held, bundle.HeldRuntimes(t.main[path], t.place)...)
	}
	for _, host := range comp.inputs.ProjectHostnames {
		ask.Runs = append(ask.Runs, hq.SetupRun{Hostname: host, Named: recipeGroupName(comp, t, host), MateOnly: recipeMateOnly(comp, t, host)})
	}
	for dev, pool := range t.retiredDevs {
		ask.Runs = append(ask.Runs, hq.SetupRun{Hostname: dev, ReplacedBy: pool})
	}
	for _, runtime := range held {
		_, repo, ok := hq.RepoOf(runtime.RepoURL, comp.hqc.Address(), comp.appID)
		variant := hq.SetupVariant{Repo: repo, Setup: runtime.SetupName, Builds: recipePartSetup(t.runtimes, runtime)}
		if ok && variant.Setup != variant.Builds && !slices.Contains(ask.Variants, variant) {
			ask.Variants = append(ask.Variants, variant)
		}
	}
	return ask
}

// recipeGroupName is the name Stage and Production run host under, as this
// Mate composes them, or by the naming rule where it composes no part from it,
// a stage or a dev half without one; "" where that is no other name.
func recipeGroupName(comp groupRecipeComposition, t recipeTiers, host string) string {
	named := tierHostname(comp.tierHosts, hq.RecipeTierPaths[hq.RecipeTierStage], host)
	if named == host && (workflow.IsStageHostname(host) ||
		slices.ContainsFunc(t.runtimes, func(r bundle.GroupRuntime) bool { return r.DevHostname == host && len(r.Stages) == 0 })) {
		named = bundle.GroupPromotedHostname(host)
	}
	if named == host {
		return ""
	}
	return named
}

// recipeMateOnly is whether a person said that host, or a service of its pair,
// serves only this Mate.
func recipeMateOnly(comp groupRecipeComposition, t recipeTiers, host string) bool {
	return comp.inputs.MateOnly[host] || slices.ContainsFunc(t.runtimes, func(r bundle.GroupRuntime) bool {
		hosts := append(make([]string, 0, 1+len(r.Stages)), r.DevHostname)
		for _, stage := range r.Stages {
			hosts = append(hosts, stage.Hostname)
		}
		return slices.Contains(hosts, host) && slices.ContainsFunc(hosts, func(h string) bool { return comp.inputs.MateOnly[h] })
	})
}

// in are the services of the tier at path with verdict, in main's order.
func (f recipeFates) in(path, verdict string) []string {
	var hosts []string
	for _, fate := range f {
		if hq.RecipeTierPaths[fate.Tier] == path && fate.Verdict == verdict {
			hosts = append(hosts, fate.Hostname)
		}
	}
	return hosts
}

// takesOut is whether what a person asked for leaves any tier.
func (f recipeFates) takesOut() bool {
	return slices.ContainsFunc(f, func(fate hq.ServiceFate) bool { return fate.Verdict == hq.FateGoes })
}

// stands is why nothing of what a person asked for leaves the setup, with what
// to do first; "" when nothing of the project holds it there.
func (f recipeFates) stands(asked string) string {
	if f.takesOut() {
		return ""
	}
	held := func(own bool) int {
		return slices.IndexFunc(f, func(fate hq.ServiceFate) bool {
			return (fate.Why == hq.WhyRuns || fate.Why == hq.WhyWrittenFrom) && (!own || fate.Hostname == asked)
		})
	}
	i := held(true)
	if i < 0 {
		i = held(false)
	}
	if i < 0 {
		return ""
	}
	if fate := f[i]; fate.Why == hq.WhyWrittenFrom {
		return fmt.Sprintf("%s stays in the app's setup: it is written from %s, which this Mate's project runs. To take it out, delete %s too first", fate.Hostname, fate.From, fate.From)
	}
	return fmt.Sprintf("%s stays in the app's setup: this Mate's project runs it. To take it out, delete it there first; if this Mate keeps it for itself, take it out of the tiers in a change of your own instead: zerops_workflow action=\"group-recipe\" branch=\"<a branch of yours>\" title=\"<what it does>\"", f[i].Hostname)
}

// stays says what stays in each tier once the rest goes, and why, a line a
// tier.
func (f recipeFates) stays() []string {
	var lines []string
	for _, tier := range recipeTierNames {
		var whys []string
		hosts := map[string][]string{}
		for _, fate := range f {
			if fate.Tier != tier || fate.Verdict == hq.FateGoes {
				continue
			}
			why := "this Mate's project has it"
			switch fate.Why {
			case hq.WhyWrittenFrom:
				why = "written from " + fate.From + ", which this Mate's project runs"
			case hq.WhyAnotherPart, hq.WhyNotAsked:
				why = "nobody asked for it to go"
			}
			if len(hosts[why]) == 0 {
				whys = append(whys, why)
			}
			hosts[why] = append(hosts[why], fate.Hostname)
		}
		said := make([]string, 0, len(whys))
		for _, why := range whys {
			said = append(said, strings.Join(hosts[why], ", ")+" ("+why+")")
		}
		if len(said) > 0 {
			lines = append(lines, tierTitle(hq.RecipeTierPaths[tier])+" keeps "+strings.Join(said, ", "))
		}
	}
	return lines
}
