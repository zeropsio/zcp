package tools

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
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

// pushAppBranch puts files on branch of the repository app, cut from main,
// as HQ.
func (f *fakeHQ) pushAppBranch(branch string, files map[string]string) string {
	const repo = "app"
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
// preview, typed and served by its setup on the Draft's head, though the
// project has no main's preview of it and the recipe repository's tiers carry
// none of it; a part of another repository that calls the new part comes as
// its caller, and another Draft of the repository leaves the part out.
// witness: internal/tools/review_build_take.go | if dev, found := ops.FindService(services, pool); err != nil && found == nil && part.Role == topology.PreviewChanged { → if dev, found := ops.FindService(services, pool); false && err != nil && found == nil && part.Role == topology.PreviewChanged {
// witness: internal/tools/review_build_take.go | return nil, err == nil, err → return nil, false, err
// witness: internal/tools/review_build_take.go | declared.Scheme = "http" → declared.Scheme = "tcp"
func TestPreviewTake_NPNewPart_AcceptBuildsTheNewPartsPreviewAndItsCallers(t *testing.T) {
	t.Parallel()
	f := newFakeHQ(t)
	lab := newHQLabWithHQ(t, f)
	repoURL := func(repo string) string { return f.srv.URL + "/git/" + labOrg + "/" + labApp + "/" + repo }
	f.landAs("app", "Ada", "ada@example.invalid", "The app", map[string]string{"index.js": "console.log('app')\n"})
	f.landAs("web", "Ada", "ada@example.invalid", "The web", map[string]string{
		"zerops.yaml":           "zerops:\n  - setup: webpool\n    run:\n      start: zcp-devsup run\n  - setup: web\n    run:\n      base: nodejs@22\n      start: node .\n      envVariables:\n        SITE_HOST: sitestage\n",
		".zcp/dev-servers.json": `{"version":1,"previewPortBase":4000,"siblingEnv":{"SITE_HOST":"sitepool"}}` + "\n",
	})
	// The recipe's Mate tier carries web alone: the Draft carries the new
	// part's setups, and no tier entry of it.
	mateTier := hq.RecipeTierPaths[hq.RecipeTierMate]
	f.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "The recipe", map[string]string{mateTier: "services:\n" +
		"  - hostname: webpool\n    type: swarm@1\n    buildFromGit: " + repoURL("web") + "\n    zeropsSetup: webpool\n" +
		"  - hostname: webstage\n    type: nodejs@22\n    buildFromGit: " + repoURL("web") + "\n    zeropsSetup: web\n"})
	appHead := f.pushAppBranch("add-site", map[string]string{
		"zerops.yaml":           "zerops:\n  - setup: sitepool\n    run:\n      start: zcp-devsup run\n  - setup: site\n    run:\n      base: bun@1.2\n      ports:\n        - port: 3000\n          httpSupport: true\n      start: bun index.js\n",
		".zcp/dev-servers.json": `{"version":1,"previewPortBase":4000}` + "\n",
	})
	otherHead := f.pushAppBranch("fix-index", map[string]string{"index.js": "console.log('fixed')\n"})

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
		Repos: []hq.MateRepo{{Name: "app", MainHead: head("app")}, {Name: "web", MainHead: head("web")}, {Name: hq.RecipeRepo, MainHead: head(hq.RecipeRepo)}},
		Changes: []hq.MateChange{
			{Number: 1, Branch: "add-site", State: open, Repos: []hq.ChangeRepo{{Repo: "app"}}},
			{Number: 2, Branch: "fix-index", State: open, Repos: []hq.ChangeRepo{{Repo: "app"}}},
		},
	})
	hqc, err := hq.Open(f.srv.Client(), hqIdentity(lab.rt))
	if err != nil {
		t.Fatal(err)
	}
	prepare := func(number int, appHead string) []previewBinding {
		t.Helper()
		build := hq.PreviewBuild{ID: "build-" + strconv.Itoa(number), Number: number, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildQueued,
			Repos: []hq.BuildRepo{{Repo: "app", Head: appHead}}}
		prepared, err := preparePreviewBuild(t.Context(), d, hqc, previewWork{app: labApp, build: build, read: func() hq.MateRead { return read }})
		if err != nil {
			t.Fatalf("prepare build #%d: %v", number, err)
		}
		return prepared.bindings
	}

	got := []hq.PreviewPart{}
	for _, binding := range prepare(1, appHead) {
		got = append(got, binding.part)
		if binding.part.Part != "sitestage" {
			continue
		}
		port, _ := ops.PreferredHTTPPort(binding.stage.Ports)
		if binding.stage.ServiceStackTypeInfo.ServiceStackTypeVersionName != "bun@1.2" || !binding.http || !binding.stage.SubdomainAccess || port.Port != 3000 || !ops.IsHTTPPort(port) {
			t.Errorf("the new part's preview = %+v, http %v; want it typed bun@1.2 and serving HTTP on 3000 by its setup, public as its pool is", binding.stage, binding.http)
		}
	}
	want := []hq.PreviewPart{
		{Repo: "app", Part: "sitestage", Setup: "site", Role: topology.PreviewChanged},
		{Repo: "web", Part: "webstage", Setup: "web", Role: topology.PreviewCaller, Calls: []string{"sitestage"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("part set = %+v, want %+v", got, want)
	}
	for _, binding := range prepare(2, otherHead) {
		if binding.part.Part == "sitestage" {
			t.Errorf("another Draft's build holds the new part: %+v", binding.part)
		}
	}
}

// witness: internal/tools/review_build_run.go | } else if stage := r.stages[mark.Part]; stage != nil { → } else if stage := r.stages[mark.Part]; stage == nil {
func TestPreviewPlace_NPAddedPorts_ANewPartsRowTakesItsBindingsPorts(t *testing.T) {
	t.Parallel()
	site := hq.PreviewPart{Repo: "app", Part: "sitestage", Setup: "site", Role: topology.PreviewChanged}
	// The project runs no main's preview of the new part: its binding stands
	// in, serving HTTP on 3000 by its setup.
	added := &platform.ServiceStack{Name: "sitestage", Ports: []platform.Port{{Port: 3000, Protocol: "tcp", Scheme: "http"}}}
	r := previewRun{work: &previewWork{build: hq.PreviewBuild{Number: 4}}, subdomainHost: "1a2b.prg1.zerops.app",
		set: []hq.PreviewPart{site}, stages: map[string]*platform.ServiceStack{"sitestage": added},
		view: previewView{previews: []ops.PreviewService{{
			Service: platform.ServiceStack{Name: "sitestagepr4"}, Mark: topology.PreviewMark{Number: 4, Part: "sitestage", Role: topology.PreviewChanged},
		}}}}

	_, place := r.place()

	row := place.Rows["sitestage"]
	if row.Ports[3000] != 3000 || row.Addresses[3000] != ops.BuildSubdomainURL("sitestagepr4", r.subdomainHost, 3000) {
		t.Errorf("the new part's row = %+v, want its preview's address on the port its setup serves", row)
	}
}
