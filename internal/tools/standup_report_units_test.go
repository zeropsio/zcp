package tools

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/standup_report.go | if containers == 0 && pools > 0 { → if containers != 0 && pools > 0 {
// witness: internal/tools/standup_report.go | switch part.services[host] { → switch pooled.parts[0].services[host] {
func TestStandupReport_SRPooled_SaysTheRowsNotThePairs(t *testing.T) {
	t.Parallel()
	pool := &standupPair{pair: workflow.MateTierPair{DevPool: true,
		Dev:    workflow.MateTierRuntime{Hostname: "hellopool", Setup: "hellopool"},
		Stages: []workflow.MateTierRuntime{{Hostname: "hellostage", Setup: "hello"}},
	}}
	stage := workflow.MateTierRuntime{Hostname: "webstage", Setup: "web"}
	container := &standupPair{pair: workflow.MateTierPair{Dev: workflow.MateTierRuntime{Hostname: "webdev"}, Stages: []workflow.MateTierRuntime{stage}},
		devDeploy: &standupDeploy{Status: standupDeployed}, stages: []*standupStage{{rt: stage, deploy: &standupDeploy{Status: standupDeployed}}}}
	pooled := pooledOutcome{verdict: mate.StandupVerdict{Headline: mate.HeadlineFailed, Rows: []mate.StandupRow{
		{Hostname: "hellopool", Kind: mate.RowPool, State: mate.RowFailed, Class: platform.ClassRefused, Cause: "pool build.base refused", Commit: "2345678901234", ProcessID: "process-1", AppVersionID: "version-1"},
		{Hostname: "hellostage", Kind: mate.RowStage, State: mate.RowFailed, Class: platform.ClassRefused, Cause: "stage build.base refused"},
		{Hostname: "otherstage", Kind: mate.RowStage, State: mate.RowDone},
	}}, parts: []pairOutcome{
		{repository: "a/repo", pool: "hellopool", commit: "2345678901234", services: map[string]serviceBuild{"hellopool": buildAsked}},
		{repository: "a/repo", pool: "otherpool", commit: "1234567890123", services: map[string]serviceBuild{"otherstage": buildOvertaken}},
	}}
	for _, tc := range []struct {
		name   string
		pairs  []*standupPair
		want   []string
		absent string
	}{
		{"pooled", []*standupPair{pool}, []string{"verdict is failed", "hellopool failed (refused): pool build.base refused", "hellostage failed (refused): stage build.base refused", "zcp asked Zerops to build hellopool at 234567890123. otherpool's part read a/repo's main at 123456789012. otherstage keeps the version that went live"}, "pairs stand"},
		{"mixed", []*standupPair{pool, container}, []string{"1 of 1 pairs stand"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			message := buildStandupResponse(standupSource{}, tc.pairs, nil, pooled).Message
			for _, want := range tc.want {
				if !strings.Contains(message, want) {
					t.Errorf("message %q lacks %q", message, want)
				}
			}
			for _, absent := range []string{tc.absent, "process-1", "version-1"} {
				if absent != "" && strings.Contains(message, absent) {
					t.Errorf("message %q contains %q", message, absent)
				}
			}
		})
	}
}

// witness: internal/tools/standup_report.go | standupDraftReady = "Once the draft is ready, tell the person they can open it in Mate." → standupDraftReady = "Tell the person the setup is ready immediately."
func TestStandupReport_SRTerms_SeparatesPreviewAndStage(t *testing.T) {
	t.Parallel()
	stage := workflow.MateTierRuntime{Hostname: "webstage", Setup: "web"}
	deployed := &standupDeploy{Status: standupDeployed, URL: "https://stage.example"}
	pair := &standupPair{pair: workflow.MateTierPair{Dev: workflow.MateTierRuntime{Hostname: "webdev"}, Stages: []workflow.MateTierRuntime{stage}},
		devDeploy: &standupDeploy{Status: standupDeployed}, stages: []*standupStage{{rt: stage, deploy: deployed}}}
	for _, tc := range []struct {
		name string
		text string
		want []string
	}{
		{"classic ready", buildStandupResponse(standupSource{}, []*standupPair{pair}, nil, pooledOutcome{}).Next, []string{"each part's stage run main", "Once the draft is ready"}},
		{"stages queued", standupDevelopmentNext, []string{"each part's stage from main", "Once the draft is ready"}},
		{"pooled built", standupPooledNext(pooledOutcome{verdict: mate.StandupVerdict{Headline: mate.HeadlineDone}}), []string{"each verdict row names the commit it runs", "draft in Mate"}},
		{"pooled stage not built", standupPooledNext(pooledOutcome{verdict: mate.StandupVerdict{Headline: mate.HeadlineReady}}), []string{"a stage is not built", "draft in Mate"}},
		{"pooled failed", standupPooledNext(pooledOutcome{verdict: mate.StandupVerdict{Headline: mate.HeadlineFailed}}), []string{"verdict row names its state"}},
		{"stage service", standupStageService(pair, pair.stages[0]).Next, []string{"part's stage running main", "https://stage.example"}},
		{"pooled plan", pooledPlanStoodLine(mate.HeadlineReady, nil, nil), []string{"stage that is not built"}},
		{"pooled plan on a Draft", pooledPlanStoodLine(mate.HeadlineReady, nil, &planDraft{repository: "app", branch: "add-site"}), []string{"stage that is not built", "draft in Mate"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, want := range tc.want {
				if !strings.Contains(tc.text, want) {
					t.Errorf("report %q lacks %q", tc.text, want)
				}
			}
			for _, wrong := range []string{"this Mate's preview", "part has no preview", "preview of main"} {
				if strings.Contains(tc.text, wrong) {
					t.Errorf("report %q contains %q", tc.text, wrong)
				}
			}
		})
	}
}

// witness: internal/tools/pooled_part.go | failure.Diagnostic = strings.Join(diagnostics, "\n") → failure.Message += strings.Join(diagnostics, "\n")
func TestPooledPlan_SRPlanDiagnostic_FailedStage_KeepsEvidenceBesideMessage(t *testing.T) {
	t.Parallel()
	const (
		cause  = "The stage ran out of memory while starting."
		detail = "runtime log: OOM Alert"
	)
	for _, tc := range []struct {
		name, detail string
	}{
		{name: "with log evidence", detail: detail},
		{name: "without log evidence"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			report := standupResponse{StandUp: standupFailed, Services: []standupService{{
				Hostname: "appstage",
				Verdict: &mate.StandupRow{
					Hostname: "appstage", Kind: mate.RowStage, State: mate.RowFailed, Class: platform.ClassFailed,
					AppVersionID: "version-id", Cause: cause, Detail: tc.detail,
				},
			}}}
			failed := pooledPlanFailed(report)
			if !strings.Contains(failed.Message, cause) || strings.Contains(failed.Message, detail) || strings.Contains(failed.Message, "version-id") {
				t.Errorf("message %q should carry the person's explanation", failed.Message)
			}
			if tc.detail != "" && !strings.Contains(failed.Diagnostic, tc.detail) {
				t.Errorf("diagnostic %q lost the evidence %q", failed.Diagnostic, tc.detail)
			}
			if tc.detail == "" && failed.Diagnostic != "" {
				t.Errorf("diagnostic = %q with no evidence", failed.Diagnostic)
			}
		})
	}
}

// SR-NO-RECIPE — An application whose recipe repository has no main has no
// recipe at all: the stand-up says so and sends the agent to the bootstrap,
// never "not merged yet"; a recipe repository the state does not list, or
// one with a main, keeps the recipe's own refusal.
// witness: internal/tools/standup.go | return r.MainHead != nil → return true
func TestStandupReport_SRNoRecipe_AnApplicationWithoutARecipe(t *testing.T) {
	t.Parallel()
	head := "abc123"
	tests := []struct {
		name  string
		repos []hq.MateRepo
		want  bool
	}{
		{"recipe repository with no main", []hq.MateRepo{{Name: "group"}, {Name: "docs", MainHead: &head}}, false},
		{"recipe repository with a main", []hq.MateRepo{{Name: "group", MainHead: &head}}, true},
		{"not listed", []hq.MateRepo{{Name: "docs", MainHead: &head}}, true},
		{"none listed", nil, true},
	}
	for _, tt := range tests {
		if got := repoHasMain(tt.repos, "group"); got != tt.want {
			t.Errorf("%s: repoHasMain = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// SR-RECIPE-WAY — the way on depends on what the Mate holds: with no pair set
// up there is nothing to compose a recipe from and the bootstrap sets the
// parts up; with a pair wired to HQ, the recipe is composed from main and a
// bootstrap would set up a part the Mate has, so the words send the agent to
// the recipe instead.
// witness: internal/tools/hq_recipe.go | return m != nil && m.IsComplete() && hqPairWired(m) → return false
func TestStandupReport_SRRecipeWay_TheWayOnByWhatTheMateHolds(t *testing.T) {
	t.Parallel()
	if got := noRecipeSuggestion(t.TempDir()); !strings.Contains(got, "workflow=\"bootstrap\"") {
		t.Errorf("a Mate with no part: %q should send the agent to the bootstrap", got)
	}
	wired := t.TempDir()
	writeHQWiredPairMeta(t, wired)
	got := noRecipeSuggestion(wired)
	if strings.Contains(got, "workflow=\"bootstrap\"") || !strings.Contains(got, "action=\"group-recipe\"") {
		t.Errorf("a Mate with a wired part: %q should send the agent to the recipe, not a bootstrap", got)
	}
}

// witness: internal/tools/standup_report.go | return fmt.Sprintf("Draft's branch %q", p.draft) → return hqBase
// witness: internal/tools/standup_report.go | if part.draft != "" { → if part.draft == "" {
func TestStandupReport_SRDraft_ADraftsBuildNamesTheDraftsBranch(t *testing.T) {
	t.Parallel()
	const repo, head, built = "app1/app", "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	for _, tt := range []struct {
		name, got string
		want      []string
	}{
		{"built from the Draft", pooledOutcome{verdict: mate.StandupVerdict{Rows: []mate.StandupRow{{Hostname: "apppool", Commit: built}}}}.partWords(
			&pairOutcome{repository: repo, pool: "apppool", draft: "add-site", commit: built, services: map[string]serviceBuild{"apppool": buildAsked}}),
			[]string{`app1/app's Draft's branch "add-site" at 222222222222`, "main lacks the part's setups", "asked Zerops to build apppool at 222222222222"}},
		{"built from main and a held stage's commit", pooledOutcome{verdict: mate.StandupVerdict{Rows: []mate.StandupRow{{Hostname: "apppool", Commit: built}, {Hostname: "appstage", Commit: head}}}}.partWords(
			&pairOutcome{repository: repo, pool: "apppool", commit: built, services: map[string]serviceBuild{"apppool": buildAsked, "appstage": buildAsked}}),
			[]string{"asked Zerops to build apppool at 222222222222", "asked Zerops to build appstage at 111111111111"}},
		{"the Draft moved on", standupPooledNext(pooledOutcome{
			verdict: mate.StandupVerdict{Headline: mate.HeadlineDone},
			parts:   []pairOutcome{{repository: repo, pool: "apppool", ahead: head, commit: built, draft: "add-site"}},
		}), []string{`app1/app's Draft's branch "add-site" was at 111111111111, ahead of 222222222222`}},
		{"main moved on", standupPooledNext(pooledOutcome{
			verdict: mate.StandupVerdict{Headline: mate.HeadlineDone},
			parts:   []pairOutcome{{repository: repo, pool: "apppool", ahead: head, commit: built}},
		}), []string{"app1/app's main was at 111111111111, ahead of 222222222222"}},
	} {
		for _, want := range tt.want {
			if !strings.Contains(tt.got, want) {
				t.Errorf("%s: %q lacks %q", tt.name, tt.got, want)
			}
		}
	}
}

// witness: internal/tools/standup_report.go | When %s's part ended, → Currently for %s,
func TestStandupReport_SRPartHeads_EachHeadBelongsToThePartThatSawIt(t *testing.T) {
	t.Parallel()
	const start = "1111111111111111111111111111111111111111"
	got := standupPooledNext(pooledOutcome{
		verdict: mate.StandupVerdict{Headline: mate.HeadlineDone},
		parts: []pairOutcome{
			{repository: "app1/app", pool: "api", commit: start, ahead: "3333333333333333333333333333333333333333"},
			{repository: "app1/app", pool: "web", commit: start, ahead: "2222222222222222222222222222222222222222"},
		},
	})
	for _, want := range []string{
		"When api's part ended, app1/app's main was at 333333333333",
		"When web's part ended, app1/app's main was at 222222222222",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
}

// witness: internal/tools/standup_pooled.go | if unsure { → if unsure && false {
// witness: internal/tools/standup_pooled.go | if unsure { → if unsure || true {
// witness: internal/tools/standup_pooled.go | res.BuildRequested && platform.IsUncertain(err) → platform.IsUncertain(err)
// witness: internal/tools/standup_report.go | case buildUnanswered: → case buildFailedBeforeRequest:
func TestStandupBuild_SVLost_ALostBuildAnswerMayHaveStarted(t *testing.T) {
	t.Parallel()
	const commit = "1111111111111111111111111111111111111111"
	for _, tc := range []struct{ call, code, want string }{
		{"BuildAndDeployAppVersion", platform.ErrZeropsWriteUncertain, "may have started"},
		{"BuildAndDeployAppVersion", platform.ErrInvalidParameter, "did not start"},
		{"BuildAndDeployAppVersion", platform.ErrAPIRateLimited, "did not start"},
		{"CreateAppVersion", platform.ErrZeropsWriteUncertain, "did not start"},
	} {
		code, want := tc.code, tc.want
		t.Run(tc.call+" "+code, func(t *testing.T) {
			t.Parallel()
			stage := runsTestService("apistage", 3000, "v-older")
			stage.ProjectID = "project"
			mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).
				WithServices([]platform.ServiceStack{stage}).WithService(&stage).
				WithError(tc.call, platform.NewPlatformError(code, "refused or lost", ""))
			d := standupDeps{batch: batchDeployer{client: mock, httpClient: okHTTP, projectID: "project", stateDir: t.TempDir()},
				source: reviewTestSource{yaml: "zerops: [{setup: api}]"}}
			of := &standupPair{repository: "app/code", pair: workflow.MateTierPair{RepoName: "api", Dev: workflow.MateTierRuntime{Hostname: "apipool"}}}
			service := pooledService{pair: of, host: "apistage", kind: mate.RowStage, setup: "api"}
			rows := newStandupVerdictRows(newStandupStatus(filepath.Join(t.TempDir(), "status.json")), []pooledService{service})

			end := d.commitDeployOne(t.Context(), of, service, &stage, commit, nil, rows, newStandupProgress(nil))
			words := pooledOutcome{verdict: rows.verdict()}.partWords(&pairOutcome{services: map[string]serviceBuild{service.host: end.outcome}})
			if strings.Contains(words, "may have started") != (want == "may have started") ||
				strings.Contains(words, "build request") != (tc.call == "BuildAndDeployAppVersion") {
				t.Errorf("the part says %q of %s that %s", words, tc.call, want)
			}

			cause := ""
			rows.set("apistage", func(in *ops.StandupRowInput) { cause = in.Cause })
			if !strings.Contains(cause, want) {
				t.Errorf("the row says %q, want %q", cause, want)
			}
		})
	}
}

// witness: internal/tools/standup_pooled.go | end := buildEnd{started: true, outcome: buildJoined} → end := buildEnd{started: true, outcome: buildAsked}
func TestStandupReport_SRJoined_AFoundVersionAndARunningBuildNeedNoRequest(t *testing.T) {
	t.Parallel()
	d, progress, mock := bootSetup(t)
	hqc, err := hq.Open(d.batch.httpClient, d.identity())
	if err != nil {
		t.Fatal(err)
	}
	pair := &standupPair{repository: "app/api", pair: workflow.MateTierPair{DevPool: true, RepoName: "api",
		Dev: workflow.MateTierRuntime{Hostname: "apipool"}, Stages: []workflow.MateTierRuntime{{Hostname: "apistage", Setup: "api"}}}}
	pairs := []*standupPair{pair}
	services := pooledServices(pairs)
	rows := newStandupVerdictRows(d.status, services)
	out := d.buildPooled(t.Context(), hqc, pairs, nil, rows, progress)
	if got := standupPooledMessage(out); !strings.Contains(got, "apipool was already built") ||
		!strings.Contains(got, "apistage was already built at 0123456789ab") || strings.Contains(got, "part read") {
		t.Fatalf("all services already built: %s", got)
	}

	stage := runsTestService("apistage", 3000, "v-main")
	stage.ProjectID, stage.ActiveAppVersion = "project", nil
	mock.WithProject(&platform.Project{ID: "project"}).WithService(&stage).
		WithProjectProcesses([]platform.Process{{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusRunning,
			ServiceStacks: []platform.ServiceStackRef{{ID: stage.ID}}, AppVersion: &platform.ProcessAppVersion{ID: "v-main", Name: ops.AppVersionName(standupHead)}}}).
		WithProcess(&platform.Process{ID: "build", Status: platform.ProcessStatusFinished}).
		WithServiceAppVersions(stage.ID, []platform.AppVersionEvent{{ID: "v-main", ServiceStackID: stage.ID, Status: platform.AppVersionStatusActive.Status()}})
	rows = newStandupVerdictRows(d.status, services)
	pool := builtService("apipool")
	d.keepBuilt(t.Context(), services[0], &pool, rows)
	end := d.commitDeployOne(t.Context(), pair, services[1], &stage, standupHead, nil, rows, progress)
	out.parts[0].services[stage.Name] = end.outcome
	out.verdict = rows.verdict()
	if got := standupPooledMessage(out); !strings.Contains(got, "apipool was already built") ||
		!strings.Contains(got, "joined the running build of apistage at 0123456789ab") || strings.Contains(got, "asked Zerops") {
		t.Errorf("found pool and joined stage: %s", got)
	}
}

// witness: internal/tools/standup_report.go | The build request for %s%s failed.", host, at → The build request for %s%s failed.", part.pool, at
func TestStandupReport_SRMixed_EachServiceKeepsItsOwnBuildAnswer(t *testing.T) {
	t.Parallel()
	out := pooledOutcome{verdict: mate.StandupVerdict{Headline: mate.HeadlineReady, Rows: []mate.StandupRow{
		{Hostname: "pool", State: mate.RowDone, Commit: "aaa"},
		{Hostname: "web", State: mate.RowFailed, Cause: "The build failed.", Commit: "bbb"},
		{Hostname: "api", State: mate.RowFailed, Cause: "The deploy may have started.", Commit: "bbb"},
		{Hostname: "site", State: mate.RowFailed, Cause: "The deploy did not start.", Commit: "bbb"},
		{Hostname: "docs", State: mate.RowDone, Commit: "ccc"},
	}}, parts: []pairOutcome{{repository: "app/code", pool: "pool", commit: "aaa", services: map[string]serviceBuild{
		"pool": buildFound, "web": buildAsked, "api": buildUnanswered, "site": buildRequestFailed, "docs": buildOvertaken,
	}}}}
	got := standupPooledMessage(out)
	for _, want := range []string{"pool was already built at aaa", "web failed", "asked Zerops to build web at bbb",
		"did not answer the build request for api at bbb", "build request for site at bbb failed", "docs keeps the version at ccc"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "nothing was built") || strings.Count(got, "asked Zerops") != 1 {
		t.Errorf("wrong build attribution: %s", got)
	}
}
