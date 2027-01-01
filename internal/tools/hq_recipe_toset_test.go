package tools

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/held"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/runtime"
)

// toSetSteps answers environments on what layout's tiers leave and says its steps.
func toSetSteps(t *testing.T, app observedApp, layout recipe.Layout) (steps, unread []string) {
	t.Helper()
	return recipeToSetSteps(layout, "shop - Ana", app.answered(t.Context(), recipeEnvironments(t.Context(), app),
		func(env appEnvironment) []held.Name { return toSetNames(layout, env) }))
}

// A person set production's LOG_LEVEL and api's DATABASE_PASSWORD, MAIL_KEY
// stands there empty, HQ writes BROUGHT_KEY itself, and stage cannot be read.
//
// witness: internal/ops/bundle/group_env.go | if len(made) == 0 && !u.Given || slices.ContainsFunc(made, asks) { → if true || slices.ContainsFunc(made, asks) {
// witness: internal/ops/bundle/group_env.go | held.Name{Service: u.Host, Key: u.Key}].AsksPerson() → held.Name{Key: u.Key}].AsksPerson()
// witness: internal/tools/hq_recipe_required.go | if !u.Given && !env.answers[ → if false && !env.answers[
func TestRecipeToSetSteps_RPToSet_AsksOnlyForWhatTheEnvironmentLacks(t *testing.T) {
	// non-parallel: the Mate's identity and profile are the process environment.
	fake, asked := appObserveHQ(t)
	hqtest.Link(t, fake.URL, "P_MATE", "good")
	observeTestProfile(t)
	app := observedApp{doer: fake.Client(), projectID: "P_MATE", rt: runtime.Info{InContainer: true, MateEnabled: true}}

	stage := recipe.Tier{Index: 3, Title: "Stage", ToSet: []recipe.Unset{{Owner: `runtime "api"`, Host: "api", Key: "DATABASE_PASSWORD"}}}
	production := recipe.Tier{Index: 4, Title: "Small Production", ToSet: []recipe.Unset{
		{Key: "LOG_LEVEL"},
		{Owner: `runtime "api"`, Host: "api", Key: "DATABASE_PASSWORD"},
		{Owner: `runtime "api"`, Host: "api", Key: "SMTP_PASSWORD"},
		{Key: "MAIL_KEY"},
		{Key: "BROUGHT_KEY"},
	}}
	steps, unread := toSetSteps(t, app, recipe.Layout{Tiers: []recipe.Tier{stage, production}})
	if len(steps) != 1 || !strings.HasPrefix(steps[0], `Small Production — Set before this environment can work: MAIL_KEY in the project; SMTP_PASSWORD in runtime "api".`) {
		t.Errorf("steps = %q, want only the values production lacks", steps)
	}
	if want := []string{"Stage's vault could not be read, so nobody is asked for `DATABASE_PASSWORD` there: whether it holds a value is not known."}; !slices.Equal(unread, want) {
		t.Errorf("unread = %q, want %q", unread, want)
	}

	all := recipe.Tier{Index: 4, Title: "Small Production", ToSet: append(production.ToSet[:2:2], recipe.Unset{Owner: `runtime "api"`, Host: "api", Key: "LOG_LEVEL"})}
	if steps, unread := toSetSteps(t, app, recipe.Layout{Tiers: []recipe.Tier{all}}); len(steps)+len(unread) != 0 {
		t.Errorf("steps = %q, unread = %q, want none once production holds every value", steps, unread)
	}
	got := asked()
	slices.Sort(got[1:3]) // the two environments are read side by side
	if want := []string{"environments", "variables P_PROD", "variables P_STAGE", "environments", "variables P_PROD"}; !slices.Equal(got, want) {
		t.Errorf("observations = %v, want %v: each environment once per pass, and none with nothing to ask of it", got, want)
	}
}

// witness: internal/ops/bundle/group_env.go | slices.ContainsFunc(made, asks) → len(made) > 0 && asks(made[0])
// witness: internal/tools/hq_recipe_required.go | environments[i].unlisted = true → environments[i].unlisted = false
func TestRecipeToSetSteps_RPToSetEach_AValueOneStageLacksIsAsked(t *testing.T) {
	t.Parallel()
	tier := recipe.Tier{Index: 3, Title: "Stage", ToSet: []recipe.Unset{{Key: "BOTH"}, {Key: "ONLY_ONE"}}}
	holding := func(project string, keys ...string) appEnvironment {
		env := appEnvironment{tier: tier.ImportPath(), name: "Stage", projectID: project, answers: held.Answers{{Key: "BOTH"}: hqAnswer(hqHeld), {Key: "ONLY_ONE"}: hqAnswer(`{"state":"missing","by":"person"}`)}}
		for _, key := range keys {
			env.answers[held.Name{Key: key}] = hqAnswer(hqHeld)
		}
		return env
	}
	layout := recipe.Layout{Tiers: []recipe.Tier{tier}}
	steps, _ := recipeToSetSteps(layout, "shop - Ana", []appEnvironment{holding("P_ONE", "ONLY_ONE"), holding("P_TWO")})
	if len(steps) != 1 || !strings.Contains(steps[0], "ONLY_ONE") || strings.Contains(steps[0], "BOTH") {
		t.Errorf("steps = %q, want ONLY_ONE asked, which one Stage lacks", steps)
	}
	// A Mate that reads no environments says of none that it is still to be made.
	steps, unread := recipeToSetSteps(layout, "shop - Ana", recipeEnvironments(t.Context(), observedApp{}))
	if len(steps) != 0 || len(unread) != 1 {
		t.Errorf("with no list of environments: steps = %q, unread = %q, want nobody asked and Stage said to be unread", steps, unread)
	}
	steps, unread = recipeToSetSteps(layout, "shop - Ana", namedEnvironments(nil))
	if len(steps) != 1 || !strings.Contains(steps[0], "BOTH and ONLY_ONE") || len(unread) != 0 {
		t.Errorf("with no Stage yet: steps = %q, unread = %q, want both asked", steps, unread)
	}
}

// witness: internal/tools/hq_wiring.go | report.lines = append(report.lines, recipe.Unread...) → _ = recipe.Unread
// witness: internal/tools/hq_recipe.go | outcome.Unread = unread → _ = unread
// witness: internal/tools/hq_recipe.go | Unread: early.Unread, Required: early.Required}) → Required: early.Required})
// witness: internal/tools/hq_recipe_pass_done.go | Unread: done.Unread, → Unread: nil,
func TestGroupRecipe_RPToSetUnread_AnUnreadVaultIsSaidBesideTheResult(t *testing.T) {
	t.Parallel()
	lab := newClosureLab(t)
	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": closureFixed})
	lab.mock.WithServiceEnv("svc-appstage", []platform.ServiceEnvVar{{Key: "MAIL_KEY", Content: "x", Type: platform.ServiceEnvUser, Sensitive: true}})
	lab.hq.unobserved = true
	asked := time.Now()

	report := reconcileMateRepositories(t.Context(), lab.mock, lab.hq.client(), lab.ssh, lab.rt, lab.stateDir, hqPassBackedOff, lab.schemas)

	const want = "Production's vault could not be read, so nobody is asked for `MAIL_KEY` there"
	if said := strings.Join(report.lines, "\n"); !strings.Contains(said, want) || strings.Contains(strings.Join(report.required, "\n"), "MAIL_KEY") {
		t.Errorf("lines %q, required %q; want %q said and nobody asked", report.lines, report.required, want)
	}
	waited, ok := recipePassWaitedFor(lab.stateDir, asked, recipePairRecords(lab.stateDir))
	if !ok || !strings.Contains(strings.Join(waited.Unread, "\n"), want) {
		t.Errorf("a pass that waited says %q, %v; want the same", waited.Unread, ok)
	}
}

// A pass over the recipe that reads a declined value as held ends its decline.
//
// witness: internal/tools/hq_recipe.go | rt: rt, stateDir: stateDir} → rt: rt}
func TestGroupRecipe_DVDeclinedPass_APassThatReadsTheValueEndsTheDecline(t *testing.T) {
	// non-parallel: the Mate's profile is the process environment.
	lab := newClosureLab(t)
	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": closureFixed})
	lab.mock.WithServiceEnv("svc-appstage", []platform.ServiceEnvVar{{Key: "MAIL_KEY", Content: "x", Type: platform.ServiceEnvUser, Sensitive: true}})
	lab.hq.observed = func(in hq.ObservationRequest) string {
		if in.Action == observeEnvironments {
			return observeTestWire(t, in.Action, `{"environments":[{"projectId":"P_PROD","name":"production","tier":"production"}]}`, http.StatusOK)
		}
		values, err := json.Marshal(in.Values)
		if err != nil {
			t.Error(err)
		}
		return observeTestWire(t, in.Action, `{"projectId":"P_PROD","variables":[],"values":`+strings.ReplaceAll(string(values), "}", `,"answer":`+hqHeld+"}")+"}", http.StatusOK)
	}
	declineInProduction(t, lab.stateDir, "app", "MAIL_KEY")

	reconcileMateRepositories(t.Context(), lab.mock, lab.hq.client(), lab.ssh, lab.rt, lab.stateDir, hqPassBackedOff, lab.schemas)

	if ops.ServiceAskDeclined(lab.stateDir, "P_PROD", "app", "MAIL_KEY") {
		t.Error("the decline of a value the pass read as held still stands")
	}
}

// So does the Mate's own look at an open card.
//
// witness: internal/tools/ask_tell.go | rt: deps.RT, stateDir: deps.StateDir} → rt: deps.RT}
func TestAskHeld_DVDeclinedCard_TheLookAtAnOpenCardEndsTheDecline(t *testing.T) {
	// non-parallel: the Mate's identity and profile are the process environment.
	fake, _ := appObserveHQ(t)
	hqtest.Link(t, fake.URL, "P_MATE", "good")
	observeTestProfile(t)
	deps := AskDeps{HTTP: fake.Client(), RT: runtime.Info{InContainer: true, MateEnabled: true, ProjectID: "P_MATE"}, StateDir: t.TempDir()}
	declineInProduction(t, deps.StateDir, "api", "DATABASE_PASSWORD")

	got, err := AskHeld(t.Context(), deps, AskedValue{Service: "api", Key: "DATABASE_PASSWORD", Environment: "P_PROD"})

	if err != nil || !got.Held {
		t.Fatalf("AskHeld = %+v, %v, want it held", got, err)
	}
	if ops.ServiceAskDeclined(deps.StateDir, "P_PROD", "api", "DATABASE_PASSWORD") {
		t.Error("the decline of a value the look read as held still stands")
	}
}

func declineInProduction(t *testing.T, stateDir, service, key string) {
	t.Helper()
	req := &ops.EnvRequestResult{Environment: "P_PROD", Scope: ops.EnvRequestScopeService, ServiceHostname: service, Key: key}
	if ok, err := ops.DeclineVaultAsk(stateDir, req, time.Unix(100, 0)); err != nil || !ok {
		t.Fatalf("record decline = %v, %v", ok, err)
	}
}
