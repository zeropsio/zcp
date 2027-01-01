package tools

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/recipe"
)

// A tier on main is the group's (D30): zcp proposes over none a person or
// another Mate wrote, since one Mate's view replaced the medusa group's
// hand-written tiers once. But a tier zcp itself wrote from this Mate, and
// nobody changed since, still says what zcp composed — and a Mate's project
// changes shape after its first recipe lands: its pairs move onto dev pools,
// a part is added, a runtime changes type. Left additive, such a
// tier described a dev service for good (two Mates' projects, 2026-10-27).
// So zcp proposes its OWN tier anew when the project's shape changed, with
// every service of that tier HQ says stays (keepTierServices),
// as the Mate's recipe change, which HQ lands by itself unless its merge would
// change an environment made from the tier or take a service out of it
// (recipeLanding).
//
// Its own: the tier's mark (bundle.StampTier) names this Mate and still
// matches the file; or, for a tier written before tiers carried the mark,
// every commit of main's history that changed the file is Core's squash of
// one of this Mate's recipe proposals — authored hq.SquashAuthorEmail of this
// Mate, titled as zcp titles them. Anything else — a person's change landed
// over it, another Mate's zcp, a mark another Mate's or one the file no
// longer matches — is the group's alone.

// recipeOwnTitles is the titles zcp gives its recipe proposals, as a regular
// expression's alternatives: the additive one's, a part's, a managed
// service's or the new parts' in each of its forms (recipeServiceTitle), a
// scale's (recipeScalingTitle), the public parts' (recipeAccessTitle), the links' (recipeLinksTitle) and the
// variables' (recipeSharedTitle). main's history keeps the squashes of proposals zcp titled before it titled them in
// the person's words, and before it said whether one adds or removes, so
// those titles are its own too.
func recipeOwnTitles() string {
	return regexp.QuoteMeta(hq.RecipeProposalTitle) +
		`|Add \S+(?:(?:, | and )\S+)* to the app's environments|Remove \S+(?:(?:, | and )\S+)* from the app's environments` +
		`|Update \S+(?:(?:, | and )\S+)* in the app's environments|Update \S+'s size in the app's environments` +
		`|Mate: the group's import files|Mate: \S+(?:, \S+)* in the group recipe|Mate: \S+'s scale in the group recipe|Mate: \S+ as the front door` +
		`|` + regexp.QuoteMeta(recipeAccessTitle) + `|` + regexp.QuoteMeta(recipeLinksTitle) + `|` + regexp.QuoteMeta(recipeVariablesTitle) +
		`|Add \w+ and \d+ more to the app's environments`
}

// recipeOwnSubject is the subject Core's squash gives one of zcp's recipe
// proposals: one of its titles, with the change's number.
var recipeOwnSubject = regexp.MustCompile(`^(` + recipeOwnTitles() + `) \(#\d+\)$`)

// recipeOwnedTiers reads which tier files on main zcp wrote from the Mate
// mateID and nobody changed since, by path. A tier main does not hold is not
// in it.
func recipeOwnedTiers(ctx context.Context, scratch *hq.Scratch, main, mateID string) (map[string]bool, error) {
	owned := map[string]bool{}
	if main == "" || mateID == "" {
		return owned, nil
	}
	paths := make([]string, 0, len(hq.RecipeTierPaths))
	for _, path := range hq.RecipeTierPaths {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		body, found, err := scratch.File(ctx, main, path)
		if err != nil {
			return nil, fmt.Errorf("could not read %q of the recipe repository %q (%w)", path, hq.RecipeRepo, err)
		}
		if !found {
			continue
		}
		if mate, intact, stamped := bundle.TierStamp(body); stamped {
			owned[path] = intact && mate == mateID
			continue
		}
		history, err := scratch.History(ctx, main, path)
		if err != nil {
			return nil, fmt.Errorf("could not read who wrote %q of the recipe repository %q (%w)", path, hq.RecipeRepo, err)
		}
		owned[path] = len(history) > 0 && !slices.ContainsFunc(history, func(c hq.Commit) bool {
			return c.AuthorEmail != hq.SquashAuthorEmail(mateID) || !recipeOwnSubject.MatchString(c.Subject)
		})
	}
	return owned, nil
}

// recipeReplacements are the composed tier files to propose over main's:
// each tier zcp owns there (comp.owned) whose shape — the services it
// creates, bundle.TierShape — differs from what this Mate composes now. A
// scale, a variable or a comment is no reason: those have their own
// targeted proposals, and a tier of the same shape stays as main has it. Nor
// is a service HQ says stays there (askRecipeFates): the tier keeps it
// (keepTierServices).
func recipeReplacements(ctx context.Context, comp groupRecipeComposition) ([]recipe.File, error) {
	t, err := readRecipeTiers(ctx, comp)
	if err != nil {
		return nil, err
	}
	var replaced []recipe.File
	var fates recipeFates
	asked := false
	for _, file := range recipeTierFiles(comp.files) {
		if !comp.owned[file.Path] {
			continue
		}
		mainBody, found := t.main[file.Path]
		if !found || slices.Equal(bundle.TierShape(mainBody), bundle.TierShape(file.Body)) {
			continue
		}
		if !asked {
			if fates, err = askRecipeFates(ctx, comp, t, ""); err != nil {
				return nil, err
			}
			asked = true
		}
		if file.Body, err = keepTierServices(mainBody, file.Body, fates.in(file.Path, hq.FateStays)); err != nil {
			return nil, fmt.Errorf("%s of the recipe repository %q: %w", file.Path, hq.RecipeRepo, err)
		}
		if slices.Equal(bundle.TierShape(mainBody), bundle.TierShape(file.Body)) {
			continue
		}
		if file.Body, err = withoutDraftValues(ctx, comp, file.Path, mainBody, file.Body); err != nil {
			return nil, fmt.Errorf("%s of the recipe repository %q: %w", file.Path, hq.RecipeRepo, err)
		}
		// What is left out may be all that differed.
		if slices.Equal(bundle.TierShape(mainBody), bundle.TierShape(file.Body)) {
			continue
		}
		replaced = append(replaced, file)
	}
	return replaced, nil
}

// withoutDraftValues is composed, this Mate's composition of the tier at path,
// which main holds, without the values and the managed services main's lacks and main's
// code does not need: those are a Draft's or nobody's, and a Draft's reach the
// tier with it (draftValues). A service built from a public repository goes
// with the values left out that name it; one nothing names stays.
func withoutDraftValues(ctx context.Context, comp groupRecipeComposition, path, mainBody, composed string) (string, error) {
	lacks := valueTier{path: path, main: mainBody, bare: mainBody, composed: composed}.lacks()
	services, utilities := lackedServices(comp, mainBody, composed), lackedUtilities(comp, mainBody, composed)
	keys := make([]string, 0, len(lacks)+len(services))
	for _, lacked := range lacks {
		keys = append(keys, lacked...)
	}
	for _, host := range slices.Concat(services, utilities) {
		keys = append(keys, serviceRead(host))
	}
	slices.Sort(keys)
	names, err := namesInCode(ctx, comp, slices.Compact(keys))
	if err != nil {
		return "", err
	}
	body := composed
	for _, host := range slices.Sorted(maps.Keys(lacks)) {
		held := slices.DeleteFunc(lacks[host], func(key string) bool { return names.mainNeeds(path, host, key) })
		if body, err = bundle.RemoveTierVaultValues(body, host, held); err != nil {
			return "", err
		}
	}
	for _, host := range utilities {
		drafts := names.on[serviceRead(host)] != "" || bundle.TierGainsAddress(body, composed, host)
		if !drafts || names.onMain[serviceRead(host)] || bundle.TierGainsAddress("", body, host) {
			continue
		}
		if body, err = bundle.RemoveTierService(body, host); err != nil {
			return "", err
		}
	}
	for _, host := range services {
		if names.mainReadsService(host, withoutTierService(body, host)) {
			continue
		}
		if body, err = bundle.RemoveTierService(body, host); err != nil {
			return "", err
		}
	}
	if body == composed {
		return body, nil
	}
	if refresh := comp.refreshUnset[path]; refresh != nil {
		body = refresh(body)
	}
	if mate, _, stamped := bundle.TierStamp(composed); stamped {
		body = bundle.StampTier(body, mate)
	}
	return body, nil
}

// recipeHeldReplacements is replaced with each tier the Mate's open recipe
// change (open) already proposes anew in the same shape as it holds it
// there. A tier proposed anew is one an environment may be made from, so its
// change may wait for a person (recipe_changes_environments), and every push
// has Core judge it again and moves it in the person's list: its shape is why
// it is proposed, and a scale the agent tried or a variable set again since
// is no reason to push it again. What the change carries of those is what
// the pass that found the shape composed. A tier whose shape changed again is
// composed anew.
func recipeHeldReplacements(ctx context.Context, comp groupRecipeComposition, open *hq.MateChange, replaced []recipe.File) ([]recipe.File, error) {
	if len(replaced) == 0 || open == nil || open.Title != hq.RecipeProposalTitle {
		return replaced, nil
	}
	head, found, err := comp.scratch.Fetch(ctx, open.Branch)
	if err != nil {
		return nil, fmt.Errorf("could not read change #%d of the recipe repository %q (%w)", open.Number, hq.RecipeRepo, err)
	}
	if !found {
		return replaced, nil
	}
	held := make([]recipe.File, 0, len(replaced))
	for _, file := range replaced {
		body, onChange, err := comp.scratch.File(ctx, head, file.Path)
		if err != nil {
			return nil, fmt.Errorf("could not read change #%d of the recipe repository %q (%w)", open.Number, hq.RecipeRepo, err)
		}
		if onChange && slices.Equal(bundle.TierShape(body), bundle.TierShape(file.Body)) {
			file.Body = body
		}
		held = append(held, file)
	}
	return held, nil
}
