// Tests for: internal/tools/hq_recipe_app_builds.go — a utility built from
// one of the application's repositories is composed as a release builds it.
package tools

import (
	"context"
	"errors"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
)

// witness: internal/tools/hq_recipe_app_builds.go | 			if !topology.SameRepoURL(u.BuildFromGit, at) && (repo.Origin == nil || !topology.SameRepoURL(u.BuildFromGit, repo.Origin.URL)) { → 			if !topology.SameRepoURL(u.BuildFromGit, at) {
func TestRecipeUtilityAppBuilds_RPAppBuild_AHelperFromTheAppsRepositoryIsBuiltFromHQ(t *testing.T) {
	t.Parallel()
	repos := []hq.MateRepo{{Name: "tools", Origin: &hq.RepoOrigin{URL: "https://github.com/acme/tools"}}, {Name: "shop"}}
	main := func(_ context.Context, repo string) (recipeMainSetup, error) {
		return recipeMainSetup{ZeropsYAML: "zerops:\n  - setup: " + repo + "\n"}, nil
	}
	shopAt, _ := hq.RepoURLAt(testHQAddress, testHQOrg, labApp, "shop")
	got, err := recipeUtilityAppBuilds(t.Context(), []bundle.GroupUtility{
		{Hostname: "jobs", BuildFromGit: "https://github.com/Acme/tools.git"},
		{Hostname: "cron", BuildFromGit: shopAt, SetupName: "nightly"},
		{Hostname: "mailpit", BuildFromGit: "https://github.com/zerops-recipe-apps/mailpit-app"},
	}, repos, testHQAddress, testHQOrg, labApp, main)
	if err != nil {
		t.Fatal(err)
	}
	toolsAt, _ := hq.RepoURLAt(testHQAddress, testHQOrg, labApp, "tools")
	for i, want := range []*bundle.UtilityAppBuild{
		{RepoURL: toolsAt, Setup: "jobs", MainZeropsYAML: "zerops:\n  - setup: tools\n"},
		{RepoURL: shopAt, Setup: "nightly", MainZeropsYAML: "zerops:\n  - setup: shop\n"},
		nil,
	} {
		if b := got[i].AppBuild; (b == nil) != (want == nil) || (b != nil && *b != *want) {
			t.Errorf("%s: app build %+v, want %+v", got[i].Hostname, b, want)
		}
	}
	unread := func(context.Context, string) (recipeMainSetup, error) {
		return recipeMainSetup{}, errors.New("cut short")
	}
	if _, err := recipeUtilityAppBuilds(t.Context(), got[:1], repos, testHQAddress, testHQOrg, labApp, unread); err == nil {
		t.Error("an unread main composed the helper, want the pass stopped")
	}
}
