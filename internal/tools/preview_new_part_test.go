package tools

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// RB-GROUP — A build covering a code repository and the recipe repository is
// taken, and its Finish names the recipe repository with its head and no
// built tree, beside the code repository's built tree.
// witness: internal/tools/review_build_run.go | if !hasPreviewBuilds(repos[i].Repo) { → if false {
// witness: internal/tools/review_build.go | }) || !slices.ContainsFunc(build.Repos, func(r hq.BuildRepo) bool { return hasPreviewBuilds(r.Repo) }) || build.Origin → }) || slices.ContainsFunc(build.Repos, func(r hq.BuildRepo) bool { return !hasPreviewBuilds(r.Repo) }) || build.Origin
func TestPreviewFinish_RBGroup_TheRecipeRepositoryHasAHeadAndNoBuiltTree(t *testing.T) {
	t.Parallel()
	const groupHead = "7777777777777777777777777777777777777777"
	build := hq.PreviewBuild{ID: "build-1", Number: 1, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildQueued,
		Repos: []hq.BuildRepo{{Repo: "code", Head: twoReposCodeHead}, {Repo: hq.RecipeRepo, Head: groupHead}}}
	if got := previewAdmission(build); got != previewTake {
		t.Fatalf("admission = %v, want the build taken", got)
	}
	alone := build
	alone.Repos = build.Repos[1:]
	if got := previewAdmission(alone); got != previewIgnore {
		t.Errorf("admission of the recipe repository alone = %v, want it ignored", got)
	}

	run := previewRun{trees: map[string]string{"code": twoReposCodeTree}}
	result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: previewFinishRepos(build), Outcome: hq.PreviewBuildPassed, Parts: []hq.PreviewBuildPart{}}
	if !run.builtTrees(t.Context(), result.Repos) {
		t.Fatal("the built trees were not read: the recipe repository, which builds no part, held the pass back")
	}
	body, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	want := `"repos":[{"repo":"code","head":"` + twoReposCodeHead + `","builtTree":"` + twoReposCodeTree + `"},{"repo":"group","head":"` + groupHead + `"}]`
	if !strings.Contains(string(body), want) {
		t.Fatalf("Finish = %s, want %s", body, want)
	}
}

// pushBranchAs puts files on branch of repo, cut from main, as HQ.
func (f *fakeHQ) pushBranchAs(repo, branch string, files map[string]string) string {
	f.t.Helper()
	clone := filepath.Join(f.t.TempDir(), "branch")
	f.git(f.t.Context(), "", "clone", "-q", f.repoDir(f.appID, repo), clone)
	for file, body := range files {
		path := filepath.Join(clone, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	f.git(f.t.Context(), clone, "add", "-A")
	f.git(f.t.Context(), clone, "-c", "user.name=Mate", "-c", "user.email=mate@example.invalid", "commit", "-qm", "Add the site part")
	cmd := exec.CommandContext(f.t.Context(), "git", "-C", clone, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "FAKE_HQ_AS_HQ=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatalf("push %s: %v\n%s", branch, err, out)
	}
	return f.git(f.t.Context(), clone, "rev-parse", "HEAD")
}

// NP-NEW-PART — An Accept of a Draft that adds a part builds the part's
// preview, named by the stage its tier entry on the Draft's branch in the
// recipe repository declares and typed by it, though the project has no
// main's preview of it yet; a part of another repository that calls the new
// part comes as its caller.
// witness: internal/tools/review_build_take.go | if declared, adds := added[part.Part]; err != nil && adds { → if declared, adds := added[part.Part]; false && adds {
func TestPreviewTake_NPNewPart_AcceptBuildsTheNewPartsPreviewAndItsCallers(t *testing.T) {
	t.Parallel()
	f := newFakeHQ(t)
	lab := newHQLabWithHQ(t, f)
	repoURL := func(repo string) string { return f.srv.URL + "/git/" + labOrg + "/" + labApp + "/" + repo }
	f.landAs("app", "Ada", "ada@example.invalid", "The app", map[string]string{"index.js": "console.log('app')\n"})
	f.landAs("web", "Ada", "ada@example.invalid", "The web", map[string]string{
		"zerops.yaml":           "zerops:\n  - setup: webpool\n    run:\n      start: zcp-devsup run\n  - setup: web\n    run:\n      start: node .\n      envVariables:\n        SITE_HOST: sitestage\n",
		".zcp/dev-servers.json": `{"version":1,"previewPortBase":4000,"siblingEnv":{"SITE_HOST":"sitepool"}}` + "\n",
	})
	tierOf := func(pairs ...string) string {
		var tier strings.Builder
		tier.WriteString("services:\n")
		for _, pair := range pairs {
			part, repo, _ := strings.Cut(pair, "@")
			tier.WriteString("  - hostname: " + part + "pool\n    type: swarm@1\n    buildFromGit: " + repoURL(repo) + "\n    zeropsSetup: " + part + "pool\n")
			tier.WriteString("  - hostname: " + part + "stage\n    type: nodejs@22\n    buildFromGit: " + repoURL(repo) + "\n    zeropsSetup: " + part + "\n")
		}
		return tier.String()
	}
	mateTier := hq.RecipeTierPaths[hq.RecipeTierMate]
	f.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "The recipe", map[string]string{mateTier: tierOf("web@web")})
	appHead := f.pushBranchAs("app", "add-site", map[string]string{
		"zerops.yaml":           "zerops:\n  - setup: sitepool\n    run:\n      start: zcp-devsup run\n  - setup: site\n    run:\n      start: node .\n",
		".zcp/dev-servers.json": `{"version":1,"previewPortBase":4000}` + "\n",
	})
	groupHead := f.pushBranchAs(hq.RecipeRepo, "add-site", map[string]string{mateTier: tierOf("web@web", "site@app")})

	for _, meta := range []*workflow.ServiceMeta{
		{Hostname: "sitepool", HQ: &workflow.HQRepoRef{AppID: labApp, Repo: "app"}, DevPool: &workflow.DevPoolRef{ServiceID: "svc-sitepool"}, Stages: []topology.StageRef{{Hostname: "sitestage", SetupName: "site"}}},
		{Hostname: "webpool", HQ: &workflow.HQRepoRef{AppID: labApp, Repo: "web"}, DevPool: &workflow.DevPoolRef{ServiceID: "svc-webpool"}, Stages: []topology.StageRef{{Hostname: "webstage", SetupName: "web"}}},
	} {
		if err := workflow.WriteServiceMeta(lab.stateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
	// The Draft's new part runs its pool alone: no main's preview of it yet.
	sitePool := liveRuntime("svc-sitepool", "sitepool", "swarm@1")
	sitePool.SubdomainAccess = true
	client := platform.NewMock().WithProject(&platform.Project{ID: labMate}).WithServices([]platform.ServiceStack{
		sitePool, liveRuntime("svc-webpool", "webpool", "swarm@1"), liveRuntime("svc-webstage", "webstage", "nodejs@22"),
	})
	d := devGitDeps{client: client, stateDir: lab.stateDir, httpClient: f.srv.Client(), rt: lab.rt}

	head := func(repo string) *string {
		h := f.git(t.Context(), f.repoDir(labApp, repo), "rev-parse", "main")
		return &h
	}
	app, open := labApp, hq.ChangeOpen
	read := hq.HeardMateRead(hq.MateFacts{AppID: &app,
		Repos:   []hq.MateRepo{{Name: "app", MainHead: head("app")}, {Name: "web", MainHead: head("web")}, {Name: hq.RecipeRepo, MainHead: head(hq.RecipeRepo)}},
		Changes: []hq.MateChange{{Number: 1, Branch: "add-site", State: open, Repos: []hq.ChangeRepo{{Repo: "app"}, {Repo: hq.RecipeRepo}}}},
	})
	build := hq.PreviewBuild{ID: "build-1", Number: 1, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildQueued,
		Repos: []hq.BuildRepo{{Repo: "app", Head: appHead}, {Repo: hq.RecipeRepo, Head: groupHead}}}
	hqc, err := hq.Open(f.srv.Client(), hqIdentity(lab.rt))
	if err != nil {
		t.Fatal(err)
	}

	prepared, err := preparePreviewBuild(t.Context(), d, hqc, previewWork{app: labApp, build: build, read: func() hq.MateRead { return read }})
	if err != nil {
		t.Fatalf("prepare the build: %v", err)
	}

	got := make([]hq.PreviewPart, 0, len(prepared.bindings))
	for _, binding := range prepared.bindings {
		got = append(got, binding.part)
		if binding.part.Part == "sitestage" && (binding.stage.ServiceStackTypeInfo.ServiceStackTypeVersionName != "nodejs@22" || !binding.http) {
			t.Errorf("the new part's preview = %+v, http %v; want it typed nodejs@22 by its tier entry and serving HTTP as its pool does", binding.stage, binding.http)
		}
	}
	want := []hq.PreviewPart{
		{Repo: "app", Part: "sitestage", Setup: "site", Role: topology.PreviewChanged},
		{Repo: "web", Part: "webstage", Setup: "web", Role: topology.PreviewCaller, Calls: []string{"sitestage"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("part set = %+v, want %+v", got, want)
	}
}
