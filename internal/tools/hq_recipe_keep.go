package tools

import (
	"encoding/json"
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
			return !slices.ContainsFunc(kept, func(k string) bool { return strings.Contains(value, "${"+k+"_") })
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
		return runs || !listed
	})
	if len(still) != len(marked) {
		if err := writeRecipeDeleted(comp.stateDir, still); err != nil {
			return nil, err
		}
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
	said := fmt.Sprintf(" %s goes from the app's setup with it, so it waits for a person: tell them that it goes and that they accept it.", strings.Join(gone, ", "))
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

// recipeDeletedFile keeps the hostnames zerops_delete deleted here, beside
// recipeChoicesFile: a name with a dash, which no hostname has.
const recipeDeletedFile = "group-recipe-deleted.json"

func readRecipeDeleted(stateDir string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(stateDir, hqStateDir, recipeDeletedFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read what zerops_delete deleted here: %w", err)
	}
	var hosts []string
	if err := json.Unmarshal(data, &hosts); err != nil {
		return nil, fmt.Errorf("could not read what zerops_delete deleted here: %w", err)
	}
	return hosts, nil
}

func writeRecipeDeleted(stateDir string, hosts []string) error {
	data, err := json.Marshal(hosts)
	if err != nil {
		return fmt.Errorf("keep what zerops_delete deleted here: %w", err)
	}
	path := filepath.Join(stateDir, hqStateDir, recipeDeletedFile)
	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return fmt.Errorf("keep what zerops_delete deleted here: %w", err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return fmt.Errorf("keep what zerops_delete deleted here: %w", err)
	}
	return nil
}

// markRecipeDeleted keeps that zerops_delete deleted host, which means the app
// lets it go (recipeRemovals). A state directory without HQ's records belongs
// to no Mate, and keeps nothing.
func markRecipeDeleted(stateDir, host string) error {
	if _, err := os.Stat(filepath.Join(stateDir, hqStateDir)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	hosts, err := readRecipeDeleted(stateDir)
	if err != nil {
		return err
	}
	if slices.Contains(hosts, host) {
		return nil
	}
	return writeRecipeDeleted(stateDir, append(hosts, host))
}
