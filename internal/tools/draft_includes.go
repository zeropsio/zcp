package tools

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

// draftIncludes is what a hand-over brought of the changes its Draft says it
// includes: its new head in the recipe repository ("" when nothing was
// written) and the line its answer adds.
type draftIncludes struct {
	head, line string
}

// handoverIncludes is, for a hand-over (ask) of change number on branch, the
// recipe repository's half of each change it says it includes (carryIncluded),
// its head pinned in ask; none for a working note.
func handoverIncludes(ctx context.Context, hqc hq.Client, target changeTarget, state hq.MateState, number int, branch string, ask *handoverAsk) (draftIncludes, error) {
	if !ask.Handover {
		return draftIncludes{}, nil
	}
	included, err := includedChanges(state, number, ask.Combine)
	if err != nil {
		return draftIncludes{}, includesUnread("read which changes the Draft includes", err)
	}
	if len(included) == 0 {
		return draftIncludes{}, nil
	}
	brought, err := carryIncluded(ctx, hqc, target.AppID, number, titleIn(state, number), branch, ask.Heads, included)
	if err != nil {
		return draftIncludes{}, err
	}
	if brought.head != "" {
		ask.Heads[hq.RecipeRepo] = brought.head
	}
	brought.line = spaced(brought.line)
	return brought, nil
}

// includedChanges is each open change number says it includes, as declared
// now (combine) or, for nil, as HQ holds it, that has a head in the recipe
// repository.
func includedChanges(state hq.MateState, number int, combine *[]int) ([]hq.MateChange, error) {
	var numbers []int
	if combine != nil {
		numbers = *combine
	} else {
		own, err := state.Change(number)
		if err != nil {
			return nil, err
		}
		if own != nil {
			numbers = own.Combines
		}
	}
	var included []hq.MateChange
	for _, n := range slices.Compact(slices.Sorted(slices.Values(numbers))) {
		c, err := state.Change(n)
		if err != nil {
			return nil, err
		}
		if c != nil && n != number && c.State == hq.ChangeOpen && c.Branch != "" && c.Heads()[hq.RecipeRepo] != "" {
			included = append(included, *c)
		}
	}
	return included, nil
}

// carryIncluded merges the recipe repository's branch of each included change
// into branch, so one Merge lands a part's code with the entries that birth its
// stage (docs/spec-mate.md §2.8b B-10). It leaves out a change whose code the
// Draft (heads) does not hold in every repository: a tier must not name a setup
// main lacks. What the branch holds already is not merged again, so a hand-over
// sent twice writes once. An unanswered read or push refuses the hand-over.
func carryIncluded(ctx context.Context, hqc hq.Client, appID string, number int, title, branch string, heads map[string]string, included []hq.MateChange) (draftIncludes, error) {
	scratch, err := hqc.OpenScratch(ctx, appID, hq.RecipeRepo)
	if err != nil {
		return draftIncludes{}, includesUnread("open the recipe repository", err)
	}
	defer scratch.Close()
	at, found, err := scratch.Fetch(ctx, branch)
	if err == nil && !found {
		at, found, err = scratch.Fetch(ctx, hqBase)
	}
	if err != nil || !found {
		return draftIncludes{}, includesUnread("read the recipe repository", cmp.Or(err, fmt.Errorf("HQ holds no %s", hqBase)))
	}
	from := at
	var said, names []string
	for _, c := range included {
		theirs, found, err := scratch.Fetch(ctx, c.Branch)
		if err != nil {
			return draftIncludes{}, includesUnread(fmt.Sprintf("read #%d in the recipe repository", c.Number), err)
		}
		if !found {
			continue
		}
		merge, err := mergedTiers(ctx, scratch, at, theirs, nil, true, nil)
		if err != nil {
			return draftIncludes{}, includesUnread(fmt.Sprintf("merge #%d in the recipe repository", c.Number), err)
		}
		if merge.files == nil {
			continue
		}
		lacks, err := codeNotHeld(ctx, hqc, appID, branch, heads, c)
		if err != nil {
			return draftIncludes{}, includesUnread(fmt.Sprintf("read whether the Draft holds the code of #%d", c.Number), err)
		}
		if len(lacks) > 0 {
			said = append(said, fmt.Sprintf("The Draft does not hold the whole #%d: its work in %s is not in it, so its entries in the app's environments stay with #%d, which lands after this Draft.", c.Number, strings.Join(lacks, ", "), c.Number))
			continue
		}
		if at, err = merge.commitOn(ctx, scratch, at, theirs, fmt.Sprintf("Merge #%d into %s, which includes it", c.Number, branch)); err != nil {
			return draftIncludes{}, includesUnread(fmt.Sprintf("merge #%d in the recipe repository", c.Number), err)
		}
		names = append(names, fmt.Sprintf("#%d", c.Number))
		said = append(said, includeDisputeWords(c.Number, merge.disputes)...)
	}
	if at == from {
		return draftIncludes{line: strings.Join(said, " ")}, nil
	}
	if err := joinRecipeToDraft(ctx, hqc, number, cmp.Or(title, "Include "+strings.Join(names, ", ")), branch); err != nil {
		return draftIncludes{}, err
	}
	if err := scratch.Push(ctx, at, branch); err != nil {
		return draftIncludes{}, includesUnread("push "+branch+" of the recipe repository", err)
	}
	said = append([]string{fmt.Sprintf("The entries of %s in the app's environments are on %q of the recipe repository %q now (%s), so one Merge lands them with this Draft.",
		strings.Join(names, ", "), branch, hq.RecipeRepo, shortCommit(at))}, said...)
	return draftIncludes{head: at, line: strings.Join(said, " ")}, nil
}

// includesUnread refuses a hand-over whose included changes zcp could not
// bring whole: err is why it could not do what.
func includesUnread(what string, err error) error {
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("Nothing was handed over: zcp could not %s (%v), and without it this Draft would merge the code of a change it includes without its entries in the app's environments.", what, err),
		afterPushStop(err.Error(), "Send the same call again."))
}

// codeNotHeld is each code repository of c whose head there the Draft on branch
// (heads) does not hold.
func codeNotHeld(ctx context.Context, hqc hq.Client, appID, branch string, heads map[string]string, c hq.MateChange) ([]string, error) {
	var lacks []string
	theirs := c.Heads()
	delete(theirs, hq.RecipeRepo)
	for _, repo := range slices.Sorted(maps.Keys(theirs)) {
		held, err := codeHeld(ctx, hqc, appID, repo, branch, heads[repo], c.Branch)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", repo, err)
		}
		if !held {
			lacks = append(lacks, repo)
		}
	}
	return lacks, nil
}

// codeHeld is whether head, the Draft's on branch of repo, holds included's
// head there.
func codeHeld(ctx context.Context, hqc hq.Client, appID, repo, branch, head, included string) (bool, error) {
	if head == "" {
		return false, nil
	}
	scratch, err := hqc.OpenScratch(ctx, appID, repo)
	if err != nil {
		return false, err
	}
	defer scratch.Close()
	if _, _, err := scratch.Fetch(ctx, branch); err != nil {
		return false, err
	}
	theirs, found, err := scratch.Fetch(ctx, included)
	if err != nil || !found {
		return !found && err == nil, err
	}
	return scratch.IsAncestor(ctx, theirs, head)
}

// includeDisputeWords says which entries #number and the Draft wrote each their
// own way, and whose stayed.
func includeDisputeWords(number int, disputes []tierDispute) []string {
	said := make([]string, 0, len(disputes))
	for _, d := range disputes {
		stays, lost := "the Draft's own stays", fmt.Sprintf("#%d's is not taken", number)
		if !d.Settled {
			stays, lost = fmt.Sprintf("#%d's stays", number), "the Draft's own cannot be written beside it"
		}
		said = append(said, fmt.Sprintf("Both wrote %q: %s and %s (#%d: %s; the Draft: %s). Read it and edit the Draft's branch there if that is wrong.", d.key(), stays, lost, number, d.Main, d.Branch))
	}
	return said
}
