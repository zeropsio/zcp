package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/recipe"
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

// recipeCarried is what the tiers on main carry, the AI Agent tier among
// them: each part by its setup, and by the hostname it runs under, which
// tells a part whose setup was named again since.
type recipeCarried struct {
	parts map[recipePart]bool
	hosts map[hq.RecipeBuild]bool
}

// host reports whether a tier runs a service of repo under hostname.
func (c recipeCarried) host(repo, hostname string) bool {
	return c.hosts[hq.RecipeBuild{Repo: repo, Host: hostname}]
}

// tierRuntimes are the parts some tier on main carries; whole says that main
// has every tier.
func (m recipeMain) tierRuntimes(ctx context.Context, place func(string) string) (recipeCarried, bool, error) {
	carried, whole := recipeCarried{parts: map[recipePart]bool{}, hosts: map[hq.RecipeBuild]bool{}}, true
	if m.head == "" {
		return carried, false, nil
	}
	for _, path := range hq.RecipeTierPaths {
		body, found, err := m.scratch.File(ctx, m.head, path)
		if err != nil {
			return recipeCarried{}, false, fmt.Errorf("could not read %q of the recipe repository %q (%w)", path, hq.RecipeRepo, err)
		}
		whole = whole && found
		for _, held := range bundle.HeldRuntimes(body, place) {
			carried.parts[recipePart{held.RepoURL, held.SetupName}] = true
			carried.hosts[hq.RecipeBuild{Repo: held.RepoURL, Host: held.Hostname}] = true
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
		at := comp.tierRepo(r.RepoURL)
		waits := func(host, name string) bool {
			environment := bundle.GroupEnvironmentSetup(r, name)
			switch {
			case carried.host(at, host) || carried.parts[recipePart{at, name}] || carried.parts[recipePart{at, environment}]:
				return false
			case setup.ZeropsYAML == "":
				return true
			case parseErr != nil || name == "":
				return false
			}
			return doc.FindEntry(name) == nil || doc.FindEntry(environment) == nil
		}
		// A pair a stage of which runs from a tier is not new, whatever its
		// dev half builds by now.
		runs := slices.ContainsFunc(r.Stages, func(stage bundle.GroupStage) bool { return carried.host(at, stage.Hostname) })
		if !r.DevPool && !runs && waits(r.DevHostname, r.SetupName) {
			for _, host := range recipePairNames(r) {
				waiting = append(waiting, recipeWaitingPart{Host: host, Repo: repo, Setup: r.SetupName})
			}
			left = append(left, leftOutPart(r, r.Stages))
			continue
		}
		var stays, out []bundle.GroupStage
		for _, stage := range r.Stages {
			if !waits(stage.Hostname, stage.SetupName) {
				stays = append(stays, stage)
				continue
			}
			out = append(out, stage)
			waiting = append(waiting, recipeWaitingPart{Host: stage.Hostname, Repo: repo, Setup: stage.SetupName})
		}
		if len(out) > 0 {
			left = append(left, leftOutPart(r, out))
		}
		if len(out) == 0 || len(stays) > 0 {
			r.Stages = stays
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

// recipePairNames are what a pair is called by: its stages, or its dev half when it
// has none.
func recipePairNames(r bundle.GroupRuntime) []string {
	if len(r.Stages) == 0 {
		return []string{r.DevHostname}
	}
	hosts := make([]string, 0, len(r.Stages))
	for _, stage := range r.Stages {
		hosts = append(hosts, stage.Hostname)
	}
	return hosts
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

// recipeWaitingReads is what a recipe refused for reading a part left out
// (bundle.TierClosureError) adds to its step: the reading is right, and ends
// waiting with the part. "" when it reads none of parts by the name the tier
// runs it under.
func recipeWaitingReads(refusal *bundle.TierClosureError, parts []recipeWaitingPart) string {
	read := slices.DeleteFunc(slices.Clone(parts), func(p recipeWaitingPart) bool {
		return !slices.ContainsFunc(refusal.Gaps, func(gap recipe.Gap) bool { return gap.Service == nameInTier(p, gap) })
	})
	if len(read) == 0 {
		return ""
	}
	if readsStageNames(refusal, parts) {
		return " Leave what a dev pool reads as it is: " + recipeWaitingLine(read) + "."
	}
	return " Leave what reads it as it is: " + recipeWaitingLine(read) + ", and the recipe is proposed then."
}

// readsStageNames reports whether refusal reads one of parts by its Stage's own
// name in a tier that gives it another: that reading is refused after the merge
// too.
func readsStageNames(refusal *bundle.TierClosureError, parts []recipeWaitingPart) bool {
	return slices.ContainsFunc(parts, func(p recipeWaitingPart) bool {
		return slices.ContainsFunc(refusal.Gaps, func(gap recipe.Gap) bool {
			return gap.Service == p.Host && nameInTier(p, gap) != p.Host
		})
	})
}

// nameInTier is the name gap's tier runs p's Stage under.
func nameInTier(p recipeWaitingPart, gap recipe.Gap) string {
	if gap.OwnNames {
		return p.Host
	}
	return bundle.GroupPromotedHostname(p.Host)
}

// recipeMootProposal is the Mate's open proposal that has less left to do, and
// the tiers it still changes, none when nothing is left: one taking out what HQ
// says stays by now, as the app runs or needs it again, whose merge would drop
// it from the setup, or one adding only services that are no part of the app any more: a tool zcp has learnt to know since, or a
// part deleted. Nothing would finish it, and every other proposal of the Mate
// would wait behind it. Nil for any other change.
func recipeMootProposal(ctx context.Context, comp groupRecipeComposition, t recipeTiers) (*hq.MateChange, []recipeServiceTier, error) {
	open := openRecipeChange(comp.state)
	if recipeRemoves(open) {
		hosts := recipeTitleHosts(open.Title)
		for _, host := range hosts {
			fates, err := askRecipeFates(ctx, comp, t, host)
			if err != nil || fates.takesOut() && len(hosts) > 1 {
				return nil, nil, err
			}
			if fates.takesOut() {
				left, err := recipeRemoval(ctx, comp, t, fates)
				return open, left, err
			}
		}
		return open, nil, nil
	}
	if open == nil || !strings.HasPrefix(open.Title, recipeServiceTitleForms[0][0]) {
		return nil, nil, nil
	}
	hosts := recipeTitleHosts(open.Title)
	if len(hosts) == 0 || slices.ContainsFunc(hosts, func(host string) bool {
		part, found := t.partOf(host)
		return recipeManagedService(comp, host) ||
			found && slices.ContainsFunc(t.runtimes, func(r bundle.GroupRuntime) bool { return t.place(r.RepoURL) == part.repo }) ||
			slices.ContainsFunc(t.runtimes, func(r bundle.GroupRuntime) bool { return r.DevHostname == host }) ||
			slices.ContainsFunc(comp.inputs.DraftParts, func(p bundle.DraftPart) bool { return p.DevHostname == host || slices.Contains(p.Stages, host) })
	}) {
		return nil, nil, nil
	}
	return open, nil, nil
}
