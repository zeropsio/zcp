package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/standup_report.go | if containers == 0 && pools > 0 { → if containers != 0 && pools > 0 {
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
	}}, main: map[string]string{"z/repo": "1234567890123", "a/repo": "2345678901234"}, built: map[string]bool{"a/repo": true}}
	for _, tc := range []struct {
		name   string
		pairs  []*standupPair
		want   []string
		absent string
	}{
		{"pooled", []*standupPair{pool}, []string{"verdict is failed", "hellopool failed (refused): pool build.base refused", "hellostage failed (refused): stage build.base refused", "a/repo was built at 234567890123", "z/repo's main is at 123456789012"}, "pairs stand"},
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
			if tc.name == "pooled" && strings.Index(message, "a/repo") > strings.Index(message, "z/repo") {
				t.Errorf("repositories not sorted: %q", message)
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
		{"pooled built", standupPooledNext(pooledOutcome{verdict: mate.StandupVerdict{Headline: mate.HeadlineDone}}), []string{"Every pooled part's pool and stages run main", "draft in Mate"}},
		{"pooled stage not built", standupPooledNext(pooledOutcome{verdict: mate.StandupVerdict{Headline: mate.HeadlineReady}}), []string{"a stage is not built", "draft in Mate"}},
		{"pooled failed", standupPooledNext(pooledOutcome{verdict: mate.StandupVerdict{Headline: mate.HeadlineFailed}}), []string{"verdict row names its state"}},
		{"stage service", standupStageService(pair, pair.stages[0]).Next, []string{"part's stage running main", "https://stage.example"}},
		{"pooled plan", pooledPlanStoodLine(mate.HeadlineReady, nil, nil, nil, nil), []string{"stage that is not built", "draft in Mate"}},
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

// SR-SETUP-CHANGE — Parts built from the Mate's setup change send the agent
// to that change first: the plan's answer and the stand-up's way on name its
// number, lease its branch, say it is merged before other work starts, and
// say the person is never handed a file or a command.
// witness: internal/tools/pooled_part.go | branch = setups[0].Branch → branch = "<your branch>"
func TestStandupReport_SRSetupChange_TheSetupChangeIsTheFirstWork(t *testing.T) {
	t.Parallel()
	setups := []standupSetupChange{{Repository: "a/docs", Number: 3, Branch: ops.SetupBranch}}
	plan := pooledPlanStoodLine(mate.HeadlineDone, nil, []pooledPlanPart{{part: "docs", pool: "docspool", stage: "docsstage"}}, setups, nil)
	next := standupPooledNext(pooledOutcome{verdict: mate.StandupVerdict{Headline: mate.HeadlineDone}, setup: map[string]int{"a/docs": 3}})
	for name, text := range map[string]string{"plan": plan, "stand-up": next} {
		for _, want := range []string{"setup change #3", "merged", "never hand them a file"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s answer lacks %q:\n%s", name, want, text)
			}
		}
	}
	if !strings.Contains(plan, `branch="mate-setup"`) {
		t.Errorf("the plan's lease is not on the setup branch:\n%s", plan)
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
		{"an HQ that lists no repositories", nil, true},
	}
	for _, tt := range tests {
		if got := repoHasMain(tt.repos, "group"); got != tt.want {
			t.Errorf("%s: repoHasMain = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// PP-DEPS — A pooled plan's answer names each dependency the plan resolves
// CREATE as not existing yet and sends the agent to import it before
// provision completes; one the plan resolves EXISTS is not named.
// witness: internal/tools/pooled_part.go | if d.Resolution == workflow.ResolutionCreate { → if false {
func TestPooledPlan_PPDeps_PlannedServicesAreImportedAtProvision(t *testing.T) {
	t.Parallel()
	plan := []workflow.BootstrapTarget{{
		Runtime: workflow.RuntimeTarget{DevHostname: "visitspool", Type: "alpine/php-nginx@8.4"},
		Dependencies: []workflow.Dependency{
			{Hostname: "mariadb", Type: "mariadb:single@10.6", Resolution: workflow.ResolutionCreate},
			{Hostname: "db", Type: "postgresql:single@18", Resolution: workflow.ResolutionExists},
		},
	}}
	line := pooledPlanStoodLine(mate.HeadlineDone, nil, []pooledPlanPart{{part: "visits", pool: "visitspool", stage: "visitsstage"}}, nil, pooledPlanToCreate(plan))
	for _, want := range []string{"mariadb (mariadb:single@10.6) do not exist yet", "zerops_import", `step="provision"`} {
		if !strings.Contains(line, want) {
			t.Errorf("answer lacks %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "postgresql") {
		t.Errorf("answer names an existing dependency:\n%s", line)
	}
}
