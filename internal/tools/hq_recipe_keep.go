package tools

import (
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/workflow"
)

// What a Mate's project runs says what the project has, never that the app
// gave something up: a project HQ made without a storage, or one somebody
// deleted a database in, would otherwise take it out of the setup of every
// environment the next time anything else changed there. So a service main's
// tiers list stays in the tier the pass writes over it (keepTierServices),
// and leaves only by an act that means it: the call
// `group-recipe service=<host>`, which a person's ask asks for, as a change
// of its own that says the service goes. HQ keeps such a change for a person.
// Nothing remembers a service that went, and no pass asks to take one out:
// zerops_delete's answer names the call (setupKeepsLine), and so does the
// answer to what serves only this Mate (mateOnlyLine).

// setupKeepsLine is what the delete of hostname says of the app's setup, read
// while its pair's record still stands. A pair's only stage stays the app's
// part while its dev service does (forgetStage), so the call takes it out
// once that one is deleted too.
func setupKeepsLine(stateDir, hostname string) string {
	keeps := fmt.Sprintf("Where the app's setup lists %s, it stays there, and new environments still get it.", hostname)
	call := func(host string) string {
		return fmt.Sprintf("zerops_workflow action=\"group-recipe\" service=%q", host)
	}
	meta, err := workflow.FindServiceMeta(stateDir, hostname)
	if err != nil || meta == nil {
		meta = &workflow.ServiceMeta{}
	}
	stages := meta.StageHostnames()
	switch {
	case slices.Equal(stages, []string{hostname}):
		return fmt.Sprintf("%s It is the app's part while %s stands. When the person wants the part gone from the app too, delete %s too, then call %s: it opens a change that a person accepts.",
			keeps, meta.Hostname, meta.Hostname, call(hostname))
	case meta.Hostname == hostname && len(stages) > 0:
		wholes := make([]string, 0, len(stages))
		for _, stage := range stages {
			wholes = append(wholes, call(stage))
		}
		return fmt.Sprintf("%s When the person wants it gone from there too, call %s, which takes out this one alone; for its whole part, once its stage is deleted too, call %s instead.",
			keeps, call(hostname), strings.Join(wholes, " or "))
	}
	return fmt.Sprintf("%s When the person wants it gone from there too, call %s: it opens a change that a person accepts.", keeps, call(hostname))
}

// keptTierHosts are the services of mainBody that composedBody lacks and
// this Mate gave no reason to drop, in main's order. A part under another
// name is there; a pair's dev half, or its pool, whose stage the tier still
// composes gave way to what composes it now.
func (t recipeTiers) keptTierHosts(mainBody, composedBody string) []string {
	held := map[string]bundle.HeldRuntime{}
	for _, h := range bundle.HeldRuntimes(mainBody, t.place) {
		held[h.Hostname] = h
	}
	composed := bundle.HeldRuntimes(composedBody, t.place)
	var kept []string
	for _, host := range bundle.TierHostnames(mainBody) {
		if bundle.TierListsService(composedBody, host) || t.devHalf(host) {
			continue
		}
		if h, isPart := held[host]; isPart {
			part := recipePart{h.RepoURL, recipePartSetup(t.runtimes, h)}
			ofRepo := slices.DeleteFunc(slices.Clone(composed), func(c bundle.HeldRuntime) bool { return c.RepoURL != part.repo })
			renamed := slices.ContainsFunc(ofRepo, func(c bundle.HeldRuntime) bool { return recipePartSetup(t.runtimes, c) == part.setup })
			if renamed || len(ofRepo) > 0 && !workflow.IsStageHostname(host) && !t.holds(part) {
				continue
			}
		}
		if stage, _, ok := workflow.StageOfPool(host); ok && bundle.TierListsPool(mainBody, host) && bundle.TierListsService(composedBody, stage) {
			continue
		}
		kept = append(kept, host)
	}
	return kept
}

// keepTierServices is composedBody with the services main's tier lists and
// this Mate does not run (keptTierHosts), as main has them, and the values
// the tier's other services read them by.
func (t recipeTiers) keepTierServices(mainBody, composedBody string) (string, error) {
	kept := t.keptTierHosts(mainBody, composedBody)
	if len(kept) == 0 {
		return composedBody, nil
	}
	body := composedBody
	var err error
	for _, host := range kept {
		if body, err = bundle.AddTierServiceInRank(body, mainBody, host); err != nil {
			return "", fmt.Errorf("could not keep %s: %w", host, err)
		}
	}
	for host, keys := range bundle.TierOwnValues(body, mainBody) {
		reads := slices.DeleteFunc(keys, func(key string) bool {
			value := bundle.TierVaultValue(mainBody, host, key)
			return len(bundle.ServicesRead(fmt.Sprintf("vault:\n  %s: %q\n", key, value), kept)) == 0
		})
		if len(reads) == 0 {
			continue
		}
		if body, err = bundle.AddTierServiceVault(body, mainBody, host, reads); err != nil {
			return "", fmt.Errorf("could not keep what %s reads: %w", host, err)
		}
	}
	if mate, _, stamped := bundle.TierStamp(composedBody); stamped {
		body = bundle.StampTier(body, mate)
	}
	return body, nil
}

// removal is what the call for host does to each tier on main when host is
// to go: host's part brought into line with this Mate (plan), or the service
// it names taken out (planRecipeRemoval), alone where it is a part's dev
// service — and, with what serves only this Mate, the volumes only that used.
// What the project runs is never taken out (recipeHostRuns).
func (t recipeTiers) removal(comp groupRecipeComposition, host string) []recipeServiceTier {
	tiers := planRecipeRemoval(comp, t, host)
	if part, found := t.partOf(host); found && !t.devOnly(host) {
		tiers = t.plan([]recipePart{part})
	}
	if recipeHostRuns(comp.inputs, host) {
		tiers = slices.DeleteFunc(tiers, func(tier recipeServiceTier) bool { return len(tier.removed) > 0 && len(tier.added) == 0 })
	}
	for i := range tiers {
		if comp.inputs.MateOnly[host] && len(tiers[i].removed) > 0 {
			t.removeMateVolumes(comp, &tiers[i])
		}
	}
	return tiers
}

// devOnly reports whether host is a part's dev service as the AI Agent tier on
// main lists it: no stage by its name, and in no tier the environments are
// made from.
func (t recipeTiers) devOnly(host string) bool {
	for path, body := range t.main {
		if path != hq.RecipeTierPaths[hq.RecipeTierMate] && bundle.TierListsService(body, host) {
			return false
		}
	}
	return !workflow.IsStageHostname(host) && bundle.TierListsService(t.main[hq.RecipeTierPaths[hq.RecipeTierMate]], host)
}

// recipeHostRuns reports whether the project runs host, by its own name or as
// the stage whose part Stage and Small Production name so, and the person did
// not say that it serves only this Mate.
func recipeHostRuns(inputs bundle.GroupRecipeInputs, host string) bool {
	return slices.ContainsFunc(inputs.ProjectHostnames, func(h string) bool {
		return !inputs.MateOnly[h] && (h == host || workflow.IsStageHostname(h) && bundle.GroupPromotedHostname(h) == host)
	})
}

// removeMateVolumes takes out of tier the volumes the composer keeps on the
// AI Agent tier alone (bundle markMateOwnVolumes), once the tier lists no
// other service kept there that may use them.
func (t recipeTiers) removeMateVolumes(comp groupRecipeComposition, tier *recipeServiceTier) {
	bodyAt := func(path string) string {
		i := slices.IndexFunc(t.composed, func(file recipe.File) bool { return file.Path == path })
		if i < 0 {
			return ""
		}
		return t.composed[i].Body
	}
	agent, composed := bodyAt(hq.RecipeTierPaths[hq.RecipeTierMate]), bodyAt(tier.path)
	var volumes []string
	for _, host := range bundle.TierHostnames(tier.body) {
		if !bundle.TierListsService(agent, host) || bundle.TierListsService(composed, host) {
			continue
		}
		if !slices.ContainsFunc(comp.inputs.ManagedServices, func(m bundle.ManagedServiceEntry) bool { return m.Hostname == host }) {
			return
		}
		volumes = append(volumes, host)
	}
	for _, host := range volumes {
		edited, err := bundle.RemoveTierService(tier.body, host)
		if err != nil {
			tier.refused = err.Error()
			return
		}
		tier.body, tier.removed = edited, append(tier.removed, host)
	}
}

// planRecipeRemoval is, for each tier file on main that lists the service
// host and that this Mate composes without it, the tier without it; none for
// a service the project runs, unless the person said it serves only this Mate.
func planRecipeRemoval(comp groupRecipeComposition, t recipeTiers, host string) []recipeServiceTier {
	runs := slices.ContainsFunc(t.composed, func(file recipe.File) bool { return bundle.TierListsService(file.Body, host) })
	if runs && !comp.inputs.MateOnly[host] || t.devHalf(host) {
		return nil
	}
	var tiers []recipeServiceTier
	for _, file := range t.composed {
		mainBody, found := t.main[file.Path]
		if !found || !bundle.TierListsService(mainBody, host) || bundle.TierListsService(file.Body, host) {
			continue
		}
		tier := recipeServiceTier{path: file.Path, body: mainBody}
		if edited, err := bundle.RemoveTierService(mainBody, host); err != nil {
			tier.refused = err.Error()
		} else {
			tier.body, tier.removed = edited, []string{host}
		}
		tiers = append(tiers, tier)
	}
	return tiers
}

// recipeGoes says in words what a proposal that takes services out of the
// tiers does, for the agent to tell the person; "" for one that takes none.
func recipeGoes(tiers []recipeServiceTier) string {
	var gone, read []string
	for _, tier := range tiers {
		for _, host := range tier.removed {
			if !slices.Contains(gone, host) {
				gone = append(gone, host)
			}
		}
		for host := range bundle.ServicesRead(tier.body, tier.removed) {
			read = append(read, tierTitle(tier.path)+" still reads "+host)
		}
	}
	if len(gone) == 0 {
		return ""
	}
	said := fmt.Sprintf(" %s goes from the app's setup with it: tell the person so when status names who accepts it.", strings.Join(gone, ", "))
	if len(read) > 0 {
		slices.Sort(read)
		said += " A value there names what goes: " + strings.Join(slices.Compact(read), "; ") + "."
	}
	return said
}

// recipeRemoves reports whether change is a proposal that takes services out.
func recipeRemoves(change *hq.MateChange) bool {
	return change != nil && strings.HasPrefix(change.Title, "Remove ") && len(recipeTitleHosts(change.Title)) > 0
}
