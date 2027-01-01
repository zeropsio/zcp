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
		return fmt.Sprintf("%s When the person wants it gone from there too, call %s, which takes out this one alone while the setup lists its stage, and its whole part otherwise; for its whole part, once its stage is deleted too, call %s instead.",
			keeps, call(hostname), strings.Join(wholes, " or "))
	}
	return fmt.Sprintf("%s When the person wants it gone from there too, call %s: it opens a change that a person accepts, and its answer names every service that goes.", keeps, call(hostname))
}

// keptTierHosts are the services of mainBody that composedBody lacks and
// this Mate gave no reason to drop, in main's order, path being the tier's. A
// part under another name is there; a part's dev service, or its pool, whose
// part the tier still composes gave way to what it is written in now.
func (t recipeTiers) keptTierHosts(path, mainBody, composedBody string) []string {
	parts := t.mainParts()
	var kept []string
	for _, host := range bundle.TierHostnames(mainBody) {
		if bundle.TierListsService(composedBody, host) || t.devHalf(host) ||
			slices.ContainsFunc(parts, func(p *mainPart) bool {
				return (p.lists(path, host) || slices.Contains(p.devs, host)) && t.runsPart(path, composedBody, p)
			}) {
			continue
		}
		kept = append(kept, host)
	}
	return kept
}

// keepTierServices is composedBody with the services main's tier lists and
// this Mate does not run (keptTierHosts), as main has them, and the values
// the tier's other services read them by.
func (t recipeTiers) keepTierServices(path, mainBody, composedBody string) (string, error) {
	kept := t.keptTierHosts(path, mainBody, composedBody)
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

// removal is what the call for host does to each tier on main when host is to
// go (planRecipeRemoval), and, while the Mate runs host's part, what brings
// that part into line with it (plan).
func (t recipeTiers) removal(comp groupRecipeComposition, host string) []recipeServiceTier {
	if tiers := planRecipeRemoval(comp, t, host); len(tiers) > 0 {
		return tiers
	}
	if part, found := t.partOf(host); found {
		return t.plan([]recipePart{part})
	}
	return nil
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

// goesWith are the services of main's tiers that go with host, by tier: its
// whole part (mainPartOf), host alone where it is the dev service or dev pool
// of a part whose stage the AI Agent tier lists, or, for a service that is no
// part of the app, its entry in every tier.
func (t recipeTiers) goesWith(host string) (goes map[string][]string, part *mainPart) {
	part, alone := t.mainPartOf(host)
	switch {
	case alone:
		return map[string][]string{hq.RecipeTierPaths[hq.RecipeTierMate]: {host}}, nil
	case part != nil:
		return part.at, part
	}
	goes = map[string][]string{}
	for path, body := range t.main {
		if bundle.TierListsService(body, host) {
			goes[path] = []string{host}
		}
	}
	return goes, nil
}

// planRecipeRemoval is each tier on main without what goes with host
// (goesWith), and, with what serves only this Mate, without the volumes only
// that used. None for a dev service a pool took over, which the pass replaces
// itself, and none while the project runs any of it, unless the person said
// that it serves only this Mate: the tiers this Mate composes with it keep it
// then.
func planRecipeRemoval(comp groupRecipeComposition, t recipeTiers, host string) []recipeServiceTier {
	goes, part := t.goesWith(host)
	hosts := []string{host}
	for _, of := range goes {
		hosts = append(hosts, of...)
	}
	mateOnly := slices.ContainsFunc(hosts, func(h string) bool { return comp.inputs.MateOnly[h] })
	if t.retiredDevs[host] || !mateOnly && slices.ContainsFunc(hosts, func(h string) bool { return t.composes(h) || recipeHostRuns(comp.inputs, h) }) {
		return nil
	}
	if part != nil && !mateOnly && slices.ContainsFunc(t.composed, func(file recipe.File) bool { return t.runsPart(file.Path, file.Body, part) }) {
		return nil
	}
	var tiers []recipeServiceTier
	for _, file := range t.composed {
		tier := recipeServiceTier{path: file.Path, body: t.main[file.Path]}
		var gone []string
		for _, h := range bundle.TierHostnames(tier.body) {
			if slices.Contains(goes[file.Path], h) && !bundle.TierListsService(file.Body, h) {
				gone = append(gone, h)
			}
		}
		if len(gone) == 0 {
			continue
		}
		if edited, err := removeTierServices(tier.body, gone); err != nil {
			tier.refused = err.Error()
		} else {
			tier.body, tier.removed = edited, gone
			if mateOnly {
				t.removeMateVolumes(comp, &tier)
			}
		}
		tiers = append(tiers, tier)
	}
	return tiers
}

// composes reports whether this Mate composes host: as a service of one of its
// tiers, or from a pair whose dev half it is.
func (t recipeTiers) composes(host string) bool {
	return slices.ContainsFunc(t.runtimes, func(r bundle.GroupRuntime) bool { return r.DevHostname == host }) || slices.ContainsFunc(t.composed, func(file recipe.File) bool { return bundle.TierListsService(file.Body, host) })
}

// removeTierServices is body without hosts.
func removeTierServices(body string, hosts []string) (string, error) {
	for _, host := range hosts {
		var err error
		if body, err = bundle.RemoveTierService(body, host); err != nil {
			return "", err
		}
	}
	return body, nil
}

// recipeRemovals reads what goes from which tiers, as "Tier without x, y".
func recipeRemovals(tiers []recipeServiceTier) string {
	var said []string
	for _, tier := range tiers {
		if len(tier.removed) > 0 {
			said = append(said, tierTitle(tier.path)+" without "+strings.Join(tier.removed, ", "))
		}
	}
	return strings.Join(said, "; ")
}

// recipeGoes says in words what a proposal that takes services out of the
// tiers does, for the agent to tell the person; "" for one that takes none.
func recipeGoes(tiers []recipeServiceTier) string {
	gone := recipeRemovals(tiers)
	if gone == "" {
		return ""
	}
	var read []string
	for _, tier := range tiers {
		for host := range bundle.ServicesRead(tier.body, tier.removed) {
			read = append(read, tierTitle(tier.path)+" still reads "+host)
		}
	}
	said := fmt.Sprintf(" It takes services out of the app's setup (%s): tell the person each of them, and who accepts it once status names them.", gone)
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
