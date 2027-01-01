package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
// `group-recipe service=<host>`, which a person's ask or a delete through
// zcp asks for, as a change of its own that says the service goes. HQ keeps
// such a change for a person. zcp names the call (recipeRemovalSteer) only
// for what zerops_delete deleted here or the person said serves only this
// Mate.

// keptTierHosts are the services of mainBody that composedBody lacks and
// this Mate gave no reason to drop, in main's order. A part under another
// name is there; a pair's dev half, or its pool, whose stage the tier still
// composes gave way to what composes it now.
func (t recipeTiers) keptTierHosts(mainBody, composedBody string) []string {
	held := map[string]bundle.HeldRuntime{}
	for _, h := range bundle.HeldRuntimes(mainBody, t.place) {
		held[h.Hostname] = h
	}
	composed := bundle.HeldRuntimes(composedBody, t.place)
	var kept []string
	for _, host := range bundle.TierHostnames(mainBody) {
		if bundle.TierListsService(composedBody, host) || t.devHalf(host) {
			continue
		}
		if h, isPart := held[host]; isPart {
			part := recipePart{h.RepoURL, recipePartSetup(t.runtimes, h)}
			ofRepo := slices.DeleteFunc(slices.Clone(composed), func(c bundle.HeldRuntime) bool { return c.RepoURL != part.repo })
			renamed := slices.ContainsFunc(ofRepo, func(c bundle.HeldRuntime) bool { return recipePartSetup(t.runtimes, c) == part.setup })
			if renamed || len(ofRepo) > 0 && !workflow.IsStageHostname(host) && !t.holds(part) {
				continue
			}
		}
		if stage, _, ok := workflow.StageOfPool(host); ok && bundle.TierListsPool(mainBody, host) && bundle.TierListsService(composedBody, stage) {
			continue
		}
		kept = append(kept, host)
	}
	return kept
}

// keepTierServices is composedBody with the services main's tier lists and
// this Mate does not run (keptTierHosts), as main has them, and the values
// the tier's other services read them by.
func (t recipeTiers) keepTierServices(mainBody, composedBody string) (string, error) {
	kept := t.keptTierHosts(mainBody, composedBody)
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

// removal is what the call for host does to each tier on main when host is
// to go: host's part brought into line with this Mate (plan), or the service
// it names taken out (planRecipeRemoval) — and, with what serves only this
// Mate, the volumes only that used.
func (t recipeTiers) removal(comp groupRecipeComposition, host string) []recipeServiceTier {
	tiers := planRecipeRemoval(comp, t, host)
	if part, found := t.partOf(host); found {
		tiers = t.plan([]recipePart{part})
	}
	for i := range tiers {
		if comp.inputs.MateOnly[host] && len(tiers[i].removed) > 0 {
			t.removeMateVolumes(comp, &tiers[i])
		}
	}
	return tiers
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

// planRecipeRemoval is, for each tier file on main that lists the service
// host and that this Mate composes without it, the tier without it; none for
// a service the project runs, unless the person said it serves only this Mate.
func planRecipeRemoval(comp groupRecipeComposition, t recipeTiers, host string) []recipeServiceTier {
	runs := slices.ContainsFunc(t.composed, func(file recipe.File) bool { return bundle.TierListsService(file.Body, host) })
	if runs && !comp.inputs.MateOnly[host] || t.devHalf(host) {
		return nil
	}
	var tiers []recipeServiceTier
	for _, file := range t.composed {
		mainBody, found := t.main[file.Path]
		if !found || !bundle.TierListsService(mainBody, host) || bundle.TierListsService(file.Body, host) {
			continue
		}
		tier := recipeServiceTier{path: file.Path, body: mainBody}
		if edited, err := bundle.RemoveTierService(mainBody, host); err != nil {
			tier.refused = err.Error()
		} else {
			tier.body, tier.removed = edited, []string{host}
		}
		tiers = append(tiers, tier)
	}
	return tiers
}

// recipeRemovals are the hosts whose leaving the tiers somebody meant: those
// zerops_delete deleted here and the project does not run again, and those
// the person said serve only this Mate. A mark no tier on main needs any more
// is forgotten.
func recipeRemovals(comp groupRecipeComposition, t recipeTiers) ([]string, error) {
	marked, err := readRecipeDeleted(comp.stateDir)
	if err != nil {
		return nil, err
	}
	still := slices.DeleteFunc(slices.Clone(marked), func(host string) bool {
		runs := slices.ContainsFunc(t.composed, func(file recipe.File) bool { return bundle.TierListsService(file.Body, host) })
		listed := false
		for _, body := range t.main {
			listed = listed || bundle.TierListsService(body, host)
		}
		if runs || !listed {
			err = errors.Join(err, forgetRecipeDeleted(comp.stateDir, host))
			return true
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	for host, only := range comp.inputs.MateOnly {
		if only && !slices.Contains(still, host) {
			still = append(still, host)
		}
	}
	slices.Sort(still)
	return still, nil
}

// recipeGoes says in words what a proposal that takes services out of the
// tiers does, for the agent to tell the person; "" for one that takes none.
func recipeGoes(tiers []recipeServiceTier) string {
	var gone, read []string
	for _, tier := range tiers {
		for _, host := range tier.removed {
			if !slices.Contains(gone, host) {
				gone = append(gone, host)
			}
		}
		for host := range bundle.ServicesRead(tier.body, tier.removed) {
			read = append(read, tierTitle(tier.path)+" still reads "+host)
		}
	}
	if len(gone) == 0 {
		return ""
	}
	said := fmt.Sprintf(" %s goes from the app's setup with it: tell the person so when status names who accepts it.", strings.Join(gone, ", "))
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

// recipeDeletedDir holds a file named by each hostname zerops_delete deleted
// here, beside recipeChoicesFile: a name with a dash, which no hostname has.
// One file each, so two deletes at once keep both.
const recipeDeletedDir = "group-recipe-deleted"

func readRecipeDeleted(stateDir string) ([]string, error) {
	files, err := os.ReadDir(filepath.Join(stateDir, hqStateDir, recipeDeletedDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("could not read what zerops_delete deleted here: %w", err)
	}
	var hosts []string
	for _, f := range files {
		hosts = append(hosts, f.Name())
	}
	return hosts, nil
}

func forgetRecipeDeleted(stateDir, host string) error {
	if err := os.Remove(filepath.Join(stateDir, hqStateDir, recipeDeletedDir, host)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("forget that zerops_delete deleted %s here: %w", host, err)
	}
	return nil
}

// markRecipeDeleted keeps that zerops_delete deleted host, which means the app
// lets it go (recipeRemovals). A state directory without HQ's records belongs
// to no Mate, and keeps nothing.
func markRecipeDeleted(stateDir, host string) error {
	records := filepath.Join(stateDir, hqStateDir)
	if _, err := os.Stat(records); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(records, recipeDeletedDir), 0o700); err != nil {
		return fmt.Errorf("keep what zerops_delete deleted here: %w", err)
	}
	if err := os.WriteFile(filepath.Join(records, recipeDeletedDir, host), nil, 0o600); err != nil {
		return fmt.Errorf("keep what zerops_delete deleted here: %w", err)
	}
	return nil
}
