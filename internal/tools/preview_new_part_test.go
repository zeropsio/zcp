package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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
// witness: internal/tools/review_build_run.go | if !hasPreviewBuilds(repos[i].Repo) || repos[i].BuiltTree != "" { → if repos[i].BuiltTree != "" {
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
	if why, err := run.builtTrees(t.Context(), run.trees, result.Repos); why != "" || err != nil {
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

// RB-NOYAML — A code repository with no zerops.yaml builds no part, and the
// Finish names the tree of its head merged onto its main all the same. A
// change that removes the zerops.yaml its main has holds the pass back; a tree
// or a main HQ did not serve is still to be read.
// witness: internal/tools/review_build_run.go | return merged, nil → return merged[:0], nil
// witness: internal/tools/review_build_run.go | _ = main.Archive.Close() → _ = main; return merged, nil
// witness: internal/tools/review_build_run.go | s.app+"/"+repo, own.Main) → s.app+"/"+repo, own.Head)
func TestPreviewFinish_RBNoYaml_ARepositoryWithNoZeropsYamlHasABuiltTree(t *testing.T) {
	t.Parallel()
	build := hq.PreviewBuild{ID: "build-1", Repos: []hq.BuildRepo{{Repo: "code", Head: twoReposCodeHead}, {Repo: "web", Head: twoReposWebHead}}}
	none := fmt.Errorf("review source: %w", &ops.MissingDeployConfigError{Tree: twoReposWebTree})
	unanswered := &ops.PreviewFetchError{Err: errors.New("no answer")}
	for _, tc := range []struct {
		name         string
		merged, main ops.DeploySource
		tree, want   string
		unserved     bool
	}{
		{"neither has a zerops.yaml", reviewTestSource{err: none}, reviewTestSource{commit: twoReposWebMain, err: &ops.MissingDeployConfigError{Tree: twoReposWebMain}}, twoReposWebTree, "", false},
		{"the change removes it", reviewTestSource{err: none}, reviewTestSource{repository: "app/web", commit: twoReposWebMain, yaml: "zerops: []"}, "", "the change removes the zerops.yaml of the repository web", false},
		{"the merge was not served", reviewTestSource{err: unanswered}, reviewTestSource{err: none}, "", "", true},
		{"main was not served", reviewTestSource{err: none}, reviewTestSource{err: unanswered}, "", "", true},
	} {
		sources := previewSources{app: "app", repos: twoReposTaken, plain: tc.main, merged: map[string]ops.DeploySource{"web": tc.merged}}
		repos := previewFinishRepos(build)
		if got, err := sources.builtTrees(t.Context(), map[string]string{"code": twoReposCodeTree}, repos); got != tc.want || errors.Is(err, unanswered) != tc.unserved {
			t.Errorf("%s: %q, %v; want %q, still to be read %t", tc.name, got, err, tc.want, tc.unserved)
		}
		if repos[1].BuiltTree != tc.tree {
			t.Errorf("%s: built tree = %q, want %q", tc.name, repos[1].BuiltTree, tc.tree)
		}
	}
}

// pushAppBranch puts files on branch of the repository app, cut from main,
// as HQ.
func (f *fakeHQ) pushAppBranch(branch string, files map[string]string) string {
	f.t.Helper()
	return f.pushBranch("app", hqBase, branch, files)
}

// pushBranch puts files on branch of repo, cut from its branch base, as HQ.
func (f *fakeHQ) pushBranch(repo, base, branch string, files map[string]string) string {
	f.t.Helper()
	clone := filepath.Join(f.t.TempDir(), "branch")
	f.git(f.t.Context(), "", "clone", "-q", f.repoDir(f.appID, repo), clone)
	if base != hqBase {
		f.git(f.t.Context(), clone, "checkout", "-q", "--detach", "origin/"+base)
	}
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
	if out, err := f.lab.combined(f.t.Context(), "", append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "FAKE_HQ_AS_HQ=1"), "git", "-C", clone, "push", "-q", "origin", "HEAD:refs/heads/"+branch); err != nil {
		f.t.Fatalf("push %s: %v\n%s", branch, err, out)
	}
	return f.git(f.t.Context(), clone, "rev-parse", "HEAD")
}

// newPartPreviewLab is an application of two repositories: app, whose
// Draft #1 on add-site adds the part site (its pool sitepool runs, its
// stage sitestage does not), and #2 on fix-index changes app's code; and
// web, whose part webstage calls the site. sitePoolEnv is the new part's
// pool's own service variables, siteRun the run block of its stage setup.
// bunSiteRun is a dynamic stage setup's run block, serving HTTP on 3000.
const bunSiteRun = "      base: bun@1.2\n      ports:\n        - port: 3000\n          httpSupport: true\n      start: bun index.js\n"

// sitePairYAML is the zerops file the site's Draft writes: its pool's setup
// and its stage's, running run.
func sitePairYAML(run string) string {
	return "zerops:\n  - setup: sitepool\n    run:\n      start: zcp-devsup run\n  - setup: site\n    run:\n" + run
}

type newPartPreviewLab struct {
	appHead, otherHead, webMain string
	appMain                     string
	client                      *platform.Mock
	// land and push put files on app's main and on a branch cut from it.
	land func(files map[string]string) string
	push func(branch string, files map[string]string) string
	// pushTier puts the site's entry, holding vault, into the recipe's Mate
	// tier on a branch cut from its main.
	pushTier func(branch, vault string) string
	// resume prepares a build HQ already took, as a restarted zcp does.
	resume  func(build hq.PreviewBuild) (previewPrepared, error)
	prepare func(number int, repos []hq.BuildRepo, selection ...hq.PartRef) previewPrepared
}

func newNewPartPreviewLab(t *testing.T, sitePoolEnv []platform.ServiceEnvVar, siteRun string) newPartPreviewLab {
	t.Helper()
	return newNewPartPreviewLabAt(t, sitePoolEnv, siteRun, false)
}

// newNewPartPreviewLabAt is newNewPartPreviewLab; heldStage puts the site's
// stage setup on app's main already, as a person's code brought in holds it,
// and the Draft adds the pool's setup alone beside it.
func newNewPartPreviewLabAt(t *testing.T, sitePoolEnv []platform.ServiceEnvVar, siteRun string, heldStage bool) newPartPreviewLab {
	t.Helper()
	mainYAML := ""
	if heldStage {
		mainYAML = "zerops:\n  - setup: site\n    run:\n" + siteRun
	}
	return newNewPartPreviewLabWith(t, sitePoolEnv, siteRun, mainYAML, "")
}

// newNewPartPreviewLabWith is newNewPartPreviewLabAt whose app main holds
// mainYAML as its zerops file ("" none), and whose recipe's Mate tier carries
// the site with mainVault as its variables ("" no entry of it).
func newNewPartPreviewLabWith(t *testing.T, sitePoolEnv []platform.ServiceEnvVar, siteRun, mainYAML, mainVault string) newPartPreviewLab {
	t.Helper()
	f := newFakeHQ(t)
	lab := newHQLabWithHQ(t, f)
	repoURL := func(repo string) string { return f.url + "/git/" + labOrg + "/" + labApp + "/" + repo }
	appMain := map[string]string{"index.js": "console.log('app')\n"}
	if mainYAML != "" {
		appMain["zerops.yaml"] = mainYAML
	}
	f.landAs("app", "Ada", "ada@example.invalid", "The app", appMain)
	f.landAs("web", "Ada", "ada@example.invalid", "The web", map[string]string{
		"zerops.yaml":           "zerops:\n  - setup: webpool\n    run:\n      start: zcp-devsup run\n  - setup: web\n    run:\n      base: nodejs@22\n      start: node .\n      envVariables:\n        SITE_HOST: sitestage\n",
		".zcp/dev-servers.json": `{"version":1,"previewPortBase":4000,"siblingEnv":{"SITE_HOST":"sitepool"}}` + "\n",
	})
	// The recipe's Mate tier carries web alone: the Draft carries the new
	// part's setups, and no tier entry of it.
	mateTier := hq.RecipeTierPaths[hq.RecipeTierMate]
	tier := func(siteVault string) string {
		body := "services:\n" +
			"  - hostname: webpool\n    type: swarm@1\n    buildFromGit: " + repoURL("web") + "\n    zeropsSetup: webpool\n" +
			"  - hostname: webstage\n    type: nodejs@22\n    buildFromGit: " + repoURL("web") + "\n    zeropsSetup: web\n"
		if siteVault != "" {
			body += "  - hostname: sitestage\n    type: bun@1.2\n    buildFromGit: " + repoURL("app") + "\n    zeropsSetup: site\n    vault:\n" + siteVault
		}
		return body
	}
	// Stage and Production give the part values of their own, which no
	// Preview may read.
	recipeFiles := func(siteVault string) map[string]string {
		return map[string]string{mateTier: tier(siteVault),
			hq.RecipeTierPaths[hq.RecipeTierStage]:      tier("      ONLY_ON_STAGE: stage-value\n"),
			hq.RecipeTierPaths[hq.RecipeTierProduction]: tier("      ONLY_ON_PRODUCTION: production-value\n")}
	}
	f.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "The recipe", recipeFiles(mainVault))
	appHead := f.pushAppBranch("add-site", map[string]string{
		"zerops.yaml":           sitePairYAML(siteRun),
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
	}).WithServiceEnv("svc-sitepool", sitePoolEnv)
	d := devGitDeps{client: client, stateDir: lab.stateDir, httpClient: f.client(), rt: lab.rt}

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
	hqc, err := hq.Open(f.client(), hqIdentity(lab.rt))
	if err != nil {
		t.Fatal(err)
	}
	return newPartPreviewLab{appHead: appHead, otherHead: otherHead, webMain: *head("web"), appMain: *head("app"), client: client,
		land: func(files map[string]string) string {
			f.landAs("app", "Ada", "ada@example.invalid", "Another change", files)
			return *head("app")
		}, push: f.pushAppBranch,
		pushTier: func(branch, vault string) string {
			return f.pushBranch(hq.RecipeRepo, hqBase, branch, recipeFiles(vault))
		},
		resume: func(build hq.PreviewBuild) (previewPrepared, error) {
			return preparePreviewBuild(t.Context(), d, hqc, previewWork{app: labApp, build: build, read: func() hq.MateRead { return read }})
		}, prepare: func(number int, repos []hq.BuildRepo, selection ...hq.PartRef) previewPrepared {
			t.Helper()
			build := hq.PreviewBuild{ID: "build-" + strconv.Itoa(number), Number: number, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildQueued,
				Repos: repos, Selection: selection}
			prepared, err := preparePreviewBuild(t.Context(), d, hqc, previewWork{app: labApp, build: build, read: func() hq.MateRead { return read }})
			if err != nil {
				t.Fatalf("prepare build #%d: %v", number, err)
			}
			return prepared
		}}
}

// NP-NEW-PART — An Accept of a Draft that adds a part builds the part's
// preview, typed and served by its setup on the Draft's head, though the
// project has no main's preview of it and the recipe repository's tiers carry
// none of it; a part of another repository that calls the new part comes as
// its caller, and another Draft of the repository leaves the part out.
// witness: internal/tools/review_build_take.go | if standIn := standIns[part.Part]; err != nil && standIn.stage != nil { → if standIn := standIns[part.Part]; false && err != nil && standIn.stage != nil {
// witness: internal/tools/review_build_take.go | return previewStandIn{out: "another Draft adds it, and it runs no preview yet"}, nil → return previewStandIn{}, nil
// witness: internal/ops/preview_service.go | declared.Scheme = httpScheme → declared.Scheme = "tcp"
func TestPreviewTake_NPNewPart_AcceptBuildsTheNewPartsPreviewAndItsCallers(t *testing.T) {
	t.Parallel()
	lab := newNewPartPreviewLab(t, nil, bunSiteRun)
	prepare := func(number int, appHead string) []previewBinding {
		return lab.prepare(number, []hq.BuildRepo{{Repo: "app", Head: appHead}}).bindings
	}
	appHead, otherHead := lab.appHead, lab.otherHead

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

// witness: internal/tools/review_build_run.go | if stage := r.stages[mark.Part]; stage != nil { → if stage := r.stages[mark.Part]; stage == nil {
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

// witness: internal/tools/review_build_take.go | if unborn && !in.Changed(ref) { → if unborn && false && !in.Changed(ref) {
// witness: internal/tools/review_build_take.go | in.Added = append(in.Added, hq.PartRef{Repo: part.Repo, Part: part.Part}) → in.Added = in.Added[:len(in.Added)]
func TestPreviewTake_NPUnbuilt_ANewPartPointsAtNothingOutsideItsDraft(t *testing.T) {
	t.Parallel()
	// The new part's pool names web's stage in a variable of its own: the
	// part calls web.
	lab := newNewPartPreviewLab(t, []platform.ServiceEnvVar{{ID: "env-1", Key: "API_URL", Content: "http://webstage:3000"}}, bunSiteRun)

	// A change of web: the site is no caller of it, as it runs no stage.
	web := lab.prepare(3, []hq.BuildRepo{{Repo: "web", Head: lab.webMain}})
	for _, binding := range web.bindings {
		if binding.part.Part == "sitestage" {
			t.Errorf("a change of web builds the new part another Draft adds: %+v", binding.part)
		}
	}
	if !slices.ContainsFunc(web.unwired, func(line string) bool {
		return strings.Contains(line, "part sitestage of repository app points at nothing in this build")
	}) {
		t.Errorf("unwired = %q, want the new part named as pointing at nothing", web.unwired)
	}

	// The Draft's own build, its Mate stating web's part alone: the part
	// it adds is still one it changes.
	own := lab.prepare(1, []hq.BuildRepo{{Repo: "app", Head: lab.appHead}, {Repo: "web", Head: lab.webMain}}, hq.PartRef{Repo: "web", Part: "webstage"})
	i := slices.IndexFunc(own.bindings, func(b previewBinding) bool { return b.part.Part == "sitestage" })
	if i < 0 || own.bindings[i].part.Role != topology.PreviewChanged {
		t.Fatalf("the Draft's build = %+v, want the part it adds built as changed", own.bindings)
	}
}

// TestPreviewTake_NPPortsBuilt_TheBuildCarriesTheAddedSetupsPorts: the
// Draft's build of a part it adds carries the ports ops.SetupPorts
// names for the setup the change adds (the runtimes: NP-IMPLICIT-PORT).
// witness: internal/tools/review_build_take.go | ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: setup.Run.Base}, Ports: ops.SetupPorts(*setup, setup.Run.Base)}, → ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: setup.Run.Base}},
func TestPreviewTake_NPPortsBuilt_TheBuildCarriesTheAddedSetupsPorts(t *testing.T) {
	t.Parallel()
	lab := newNewPartPreviewLab(t, nil, "      base: static\n")
	prepared := lab.prepare(1, []hq.BuildRepo{{Repo: "app", Head: lab.appHead}})
	i := slices.IndexFunc(prepared.bindings, func(b previewBinding) bool { return b.part.Part == "sitestage" })
	if i < 0 {
		t.Fatalf("the Draft's build = %+v, want the part it adds", prepared.bindings)
	}
	if port, _ := ops.PreferredHTTPPort(prepared.bindings[i].stage.Ports); port.Port != 80 || !ops.IsHTTPPort(port) {
		t.Errorf("the new static part's preview ports = %+v, want HTTP on the platform's port 80", prepared.bindings[i].stage.Ports)
	}
}

// witness: internal/ops/preview_service.go | implicit := IsImplicitWebServerType(cmpOr(strings.TrimSpace(setup.Run.Base), serviceType)) → implicit := false
// witness: internal/ops/preview_service.go | implicit := IsImplicitWebServerType(cmpOr(strings.TrimSpace(setup.Run.Base), serviceType)) → implicit := true
// witness: internal/ops/preview_service.go | implicit := IsImplicitWebServerType(cmpOr(strings.TrimSpace(setup.Run.Base), serviceType)) → implicit := IsImplicitWebServerType(setup.Run.Base)
// witness: internal/ops/preview_service.go | if implicit && port.Port == 80 { → if false {
func TestNewPartPreviewPorts_NPImplicitPort_TheRuntimeDecidesThePlatformsPort(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		run     string
		service string
		port80  bool
	}{
		// A static, nginx or PHP runtime serves on the platform's port
		// with no port declared.
		{"      base: static\n", "", true},
		{"      base: nginx@1.22\n", "", true},
		{"      base: php-nginx@8.4\n", "", true},
		{"      base: php-apache@8.3\n", "", true},
		// Whatever it declares: 80 comes first, and a declared 80 is not
		// listed twice.
		{"      base: php-nginx@8.4\n      ports:\n        - port: 8080\n          httpSupport: true\n        - port: 80\n          httpSupport: true\n", "", true},
		// A dynamic runtime serves on what it declares: none, no HTTP.
		{"      base: bun@1.2\n      start: bun worker.js\n", "", false},
		// A setup that names no base runs on its service's type.
		{"      documentRoot: public\n", "php-nginx@8.4", true},
		{"      start: node worker.js\n", "nodejs@24", false},
		{"      base: bun@1.2\n      start: bun worker.js\n", "php-nginx@8.4", false},
	} {
		doc, err := ops.ParseZeropsYmlContent([]byte("zerops:\n  - setup: site\n    run:\n"+c.run), "")
		if err != nil {
			t.Fatalf("%q: %v", c.run, err)
		}
		ports := ops.SetupPorts(*doc.FindEntry("site"), c.service)
		port, _ := ops.PreferredHTTPPort(ports)
		if served := port.Port == 80 && ops.IsHTTPPort(port); served != c.port80 {
			t.Errorf("%q on %q: the new part's preview ports = %+v, want HTTP on the platform's port 80: %v", c.run, c.service, ports, c.port80)
		}
		if n := len(slices.DeleteFunc(slices.Clone(ports), func(p platform.Port) bool { return p.Port != 80 })); n > 1 {
			t.Errorf("%q: the new part's preview lists port 80 %d times: %+v", c.run, n, ports)
		}
	}
}

// witness: internal/tools/review_build_take.go | if standIns, err = previewStandIns(ctx, prepared.values, work.app, parts, metas, services, build.Repos); err != nil { → if standIns, err = nil, nil; err != nil {
// witness: internal/tools/review_build_take.go | return nil, fmt.Errorf("find the main's preview %s: %w", part.Part, err) → continue
func TestPreviewTake_NPResumed_ATakenBuildKeepsEveryPartItTook(t *testing.T) {
	t.Parallel()
	lab := newNewPartPreviewLab(t, nil, bunSiteRun)
	taken := hq.PreviewBuild{ID: "build-1", Number: 1, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildBuilding,
		Repos: []hq.BuildRepo{{Repo: "app", Head: lab.appHead, Main: lab.appMain}},
		Parts: []hq.PreviewBuildPart{
			{PreviewPart: hq.PreviewPart{Repo: "app", Part: "sitestage", Setup: "site", Role: topology.PreviewChanged}},
			{PreviewPart: hq.PreviewPart{Repo: "web", Part: "webstage", Setup: "web", Role: topology.PreviewCaller, Calls: []string{"sitestage"}}},
		}}

	// zcp restarts while HQ holds the build taken: the part the Draft adds
	// stands in again.
	resumed, err := lab.resume(taken)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	i := slices.IndexFunc(resumed.bindings, func(b previewBinding) bool { return b.part.Part == "sitestage" })
	if len(resumed.bindings) != 2 || i < 0 || resumed.bindings[i].stage.ServiceStackTypeInfo.ServiceStackTypeVersionName != "bun@1.2" {
		t.Fatalf("the resumed build = %+v, want both taken parts, the new one standing in", resumed.bindings)
	}

	// The caller's stage is deleted while its pool runs: the read fails,
	// never a build that finishes without a part it took.
	sitePool := liveRuntime("svc-sitepool", "sitepool", "swarm@1")
	sitePool.SubdomainAccess = true
	lab.client.WithServices([]platform.ServiceStack{sitePool, liveRuntime("svc-webpool", "webpool", "swarm@1")})
	if _, err := lab.resume(taken); err == nil || !strings.Contains(err.Error(), "find the main's preview webstage") {
		t.Errorf("resume without webstage = %v, want the taken caller's missing preview to fail the read", err)
	}
}

// NP-HELD-STAGE — A Draft that adds a part whose stage setup main holds
// already (a person's code brought in, beside which zcp adds the pool's setup
// alone) builds the part's preview on Accept from that setup, whatever parts
// its Mate stated, and so does a change of the repository beside that Draft:
// the project runs no stage of it until the merge.
// witness: internal/tools/review_build_take.go | !reflect.DeepEqual(setupIn(ran, poolSetup), setupIn(main, poolSetup)) → false
func TestPreviewTake_NPHeldStage_AStageSetupMainHoldsStandsInWhileTheDraftAddsItsPool(t *testing.T) {
	t.Parallel()
	lab := newNewPartPreviewLabAt(t, nil, bunSiteRun, true)
	bindings := lab.prepare(1, []hq.BuildRepo{{Repo: "app", Head: lab.appHead, Main: lab.appMain}, {Repo: "web", Head: lab.webMain}},
		hq.PartRef{Repo: "web", Part: "webstage"}).bindings
	i := slices.IndexFunc(bindings, func(b previewBinding) bool { return b.part.Part == "sitestage" })
	if i < 0 || bindings[i].stage.ServiceStackTypeInfo.ServiceStackTypeVersionName != "bun@1.2" || !bindings[i].http {
		t.Fatalf("bindings = %+v, want the part the Draft adds standing in by the stage setup main holds", bindings)
	}
	beside, err := lab.resume(hq.PreviewBuild{ID: "build-2", Number: 2, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildBuilding,
		Repos: []hq.BuildRepo{{Repo: "app", Head: lab.otherHead, Main: lab.appMain}},
		Parts: []hq.PreviewBuildPart{{PreviewPart: hq.PreviewPart{Repo: "app", Part: "sitestage", Setup: "site", Role: topology.PreviewChanged}}}})
	if err != nil || len(beside.bindings) != 1 || beside.bindings[0].stage.ServiceStackTypeInfo.ServiceStackTypeVersionName != "bun@1.2" {
		t.Errorf("a build of a head lacking the pool's setup = %+v, %v; want the stage setup main holds standing in", beside.bindings, err)
	}
}

// NP-REPAIRED-PAIR — A Draft that repairs the pair main holds broken (a
// zerops file that does not parse, or a pool setup a pool cannot run: the
// agent's fix on the Draft, B-10) builds the part's preview on Accept from
// the Draft's head, as for a part whose both setups the Draft adds: main's
// broken pair is no main's preview, and the project runs no stage of it
// until the merge.
// witness: internal/tools/review_build_take.go | if err != nil && !errors.As(err, new(*ops.InvalidZeropsYmlError)) { → if err != nil {
// witness: internal/tools/review_build_take.go | case setup == nil && onMain != nil: → case onMain != nil:
func TestPreviewTake_NPRepairedPair_ADraftRepairingMainsPairStandsInFromItsHead(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, tt := range []struct{ name, mainYAML string }{
		{name: "unparsed", mainYAML: "zerops:\n  - setup: site\n    build:\n      buildCommands: [true]\n     deployFiles: ./\n"},
		{name: "pool without its ports", mainYAML: "zerops:\n  - setup: sitepool\n    run:\n      start: bun index.js\n  - setup: site\n    run:\n" + bunSiteRun},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newNewPartPreviewLabWith(t, nil, bunSiteRun, tt.mainYAML, "")
			bindings := lab.prepare(1, []hq.BuildRepo{{Repo: "app", Head: lab.appHead, Main: lab.appMain}}).bindings
			i := slices.IndexFunc(bindings, func(b previewBinding) bool { return b.part.Part == "sitestage" })
			if i < 0 || bindings[i].stage.ServiceStackTypeInfo.ServiceStackTypeVersionName != "bun@1.2" || !bindings[i].http {
				t.Fatalf("bindings = %+v, want the part the repairing Draft adds standing in by its head's stage setup", bindings)
			}
		})
	}
}

// NP-UNBORN-STAGE — A part whose setups main holds and whose stage the project
// does not run builds its preview from the setup its copy runs, whichever
// change put the setups on main.
// witness: internal/tools/review_build_take.go | case setup == nil: → case setup == nil || onMain != nil:
// witness: internal/tools/review_build_take.go | case setup == nil && onMain != nil: → case false:
// witness: internal/tools/review_build_take.go | if err == nil && body == "" { → if err == nil && body == "" && false {
// witness: internal/tools/review_build_take.go | changes := !reflect.DeepEqual(setup, onMain) || → changes := setup != nil ||
func TestPreviewTake_NPUnbornStage_ThePartIsBuiltFromTheSetupItsCopyRuns(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	site := func(bindings []previewBinding) *platform.ServiceStack {
		if i := slices.IndexFunc(bindings, func(b previewBinding) bool { return b.part.Part == "sitestage" }); i >= 0 {
			return bindings[i].stage
		}
		return nil
	}
	said := func(prepared previewPrepared, why string) bool {
		return slices.Contains(prepared.unwired, "part sitestage of repository app points at nothing in this build: "+why)
	}
	for _, tt := range []struct {
		name, main string
		check      func(t *testing.T, lab newPartPreviewLab)
	}{
		{"main holds the pair and the change touches the part", sitePairYAML(bunSiteRun), func(t *testing.T, lab newPartPreviewLab) {
			t.Helper()
			for number, head := range map[int]string{1: lab.appHead, 2: lab.otherHead} {
				stage := site(lab.prepare(number, []hq.BuildRepo{{Repo: "app", Head: head}}).bindings)
				if stage == nil || stage.ServiceStackTypeInfo.ServiceStackTypeVersionName != "bun@1.2" {
					t.Errorf("change #%d builds the site as %+v, want its setup standing in", number, stage)
				}
			}
		}},
		{"main holds the pair and the change states another part", sitePairYAML(bunSiteRun), func(t *testing.T, lab newPartPreviewLab) {
			t.Helper()
			prepared := lab.prepare(2, []hq.BuildRepo{{Repo: "app", Head: lab.otherHead}, {Repo: "web", Head: lab.webMain}}, hq.PartRef{Repo: "web", Part: "webstage"})
			if site(prepared.bindings) != nil || !said(prepared, "its pool runs and no stage of it does") {
				t.Errorf("bindings = %+v, unwired = %q; want the site left out and said", prepared.bindings, prepared.unwired)
			}
		}},
		{"main's pair has no type and the change leaves it alone", sitePairYAML("      start: node .\n"), func(t *testing.T, lab newPartPreviewLab) {
			t.Helper()
			prepared := lab.prepare(2, []hq.BuildRepo{{Repo: "app", Head: lab.otherHead}, {Repo: "web", Head: lab.webMain}}, hq.PartRef{Repo: "web", Part: "webstage"})
			if site(prepared.bindings) != nil || !said(prepared, "main's setup \"site\" names no run.base, so nothing types it") {
				t.Errorf("bindings = %+v, unwired = %q; want the site left out and said", prepared.bindings, prepared.unwired)
			}
		}},
		{"the change takes the part out", sitePairYAML(bunSiteRun), func(t *testing.T, lab newPartPreviewLab) {
			t.Helper()
			head := lab.push("drop-site", map[string]string{"zerops.yaml": "zerops:\n  - setup: jobs\n    run:\n      base: bun@1.2\n"})
			prepared := lab.prepare(1, []hq.BuildRepo{{Repo: "app", Head: head}})
			if site(prepared.bindings) != nil || !said(prepared, "the change takes it out") {
				t.Errorf("bindings = %+v, unwired = %q; want the site left out and said", prepared.bindings, prepared.unwired)
			}
		}},
		{"the change does not merge", "", func(t *testing.T, lab newPartPreviewLab) {
			t.Helper()
			main := lab.land(map[string]string{"zerops.yaml": sitePairYAML("      base: static\n")})
			prepared, err := lab.resume(hq.PreviewBuild{ID: "build-1", Number: 1, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildBuilding,
				Repos: []hq.BuildRepo{{Repo: "app", Head: lab.appHead, Main: main}},
				Parts: []hq.PreviewBuildPart{{PreviewPart: hq.PreviewPart{Repo: "app", Part: "sitestage", Setup: "site", Role: topology.PreviewChanged}}}})
			if stage := site(prepared.bindings); err != nil || stage == nil || stage.ServiceStackTypeInfo.ServiceStackTypeVersionName != "bun@1.2" {
				t.Errorf("the site = %+v, %v; want its head's setup standing in, so the run names the conflict", stage, err)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.check(t, newNewPartPreviewLabWith(t, nil, bunSiteRun, tt.main, ""))
		})
	}
}

// NP-BORN-VALUES — A part standing in for a main's preview the project does
// not run yet is built with the variables its merge gives that service: the
// Mate tier's entry's at the change's head of the recipe repository, else at
// its main, a secret drawn anew the pool's where the pool holds it and drawn
// for it where not, one still to be set none; a value among them that points
// at another part makes it a call. Stage's and Production's tiers are never
// read.
// witness: internal/tools/review_build_values.go | case p.standsIn[part]: → case false && p.standsIn[part]:
// witness: internal/tools/review_build_values.go | range []string{recipe.Head, recipe.Main} { → range []string{recipe.Main} {
// witness: internal/tools/review_build_values.go | range []string{recipe.Head, recipe.Main} { → range []string{recipe.Head} {
// witness: internal/tools/review_build_values.go | hq.RecipeTierPaths[hq.RecipeTierMate] → hq.RecipeTierPaths[hq.RecipeTierStage]
// witness: internal/tools/review_build_values.go | if p.standsIn[part] { → if false && p.standsIn[part] {
// witness: internal/tools/review_build_values.go | values.Values[part.Part+" vault "+key] = value → _, _ = key, value
func TestPreviewTake_NPBornValues_AStandInHasTheVariablesItsMergeGivesIt(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	const vault = "      API_URL: http://webstage:3000\n      SESSION_SECRET: <@generateRandomString(<32>)>\n      MAIL_KEY: {value: \"\", sensitive: true}\n"
	poolSecret := []platform.ServiceEnvVar{{Key: "SESSION_SECRET", Content: platform.MaskedEnvValue, Sensitive: true}}
	for _, tt := range []struct {
		name, mainVault, headVault string
		pool                       []platform.ServiceEnvVar
	}{
		{"the change's own entry", "", vault, poolSecret},
		{"the change's entry over main's", "      API_URL: http://old:3000\n", vault, nil},
		{"main's entry, the change's recipe older than it", vault, "", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newNewPartPreviewLabWith(t, tt.pool, bunSiteRun, "", tt.mainVault)
			repos := []hq.BuildRepo{{Repo: "app", Head: lab.appHead}}
			if tt.headVault != "" {
				repos = append(repos, hq.BuildRepo{Repo: hq.RecipeRepo, Head: lab.pushTier("add-site", tt.headVault)})
			}
			prepared := lab.prepare(1, repos)
			i := slices.IndexFunc(prepared.bindings, func(b previewBinding) bool { return b.part.Part == "sitestage" })
			if i < 0 || !slices.Contains(prepared.bindings[i].part.Calls, "webstage") {
				t.Fatalf("bindings = %+v, want the site calling webstage, as its API_URL says", prepared.bindings)
			}
			repos[0].Main = lab.appMain
			run := previewRun{work: &previewWork{build: hq.PreviewBuild{Number: 1}}, previewSources: previewSources{app: labApp, repos: repos}, values: prepared.values}

			got, err := run.vault(t.Context(), prepared.bindings[i])

			held := map[string]ops.PreviewVaultValue{}
			for _, value := range got {
				held[value.Key] = value
			}
			secret := held["SESSION_SECRET"]
			drawn := len(secret.Value) == 32 && secret.Drawn && !secret.Shared
			if tt.pool != nil {
				drawn = secret.Value == "${sitepool_SESSION_SECRET}" && secret.Shared
			}
			if err != nil || len(held) != 2 || held["API_URL"].Value != "http://webstage:3000" || !drawn || !secret.Sensitive {
				t.Errorf("the site's variables = %+v, %v; want its entry's address and a hidden secret, and none still to be set", got, err)
			}
		})
	}
}

// NP-BORN-CALLS — A part standing in for a main's preview the project does not
// run yet gets the calls its dev pool's setup declares, with the recipe holding
// no entry of it, and a project's variable that points at a part of the change
// reaches its preview as that part's preview; a name the stage's setup declares
// itself stays the setup's.
// witness: internal/tools/review_build_run.go | 		vault = append(vault, calls...) → 		_ = calls
// witness: internal/tools/review_build_run.go | return append(vault, shared...), err → return append(vault, shared[:0]...), err
// witness: internal/tools/stage_calls.go | return value, value != row.Content → return value, true
// witness: internal/tools/stage_calls.go | moved && !given[row.Key] { → moved {
// witness: internal/tools/stage_calls.go | moved && !row.Sensitive { → moved && false {
func TestPreviewVault_NPBornCalls_AStandInHasTheCallsItsPoolDeclares(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	const body = "zerops:\n  - setup: sitepool\n    run:\n      envVariables:\n        API_URL: http://webstage:3000\n      start: zcp-devsup run\n  - setup: site\n    run:\n" + bunSiteRun
	for _, tt := range []struct {
		name, setup string // setup: the lines of setup site's run.envVariables
		want        map[string]string
	}{
		{"nothing else names the part", "", map[string]string{"API_URL": "http://webc1:3000", "WEB_ADDRESS": "http://webc1:3000"}},
		{"the stage's setup declares the project's name", "        WEB_ADDRESS: https://example.com\n", map[string]string{"API_URL": "http://webc1:3000"}},
		{"the stage's setup reads the project's value", "        API_URL: ${WEB_ADDRESS}\n", map[string]string{"WEB_ADDRESS": "http://webc1:3000"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newNewPartPreviewLab(t, nil, bunSiteRun)
			lab.client.WithProjectEnv([]platform.ProjectEnvVar{{Key: "WEB_ADDRESS", Content: "http://webstage:3000"}, {Key: "MODE", Content: "demo"}})
			yaml := body
			if tt.setup != "" {
				yaml += "      envVariables:\n" + tt.setup
			}
			repos := []hq.BuildRepo{{Repo: "app", Head: lab.push("calls", map[string]string{"zerops.yaml": yaml})}}
			prepared := lab.prepare(1, repos)
			i := slices.IndexFunc(prepared.bindings, func(b previewBinding) bool { return b.part.Part == "sitestage" })
			if i < 0 {
				t.Fatalf("bindings = %+v, want the site", prepared.bindings)
			}
			repos[0].Main = lab.appMain
			web := hq.PreviewPart{Repo: "web", Part: "webstage", Setup: "web", Role: topology.PreviewCaller}
			run := previewRun{work: &previewWork{build: hq.PreviewBuild{Number: 1}}, previewSources: previewSources{app: labApp, repos: repos}, values: prepared.values,
				set: []hq.PreviewPart{web}, view: previewView{previews: []ops.PreviewService{{
					Service: platform.ServiceStack{Name: "webc1"}, Mark: topology.PreviewMark{Number: 1, Part: "webstage", Role: topology.PreviewCaller},
				}}}}

			got, err := run.vault(t.Context(), prepared.bindings[i])

			held := map[string]string{}
			for _, value := range got {
				held[value.Key] = value.Value
			}
			if err != nil || !maps.Equal(held, tt.want) {
				t.Errorf("the site's variables = %v, %v; want %v", held, err, tt.want)
			}
			// A build reads the project's name plain, whatever the service holds.
			shared, err := run.sharedInBuild(t.Context())
			if want := map[string]string{"WEB_ADDRESS": "http://webc1:3000"}; err != nil || !maps.Equal(shared, want) {
				t.Errorf("the site's build is given %v, %v; want %v", shared, err, want)
			}
		})
	}
}
