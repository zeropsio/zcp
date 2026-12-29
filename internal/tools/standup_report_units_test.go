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
// witness: internal/tools/standup_report.go | case len(part.built) > 0: → case len(p.parts[0].built) > 0:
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
		{Hostname: "hellopool", Kind: mate.RowPool, State: mate.RowFailed, Class: platform.ClassRefused, Cause: "pool build.base refused", ProcessID: "process-1", AppVersionID: "version-1"},
		{Hostname: "hellostage", Kind: mate.RowStage, State: mate.RowFailed, Class: platform.ClassRefused, Cause: "stage build.base refused"},
	}}, parts: []pairOutcome{
		{repository: "a/repo", pool: "hellopool", commit: "2345678901234", built: []string{"2345678901234"}},
		{repository: "a/repo", pool: "otherpool", commit: "1234567890123", kept: []string{"otherstage"}},
	}}
	for _, tc := range []struct {
		name   string
		pairs  []*standupPair
		want   []string
		absent string
	}{
		{"pooled", []*standupPair{pool}, []string{"verdict is failed", "hellopool failed (refused): pool build.base refused", "hellostage failed (refused): stage build.base refused", "hellopool's part was built from a/repo at 234567890123. otherpool's part read a/repo's main at 123456789012; nothing was built. otherstage keeps the version that went live"}, "pairs stand"},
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
// witness: internal/tools/standup_report.go | words += fmt.Sprintf(", the head of the Draft's branch → _ = fmt.Sprintf(", the head of the Draft's branch
func TestStandupReport_SRDraft_ADraftsBuildNamesTheDraftsBranch(t *testing.T) {
	t.Parallel()
	const repo, head, built = "app1/app", "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	for _, tt := range []struct {
		name, got string
		want      []string
	}{
		{"built from the Draft", (&pairOutcome{repository: repo, pool: "apppool", draft: "add-site", built: []string{built}}).builtWords(),
			[]string{"built from app1/app at 222222222222", `the head of the Draft's branch "add-site"`, "main lacks the parts' setups"}},
		{"built from main and a held stage's commit", (&pairOutcome{repository: repo, pool: "apppool", commit: built, built: []string{head, built}}).builtWords(),
			[]string{"apppool's part was built from app1/app at 111111111111 and 222222222222."}},
		{"the Draft moved on", standupPooledNext(pooledOutcome{
			verdict: mate.StandupVerdict{Headline: mate.HeadlineDone},
			parts:   []pairOutcome{{repository: repo, pool: "apppool", ahead: head, commit: built, draft: "add-site"}},
		}), []string{`app1/app's Draft's branch "add-site" is at 111111111111, ahead of 222222222222, which apppool's part read`}},
		{"main moved on", standupPooledNext(pooledOutcome{
			verdict: mate.StandupVerdict{Headline: mate.HeadlineDone},
			parts:   []pairOutcome{{repository: repo, pool: "apppool", ahead: head, commit: built}},
		}), []string{"app1/app's main is at 111111111111, ahead of 222222222222, which apppool's part read"}},
	} {
		for _, want := range tt.want {
			if !strings.Contains(tt.got, want) {
				t.Errorf("%s: %q lacks %q", tt.name, tt.got, want)
			}
		}
	}
}

// witness: internal/tools/standup_pooled.go | if unsure { → if false {
// witness: internal/tools/standup_pooled.go | if unsure { → if true {
// witness: internal/tools/standup_pooled.go | res.BuildRequested && platform.IsUncertain(err) → platform.IsUncertain(err)
// witness: internal/tools/standup_report.go | case part.unsure: → case false:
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
			words := pooledOutcome{}.partWords(&pairOutcome{repository: "app/code", pool: "apipool", commit: commit, unsure: end.unsure})
			if known := want == "did not start"; known != strings.Contains(words, "nothing was built") {
				t.Errorf("the part says %q of a deploy that %s", words, want)
			}

			cause := ""
			rows.set("apistage", func(in *ops.StandupRowInput) { cause = in.Cause })
			if !strings.Contains(cause, want) {
				t.Errorf("the row says %q, want %q", cause, want)
			}
		})
	}
}
