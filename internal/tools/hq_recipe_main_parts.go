package tools

import (
	"slices"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/workflow"
)

// mainPart is one part of the app as main's tiers list it: its stage and what
// its code is written in on the AI Agent tier, and the runtime Stage and Small
// Production have for it.
type mainPart struct {
	// repo is the repository it builds from, "" for a dev pool, which builds
	// nothing, no stage stands beside.
	repo, setup, name string
	// stage is whether the AI Agent tier lists its stage.
	stage bool
	// devs are its dev service and its dev pool there.
	devs []string
	// at are its services by tier, its dev service and pool left out where
	// another part is written in them too.
	at map[string][]string
}

// lists reports whether the part's entry in the tier at path is host.
func (p *mainPart) lists(path, host string) bool { return slices.Contains(p.at[path], host) }

// mainParts are the app's parts as main's tiers list them: the one reading of
// which services make one part. On the AI Agent tier a stage is written in the
// dev pool or dev service named like it, else, as the stand-up pairs them
// (workflow.ParseMateTier), in the only runtime beside the repository's stages,
// unless that one is a part of its own, by the name a group tier runs it
// under. A dev service or pool no stage is written in is a part itself. Stage
// and Small Production then run for a part, of the same repository: the
// runtime of its name and setup; else the one of its setup, which a tier may
// hold under another name; else the one of its name, whatever it builds: the
// setup a dev service builds is its own, and of a stage whose pair was deleted
// nothing tells any more which setup its preview variant extends. What is left is
// written in the repository's only runtime on the AI Agent tier, or is a part
// that tier does not list.
func (t recipeTiers) mainParts() []*mainPart {
	agent := hq.RecipeTierPaths[hq.RecipeTierMate]
	paths := []string{hq.RecipeTierPaths[hq.RecipeTierStage], hq.RecipeTierPaths[hq.RecipeTierProduction]}
	runs := map[string][]bundle.HeldRuntime{}
	for _, path := range paths {
		for _, held := range bundle.HeldRuntimes(t.main[path], t.place) {
			held.SetupName = recipePartSetup(t.runtimes, held)
			runs[path] = append(runs[path], held)
		}
	}
	parts := t.agentParts(t.main[agent], runs)

	has := map[string]map[string]bool{}
	for _, path := range paths {
		has[path] = map[string]bool{}
	}
	take := func(path string, p *mainPart, held bundle.HeldRuntime) {
		p.at[path], has[path][held.Hostname] = append(p.at[path], held.Hostname), true
		p.repo = held.RepoURL
	}
	// apart reports a tier that runs the part under its own name beside host:
	// host is another part there, of whatever setup.
	apart := func(p *mainPart, host string) bool {
		return slices.ContainsFunc(paths, func(path string) bool {
			return len(p.at[path]) > 0 && !p.lists(path, host) &&
				slices.ContainsFunc(runs[path], func(h bundle.HeldRuntime) bool { return h.RepoURL == p.repo && h.Hostname == host })
		})
	}
	named := func(p *mainPart, held bundle.HeldRuntime) bool {
		return (p.repo == held.RepoURL || p.repo == "") && p.name == held.Hostname
	}
	built := func(p *mainPart, held bundle.HeldRuntime) bool {
		return p.repo == held.RepoURL && p.setup == held.SetupName
	}
	for _, same := range []func(*mainPart, bundle.HeldRuntime) bool{
		func(p *mainPart, held bundle.HeldRuntime) bool { return named(p, held) && built(p, held) },
		func(p *mainPart, held bundle.HeldRuntime) bool {
			return p.stage && built(p, held) && !apart(p, held.Hostname)
		},
		named,
		func(p *mainPart, held bundle.HeldRuntime) bool { return built(p, held) && !apart(p, held.Hostname) },
	} {
		for _, path := range paths {
			for _, held := range runs[path] {
				if has[path][held.Hostname] {
					continue
				}
				if i := slices.IndexFunc(parts, func(p *mainPart) bool { return len(p.at[path]) == 0 && same(p, held) }); i >= 0 {
					take(path, parts[i], held)
				}
			}
		}
	}

	var alone []*mainPart
	for _, path := range paths {
		for _, held := range runs[path] {
			if has[path][held.Hostname] {
				continue
			}
			i := slices.IndexFunc(alone, func(p *mainPart) bool { return len(p.at[path]) == 0 && named(p, held) })
			if i < 0 {
				i = slices.IndexFunc(alone, func(p *mainPart) bool {
					return len(p.at[path]) == 0 && built(p, held) && !apart(p, held.Hostname)
				})
			}
			if i < 0 {
				i = len(alone)
				alone = append(alone, &mainPart{repo: held.RepoURL, setup: held.SetupName, name: held.Hostname, at: map[string][]string{}})
			}
			take(path, alone[i], held)
		}
	}
	// A repository's only runtime on the AI Agent tier is what every other one
	// of it is written in.
	for _, p := range parts {
		only := !p.stage && p.repo != "" && len(p.at) == 1 &&
			!slices.ContainsFunc(parts, func(other *mainPart) bool { return other != p && other.repo == p.repo })
		if !only {
			continue
		}
		for _, other := range alone {
			for path, hosts := range other.at {
				if other.repo == p.repo {
					p.at[path] = append(p.at[path], hosts...)
				}
			}
		}
		alone = slices.DeleteFunc(alone, func(other *mainPart) bool { return other.repo == p.repo })
	}
	return append(parts, alone...)
}

// agentParts are the parts the AI Agent tier's body lists, runs being what the
// group tiers run.
func (t recipeTiers) agentParts(body string, runs map[string][]bundle.HeldRuntime) []*mainPart {
	agent := hq.RecipeTierPaths[hq.RecipeTierMate]
	var parts []*mainPart
	var stages, devs []bundle.HeldRuntime
	for _, held := range bundle.HeldRuntimes(body, t.place) {
		held.SetupName = recipePartSetup(t.runtimes, held)
		if workflow.IsStageHostname(held.Hostname) {
			stages = append(stages, held)
		} else {
			devs = append(devs, held)
		}
	}
	for _, host := range bundle.TierHostnames(body) {
		if bundle.TierListsPool(body, host) {
			devs = append(devs, bundle.HeldRuntime{Hostname: host})
		}
	}
	ofRepo := func(repo string) []bundle.HeldRuntime {
		return slices.DeleteFunc(slices.Clone(devs), func(h bundle.HeldRuntime) bool { return h.RepoURL != repo })
	}
	// ownPart reports a dev service a group tier runs a part of its own for:
	// one of its name no stage here is named like, or builds under another name.
	ownPart := func(dev bundle.HeldRuntime) bool {
		name := bundle.GroupPromotedHostname(dev.Hostname)
		for _, held := range runs {
			for _, r := range held {
				if r.RepoURL != dev.RepoURL || r.Hostname != name {
					continue
				}
				if !slices.ContainsFunc(stages, func(s bundle.HeldRuntime) bool {
					stage := bundle.GroupPromotedHostname(s.Hostname)
					return s.RepoURL == dev.RepoURL && (stage == name || s.SetupName == r.SetupName &&
						!slices.ContainsFunc(held, func(h bundle.HeldRuntime) bool { return h.RepoURL == s.RepoURL && h.Hostname == stage }))
				}) {
					return true
				}
			}
		}
		return false
	}
	written := map[string]int{}
	for _, stage := range stages {
		p := &mainPart{repo: stage.RepoURL, setup: stage.SetupName, name: bundle.GroupPromotedHostname(stage.Hostname), stage: true, at: map[string][]string{agent: {stage.Hostname}}}
		pool, stem, _ := workflow.PoolOfStage(stage.Hostname)
		beside := ofRepo(stage.RepoURL)
		for _, dev := range devs {
			if dev.Hostname == pool && (dev.RepoURL == "" || dev.RepoURL == stage.RepoURL) {
				p.devs = append(p.devs, dev.Hostname)
			}
		}
		for _, host := range []string{stem + "dev", stem} {
			if slices.ContainsFunc(beside, func(h bundle.HeldRuntime) bool { return h.Hostname == host }) {
				p.devs = append(p.devs, host)
				break
			}
		}
		if len(p.devs) == 0 && len(beside) == 1 && !ownPart(beside[0]) {
			p.devs = append(p.devs, beside[0].Hostname)
		}
		for _, host := range p.devs {
			written[host]++
		}
		parts = append(parts, p)
	}
	for _, p := range parts {
		for _, host := range p.devs {
			if written[host] == 1 {
				p.at[agent] = append(p.at[agent], host)
			}
		}
	}
	for _, dev := range devs {
		if written[dev.Hostname] > 0 {
			continue
		}
		name := bundle.GroupPromotedHostname(dev.Hostname)
		i := slices.IndexFunc(parts, func(p *mainPart) bool {
			return !p.stage && p.name == name && (p.repo == dev.RepoURL || p.repo == "" || dev.RepoURL == "")
		})
		if i < 0 {
			i = len(parts)
			parts = append(parts, &mainPart{repo: dev.RepoURL, setup: dev.SetupName, name: name, at: map[string][]string{}})
		}
		parts[i].devs = append(parts[i].devs, dev.Hostname)
		parts[i].at[agent] = append(parts[i].at[agent], dev.Hostname)
	}
	return parts
}

// mainPartOf is the part main's tiers list host for, and whether host goes
// alone: a dev service or dev pool whose part's stage the AI Agent tier lists
// too. Nil for a host no tier lists for a part.
func (t recipeTiers) mainPartOf(host string) (part *mainPart, alone bool) {
	parts := t.mainParts()
	agent := hq.RecipeTierPaths[hq.RecipeTierMate]
	for _, p := range parts {
		if slices.Contains(p.devs, host) {
			return p, p.stage
		}
		if p.lists(agent, host) {
			return p, false
		}
	}
	for _, p := range parts {
		for path := range p.at {
			if p.lists(path, host) {
				return p, false
			}
		}
	}
	return nil, false
}

// runsPart reports whether body, the tier at path as this Mate composes it,
// has a runtime for part: one of its names there or of its repository and
// setup, that main's tier does not list for another part.
func (t recipeTiers) runsPart(path, body string, part *mainPart) bool {
	setups := map[string]bool{}
	if part.stage {
		setups[part.setup] = true
	}
	for at, hosts := range part.at {
		for _, held := range bundle.HeldRuntimes(t.main[at], t.place) {
			if slices.Contains(hosts, held.Hostname) && !slices.Contains(part.devs, held.Hostname) {
				setups[recipePartSetup(t.runtimes, held)] = true
			}
		}
	}
	return slices.ContainsFunc(bundle.HeldRuntimes(body, t.place), func(held bundle.HeldRuntime) bool {
		if held.RepoURL != part.repo || slices.Contains(part.devs, held.Hostname) {
			return false
		}
		if part.lists(path, held.Hostname) {
			return true
		}
		if t.devHalf(held.Hostname) || bundle.TierListsService(t.main[path], held.Hostname) {
			return false
		}
		return setups[recipePartSetup(t.runtimes, held)] || bundle.GroupPromotedHostname(held.Hostname) == part.name
	})
}
