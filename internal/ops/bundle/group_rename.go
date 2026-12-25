package bundle

import (
	"github.com/zeropsio/zcp/internal/ops/wiring"
	"github.com/zeropsio/zcp/internal/platform"
)

// A group environment has one runtime per pair, under its promoted name
// (`medusadev`/`medusastage` → `medusa`), so a value that names a pair's dev
// or stage half names a service that is not there. The Mate's project is
// where a pair's environment-specific wiring lives — a storefront reaching
// its backend through `MEDUSA_INTERNAL_URL: http://medusastage:9000`, a
// `${medusastage_CHANNEL_PUBLISHABLE_KEY}` — and copied as it is into a stage
// or a production it points nowhere. So the group environments rewrite every
// value pointing at a pair's half with the one wiring function and the tier's
// table (docs/spec-mate.md §2.8e Wiring): a group environment is a project of
// its own, so every reference to a half moves, and a bare hostname too. The
// AI Agent tier re-creates the Mate's pairs under their own names and renames
// nothing. A public address of a service of the Mate's own project written
// out (`https://kioskstage-a012-5173.prg1.zerops.app`) is never renamed here:
// every tier writes it as the environment's own address, or keeps it as
// written (tierAddresses).

// pairPromoter rewrites values for a group environment, its table built once
// per recipe.
type pairPromoter struct {
	renames map[string]string
	names   wiring.Names
	tier    wiring.Place
}

// DraftPart is a part a Draft adds and main does not know yet: a dev half and
// its stages by the Mate's hostnames. The recipe carries none of it, but a
// value of the project that names it is written for the environments the part
// will run in once its Draft merges.
type DraftPart struct {
	DevHostname string
	Stages      []string
}

// addDraftRenames gives each half of parts the name a group environment runs
// it under once its Draft merges — its stage's stem, the dev half its first
// stage's (nameGroupParts) — so a value naming the part reads right whichever
// of the two Drafts merges first. A name another service of the group
// environments has (taken) is no name of the part: the value stays as
// written. A half renames already names is of a pair the recipe carries, a
// stage of which alone is left out, and keeps its name.
func addDraftRenames(renames map[string]string, parts []DraftPart, taken map[string]bool) {
	for _, part := range parts {
		for i, stage := range part.Stages {
			name := GroupPromotedHostname(stage)
			if taken[name] || platform.ValidateHostname(name) != nil {
				continue
			}
			for _, half := range []string{stage, part.DevHostname} {
				if _, runs := renames[half]; !runs && half != name && (half == stage || i == 0) {
					renames[half] = name
				}
			}
		}
	}
}

// groupEnvironmentHosts is every hostname the group environments' services
// may have.
func groupEnvironmentHosts(parts map[string][]groupPart, managed []ManagedServiceEntry, utilities []GroupUtility, boxes []GroupBox) map[string]bool {
	hosts := map[string]bool{}
	for _, list := range parts {
		for _, part := range list {
			hosts[part.hostname] = true
		}
	}
	for _, m := range managed {
		hosts[m.Hostname] = true
	}
	for _, u := range utilities {
		hosts[u.Hostname] = true
	}
	for _, b := range boxes {
		hosts[b.Hostname] = true
	}
	return hosts
}

// newPairPromoter is the promoter of renames, each pair half's hostname to
// its pair's promoted one.
func newPairPromoter(renames map[string]string) *pairPromoter {
	p := &pairPromoter{renames: renames, tier: wiring.Place{Environment: true, Rows: map[string]wiring.Row{}}}
	for half, runtime := range renames {
		p.names.Parts = append(p.names.Parts, half)
		p.tier.Rows[half] = wiring.Row{Host: runtime}
	}
	return p
}

// promote rewrites one value.
func (p *pairPromoter) promote(value string) string {
	return p.names.Wire(value, p.tier)
}

// pairRenames maps every pair half's hostname that a group environment
// renames to the runtime that runs its part there: a stage to its own part's,
// the dev half to the first part's. A part the group environments leave out
// renames nothing; one a Draft adds is named by addDraftRenames.
func pairRenames(runtimes []GroupRuntime, parts map[string][]groupPart) map[string]string {
	renames := map[string]string{}
	for _, r := range runtimes {
		list := parts[r.DevHostname]
		if len(list) == 0 {
			continue
		}
		halves := map[string]string{r.DevHostname: list[0].hostname}
		for _, part := range list {
			if part.stage != "" {
				halves[part.stage] = part.hostname
			}
		}
		for half, runtime := range halves {
			if runtime != "" && half != runtime {
				renames[half] = runtime
			}
		}
	}
	return renames
}
