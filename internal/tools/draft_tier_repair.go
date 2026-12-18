package tools

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
)

// draftTierRepairTurn is a Mate pass's turn for its open Drafts the recipe
// repository joined to carry their new parts' tier entries
// (docs/spec-mate.md §2.8b B-10), where HQ reads the Draft's branch there in
// conflict with main: the agent never edits the recipe repository for them,
// so the repair is zcp's own. It merges main into the branch — main's tiers
// with the entries the Draft added — and pushes it; one line per Draft
// repaired or left, none for a Draft in step with main. A tier main gained
// after the Draft began reaches the branch without the Draft's parts, which
// the plan composed for the tiers it saw and the repair cannot compose: the
// line names it, as the plan's answer names a tier it could not edit.
//
// A handed-over Draft is frozen until a person accepts it or asks its Mate
// to change it: any push ends a hand-over (zeropsio/mate-hq:spec/changes.md,
// A push ends a handover) and voids an Accept's pinned heads, so the repair
// waits for the Draft to stand working again, when its Mate hands it over
// anew anyway.
func draftTierRepairTurn(ctx context.Context, hqc hq.Client, state hq.MateState) []string {
	app, err := state.App()
	if err != nil || app == nil {
		return nil
	}
	changes, err := state.Changes(hq.RecipeRepo)
	if err != nil {
		return nil
	}
	var lines []string
	for _, c := range changes {
		group, _ := c.In(hq.RecipeRepo)
		if c.Recipe() || c.State != hq.ChangeOpen || c.Branch == "" || group.Mergeability != hq.MergeConflict {
			continue
		}
		if !draftWorking(c) {
			continue
		}
		name := mateChangeName(c)
		merged, gained, err := mergeDraftTiers(ctx, hqc, *app, c.Branch)
		if err != nil {
			lines = append(lines, fmt.Sprintf("%s's tier entries on %q of the recipe repository %q conflict with its main, and zcp could not merge main in (%v): tell the person the Draft merges once a person brings that branch in step with main",
				name, c.Branch, hq.RecipeRepo, err))
			continue
		}
		line := fmt.Sprintf("%s's tier entries on %q of the recipe repository %q conflicted with its main: zcp merged main in, keeping them (%s); never edit %q for them",
			name, c.Branch, hq.RecipeRepo, shortCommit(merged), hq.RecipeRepo)
		if len(gained) > 0 {
			line += fmt.Sprintf(". The tiers main gained since the Draft began (%s) carry none of its new parts, which its plan composed for the tiers it saw: the environments made from them get the parts only by a recipe change of their own once the Draft merges (zerops_workflow action=\"group-recipe\"); tell the person so in plain words",
				strings.Join(gained, ", "))
		}
		lines = append(lines, line)
	}
	return lines
}

// draftWorking is whether HQ reads c's Draft as working, its revision not
// handed over.
func draftWorking(c hq.MateChange) bool {
	return c.Standing.Draft != nil && c.Standing.Draft.Kind == hq.DraftWorking
}

// mergeDraftTiers merges main of app's recipe repository into branch and
// pushes the merge: each tier main holds, with every service the branch's
// tier added since the two parted added to it as the branch writes it. A
// person's edits on main stay as they are; a service main lists already
// keeps main's entry. It answers the merge's commit and the titles of the
// tiers main holds and the branch does not, which gain nothing.
func mergeDraftTiers(ctx context.Context, hqc hq.Client, app, branch string) (commit string, gained []string, err error) {
	scratch, err := hqc.OpenScratch(ctx, app, hq.RecipeRepo)
	if err != nil {
		return "", nil, err
	}
	defer scratch.Close()
	head, found, err := scratch.Fetch(ctx, branch)
	if err != nil || !found {
		return "", nil, cmp.Or(err, fmt.Errorf("HQ holds no branch %q", branch))
	}
	main, found, err := scratch.Fetch(ctx, hqBase)
	if err != nil || !found {
		return "", nil, cmp.Or(err, fmt.Errorf("HQ holds no %s", hqBase))
	}
	base, err := scratch.MergeBase(ctx, head, main)
	if err != nil {
		return "", nil, err
	}
	files := map[string]string{}
	for _, path := range recipeTierPathList() {
		body, onMain, err := scratch.File(ctx, main, path)
		if err != nil {
			return "", nil, err
		}
		drafted, onBranch, err := scratch.File(ctx, head, path)
		if err != nil {
			return "", nil, err
		}
		if !onMain {
			continue
		}
		if !onBranch {
			gained = append(gained, tierTitle(path))
			continue
		}
		before := ""
		if base != "" {
			if before, _, err = scratch.File(ctx, base, path); err != nil {
				return "", nil, err
			}
		}
		edited := body
		for _, host := range bundle.TierHostnames(drafted) {
			if slices.Contains(bundle.TierHostnames(before), host) || bundle.TierListsService(edited, host) {
				continue
			}
			if edited, err = bundle.AddTierServiceInRank(edited, drafted, host); err != nil {
				return "", nil, fmt.Errorf("%s: %w", tierTitle(path), err)
			}
		}
		if edited != body {
			files[path] = edited
		}
	}
	tree, err := scratch.TreeWith(ctx, main, files)
	if err != nil {
		return "", nil, err
	}
	commit, err = scratch.Commit(ctx, hq.CommitSpec{Tree: tree, Parents: []string{head, main},
		Message: fmt.Sprintf("Merge %s into %s, keeping the new parts' tier entries\n", hqBase, branch),
		Name:    ops.DeployGitIdentity.Name, Email: ops.DeployGitIdentity.Email})
	if err != nil {
		return "", nil, err
	}
	if err := scratch.Push(ctx, commit, branch); err != nil {
		return "", nil, err
	}
	slices.Sort(gained)
	return commit, gained, nil
}
