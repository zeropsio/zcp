package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/workflow"
)

// recipeWaitingPart is a part of this Mate left out of the recipe while main
// of its repository has no setup for it (docs/spec-mate.md §10.10, the
// proposal's states): Host is what runs it here, Setup the setup main lacks,
// "" when nothing names it.
type recipeWaitingPart struct {
	Host  string `json:"host"`
	Repo  string `json:"repo"`
	Setup string `json:"setup,omitempty"`
}

// recipeRepoNames is each wired pair's repository by the address the recipe
// builds it from.
func recipeRepoNames(wired []*workflow.ServiceMeta, address, orgID, appID string) map[string]string {
	names := map[string]string{}
	for _, m := range wired {
		if at, err := hq.RepoURLAt(address, orgID, appID, m.HQ.Repo); err == nil {
			names[at] = m.HQ.Repo
		}
	}
	return names
}

// tierRuntimes are the parts some tier on main carries, the AI Agent tier
// among them; whole says that main has every tier.
func (m recipeMain) tierRuntimes(ctx context.Context, place func(string) string) (map[recipePart]bool, bool, error) {
	carried, whole := map[recipePart]bool{}, true
	if m.head == "" {
		return carried, false, nil
	}
	for _, path := range hq.RecipeTierPaths {
		body, found, err := m.scratch.File(ctx, m.head, path)
		if err != nil {
			return nil, false, fmt.Errorf("could not read %q of the recipe repository %q (%w)", path, hq.RecipeRepo, err)
		}
		whole = whole && found
		for _, held := range bundle.HeldRuntimes(body, place) {
			carried[recipePart{held.RepoURL, held.SetupName}] = true
		}
	}
	return carried, whole, nil
}

// leaveOutWaiting takes out of inputs every part no tier on main carries and
// whose setup main of its repository lacks: Core holds back a change that
// builds one, and every other part would wait with it. One stage of a pair
// waits alone. repos names each repository by its address, setups reads its
// main. While main lacks a tier and every part waits, all stay: the first
// merge brings a setup, and the next pass keeps what then runs.
func (m recipeMain) leaveOutWaiting(ctx context.Context, comp groupRecipeComposition, inputs *bundle.GroupRecipeInputs, repos map[string]string, setups recipeRepoSetup) ([]recipeWaitingPart, error) {
	carried, whole, err := m.tierRuntimes(ctx, comp.tierRepo)
	if err != nil {
		return nil, err
	}
	var kept []bundle.GroupRuntime
	var left []bundle.DraftPart
	var waiting []recipeWaitingPart
	for _, r := range inputs.Runtimes {
		repo := repos[r.RepoURL]
		if repo == "" {
			kept = append(kept, r)
			continue
		}
		setup, err := setups(ctx, repo)
		if err != nil {
			return nil, fmt.Errorf("whether main has the setup of %s cannot be told: %w", r.DevHostname, err)
		}
		doc, parseErr := ops.ParseZeropsYmlContent([]byte(setup.ZeropsYAML), "zerops.yaml")
		waits := func(name string) bool {
			at := comp.tierRepo(r.RepoURL)
			environment := bundle.GroupEnvironmentSetup(r, name)
			switch {
			case carried[recipePart{at, name}] || carried[recipePart{at, environment}]:
				return false
			case setup.ZeropsYAML == "":
				return true
			case parseErr != nil || name == "":
				return false
			}
			return doc.FindEntry(name) == nil || doc.FindEntry(environment) == nil
		}
		if !r.DevPool && waits(r.SetupName) {
			host := r.DevHostname
			if len(r.Stages) > 0 {
				host = r.Stages[0].Hostname
			}
			waiting = append(waiting, recipeWaitingPart{Host: host, Repo: repo, Setup: r.SetupName})
			left = append(left, leftOutPart(r, r.Stages))
			continue
		}
		var runs, out []bundle.GroupStage
		for _, stage := range r.Stages {
			if !waits(stage.SetupName) {
				runs = append(runs, stage)
				continue
			}
			out = append(out, stage)
			waiting = append(waiting, recipeWaitingPart{Host: stage.Hostname, Repo: repo, Setup: stage.SetupName})
		}
		if len(out) > 0 {
			left = append(left, leftOutPart(r, out))
		}
		if len(out) == 0 || len(runs) > 0 {
			r.Stages = runs
			kept = append(kept, r)
		}
	}
	if len(waiting) == 0 || (len(kept) == 0 && !whole) {
		return nil, nil
	}
	inputs.Runtimes, inputs.DraftParts = kept, append(inputs.DraftParts, left...)
	return waiting, nil
}

// composeWithoutWaiting composes on without the parts that wait
// (leaveOutWaiting) and names them in outcome; false when nothing is left to
// compose or a main cannot be read, outcome saying which.
func (m recipeMain) composeWithoutWaiting(ctx context.Context, comp *groupRecipeComposition, inputs *bundle.GroupRecipeInputs, outcome *recipeOutcome, repos map[string]string, setups recipeRepoSetup) bool {
	waiting, err := m.leaveOutWaiting(ctx, *comp, inputs, repos, setups)
	if err != nil {
		outcome.Line = fmt.Sprintf("the group recipe is not proposed yet (%v) — retrying on the next pass.", err)
		return false
	}
	if len(waiting) == 0 {
		return true
	}
	comp.waiting, outcome.waiting = waiting, waiting
	said := recipeWaitingLine(waiting)
	if len(inputs.Runtimes) == 0 {
		outcome.Line, outcome.decided = said+".", true
		return false
	}
	outcome.Warnings = append(outcome.Warnings, said)
	return true
}

func leftOutPart(r bundle.GroupRuntime, stages []bundle.GroupStage) bundle.DraftPart {
	part := bundle.DraftPart{DevHostname: r.DevHostname}
	for _, stage := range stages {
		part.Stages = append(part.Stages, stage.Hostname)
	}
	return part
}

// recipeWaitingLine names the parts left out until their setup is on main.
func recipeWaitingLine(parts []recipeWaitingPart) string {
	named := make([]string, 0, len(parts))
	for _, p := range parts {
		what := "no zerops.yaml"
		if p.Setup != "" {
			what = fmt.Sprintf("no setup %q", p.Setup)
		}
		named = append(named, fmt.Sprintf("%q (main of %q has %s)", p.Host, p.Repo, what))
	}
	return fmt.Sprintf("the app's environments are set up without this Mate's %s; each comes in by itself once a merged change brings its setup to main", strings.Join(named, ", "))
}

// recipeWaitingSteps is what status says of the parts the last pass left out:
// only a person decides what becomes of a part no change brings to main.
func recipeWaitingSteps(parts []recipeWaitingPart) []string {
	if len(parts) == 0 {
		return nil
	}
	return []string{recipeWaitingLine(parts) + ". Nothing else waits for them. If the person asks for one in Stage or Production, tell them so, and that it needs a change with its setup merged; one that was only temporary is deleted with their consent"}
}

// recipeWaitingHost is why a service= call for host proposes nothing: its
// part waits for its setup on main. "" for any other host.
func recipeWaitingHost(parts []recipeWaitingPart, host string) string {
	i := slices.IndexFunc(parts, func(p recipeWaitingPart) bool { return p.Host == host })
	if i < 0 {
		return ""
	}
	return recipeWaitingLine(parts[i : i+1])
}
