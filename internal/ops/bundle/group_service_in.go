package bundle

import (
	"cmp"
	"slices"
)

// tierService is a service of the application as one tier has it.
type tierService struct {
	// name is the tier's name for it, "" where the tier leaves it out for good.
	name string
	// mateOnly reports one left out of every group environment.
	mateOnly bool
}

// serviceIn is whether policy's tier runs host, a service of this Mate or of
// another one, and under which name. A part answers for both its halves, and
// the name of a dev tool decides only where no part has it. A service a step of
// the Mate's brings back is not left out (recipe.Tier.LeftOut).
func (plan groupPlan) serviceIn(policy groupTierPolicy, host string) tierService {
	runs := tierService{name: host}
	if !policy.pairs {
		runs.name = cmp.Or(plan.promoter.renames[host], host)
	}
	if part, found := plan.partOf(host); found {
		if !policy.pairs && part.mateWired && part.leftOut == "" {
			return tierService{mateOnly: true}
		}
		return runs
	}
	if slices.ContainsFunc(plan.inputs.DraftParts, func(p DraftPart) bool { return p.DevHostname == host || slices.Contains(p.Stages, host) }) {
		return runs
	}
	if policy.pairs && slices.Contains(plan.inputs.MainTiers[policy.importPath()], host) {
		return runs
	}
	if i := slices.IndexFunc(plan.utilities, func(u GroupUtility) bool { return u.Hostname == host }); i >= 0 {
		if left, why, lasting := plan.utilityOut(policy, plan.utilities[i]); left && (why == "" || lasting) {
			return tierService{mateOnly: plan.mateOnly[host]}
		}
		return runs
	}
	if slices.Contains(plan.otherMates, host) {
		onMain := func(tier groupTierPolicy) bool {
			listed := plan.inputs.MainTiers[tier.importPath()]
			return slices.Contains(listed, host) || slices.Contains(listed, GroupPromotedHostname(host))
		}
		if onMain(policy) {
			return runs
		}
		return tierService{mateOnly: !slices.ContainsFunc(groupTiers, func(tier groupTierPolicy) bool { return !tier.pairs && onMain(tier) })}
	}
	if policy.pairs && slices.ContainsFunc(plan.managed, func(m ManagedServiceEntry) bool { return m.Hostname == host }) {
		return runs
	}
	if mateOnly, said := plan.inputs.MateOnly[host]; mateOnly || plan.mateOnly[host] || !said && devOnlyName(host) {
		return tierService{mateOnly: true}
	}
	return runs
}

// partOf is the part host is a half of: its own stage's, the dev half's the
// first one (pairRenames).
func (plan groupPlan) partOf(host string) (part groupPart, found bool) {
	for _, r := range plan.runtimes {
		parts := plan.parts[r.DevHostname]
		if at := slices.IndexFunc(parts, func(p groupPart) bool { return p.stage == host }); at >= 0 {
			return parts[at], true
		}
		if r.DevHostname == host {
			if len(parts) > 0 {
				part = parts[0]
			}
			return part, true
		}
	}
	return groupPart{}, false
}

// A tool without a public build can appear only in a link, since no tier lists it.
func (in GroupRecipeInputs) runElsewhere() []string {
	own, envs := in.projectValues()
	if len(own) == 0 {
		return nil
	}
	for _, u := range in.Utilities {
		own = append(own, u.Hostname)
	}
	others := slices.Clone(in.OtherMates)
	for _, env := range envs {
		if env.hidden() {
			continue
		}
		for _, a := range serviceAddresses(env.Value, func(host, _ string) bool { return devOnlyName(host) }) {
			others = append(others, a.host)
		}
	}
	others = slices.DeleteFunc(others, func(host string) bool { return slices.Contains(own, host) })
	slices.Sort(others)
	return slices.Compact(others)
}

// promotedElsewhere are the parts among others that a group tier on main runs
// under their promoted name alone, for addDraftRenames.
func (in GroupRecipeInputs) promotedElsewhere(others []string) []DraftPart {
	var parts []DraftPart
	for _, host := range others {
		name := GroupPromotedHostname(host)
		for path, listed := range in.MainTiers {
			if path != groupTiers[0].importPath() && name != host && slices.Contains(listed, name) && !slices.Contains(listed, host) {
				parts = append(parts, DraftPart{DevHostname: host, Stages: []string{host}})
				break
			}
		}
	}
	return parts
}
