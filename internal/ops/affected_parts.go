package ops

import (
	"cmp"
	"maps"
	"slices"

	"github.com/zeropsio/zcp/internal/ops/wiring"
)

// PartValues is one part of the application and its values
// (docs/spec-mate.md §2.8e What a change affects): the run and build lists
// of the setups its services deploy, at the commit its copy runs, and its own
// vault values, each by name.
type PartValues struct {
	Repo, Part string
	Values     map[string]string
}

// Affecting is what a change's affected set is read from: every part of the
// application with its values, the repositories the change touches, the
// parts its Mate stated (none of a touched repository: every part of each
// touched repository), and
// the project's subdomain host its parts' addresses are written with.
type Affecting struct {
	Parts         []PartValues
	Touched       []string
	Stated        []string
	SubdomainHost string
}

// AffectedPart is one part a change affects: changed, or a caller that runs
// its repository's main, and the parts of the set its values point at.
type AffectedPart struct {
	Repo, Part string
	Changed    bool
	Calls      []string
}

// AffectedParts is a change's affected set: its changed parts and every part
// one of whose values points at a part already affected, until none joins, in
// any repository, a link back included. The Draft's leases and a build's part
// set both read it, from the same values. Sorted by repository, then part.
func AffectedParts(in Affecting) []AffectedPart {
	names := wiring.Names{SubdomainHost: in.SubdomainHost}
	points := map[string][]string{}
	for _, p := range in.Parts {
		names.Parts = append(names.Parts, p.Part)
	}
	for _, p := range in.Parts {
		var at []string
		for _, value := range p.Values {
			for _, part := range names.PointsAt(value) {
				if part != p.Part && !slices.Contains(at, part) {
					at = append(at, part)
				}
			}
		}
		points[p.Part] = at
	}
	// A stated part counts only in a repository the change touches: one of
	// a repository merged ahead runs its main.
	touched := func(p PartValues) bool { return slices.Contains(in.Touched, p.Repo) }
	stated := slices.ContainsFunc(in.Parts, func(p PartValues) bool { return touched(p) && slices.Contains(in.Stated, p.Part) })
	affected := map[string]bool{}
	for _, p := range in.Parts {
		if touched(p) && (!stated || slices.Contains(in.Stated, p.Part)) {
			affected[p.Part] = true
		}
	}
	changed := maps.Clone(affected)
	for joined := true; joined; {
		joined = false
		for _, p := range in.Parts {
			if affected[p.Part] {
				continue
			}
			if slices.ContainsFunc(points[p.Part], func(part string) bool { return affected[part] }) {
				affected[p.Part], joined = true, true
			}
		}
	}
	var out []AffectedPart
	for _, p := range in.Parts {
		if !affected[p.Part] {
			continue
		}
		calls := slices.DeleteFunc(slices.Clone(points[p.Part]), func(part string) bool { return !affected[part] })
		slices.Sort(calls)
		if len(calls) == 0 {
			calls = nil
		}
		out = append(out, AffectedPart{Repo: p.Repo, Part: p.Part, Changed: changed[p.Part], Calls: calls})
	}
	slices.SortFunc(out, func(a, b AffectedPart) int { return cmp.Or(cmp.Compare(a.Repo, b.Repo), cmp.Compare(a.Part, b.Part)) })
	return out
}
