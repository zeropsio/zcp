package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/topology"
)

// recipeUtilityAppBuilds is utilities, each one built from one of the
// application's repositories (repos, every repository HQ lists for it) given
// how a release builds it (bundle.UtilityAppBuild): a utility is built from
// one when its build is the address HQ serves the repository at or the
// origin HQ follows or mirrors for it, also while that connection is stopped,
// unless another repository holds the address now. A release pins HQ's address alone, so
// Small Production names that, with the setup the utility's build named — the
// one named after its hostname where it named none, as the platform built it
// — and main's zerops.yaml there, which must declare it. A main that could
// not be read is an error: only HQ's answer proves what main declares.
func recipeUtilityAppBuilds(ctx context.Context, utilities []bundle.GroupUtility, repos []hq.MateRepo, address, orgID, appID string, readMain recipeRepoSetup) ([]bundle.GroupUtility, error) {
	at := make([]string, len(repos))
	for i, repo := range repos {
		url, err := hq.RepoURLAt(address, orgID, appID, repo.Name)
		if err != nil {
			return nil, err
		}
		at[i] = url
	}
	out := make([]bundle.GroupUtility, 0, len(utilities))
	for _, u := range utilities {
		held := repositoryBuiltFrom(u.BuildFromGit, repos, at)
		if held >= 0 {
			name := repos[held].Name
			main, err := readMain(ctx, name)
			if err != nil {
				return nil, fmt.Errorf("whether main of %s declares the setup %s builds cannot be told: %w", name, u.Hostname, err)
			}
			setup := strings.TrimSpace(u.SetupName)
			if setup == "" {
				setup = u.Hostname
			}
			u.AppBuild = &bundle.UtilityAppBuild{RepoURL: at[held], Setup: setup, MainZeropsYAML: main.ZeropsYAML}
		}
		out = append(out, u)
	}
	return out, nil
}

// repositoryBuiltFrom is the index in repos of the one url is code of, -1 for
// none: HQ serves it there (at), or it is the origin's address. One whose
// connection is stopped keeps its last address only until another holds it.
func repositoryBuiltFrom(url string, repos []hq.MateRepo, at []string) int {
	last := -1
	for i, repo := range repos {
		switch {
		case topology.SameRepoURL(url, at[i]), repo.Origin != nil && !repo.Origin.Stopped() && topology.SameRepoURL(url, repo.Origin.URL):
			return i
		case last < 0 && repo.Origin != nil && topology.SameRepoURL(url, repo.Origin.URL):
			last = i
		}
	}
	return last
}

// recipeReleasedHosts are the services Small Production on main (scratch at
// main) carries, none when main holds no such tier.
func recipeReleasedHosts(ctx context.Context, scratch *hq.Scratch, main string) ([]string, error) {
	if main == "" {
		return nil, nil
	}
	path := hq.RecipeTierPaths[hq.RecipeTierProduction]
	body, found, err := scratch.File(ctx, main, path)
	if err != nil {
		return nil, fmt.Errorf("could not read %q of the recipe repository %q (%w)", path, hq.RecipeRepo, err)
	}
	if !found {
		return nil, nil
	}
	return bundle.TierHostnames(body), nil
}
