package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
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

// setupKeepsLine is what the delete of hostname says of the app's setup.
func setupKeepsLine(hostname string) string {
	return fmt.Sprintf("Where the app's setup lists %s, it stays there, and new environments still get it. When the person wants it gone from there too, call zerops_workflow action=\"group-recipe\" service=%q: it opens a change that a person accepts, and its answer names what goes, what stays and why, or what to delete first.", hostname, hostname)
}

// keepTierServices is composedBody with the services kept of main's tier as
// main has them, and the values the tier's other services and its project read
// them by.
func keepTierServices(mainBody, composedBody string, kept []string) (string, error) {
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
	readsKept := func(host, key string) bool {
		value := bundle.TierVaultValue(mainBody, host, key)
		return len(bundle.ServicesRead(fmt.Sprintf("vault:\n  %s: %q\n", key, value), kept)) > 0
	}
	shared := bundle.TierProjectValues(body, mainBody, func(key string) bool { return readsKept("", key) })
	if len(shared) > 0 {
		if body, err = bundle.AddTierServiceVault(body, mainBody, "", shared); err != nil {
			return "", fmt.Errorf("could not keep what the project reads: %w", err)
		}
	}
	for host, keys := range bundle.TierOwnValues(body, mainBody) {
		reads := slices.DeleteFunc(keys, func(key string) bool { return !readsKept(host, key) })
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

// recipeRemoval is each tier on main without what goes with what a person
// asked for, a tier this Mate does not compose among them: every one of them,
// or an error and none.
func recipeRemoval(ctx context.Context, comp groupRecipeComposition, t recipeTiers, fates recipeFates) ([]recipeServiceTier, error) {
	var tiers []recipeServiceTier
	for _, name := range recipeTierNames {
		tier := recipeServiceTier{path: hq.RecipeTierPaths[name]}
		if tier.removed = fates.in(tier.path, hq.FateGoes); len(tier.removed) == 0 {
			continue
		}
		body, read := t.main[tier.path]
		var err error
		if !read {
			if body, _, err = comp.scratch.File(ctx, comp.main, tier.path); err != nil {
				return nil, fmt.Errorf("could not read %q of the recipe repository %q (%w)", tier.path, hq.RecipeRepo, err)
			}
		}
		if tier.body, err = removeTierServices(body, tier.removed); err != nil {
			return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("The service proposal was not made: %s of the app's setup cannot give up %s by an edit (%v), so no tier was changed.", tierTitle(tier.path), strings.Join(tier.removed, ", "), err),
				"Ask a person to correct that entry in the recipe repository, then call again.")
		}
		tiers = append(tiers, tier)
	}
	return tiers, nil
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
