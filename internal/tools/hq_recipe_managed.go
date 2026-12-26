package tools

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
)

// A managed service the Mate adds to its project — a database, a cache, a
// storage its app's zerops.yaml now reads the variables of — is part of the
// app, and a tier on main that lacks it makes environments whose app does
// not start. The additive reconcile never proposes over a tier on main
// (reconcileGroupRecipe), and a person cannot write main of the recipe
// repository. One a Draft reads travels with that Draft (draftValues); one
// main reads, or a person asked for by itself, takes the part proposal's way
// (hq_recipe_parts.go) for any app, one part or several: the reconcile names the call, and
// `group-recipe service=<host>` proposes that ONE service added to each tier
// file on main lacking it — the composer's entry, each tier's policy applied
// (the Small Production tier's highly available variant, the AI Agent and
// Stage tiers' as the Mate runs it), placed among the managed services ahead
// of every runtime — every other line as main has it, as the Mate's recipe
// change. It only ever adds: a managed service a tier carries and
// the Mate's project does not may be one people want there, so nothing
// removes it. Merging the change imports the service into every stage or
// production environment made from a tier it changes, so such a change waits
// for a person to merge it (recipeLanding).

// recipeManagedService reports whether host is a managed service this
// Mate's project runs.
func recipeManagedService(comp groupRecipeComposition, host string) bool {
	return slices.ContainsFunc(comp.inputs.ManagedServices, func(m bundle.ManagedServiceEntry) bool { return m.Hostname == host })
}

// planRecipeManaged is, for each tier file on main, what adding the managed
// service host does: the composed tier's entry for it added where main's
// tier, read as YAML, lacks it, main's own body where it lists host already
// or the edit refused (why, in refused).
func planRecipeManaged(ctx context.Context, comp groupRecipeComposition, host string) ([]recipeServiceTier, error) {
	var tiers []recipeServiceTier
	for _, file := range recipeTierFiles(comp.files) {
		mainBody, found, err := comp.scratch.File(ctx, comp.main, file.Path)
		if err != nil {
			return nil, fmt.Errorf("could not read %q of the recipe repository %q (%w)", file.Path, hq.RecipeRepo, err)
		}
		if !found || !bundle.TierListsService(file.Body, host) {
			continue
		}
		tier := recipeServiceTier{path: file.Path, body: mainBody}
		if !bundle.TierListsService(mainBody, host) {
			if edited, err := bundle.AddTierServiceInRank(mainBody, file.Body, host); err != nil {
				tier.refused = err.Error()
			} else {
				tier.body, tier.added = edited, []string{host}
			}
		}
		tiers = append(tiers, tier)
	}
	return tiers, nil
}

// recipeDeclined reports whether a person declined the proposal whose title
// titled matches (recipeTitled, recipeProposalOf): the Mate's latest such
// change in the recipe repository was closed without merging, none of the Mate's changes there reached main
// after it (recipeClosedProposal), and no merge before it superseded it
// (recipeSuperseded). A proposal that landed with another change is on main,
// never declined. A later merge — a tier added, another service carried —
// changes main, and what the proposal would be is worth asking about
// again. scratch holds main of the recipe repository at main; the closed
// change's branch is read into it only when a merge came before it.
func recipeDeclined(ctx context.Context, scratch *hq.Scratch, main string, state recipeState, titled func(string) bool) bool {
	closed := recipeClosedProposal(state, titled)
	if closed == nil {
		return false
	}
	earlier := recipeEarlierMerges(state, *closed)
	return len(earlier) == 0 || !recipeSuperseded(ctx, scratch, main, *closed, earlier)
}

// recipeTitled matches the one title title.
func recipeTitled(title string) func(string) bool {
	return func(t string) bool { return t == title }
}

// recipeClosedProposal is the Mate's latest change in the recipe repository
// whose title titled matches, when it was closed without merging, its work not on main
// (hq.MateChange.OnMain), and none of the Mate's changes there reached main
// after it, merged or landed with another; nil otherwise.
func recipeClosedProposal(state recipeState, titled func(string) bool) *hq.MateChange {
	var latest *hq.MateChange
	for i := range state.changes {
		if c := &state.changes[i]; c.Title != nil && titled(*c.Title) && (latest == nil || c.Number > latest.Number) {
			latest = c
		}
	}
	if latest == nil || latest.State != hq.ChangeClosed || latest.OnMain() || slices.ContainsFunc(state.changes, func(c hq.MateChange) bool {
		return c.OnMain() && c.Number > latest.Number
	}) {
		return nil
	}
	return latest
}

// recipeEarlierMerges are the Mate's changes in the recipe repository that
// were opened before closed — HQ numbers a repository's changes as they open
// — and merged, each naming the commit its landing left on main: one that
// landed with another change left none of its own, and is not among them.
func recipeEarlierMerges(state recipeState, closed hq.MateChange) []hq.MateChange {
	var merged []hq.MateChange
	for _, c := range state.changes {
		if in, recipe := c.In(hq.RecipeRepo); recipe && c.State == hq.ChangeMerged && c.Number < closed.Number && in.MergedSha != nil {
			merged = append(merged, c)
		}
	}
	return merged
}

// recipeSuperseded reports whether a merge in earlier superseded closed, a
// duplicate of it rather than a proposal a person turned down: closed was
// composed against a main from before that merge landed — the commit the
// landing left on main is not in closed's history, as with the second of two
// passes at once — or closed holds nothing main lacks, as once a pass
// brought such a duplicate to main's tree and Core closed it empty. The
// Mate's state names no time a settled change opened, merged or closed, so
// git tells. Whatever git cannot tell — a branch HQ no longer has, an HQ
// that does not answer — leaves the close a decline.
func recipeSuperseded(ctx context.Context, scratch *hq.Scratch, main string, closed hq.MateChange, earlier []hq.MateChange) bool {
	in, _ := closed.In(hq.RecipeRepo)
	if in.Head == nil || scratch == nil {
		return false
	}
	if _, found, err := scratch.Fetch(ctx, closed.Branch); err != nil || !found {
		return false
	}
	head := *in.Head
	for _, merged := range earlier {
		landing, _ := merged.In(hq.RecipeRepo)
		if landed, err := scratch.IsAncestor(ctx, *landing.MergedSha, head); err == nil && !landed {
			return true
		}
	}
	return recipeCarriedByMain(ctx, scratch, main, head)
}

// recipeCarriedByMain reports whether main holds every file rev holds, as
// rev holds it: the same object as a plain file at the same path, which is
// what writing rev's files over main would leave unchanged; false when git
// cannot tell.
func recipeCarriedByMain(ctx context.Context, scratch *hq.Scratch, main, rev string) bool {
	held, err := scratch.Blobs(ctx, rev)
	if err != nil {
		return false
	}
	onMain, err := scratch.Blobs(ctx, main)
	if err != nil {
		return false
	}
	for path, blob := range held {
		if m, ok := onMain[path]; !ok || m.Mode != "100644" || m.ID != blob.ID {
			return false
		}
	}
	return true
}

// recipeManagedSteer is what the reconcile says when tiers on main lack a
// managed service this Mate's project runs: for each, the call that
// proposes it — or, for the tiers zcp's edit cannot write, that it is added
// to them by hand — and that merging the change imports it into every stage
// or production environment made from those tiers, so it waits for a person
// unless none is. A service a person declined (recipeDeclined) is not said
// again. "" when every tier on main lists every managed service.
//
// Only a service main's code reads is the app's already. One an open Draft
// reads travels with that Draft (draftValues) and is not said here; of one
// nobody reads yet, the line says that it will.
func recipeManagedSteer(ctx context.Context, comp groupRecipeComposition) (string, error) {
	var calls, byHand, unread []string
	names, mains, err := managedReads(ctx, comp)
	if err != nil {
		return "", err
	}
	for _, m := range comp.inputs.ManagedServices {
		tiers, err := planRecipeManaged(ctx, comp, m.Hostname)
		if err != nil {
			return "", err
		}
		if !names.mainReadsService(m.Hostname, mains...) {
			if len(serviceTierEdits(tiers)) > 0 && !names.atAll[serviceRead(m.Hostname)] && !recipeProposes(openRecipeChange(comp.state), m.Hostname) {
				unread = append(unread, m.Hostname)
			}
			continue
		}
		var refused []string
		for _, tier := range tiers {
			if tier.refused != "" {
				refused = append(refused, tierTitle(tier.path))
			}
		}
		if len(refused) > 0 {
			byHand = append(byHand, fmt.Sprintf("%s (%s)", m.Hostname, strings.Join(refused, ", ")))
		}
		edits := serviceTierEdits(tiers)
		if len(edits) == 0 || recipeDeclined(ctx, comp.scratch, comp.main, comp.state, recipeTitledHosts(m.Hostname)) {
			continue
		}
		calls = append(calls, fmt.Sprintf("zerops_workflow action=\"group-recipe\" service=%q (%s)", m.Hostname, strings.Join(edits, "; ")))
	}
	var waits string
	if len(unread) > 0 {
		waits = fmt.Sprintf("no code reads %s yet, so the app's environments stay without: a service a Draft's zerops.yaml reads, as ${<service>_hostname} or an address like <service>:6379, travels with that Draft when it is handed over. Only when the person asks for one there by itself, call zerops_workflow action=\"group-recipe\" service=<hostname>", strings.Join(unread, ", "))
	}
	if len(calls)+len(byHand) == 0 {
		return waits, nil
	}
	line := fmt.Sprintf("the tiers on %q of the recipe repository %q lack managed services this Mate's project runs, so the environments made from them would come up without them", hqBase, hq.RecipeRepo)
	if len(calls) > 0 {
		line += " — to propose each as the Mate's recipe change, call " + strings.Join(calls, ", then ")
	}
	if len(byHand) > 0 {
		if len(calls) > 0 {
			line += "; "
		} else {
			line += " — "
		}
		line += "zcp's edit cannot write into some of them as they are written, so add these to those tiers by hand: " + strings.Join(byHand, "; ")
	}
	merging := "Merging the change imports it"
	if len(calls)+len(byHand) > 1 {
		merging = "Merging each change imports its service"
	}
	line += ". " + merging + " into every stage or production environment made from those tiers, so it waits for a person to merge it unless none is made from them"
	if waits != "" {
		line += "; " + waits
	}
	return line, nil
}

// managedReads is where the managed services main's tiers lack are read, in
// the app's code (namesInCode), and main's tiers.
func managedReads(ctx context.Context, comp groupRecipeComposition) (draftNames, []string, error) {
	t, err := readRecipeTiers(ctx, comp)
	if err != nil {
		return draftNames{}, nil, err
	}
	lacked := map[string]bool{}
	for _, file := range t.composed {
		if body, onMain := t.main[file.Path]; onMain {
			for _, host := range lackedServices(comp, body, file.Body) {
				lacked[serviceRead(host)] = true
			}
		}
	}
	names, err := namesInCode(ctx, comp, slices.Sorted(maps.Keys(lacked)))
	return names, slices.Collect(maps.Values(t.main)), err
}

// withoutDraftServices is missing, the tiers main lacks, without the managed
// services no tier main holds lists and main's code does not read: those are a
// Draft's or nobody's (draftValues). An app whose main holds no tier yet takes
// its first recipe whole.
func withoutDraftServices(ctx context.Context, comp groupRecipeComposition, missing []recipe.File) ([]recipe.File, error) {
	t, err := readRecipeTiers(ctx, comp)
	if err != nil || len(t.main) == 0 {
		return missing, err
	}
	mains := slices.Collect(maps.Values(t.main))
	lacked := map[string]bool{}
	for _, file := range missing {
		for _, host := range lackedServices(comp, "", file.Body) {
			if !slices.ContainsFunc(mains, func(body string) bool { return bundle.TierListsService(body, host) }) {
				lacked[host] = true
			}
		}
	}
	keys := make([]string, 0, len(lacked))
	for host := range lacked {
		keys = append(keys, serviceRead(host))
	}
	slices.Sort(keys)
	names, err := namesInCode(ctx, comp, keys)
	if err != nil {
		return nil, err
	}
	kept := make([]recipe.File, 0, len(missing))
	for _, file := range missing {
		body := file.Body
		for _, host := range slices.Sorted(maps.Keys(lacked)) {
			if !bundle.TierListsService(body, host) || names.mainReadsService(host, append(slices.Clone(mains), withoutTierService(body, host))...) {
				continue
			}
			if body, err = bundle.RemoveTierService(body, host); err != nil {
				return nil, fmt.Errorf("%s: %w", tierTitle(file.Path), err)
			}
		}
		if mate, _, stamped := bundle.TierStamp(file.Body); stamped && body != file.Body {
			body = bundle.StampTier(body, mate)
		}
		file.Body = body
		kept = append(kept, file)
	}
	return kept, nil
}

// managedOnDraft is planned, the proposal of the managed service host by
// itself, without the tiers an open Draft of this Mate carries it in: it
// travels with that Draft there. While a Draft's own code reads it, or Drafts
// carry it in every tier planned, it is refused. One main reads waits for none.
func managedOnDraft(ctx context.Context, comp groupRecipeComposition, host string, planned []recipeServiceTier) ([]recipeServiceTier, error) {
	names, mains, err := managedReads(ctx, comp)
	if err != nil {
		return nil, err
	}
	if names.mainReadsService(host, mains...) {
		return planned, nil
	}
	branch := names.on[serviceRead(host)]
	if branch == "" {
		return withoutCarriedTiers(ctx, comp, host, planned)
	}
	return nil, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("The service proposal was not made: %s reads %s and main does not, so %s travels with it (refused): a second change would add it to Stage and Production without the code that uses it.", comp.state.draftOn(branch), host, host),
		"Hand that Draft over: zcp writes the service on its branch, its description names it, and the merge creates it in every environment before the code runs there.")
}

// withoutCarriedTiers is planned without the tiers an open Draft's branch lists
// host in, each named with its Draft.
func withoutCarriedTiers(ctx context.Context, comp groupRecipeComposition, host string, planned []recipeServiceTier) ([]recipeServiceTier, error) {
	changes, err := comp.state.Changes("")
	if err != nil {
		return nil, err
	}
	var carriedBy string
	for _, c := range changes {
		if c.State != hq.ChangeOpen || c.Recipe() {
			continue
		}
		head, found, err := comp.scratch.Fetch(ctx, c.Branch)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		for i, tier := range planned {
			if len(tier.added) == 0 {
				continue
			}
			body, _, err := comp.scratch.File(ctx, head, tier.path)
			if err != nil {
				return nil, err
			}
			if !bundle.TierListsService(body, host) {
				continue
			}
			main, _, err := comp.scratch.File(ctx, comp.main, tier.path)
			if err != nil {
				return nil, err
			}
			carriedBy = comp.state.draftOn(c.Branch)
			planned[i] = recipeServiceTier{path: tier.path, body: main, refused: carriedBy + " brings it there"}
		}
	}
	if carriedBy != "" && len(serviceTierEdits(planned)) == 0 {
		return nil, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("The service proposal was not made: %s brings %s to the app's environments, so it travels with that Draft (refused).", carriedBy, host),
			"Nothing to propose while that Draft is open. If its code needs the service no more, hand the Draft over again and repeat the call.")
	}
	return planned, nil
}

// draftOn names the Mate's open Draft on branch.
func (s recipeState) draftOn(branch string) string {
	if changes, err := s.Changes(""); err == nil {
		for _, c := range changes {
			if c.State == hq.ChangeOpen && c.Branch == branch {
				return fmt.Sprintf("this Mate's Draft #%d", c.Number)
			}
		}
	}
	return "this Mate's Draft on " + branch
}
