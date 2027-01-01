package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A tier on main is the group's, and the additive reconcile never proposes
// over it (reconcileGroupRecipe). A change to the app's set of parts — a
// stage a pair gained or lost (spec-mate §2.8a.4) — still has to reach it, or
// production never runs the new part. So it
// has a narrow way back, the scaling proposal's (hq_recipe_scaling.go): the
// reconcile says which part main's tiers lack, or carry though this Mate
// deleted it (recipeRemovals), and names the call, and that call proposes adding or removing that ONE part's service in
// each tier file on main, every other line as main has it, as the Mate's
// change in the recipe repository (§2.8a.5), which HQ lands by itself unless
// its merge would change an environment made from a tier or take a service
// out of one (recipeLanding). The
// service added is the composer's entry, under the hostname the tier holds
// for the part or the one the naming rule gives a new part — never one
// recomputed for a service a tier already carries. A part no tier holds yet,
// in a repository the tiers carry or a new one, is the pass's own to propose
// (recipeNewPartsTurn).

// recipeServiceTitle is the title of a part's or a managed service's
// proposal, in the person's words, by what its tiers' edits do as it opens:
// "Add" when every edit adds, "Remove" when every edit removes, "Update"
// otherwise; the parts by their names, the last joined by " and ". Several
// title the pass's proposal of several new parts (recipeNewPartsTurn). An
// open proposal keeps the title it opened with (recipeProposalTitle).
func recipeServiceTitle(tiers []recipeServiceTier, hosts ...string) string {
	named := strings.Join(hosts, ", ")
	if len(hosts) > 1 {
		named = strings.Join(hosts[:len(hosts)-1], ", ") + " and " + hosts[len(hosts)-1]
	}
	var adds, removes bool
	for _, tier := range tiers {
		adds = adds || len(tier.added) > 0
		removes = removes || len(tier.removed) > 0
	}
	switch {
	case adds && !removes:
		return "Add " + named + " to the app's environments"
	case removes && !adds:
		return "Remove " + named + " from the app's environments"
	}
	return "Update " + named + " in the app's environments"
}

// recipeServiceTitleForms are the forms of recipeServiceTitle, each its
// words before the hosts and after them.
var recipeServiceTitleForms = [][2]string{
	{"Add ", " to the app's environments"},
	{"Remove ", " from the app's environments"},
	{"Update ", " in the app's environments"},
}

// recipeTitleHosts are the hosts a part's or a managed service's proposal
// title names, in any of its forms — the "Update" one too for a proposal
// that adds or removes, titled before zcp said which — none for any other
// title.
func recipeTitleHosts(title string) []string {
	if recipeSharedTitled(title) {
		return nil
	}
	for _, form := range recipeServiceTitleForms {
		rest, ok := strings.CutPrefix(title, form[0])
		if !ok {
			continue
		}
		if rest, ok = strings.CutSuffix(rest, form[1]); !ok {
			continue
		}
		// The last host follows the last " and ": a host named "and"
		// earlier in the list stays a host.
		if at := strings.LastIndex(rest, " and "); at >= 0 {
			rest = rest[:at] + ", " + rest[at+len(" and "):]
		}
		hosts := strings.Split(rest, ", ")
		for _, host := range hosts {
			if host == "" || strings.ContainsAny(host, " '") {
				return nil
			}
		}
		return hosts
	}
	return nil
}

// recipeProposes reports whether change is a proposal naming host.
func recipeProposes(change *hq.MateChange, host string) bool {
	return change != nil && slices.Contains(recipeTitleHosts(change.Title), host)
}

// recipeTitledHosts matches the title of a proposal of hosts alone, in
// any of its forms (recipeTitleHosts).
func recipeTitledHosts(hosts ...string) func(string) bool {
	return func(title string) bool { return slices.Equal(recipeTitleHosts(title), hosts) }
}

// recipeProposesOnly reports whether change is a proposal of hosts alone.
func recipeProposesOnly(change *hq.MateChange, hosts ...string) bool {
	return change != nil && recipeTitledHosts(hosts...)(change.Title)
}

// recipeProposalTitle is the title a proposal of hosts is written under:
// the open change's while it proposes hosts alone — zcp knows its open
// proposal by its title (ownRecipeChange), so a proposal keeps the one it
// opened with — and otherwise the one tiers give it (recipeServiceTitle).
func recipeProposalTitle(open *hq.MateChange, tiers []recipeServiceTier, hosts ...string) string {
	if recipeProposesOnly(open, hosts...) {
		return open.Title
	}
	return recipeServiceTitle(tiers, hosts...)
}

// recipePart is a part of the app as the recipe names it: the repository a
// service builds from and the setup the part's group environments build
// (recipePartSetup) — the AI Agent tier's stage deploying Mate's preview
// variant of a setup and a group environment's runtime building the setup it
// extends are one part.
type recipePart struct{ repo, setup string }

// recipeNamedPart is a part and the host that names it: its stage as the AI
// Agent tier lists it, or else a tier's runtime.
type recipeNamedPart struct {
	part recipePart
	host string
}

// recipePartSetup is the setup held names its part by: the setup a group
// environment builds for it, read through the pair's zerops.yaml
// (bundle.GroupEnvironmentSetup) — a stage's own setup unless it is Mate's
// preview variant of another — while a dev half, which no group environment
// builds, keeps its own.
func recipePartSetup(runtimes []bundle.GroupRuntime, held bundle.HeldRuntime) string {
	for _, r := range runtimes {
		if r.DevHostname == held.Hostname {
			return held.SetupName
		}
	}
	for _, r := range runtimes {
		if topology.SameRepoURL(r.RepoURL, held.RepoURL) {
			return bundle.GroupEnvironmentSetup(r, held.SetupName)
		}
	}
	return held.SetupName
}

// recipeServiceTier is what a proposal writes to one tier file on main:
// main's body with services added or removed, or main's own when nothing
// changes or the edit refused (why, in refused).
type recipeServiceTier struct {
	path, body     string
	added, removed []string
	// wired are the values the tier's other runtimes reach an added part
	// by, as "<host> <KEY>, <KEY>" (bundle.TierCallerValues); unwired the
	// ones the edit could not write, as "<host>'s vault needs KEY: value",
	// which never keep the part out.
	wired, unwired []string
	refused        string
}

// recipeTiers is what a part's proposal is planned from: this Mate's
// composed tier files, main's body of each tier main holds, by path, and the
// composed runtimes, which tell a pair's dev half — a dev service, or a dev
// pool, which a tier holds with no build — from its stages. retiredDevs are
// the dev services a pool took over, a tier the group keeps may still name
// as a dev half. place is the address HQ serves a tier's repository at now
// (hq.Client.TierRepoURL), which every part is compared by.
type recipeTiers struct {
	composed    []recipe.File
	main        map[string]string
	runtimes    []bundle.GroupRuntime
	retiredDevs map[string]bool
	place       func(repoURL string) string
	// gaps are what the composed tiers' runtimes read and their tier lacks.
	gaps []recipe.Gap
	// uncomposed is whether main holds a tier this Mate does not compose now.
	uncomposed bool
}

// readRecipeTiers reads the tiers comp's main holds beside its composition.
func readRecipeTiers(ctx context.Context, comp groupRecipeComposition) (recipeTiers, error) {
	t := recipeTiers{composed: recipeTierFiles(comp.files), main: map[string]string{}, runtimes: comp.inputs.Runtimes, retiredDevs: comp.retiredDevs, place: comp.tierRepo}
	for _, file := range t.composed {
		body, found, err := comp.scratch.File(ctx, comp.main, file.Path)
		if err != nil {
			return recipeTiers{}, fmt.Errorf("could not read %q of the recipe repository %q (%w)", file.Path, hq.RecipeRepo, err)
		}
		if found {
			t.main[file.Path] = body
		}
	}
	for _, path := range hq.RecipeTierPaths {
		t.uncomposed = t.uncomposed || slices.Contains(comp.paths, path) && t.main[path] == ""
	}
	return t, nil
}

// partOf is the part host names in the composed tiers or in main's — a
// stage of the Mate's, a tier's own runtime, or a part's dev pool, which
// names its stage's part — and whether one does.
func (t recipeTiers) partOf(host string) (recipePart, bool) {
	for _, r := range t.runtimes {
		if r.DevPool && r.DevHostname == host && len(r.Stages) > 0 {
			host = r.Stages[0].Hostname
		}
	}
	for _, file := range t.composed {
		bodies := []string{file.Body}
		if body, found := t.main[file.Path]; found {
			bodies = append(bodies, body)
		}
		for _, body := range bodies {
			for _, held := range bundle.HeldRuntimes(body, t.place) {
				if held.Hostname == host {
					return recipePart{held.RepoURL, recipePartSetup(t.runtimes, held)}, true
				}
			}
		}
	}
	return recipePart{}, false
}

// holds reports whether Stage or Small Production on main holds part: a
// service built from its repository for its setup. Those are the tiers the
// composer places a part in, and the environments are made from them; the
// AI Agent tier re-creates a Mate's own project, so its holding a part — as
// it does once a Draft that added the part landed — leaves the part new to
// the environments.
func (t recipeTiers) holds(part recipePart) bool {
	for _, tier := range []string{hq.RecipeTierStage, hq.RecipeTierProduction} {
		if slices.ContainsFunc(bundle.HeldRuntimes(t.main[hq.RecipeTierPaths[tier]], t.place), func(held bundle.HeldRuntime) bool {
			return held.RepoURL == part.repo && recipePartSetup(t.runtimes, held) == part.setup
		}) {
			return true
		}
	}
	return false
}

// carries reports whether a tier on main holds a service built from repo.
func (t recipeTiers) carries(repo string) bool {
	for _, body := range t.main {
		if slices.ContainsFunc(bundle.HeldRuntimes(body, t.place), func(held bundle.HeldRuntime) bool { return held.RepoURL == repo }) {
			return true
		}
	}
	return false
}

// devHalf reports whether host is a pair's dev half — the dev service a
// pool took over among them.
func (t recipeTiers) devHalf(host string) bool {
	return t.retiredDevs[host] || slices.ContainsFunc(t.runtimes, func(r bundle.GroupRuntime) bool { return r.DevHostname == host })
}

// partHosts are composedBody's entries of part, in its order: each runtime
// built for it and, beside a stage of it, its pair's dev pool — and its dev
// service too with devs, which a new part brings along.
func (t recipeTiers) partHosts(composedBody string, part recipePart, devs bool) []string {
	of := map[string]bool{}
	for _, held := range bundle.HeldRuntimes(composedBody, t.place) {
		if held.RepoURL == part.repo && recipePartSetup(t.runtimes, held) == part.setup {
			of[held.Hostname] = true
		}
	}
	for _, r := range t.runtimes {
		if (r.DevPool || devs) && slices.ContainsFunc(r.Stages, func(s bundle.GroupStage) bool { return of[s.Hostname] }) {
			of[r.DevHostname] = true
		}
	}
	var hosts []string
	for _, host := range bundle.TierHostnames(composedBody) {
		if of[host] {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

// tierEdit is what bringing part into line with this Mate does to one tier,
// body as main has it with what the proposal added before, composedBody as
// the Mate composes it. A new part — one whose repository no tier on main
// carries — gains every entry the composer writes for it there, after the
// tier's last runtime. A tier that carries a service of the part's
// repository gains the part's runtime — beside a stage, its dev pool — after
// the repository's last service where it lacks the part, and loses it where
// the composed tier does not carry it; a tier that carries none of a
// repository another tier carries is one people wrote without it, and is
// left alone, as is a dev half.
func (t recipeTiers) tierEdit(composedBody, body string, part recipePart) (string, []string, []string, error) {
	if !t.carries(part.repo) {
		return addTierHosts(body, composedBody, t.partHosts(composedBody, part, true), bundle.LastTierRuntime(body))
	}
	onMain, carried, anchor := "", false, ""
	for _, held := range bundle.HeldRuntimes(body, t.place) {
		if held.RepoURL != part.repo {
			continue
		}
		carried, anchor = true, held.Hostname
		if recipePartSetup(t.runtimes, held) == part.setup {
			onMain = held.Hostname
		}
	}
	if onMain == "" {
		onMain = t.deletedStageIn(composedBody, body, part)
	}
	hosts := t.partHosts(composedBody, part, false)
	switch {
	case !carried:
		return body, nil, nil, nil
	case len(hosts) > 0 && onMain == "":
		return addTierHosts(body, composedBody, hosts, anchor)
	case len(hosts) == 0 && onMain != "" && !t.devHalf(onMain):
		return removeTierPart(body, composedBody, onMain)
	}
	return body, nil, nil, nil
}

// deletedStageIn is the runtime body lists for a stage this Mate no longer
// has: the delete took the pair's zerops.yaml, which told that the stage's
// preview variant and the setup this tier builds are one part, so the
// stage's name tells it. "" for none.
func (t recipeTiers) deletedStageIn(composedBody, body string, part recipePart) string {
	agent := hq.RecipeTierPaths[hq.RecipeTierMate]
	for _, stage := range bundle.HeldRuntimes(t.main[agent], t.place) {
		if stage.RepoURL != part.repo || recipePartSetup(t.runtimes, stage) != part.setup || t.devHalf(stage.Hostname) ||
			slices.ContainsFunc(t.composed, func(file recipe.File) bool { return bundle.TierListsService(file.Body, stage.Hostname) }) {
			continue
		}
		name := bundle.GroupPromotedHostname(stage.Hostname)
		if !bundle.TierListsService(composedBody, name) && slices.ContainsFunc(bundle.HeldRuntimes(body, t.place), func(h bundle.HeldRuntime) bool {
			return h.Hostname == name && h.RepoURL == part.repo
		}) {
			return name
		}
	}
	return ""
}

// removeTierPart takes a part's service host out of body and, beside a stage,
// the dev service and the dev pool that served it alone, which nothing
// composes any more.
func removeTierPart(body, composedBody, host string) (string, []string, []string, error) {
	gone := []string{host}
	if pool, part, ok := workflow.PoolOfStage(host); ok {
		for _, dev := range []string{pool, part + "dev"} {
			if bundle.TierListsService(body, dev) && !bundle.TierListsService(composedBody, dev) {
				gone = append(gone, dev)
			}
		}
	}
	edited := body
	for _, h := range gone {
		var err error
		if edited, err = bundle.RemoveTierService(edited, h); err != nil {
			return body, nil, nil, err
		}
	}
	return edited, nil, gone, nil
}

// addTierHosts adds composedBody's entries of hosts that body lacks, each
// after the one before, the first after after.
func addTierHosts(body, composedBody string, hosts []string, after string) (string, []string, []string, error) {
	var added []string
	for _, host := range hosts {
		if bundle.TierListsService(body, host) {
			continue
		}
		edited, err := bundle.AddTierService(body, composedBody, host, after)
		if err != nil {
			return body, nil, nil, err
		}
		body, after, added = edited, host, append(added, host)
	}
	return body, added, nil, nil
}

// plan is, for each tier file on main, what bringing parts into line with
// this Mate does (tierEdit), one part after another; a part an edit
// refuses is left out of that tier, and why is said.
func (t recipeTiers) plan(parts []recipePart) []recipeServiceTier {
	var tiers []recipeServiceTier
	for _, file := range t.composed {
		mainBody, found := t.main[file.Path]
		if !found {
			continue
		}
		tier := recipeServiceTier{path: file.Path, body: mainBody}
		var refused []string
		for _, part := range parts {
			edited, added, removed, err := t.tierEdit(file.Body, tier.body, part)
			if err != nil {
				refused = append(refused, err.Error())
				continue
			}
			if why := t.lacks(file.Path, edited, added); why != "" {
				refused = append(refused, why)
				continue
			}
			tier.body = edited
			tier.added = append(tier.added, added...)
			tier.removed = append(tier.removed, removed...)
		}
		// The tier's runtimes that call an added part reach it by the values
		// the composer wires for this tier, or an environment made from it
		// starts them pointing at nothing.
		tier.wire(file.Body, bundle.TierCallerValues(tier.body, file.Body, tier.added))
		tier.refused = strings.Join(refused, "; ")
		tiers = append(tiers, tier)
	}
	return tiers
}

// wire adds to the tier's body each of values — keys by runtime, the
// project's under "" — as composedBody writes it, naming each one the edit cannot write in unwired.
func (tier *recipeServiceTier) wire(composedBody string, values map[string][]string) {
	for _, host := range slices.Sorted(maps.Keys(values)) {
		edited, err := bundle.AddTierServiceVault(tier.body, composedBody, host, values[host])
		if err != nil {
			for _, key := range values[host] {
				tier.unwired = append(tier.unwired, fmt.Sprintf("%s's vault needs %s: %s", cmp.Or(host, "the project"), key, bundle.TierVaultValue(composedBody, host, key)))
			}
			continue
		}
		tier.body = edited
		tier.wired = append(tier.wired, cmp.Or(host, "the project")+" "+strings.Join(values[host], ", "))
	}
}

// newParts are this Mate's new parts: each no tier on main holds, in a
// repository the tiers carry or a new one, which a tier main holds gains
// (plan) — named by its stage, never its dev half. A part some tier holds
// and another lacks is one people left out of that tier: only a call
// proposes it (recipePartSteer).
func (t recipeTiers) newParts() []recipeNamedPart {
	seen := map[recipePart]bool{}
	var parts []recipeNamedPart
	for _, file := range t.composed {
		for _, held := range bundle.HeldRuntimes(file.Body, t.place) {
			part := recipePart{held.RepoURL, recipePartSetup(t.runtimes, held)}
			paired := slices.ContainsFunc(t.runtimes, func(r bundle.GroupRuntime) bool { return r.DevHostname == held.Hostname && len(r.Stages) > 0 })
			if seen[part] || paired || t.holds(part) {
				continue
			}
			seen[part] = true
			if len(serviceTierEdits(t.plan([]recipePart{part}))) > 0 {
				parts = append(parts, recipeNamedPart{part, held.Hostname})
			}
		}
	}
	slices.SortFunc(parts, func(a, b recipeNamedPart) int { return strings.Compare(a.host, b.host) })
	return parts
}

// recipeTierFiles are the composed recipe's tier files.
func recipeTierFiles(files []recipe.File) []recipe.File {
	var tiers []recipe.File
	for _, file := range files {
		if strings.HasSuffix(file.Path, "/import.yaml") {
			tiers = append(tiers, file)
		}
	}
	return tiers
}

// recipeTierBodies writes each planned tier's body over main.
func recipeTierBodies(tiers []recipeServiceTier) recipeFiles {
	return func(context.Context, *hq.Scratch, string, []string) (map[string]string, error) {
		files := make(map[string]string, len(tiers))
		for _, tier := range tiers {
			files[tier.path] = tier.body
		}
		return files, nil
	}
}

// serviceTierEdits reads the tiers a proposal changes as "Tier: adds x, y".
func serviceTierEdits(tiers []recipeServiceTier) []string {
	var out []string
	for _, tier := range tiers {
		var what []string
		if len(tier.added) > 0 {
			what = append(what, "adds "+strings.Join(tier.added, ", "))
		}
		if len(tier.removed) > 0 {
			what = append(what, "removes "+strings.Join(tier.removed, ", "))
		}
		if len(tier.wired) > 0 {
			what = append(what, "gives "+strings.Join(tier.wired, "; "))
		}
		if len(what) > 0 {
			out = append(out, tierTitle(tier.path)+": "+strings.Join(what, ", "))
		}
	}
	return out
}

// refusedServiceTiers reads the tiers left as main has them, and why.
func refusedServiceTiers(tiers []recipeServiceTier) string {
	var out []string
	for _, tier := range tiers {
		if tier.refused != "" {
			out = append(out, tierTitle(tier.path)+" ("+tier.refused+")")
		}
	}
	if len(out) == 0 {
		return ""
	}
	return " Left as main has it: " + strings.Join(out, "; ") + "."
}

// unwiredCallerValues names, tier by tier, each value a runtime reaches an
// added part by that zcp could not write into the tier, for a person to add
// by hand; "" when there is none.
func unwiredCallerValues(tiers []recipeServiceTier) string {
	var out []string
	for _, tier := range tiers {
		if len(tier.unwired) > 0 {
			out = append(out, "in "+tierTitle(tier.path)+", "+strings.Join(tier.unwired, "; "))
		}
	}
	if len(out) == 0 {
		return ""
	}
	return " zcp could not write the values these runtimes reach the added parts by, so they must be added to the tier by hand, or the environments made from it start them pointing at nothing: " + strings.Join(out, "; ") + "."
}

// recipeProposalMessage is the commit message of a proposal of hosts, which
// the person who merges it reads: what it does, from which project, and each
// value a runtime reaches an added part by that they must add by hand.
func recipeProposalMessage(tiers []recipeServiceTier, project string, hosts ...string) string {
	message := recipeServiceTitle(tiers, hosts...) + ", from " + project
	if unwired := strings.TrimSpace(unwiredCallerValues(tiers)); unwired != "" {
		message += "\n\n" + unwired
	}
	return message
}

// recipePartSteer is what the reconcile says when main's tiers do not carry
// this Mate's parts of a repository they carry as it runs them: for each
// part one tier holds and another lacks, the call that proposes it, and for
// each service somebody meant to go and a tier still lists (recipeRemovals),
// the call that takes it out. A removal a person closed is not said again,
// nor one that would wait for another open proposal. A part is named by
// the Mate's stage, as the AI Agent tier lists it, or else by a tier's
// runtime. A new part is the pass's own to propose (recipeNewPartsTurn).
// "" when every tier carries the parts as the Mate runs them.
func recipePartSteer(ctx context.Context, comp groupRecipeComposition) (string, error) {
	t, err := readRecipeTiers(ctx, comp)
	if err != nil {
		return "", err
	}
	var candidates []recipeNamedPart
	seen := map[recipePart]bool{}
	for _, file := range t.composed {
		for _, held := range append(bundle.HeldRuntimes(file.Body, t.place), bundle.HeldRuntimes(t.main[file.Path], t.place)...) {
			part := recipePart{held.RepoURL, recipePartSetup(t.runtimes, held)}
			if !seen[part] && t.carries(part.repo) && t.holds(part) {
				seen[part] = true
				candidates = append(candidates, recipeNamedPart{part, held.Hostname})
			}
		}
	}
	meant, err := recipeRemovals(comp, t)
	if err != nil {
		return "", err
	}
	open := openRecipeChange(comp.state)
	meant = slices.DeleteFunc(meant, func(host string) bool {
		if open != nil {
			return !recipeProposes(open, host)
		}
		if !recipeDeclined(ctx, comp.scratch, comp.main, comp.state, recipeTitledHosts(host)) {
			return false
		}
		// The person said it stays: the delete means nothing more.
		err = errors.Join(err, forgetRecipeDeleted(comp.stateDir, host))
		return true
	})
	if err != nil {
		return "", err
	}
	var calls []string
	named := map[string]bool{}
	for _, c := range candidates {
		tiers := t.plan([]recipePart{c.part})
		host := c.host
		at := slices.IndexFunc(meant, func(host string) bool { p, found := t.partOf(host); return found && p == c.part })
		for i := range tiers {
			if at < 0 {
				tiers[i].removed = nil
			}
		}
		if at >= 0 {
			host, named[meant[at]] = meant[at], true
			tiers = t.removal(comp, host)
		}
		edits := serviceTierEdits(tiers)
		if len(edits) == 0 {
			continue
		}
		calls = append(calls, fmt.Sprintf("zerops_workflow action=\"group-recipe\" service=%q (%s)", host, strings.Join(edits, "; ")))
	}
	for _, host := range meant {
		if edits := serviceTierEdits(t.removal(comp, host)); !named[host] && len(edits) > 0 {
			calls = append(calls, fmt.Sprintf("zerops_workflow action=\"group-recipe\" service=%q (%s)", host, strings.Join(edits, "; ")))
		}
	}
	if len(calls) == 0 {
		return "", nil
	}
	return fmt.Sprintf("the tiers on %q of the recipe repository %q do not carry the app's services as this Mate runs them — to propose each as the Mate's recipe change, call %s",
		hqBase, hq.RecipeRepo, strings.Join(calls, ", then ")), nil
}

// handleGroupRecipeService is `zerops_workflow action="group-recipe"
// service=<host>`: the Mate's change in the recipe repository, titled for
// host, that adds host's part's service to each tier file on main lacking it,
// or removes it from each still carrying it, and changes nothing else — and a
// managed service or a utility the project does not run any more, which the
// tiers still list (planRecipeRemoval). Every
// tier that carries the part's repository is written as this proposal has
// it, over main: an earlier proposal for the same host moves forward on the
// same change, and one with nothing left to propose is brought to main's
// tree.
func handleGroupRecipeService(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	rt runtime.Info,
	stateDir, host string,
	schemas *schema.Cache,
) (*mcp.CallToolResult, any, error) {
	comp, outcome, ok := composeGroupRecipe(ctx, client, httpClient, rt, stateDir, schemas)
	if !ok {
		reason := outcome.Blocked
		if reason == "" {
			reason = outcome.Line
		}
		if waits := recipeWaitingHost(outcome.waiting, host); waits != "" {
			return recipeWaitingRefusal(waits), nil, nil
		}
		return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
			"The service proposal was not made: "+reason,
			"Retry once this Mate is linked to its HQ and a pair has its repository there."), WithRecoveryStatus()), nil, nil
	}
	defer comp.close()
	// A managed service the Mate's project runs is proposed for any app
	// (hq_recipe_managed.go); anything else is a part of the app.
	what, open := "the managed service "+host, openRecipeChange(comp.state)
	var title string
	var tiers []recipeServiceTier
	if recipeManagedService(comp, host) {
		planned, err := planRecipeManaged(ctx, comp, host)
		if err != nil {
			return serviceProposalFailed(err), nil, nil
		}
		if planned, err = managedOnDraft(ctx, comp, host, planned); err != nil {
			var said *platform.PlatformError
			if errors.As(err, &said) {
				return convertError(said, WithRecoveryStatus()), nil, nil
			}
			return serviceProposalFailed(err), nil, nil
		}
		tiers, title = planned, recipeProposalTitle(open, planned, host)
	} else {
		t, err := readRecipeTiers(ctx, comp)
		if err != nil {
			return serviceProposalFailed(err), nil, nil
		}
		part, found := t.partOf(host)
		if !found && recipeProposesOnly(open, host) && !recipeRemoves(open) {
			return withdrawRecipeService(ctx, comp, open, host), nil, nil
		}
		if waits := recipeWaitingHost(comp.waiting, host); !found && waits != "" {
			return recipeWaitingRefusal(waits), nil, nil
		}
		removal := t.removal(comp, host)
		if !found && len(removal) == 0 {
			return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("The service proposal was not made: this Mate's project runs no managed service %q, and neither this Mate's recipe nor the tiers on %q of the recipe repository %q name a service %q built from a repository with a setup.", host, hqBase, hq.RecipeRepo, host),
				"Name a managed service this Mate's project runs, a stage of this Mate's pair, or a runtime a tier on main carries."), WithRecoveryStatus()), nil, nil
		}
		parts := []recipePart{part}
		if found {
			what = host + "'s part"
		} else {
			what, parts = host, nil
		}
		if recipeProposes(open, host) {
			// The pass's one proposal of several new parts, host's among
			// them, moves forward whole, under its title.
			title, parts = open.Title, nil
			for _, h := range recipeTitleHosts(title) {
				if p, ok := t.partOf(h); ok {
					parts = append(parts, p)
				}
			}
		}
		if tiers = removal; len(parts) > 1 {
			tiers = t.plan(parts)
		}
		if title == "" {
			title = recipeServiceTitle(tiers, host)
		}
	}
	written, err := writeRecipeChange(ctx, comp, open, title, recipeProposalMessage(tiers, comp.inputs.MateProjectName, host), recipeTierBodies(tiers))
	if err != nil {
		return serviceProposalFailed(err), nil, nil
	}
	edits := serviceTierEdits(tiers)
	result := map[string]any{"groupRepo": hq.RecipeRepo}
	if written.edited && len(edits) > 0 {
		return recipeEditedRefusal("The service proposal", comp, written), nil, nil
	}
	if written.other != nil && len(edits) > 0 {
		return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("The service proposal was not made: this Mate's change #%d in the recipe repository %q (%q) is open, and this Mate keeps one recipe proposal open at a time.",
				written.other.number, hq.RecipeRepo, written.other.title),
			fmt.Sprintf("Retry once change #%d is merged or closed (%s).", written.other.number,
				comp.hqc.ChangeURL(comp.appID, written.other.number))), WithRecoveryStatus()), nil, nil
	}
	if written.number != 0 {
		result["change"] = written.number
		result["changeUrl"] = comp.hqc.ChangeURL(comp.appID, written.number)
	}
	if len(edits) == 0 {
		message := fmt.Sprintf("The tiers on %q of the recipe repository %q already carry %s as this Mate runs it — nothing to propose.", hqBase, hq.RecipeRepo, what)
		if written.pushed {
			message += fmt.Sprintf(" Change #%d, which proposed it before, now adds nothing.", written.number)
		}
		result["message"] = message + refusedServiceTiers(tiers) + unwiredCallerValues(tiers) + recipeEditSteer
		return jsonResult(result), nil, nil
	}
	result["branch"] = written.branch
	result["tiers"] = edits
	message := fmt.Sprintf("Proposed %s to the recipe repository %q as change #%d (%s): %s — every other line of each tier as main has it. %s.%s",
		what, hq.RecipeRepo, written.number, result["changeUrl"], strings.Join(edits, "; "), recipeLanding, refusedServiceTiers(tiers)+unwiredCallerValues(tiers))
	if recipeManagedService(comp, host) {
		message += fmt.Sprintf(" Merging it imports %s into every stage or production environment made from the tiers it changes.", host)
	}
	result["message"] = message + recipeGoes(tiers)
	return jsonResult(result), nil, nil
}

func serviceProposalFailed(err error) *mcp.CallToolResult {
	return convertError(causedError(err, platform.ErrAPIError,
		"The service proposal was not made: "+err.Error(),
		"Retry the call; the project is unaffected."), WithRecoveryStatus())
}

// recipeWaitingRefusal is a service= call for a part that waits for its setup
// on main (recipeWaitingHost).
func recipeWaitingRefusal(waits string) *mcp.CallToolResult {
	return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
		"The service proposal was not made: "+waits+".",
		"Merge a change whose zerops.yaml declares the setup; nothing else is needed."), WithRecoveryStatus())
}

// withdrawRecipeService is a service= call for host while the Mate's open
// change in the recipe repository is host's proposal and nothing names host
// any more — a managed service the Mate has since deleted: the change is
// brought to main's tree under its title, so it adds nothing and Core closes
// it.
func withdrawRecipeService(ctx context.Context, comp groupRecipeComposition, open *hq.MateChange, host string) *mcp.CallToolResult {
	written, err := writeRecipeWithdrawal(ctx, comp, open, nil, host, "from "+comp.inputs.MateProjectName)
	if err != nil {
		return serviceProposalFailed(err)
	}
	if written.edited {
		return recipeEditedRefusal("The withdrawal of "+host+"'s proposal", comp, written)
	}
	url := comp.hqc.ChangeURL(comp.appID, written.number)
	return jsonResult(map[string]any{
		"groupRepo": hq.RecipeRepo,
		"change":    written.number,
		"changeUrl": url,
		"message": fmt.Sprintf("This Mate's project no longer runs %s, so change #%d (%s), which proposed it to the recipe repository %q, is withdrawn: it now adds nothing.",
			host, written.number, url, hq.RecipeRepo),
	})
}

// A new part — one in a repository no tier on main carries, which a Mate
// adds by bootstrapping a pair on a new repository in HQ — reaches main by
// no steer: the new Mates and environments made from the tiers would never
// get it while nobody calls for it (two new parts of a Mate's project, 2026-11-20).
// So the pass proposes it itself, every new part in one change, as the
// Mate's one open recipe proposal; a person who closes it unmerged is not
// asked again until a later recipe change of the Mate merges
// (recipeDeclined). Status says what stands (recipeNewPartsSteps).

// recipeNewPartsTurn is the pass's own proposal of this Mate's new parts
// (recipeTiers.newParts), those a person declined left out: the change
// carrying them all, moved forward or opened, or left for a later pass while
// another recipe change of the Mate is open. line says what it did, ""
// when nothing moved; parts is what status says of them, nil when none.
func recipeNewPartsTurn(ctx context.Context, comp groupRecipeComposition) (line string, parts *recipeNewParts, err error) {
	t, err := readRecipeTiers(ctx, comp)
	if err != nil {
		return "", nil, err
	}
	hosts, proposed := recipeNewPartsProposal(t, func(host string) bool {
		return recipeDeclined(ctx, comp.scratch, comp.main, comp.state, func(title string) bool { return slices.Contains(recipeTitleHosts(title), host) })
	})
	if moot := recipeMootProposal(comp, t); moot != nil {
		line, err := withdrawRecipeMoot(ctx, comp, moot)
		if len(hosts) > 0 {
			parts = &recipeNewParts{Hosts: hosts}
		}
		return line, parts, err
	}
	if len(hosts) == 0 {
		return "", nil, nil
	}
	named := strings.Join(hosts, ", ")
	tiers := t.plan(proposed)
	written, err := writeRecipeChange(ctx, comp, openRecipeChange(comp.state), recipeProposalTitle(openRecipeChange(comp.state), tiers, hosts...),
		recipeProposalMessage(tiers, comp.inputs.MateProjectName, hosts...), recipeTierBodies(tiers))
	if err != nil {
		return "", &recipeNewParts{Hosts: hosts}, err
	}
	parts = &recipeNewParts{Hosts: hosts}
	switch {
	case written.other != nil && slices.ContainsFunc(recipeTitleHosts(written.other.title), func(host string) bool { return slices.Contains(hosts, host) }):
		// A part's own proposal, the agent's service= call, carries some of
		// them: status names that change.
		parts.Change, parts.ChangeURL = written.other.number, comp.hqc.ChangeURL(comp.appID, written.other.number)
	case written.number != 0 && written.other == nil:
		parts.Change, parts.ChangeURL = written.number, comp.hqc.ChangeURL(comp.appID, written.number)
	}
	switch {
	case written.other != nil:
		return fmt.Sprintf("this Mate's new parts %s wait for its change #%d in the recipe repository %q (%q) to be merged or closed: it keeps one recipe proposal open at a time, and the next pass proposes them",
			named, written.other.number, hq.RecipeRepo, written.other.title), parts, nil
	case written.edited:
		return recipeEditedLine(parts.Change, parts.ChangeURL) + strings.TrimSuffix(unwiredCallerValues(tiers), "."), parts, nil
	case written.created || written.pushed:
		return fmt.Sprintf("this Mate's new parts %s are proposed to the tiers on %q of the recipe repository %q as change #%d (%s): %s — every other line of each tier as main has it. %s%s",
			named, hqBase, hq.RecipeRepo, parts.Change, parts.ChangeURL, strings.Join(serviceTierEdits(tiers), "; "), recipeLanding, strings.TrimSuffix(refusedServiceTiers(tiers)+unwiredCallerValues(tiers), ".")), parts, nil
	}
	return "", parts, nil
}

// withdrawRecipeMoot brings moot (recipeMootProposal) to main's tree, so
// it changes nothing and Core closes it; one a person edited stays theirs.
func withdrawRecipeMoot(ctx context.Context, comp groupRecipeComposition, moot *hq.MateChange) (string, error) {
	named := strings.Join(recipeTitleHosts(moot.Title), ", ")
	written, err := writeRecipeWithdrawal(ctx, comp, moot, nil, named, "from "+comp.inputs.MateProjectName)
	switch {
	case err != nil:
		return "", err
	case written.edited:
		return strings.TrimSuffix(recipeEditedLine(moot.Number, comp.hqc.ChangeURL(comp.appID, moot.Number)), "."), nil
	case !written.pushed:
		return "", nil
	}
	if recipeRemoves(moot) {
		return fmt.Sprintf("%s stays in the app's setup, so change #%d of the recipe repository %q, which took it out, now changes nothing and closes by itself", named, moot.Number, hq.RecipeRepo), nil
	}
	return fmt.Sprintf("%s is no part of the app any more, so change #%d of the recipe repository %q, which proposed it, now adds nothing and closes by itself", named, moot.Number, hq.RecipeRepo), nil
}

// writeRecipeWithdrawal brings open, which proposes named, to main's tree
// under its title, but for the tiers it keeps.
func writeRecipeWithdrawal(ctx context.Context, comp groupRecipeComposition, open *hq.MateChange, kept []recipeServiceTier, named, why string) (recipeWrite, error) {
	return writeRecipeChange(ctx, comp, open, open.Title,
		"recipe: "+named+" withdrawn, "+why, recipeTierBodies(kept))
}

// recipeNewPartsProposal is the one proposal of new parts a pass makes:
// every new part of t (recipeTiers.newParts) but those declined says a
// person declined, by its stage's host, and the parts themselves.
func recipeNewPartsProposal(t recipeTiers, declined func(host string) bool) (hosts []string, parts []recipePart) {
	for _, p := range t.newParts() {
		if !declined(p.host) {
			hosts, parts = append(hosts, p.host), append(parts, p.part)
		}
	}
	return hosts, parts
}

// recipeNewParts is what the last pass left of this Mate's new parts: their
// hosts and the change proposing them, 0 when none does.
type recipeNewParts struct {
	Hosts     []string `json:"hosts"`
	Change    int      `json:"change,omitempty"`
	ChangeURL string   `json:"changeUrl,omitempty"`
}

// recipeNewPartsSteps is what status says of the new parts the last pass
// left (parts): while no change proposes them, a required step naming the
// call that does; while their change is open — state, when heard, says so —
// one line naming it, which lands as HQ decides (said too while state cannot
// say); none once it is not, for
// the next pass to decide.
func recipeNewPartsSteps(parts *recipeNewParts, state *hq.MateState) []string {
	if parts == nil || len(parts.Hosts) == 0 {
		return nil
	}
	named := strings.Join(parts.Hosts, ", ")
	if parts.Change == 0 {
		return []string{fmt.Sprintf("the tiers on %q of the recipe repository %q — what new Mates and the group's stage and production are made from — lack this Mate's new parts %s: call zerops_workflow action=\"group-recipe\" to propose them as the Mate's recipe change (it waits while another recipe change of the Mate is open, and says which)",
			hqBase, hq.RecipeRepo, named)}
	}
	if state != nil {
		// Unread, the change is named as still open.
		if changes, err := state.Changes(hq.RecipeRepo); err == nil && !slices.ContainsFunc(changes, func(c hq.MateChange) bool {
			return c.Number == parts.Change && c.State == hq.ChangeOpen
		}) {
			return nil
		}
	}
	return []string{fmt.Sprintf("this Mate's new parts %s reach the tiers new Mates and the group's stage and production are made from only once change #%d (%s) of the recipe repository %q lands",
		named, parts.Change, parts.ChangeURL, hq.RecipeRepo)}
}
