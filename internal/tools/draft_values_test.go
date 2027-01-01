// Tests for: tools/draft_values.go: the variables a Draft's code reads, which
// travel with the Draft to the app's environments (hq_change_SENTENCES.md).
package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/held"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// draftValueOwn is a secret this Mate's project holds, which no tier may.
const draftValueOwn = "Zk3vQ9xLr7TbN2mWc8JdHs5YgPfA1uEo"

// draftValuesLab is the recipe lab whose tiers are on main beside a worker,
// and whose project gained three variables since: a Shared secret, a Shared
// one nothing names and the app stage's link to the worker.
func draftValuesLab(t *testing.T) (*hqLab, platform.Client) {
	t.Helper()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	if outcome := lab.proposeRecipe(addWorker(t, lab)); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	return lab, recipeReconcileClient(workerStage).WithProjectEnv([]platform.ProjectEnvVar{
		{Key: "API_SHARED_SECRET", Content: draftValueOwn, Type: platform.ProjectEnvUser, Sensitive: true},
		{Key: "SCRATCH_NOTE", Content: "x", Type: platform.ProjectEnvUser},
	}).WithServiceEnv("svc-appstage", []platform.ServiceEnvVar{
		{Key: "WORKER_URL", Content: "http://workerstage:8080", Type: platform.ServiceEnvUser},
	})
}

// witness: internal/tools/draft_values.go | told.names = comp.tierToSet[t.path][at].Names → _ = at
// witness: internal/tools/draft_values.go | lost[absentValue{branchEntry{unset.Host, unset.Key}, unset.Names}] = true → _ = lost
// witness: internal/tools/draft_values.go | unset: true, names: unset.Names}) → unset: true})
// witness: internal/tools/draft_values.go | links[absentValue{branchEntry{link.Host, link.Key}, link.Names}] = true → links[absentValue{branchEntry{link.Host, link.Key}, link.Names}] = false; clear(links)
func TestDraftValues_DVAbsent_AValueNamingWhatStageLacksIsAskedForInWords(t *testing.T) {
	t.Parallel()
	lab, _ := draftValuesLab(t)
	client := recipeReconcileClient(workerStage, publicBuildRuntime("svc-mailpit", "mailpit", "alpine@3.21", "https://github.com/zerops-recipe-apps/mailpit-app"), publicBuildRuntime("svc-mailhog", "mailhog", "alpine@3.21", "")).
		WithProject(&platform.Project{ID: labMate, Name: "acme-mate-1", Status: "ACTIVE", SubdomainHost: "a012.prg1.zerops.app"}).
		WithProjectEnv([]platform.ProjectEnvVar{{Key: "SMTP_HOST", Content: "mailpit", Type: platform.ProjectEnvUser}, {Key: "HOG_HOST", Content: "mailhog", Type: platform.ProjectEnvUser}, {Key: "INBOX_URL", Content: "https://mailpit-a012-8025.prg1.zerops.app", Type: platform.ProjectEnvUser}}).
		WithServiceEnv("svc-appstage", []platform.ServiceEnvVar{{Key: "MAIL_URL", Content: "smtp://mailpit:1025", Type: platform.ServiceEnvUser}, {Key: "HOG_URL", Content: "smtp://mailhog:1025", Type: platform.ServiceEnvUser}})
	lab.pushBranch("words", map[string]string{"worker.js": "send(process.env.SMTP_HOST, process.env.MAIL_URL, process.env.INBOX_URL, process.env.HOG_HOST, process.env.HOG_URL)\n"})
	if _, text, isError := lab.openChangeFrom("words", "Send the words"); isError {
		t.Fatal(text)
	}

	answer := lab.handOverWith(client)

	for tier, path := range hq.RecipeTierPaths {
		body := lab.hq.recipeFiles("words")[path]
		if carries := strings.Contains(body, "mailpit:1025"); carries != (tier == hq.RecipeTierMate) {
			t.Errorf("%s holds the mail catcher's address: %v, want it in a Mate alone:\n%s", path, carries, body)
		}
		if !strings.Contains(body, "HOG_HOST: {value: \"\"") {
			t.Errorf("%s misses HOG_HOST, written empty since no tier builds mailhog:\n%s", path, body)
		}
	}
	if body := lab.hq.recipeFiles("words")[hq.RecipeTierPaths[hq.RecipeTierProduction]]; !strings.Contains(body, "INBOX_URL: \"\"\n") {
		t.Errorf("Production's tier misses INBOX_URL, written empty and asked of nobody:\n%s", body)
	}
	for _, want := range []string{
		"`SMTP_HOST`: Stage and Production have none and it is not copied, so Mate itself asks for it after the merge, on Stage and in the release review.",
		"`MAIL_URL` on app: Stage and Production have none and it is not copied, so you ask for it after the merge",
		"Where mailhog does not run, `HOG_HOST` and `HOG_URL` on app take",
		"`HOG_URL` on the service appstage names mailhog, which the recipe creates in no Mate, so every other Mate runs the merged code without it",
		"Where mailpit does not run, `SMTP_HOST` and `MAIL_URL` on app take",
		"`INBOX_URL` holds the public address of mailpit, which only this Mate runs",
		absentInstead,
	} {
		if !strings.Contains(answer.Message, want) {
			t.Errorf("answer = %q, want %q in it", answer.Message, want)
		}
	}
	if strings.Contains(answer.Message, "you asked for here") {
		t.Errorf("answer = %q, takes a value a tier leaves out for one the person was asked for", answer.Message)
	}
}

// toldEnvironments are Stage A, Stage B and Production, each with HQ's answers
// of answers under its name on Shared keys; any other key is missing.
func toldEnvironments(answers map[string]map[string]string) []appEnvironment {
	environments := namedEnvironments([]ops.AppEnvironment{
		{ProjectID: "P_A", Kind: ops.AppEnvironmentStage, Name: "A"}, {ProjectID: "P_B", Kind: ops.AppEnvironmentStage, Name: "B"}, {ProjectID: "P_LIVE", Kind: ops.AppEnvironmentProduction, Name: "Live"},
	})
	for i, name := range []string{"A", "B", "Production"} {
		environments[i].answers = held.Answers{}
		for _, key := range []string{"SMTP_HOST", "PRICE_LIMIT", "PAGE_SIZE", "MATE_ONLY"} {
			environments[i].answers[held.Name{Key: key}] = hqAnswer(cmp.Or(answers[name][key], `{"state":"missing","by":"person"}`))
		}
	}
	return environments
}

// witness: internal/tools/draft_values_told.go | keeps = append(keeps, env.name) → takes = append(takes, env.name)
// witness: internal/tools/draft_values_told.go | 			if len(made) > 1 { → 			if false {
// witness: internal/tools/draft_values_told.go | case env.made() && !there.Known(): → case false:
// witness: internal/tools/draft_values_told.go | case value.unset, there.StandsEmpty(): → case value.unset:
// witness: internal/tools/draft_values_told.go | case there.LeftEmpty() && !there.LeftEmptyByRecipe(): → case false:
// witness: internal/tools/draft_values_told.go | case value.unset && there.LeftEmpty() && there.Shared(): → case false:
func TestDraftValues_DVHeldThere_AnEnvironmentsOwnValueIsNotAskedFor(t *testing.T) {
	t.Parallel()
	const onA, onB, review = "on Stage \"A\"", "on Stage \"B\"", "in the release review"
	const lacks, mailpit = " none and it is not copied, so Mate itself asks for it after the merge, ", "Where mailpit does not run, `SMTP_HOST` takes " + absentInstead
	const unread = " vault could not be read, so whether it needs a value there is not known: never say that it does"
	stage, production := hq.RecipeTierPaths[hq.RecipeTierStage], hq.RecipeTierPaths[hq.RecipeTierProduction]
	for name, tt := range map[string]struct {
		there map[string]string
		told  []toldValue
		want  string
	}{
		"nobody holds it": {
			told: []toldValue{{tier: stage, unset: true}, {tier: production, unset: true}},
			want: "`SMTP_HOST`: Stage \"A\", Stage \"B\" and Production have" + lacks + onA + ", " + onB + " and " + review + ".",
		},
		"one Stage holds it": {
			there: map[string]string{"A": `{"state":"held","by":"person","as":"smtp_host"}`},
			told:  []toldValue{{tier: stage, unset: true}, {tier: production, unset: true}},
			want:  "`SMTP_HOST`: Stage \"A\" keeps the value it has, to check there in Zerops; Stage \"B\" and Production have" + lacks + onB + " and " + review + ".",
		},
		"all hold it": {
			there: map[string]string{"A": hqHeld, "B": hqHeld, "Production": hqHeld},
			told:  []toldValue{{tier: stage, unset: true}, {tier: production, unset: true}},
			want:  "`SMTP_HOST`: Stage \"A\", Stage \"B\" and Production keep the values they have, to check there in Zerops.",
		},
		"the service runs on Stage and not on Production": {
			there: map[string]string{"B": hqHeld},
			told:  []toldValue{{tier: stage}, {tier: production, unset: true, names: "mailpit"}},
			want:  "`SMTP_HOST`: Stage \"B\" keeps the value it has, to check there in Zerops; Stage \"A\" gets this change's with the merge; Production has" + lacks + review + ". " + mailpit + ".",
		},
		"one Stage could not be read": {
			there: map[string]string{"A": `{"state":"not_known"}`, "B": hqHeld, "Production": hqHeld},
			told:  []toldValue{{tier: stage, unset: true}, {tier: production, unset: true}},
			want:  "`SMTP_HOST`: Stage \"B\" and Production keep the values they have, to check there in Zerops; Stage \"A\"'s" + unread + ".",
		},
		"a person left it empty on one Stage, and it stands empty on the other": {
			there: map[string]string{"A": hqLeftEmpty, "B": hqEmpty, "Production": hqBrings},
			told:  []toldValue{{tier: stage}, {tier: production}},
			want:  "`SMTP_HOST`: Production gets this change's with the merge; Stage \"B\" has" + lacks + onB + ".",
		},
		"a service would read Shared's, which main's recipe leaves empty": {
			there: map[string]string{"A": hqHeld, "B": hqHeld, "Production": `{"state":"left_empty","by":"recipe","empty":true,"shared":true}`},
			told:  []toldValue{{tier: stage, unset: true}, {tier: production, unset: true}},
			want:  "`SMTP_HOST`: Stage \"A\" and Stage \"B\" keep the values they have, to check there in Zerops.",
		},
	} {
		there := map[string]map[string]string{}
		for env, said := range tt.there {
			there[env] = map[string]string{"SMTP_HOST": said}
		}
		for i := range tt.told {
			tt.told[i].entry = branchEntry{key: "SMTP_HOST"}
		}
		comp := groupRecipeComposition{environments: toldEnvironments(there)}
		if _, said, _ := strings.Cut(comp.valueWords(tt.told), "without the reasons: "); said != tt.want {
			t.Errorf("%s: the answer says\n%s\nwant\n%s", name, said, tt.want)
		}
	}
}

// witness: internal/tools/draft_values_told.go | if ops.ServiceAskDeclined(c.stateDir, env.projectID, entry.host, entry.key) { → if false {
func TestDraftValues_DVDeclinedThere_OnlyTheOtherStageNeedsAServiceRequest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	req := &ops.EnvRequestResult{Environment: "P_A", Scope: ops.EnvRequestScopeService, ServiceHostname: "app", Key: "SMTP_HOST"}
	if ok, err := ops.DeclineVaultAsk(dir, req, time.Unix(100, 0)); err != nil || !ok {
		t.Fatalf("record decline = %v, %v", ok, err)
	}
	for name, tt := range map[string]struct {
		entry         branchEntry
		stages        int
		declined, ask string
	}{
		"only stage":    {branchEntry{"app", "SMTP_HOST"}, 1, `the person declined it for Stage "A"`, ""},
		"two stages":    {branchEntry{"app", "SMTP_HOST"}, 2, `the person declined it for Stage "A"`, `Stage "B" has none`},
		"other service": {branchEntry{"worker", "SMTP_HOST"}, 1, "", `Stage "A" has none`},
		"other key":     {branchEntry{"app", "SMTP_PORT"}, 1, "", `Stage "A" has none`},
	} {
		envs := toldEnvironments(nil)[:tt.stages]
		for _, env := range envs {
			env.answers[held.Name{Service: tt.entry.host, Key: tt.entry.key}] = hqAnswer(`{"state":"missing","by":"person"}`)
		}
		comp := groupRecipeComposition{stateDir: dir, environments: envs}
		said := comp.valueWords([]toldValue{{entry: tt.entry, tier: envs[0].tier, unset: true}})
		if !strings.Contains(said, tt.declined) || strings.Contains(said, "declined") != (tt.declined != "") ||
			!strings.Contains(said, tt.ask) || strings.Contains(said, "you ask for it") != (tt.ask != "") {
			t.Errorf("%s: got %q, want decline %q and request %q", name, said, tt.declined, tt.ask)
		}
	}
}

// A value given after a decline ends that decline: gone again, it is asked for.
// witness: internal/tools/draft_values_told.go | ops.EndServiceDeclineOfHeld(c.stateDir, env.projectID, entry.host, entry.key, env.readAt) → _ = env.readAt
// witness: internal/ops/secret_ask.go | 		!recorded.DeclinedAt.IsZero() && !recorded.DeclinedAt.After(readAt) { → 		!recorded.DeclinedAt.IsZero() {
// witness: internal/ops/secret_ask.go | return found && ask.AnsweredAt.IsZero() && !ask.DeclinedAt.IsZero() → return found && !ask.DeclinedAt.IsZero()
func TestDraftValues_DVDeclinedAnswered_AGivenValueEndsTheDecline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	req := &ops.EnvRequestResult{Environment: "P_A", Scope: ops.EnvRequestScopeService, ServiceHostname: "app", Key: "SMTP_HOST"}
	if ok, err := ops.DeclineVaultAsk(dir, req, time.Unix(100, 0)); err != nil || !ok {
		t.Fatalf("record decline = %v, %v", ok, err)
	}
	said := func(answer string, readAt time.Time) string {
		envs := toldEnvironments(nil)[:1]
		envs[0].readAt = readAt
		envs[0].answers[held.Name{Service: "app", Key: "SMTP_HOST"}] = hqAnswer(answer)
		comp := groupRecipeComposition{stateDir: dir, environments: envs}
		return comp.valueWords([]toldValue{{entry: branchEntry{"app", "SMTP_HOST"}, tier: envs[0].tier, unset: true}})
	}
	const missing = `{"state":"missing","by":"person"}`
	said(hqHeld, time.Now().Add(-time.Hour))
	if got := said(missing, time.Now()); !strings.Contains(got, "declined") {
		t.Errorf("got %q, want the decline told after the value was read to stand", got)
	}
	said(hqHeld, time.Now())
	if got := said(missing, time.Now()); strings.Contains(got, "declined") || !strings.Contains(got, `Stage "A" has none`) || !strings.Contains(got, "you ask for it") {
		t.Errorf("got %q, want the value asked for again", got)
	}
}

// A reveal that reads the value as held ends its decline too.
// witness: internal/tools/app_propose.go | ops.EndServiceDeclineOfHeld(a.stateDir, projectID, name.Service, name.Key, began) → _ = began
func TestDraftValues_DVDeclinedSeen_AValueReadForARevealEndsTheDecline(t *testing.T) {
	// non-parallel: the Mate's identity and profile are the process environment.
	observeTestProfile(t)
	dir := t.TempDir()
	req := &ops.EnvRequestResult{Environment: "P_A", Scope: ops.EnvRequestScopeService, ServiceHostname: "app", Key: "SMTP_HOST"}
	if ok, err := ops.DeclineVaultAsk(dir, req, time.Unix(100, 0)); err != nil || !ok {
		t.Fatalf("record decline = %v, %v", ok, err)
	}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(observeTestWire(t, "variables", `{"projectId":"P_A","variables":[],"values":[{"service":"app","key":"SMTP_HOST","answer":`+hqHeld+`}]}`, http.StatusOK)))
	}))
	defer fake.Close()
	hqtest.Link(t, fake.URL, "P_MATE", "good")
	app := observedApp{doer: fake.Client(), projectID: "P_MATE", rt: runtime.Info{InContainer: true, MateEnabled: true}, stateDir: dir}
	if _, err := app.ValuesHeld(t.Context(), "P_A", []held.Name{{Service: "app", Key: "SMTP_HOST"}}); err != nil {
		t.Fatal(err)
	}
	if ops.ServiceAskDeclined(dir, "P_A", "app", "SMTP_HOST") {
		t.Error("the decline of a value read as held still stands")
	}
}

// witness: internal/tools/draft_values_told.go | case !env.made(), there.Lacks(): → case there.Lacks():
// witness: internal/tools/draft_values_told.go | holding = append(holding, env.name) → lacking = append(lacking, env.name)
// witness: internal/tools/draft_values_told.go | branchEntry{tierHostname(c.tierHosts, env.tier, entry.host), entry.key} → branchEntry{tierHostname(nil, env.tier, entry.host), entry.key}
func TestDraftValues_DVStanding_WhatNothingBringsIsSaidByWhatEachHolds(t *testing.T) {
	t.Parallel()
	said := func(environments []appEnvironment) string {
		open := map[branchEntry]bool{{key: "PRICE_LIMIT"}: true}
		return draftNames{}.leftOpen(groupRecipeComposition{environments: environments}, valueTiers{}, open, nil)
	}
	for name, tt := range map[string]struct {
		environments []appEnvironment
		want         string
	}{
		"none is made yet": {namedEnvironments(nil), "while the app's environments lack it and nothing brings it to them: `PRICE_LIMIT`. If"},
		"all lack it":      {toldEnvironments(nil), "while the app's environments lack it and nothing brings it to them: `PRICE_LIMIT`. If"},
		"each its own way": {toldEnvironments(map[string]map[string]string{"A": {"PRICE_LIMIT": `{"state":"not_known"}`}, "B": {"PRICE_LIMIT": hqLeftEmpty}, "Production": {"PRICE_LIMIT": hqHeld}}),
			"and nothing brings it to the app's environments: `PRICE_LIMIT`. Production holds it already. In Stage \"B\" it stays empty on purpose. Stage \"A\"'s vault could not be read, so whether it lacks it is not known. If"},
	} {
		if got := said(tt.environments); !strings.Contains(got, tt.want) {
			t.Errorf("%s: %q, want %q in it", name, got, tt.want)
		}
	}
	// A Mate's appstage runs as app in Production, which holds the value there.
	production := hq.RecipeTierPaths[hq.RecipeTierProduction]
	comp, own := groupRecipeComposition{tierHosts: map[string]map[string]string{production: {"appstage": "app"}}}, branchEntry{"appstage", "PRICE_LIMIT"}
	env := appEnvironment{tier: production, name: "Production", projectID: "P_LIVE"}
	asked := comp.valueNames(env, []toldValue{{tier: production, entry: branchEntry{"app", "SMTP_HOST"}}}, map[branchEntry]bool{own: true})
	if want := []held.Name{{Service: "app", Key: "SMTP_HOST"}, {Service: "app", Key: "PRICE_LIMIT"}}; !slices.Equal(asked, want) {
		t.Fatalf("HQ is asked about %v, want %v", asked, want)
	}
	env.answers = held.Answers{asked[1]: hqAnswer(hqHeld)}
	comp.environments = []appEnvironment{env}
	if lacking, others := comp.standing(own); len(lacking) != 0 || others != " Production holds it already." {
		t.Errorf("lacking %v, said %q; want Production to hold what its app holds", lacking, others)
	}
}

// witness: internal/tools/draft_values_told.go | 		if at < 0 { → 		if at < 0 && len(values) == 0 {
// witness: internal/tools/draft_values_told.go | 	if len(keeps)+len(lacks)+len(declined)+len(unread) == 0 { → 	if len(keeps)+len(lacks)+len(declined)+len(unread)+len(takes) == 0 {
func TestDraftValues_DVOwnStays_APlainValueSetThereBeforeIsNamed(t *testing.T) {
	t.Parallel()
	comp := groupRecipeComposition{environments: toldEnvironments(map[string]map[string]string{"A": {"PRICE_LIMIT": hqHeld, "MATE_ONLY": hqHeld}})}
	stage, production := hq.RecipeTierPaths[hq.RecipeTierStage], hq.RecipeTierPaths[hq.RecipeTierProduction]
	limit, size := branchEntry{key: "PRICE_LIMIT"}, branchEntry{key: "PAGE_SIZE"}
	said := comp.valueWords([]toldValue{
		{entry: limit, tier: stage}, {entry: limit, tier: production}, {entry: size, tier: stage}, {entry: size, tier: production},
		{entry: branchEntry{key: "MATE_ONLY"}, tier: hq.RecipeTierPaths[hq.RecipeTierMate]},
	})
	const want = "`PRICE_LIMIT`: Stage \"A\" keeps the value it has, to check there in Zerops; Stage \"B\" and Production get this change's with the merge."
	if !strings.HasSuffix(said, "without the reasons: "+want) {
		t.Errorf("the answer says %q, want only %q", said, want)
	}
}

// An agent often sets a mail catcher's address before it imports it. Until it
// runs, no tier of the first recipe holds the address; the Draft whose code
// names it brings it as the tiers judge it.
//
// witness: internal/tools/hq_recipe.go | *inputs = inputs.Without(comp.unplaced) → _ = inputs.Without(comp.unplaced)
// witness: internal/tools/hq_recipe.go | return bundle.TierHoldsValue(body, host, address.Key) → return bundle.TierHoldsValue("", host, address.Key)
// witness: internal/tools/draft_values.go | if n.newly[address.Key] { → if n.newly[address.Key] && false {
func TestDraftValues_DVUnplaced_AnAddressSetBeforeItsServiceWaitsForIt(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	env := []platform.ProjectEnvVar{{Key: "SMTP_HOST", Content: "mailpit", Type: platform.ProjectEnvUser}, {Key: "PAGE_SIZE", Content: "20", Type: platform.ProjectEnvUser}}
	if outcome := lab.proposeRecipe(recipeReconcileClient().WithProjectEnv(env)); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	for tier, path := range hq.RecipeTierPaths {
		if body := lab.hq.recipeFiles("main")[path]; bundle.TierHoldsValue(body, "", "SMTP_HOST") || !bundle.TierHoldsValue(body, "", "PAGE_SIZE") {
			t.Errorf("main's %s tier, want PAGE_SIZE and no SMTP_HOST:\n%s", tier, body)
		}
	}

	mailpit := publicBuildRuntime("svc-mailpit", "mailpit", "alpine@3.21", "https://github.com/zerops-recipe-apps/mailpit-app")
	lab.pushBranch("words", map[string]string{"mail.js": "send(process.env.SMTP_HOST)\n"})
	if _, text, isError := lab.openChangeFrom("words", "Mail the words"); isError {
		t.Fatal(text)
	}
	if answer := lab.handOverWith(recipeReconcileClient().WithProjectEnv(env)); !strings.Contains(answer.Message, "`SMTP_HOST` holds the address of mailpit, which this project does not run") || strings.Contains(answer.Message, "The Draft brings") {
		t.Errorf("handed over before mailpit runs, the answer = %q, want the value held back and said", answer.Message)
	}
	lab.handOverWith(recipeReconcileClient(mailpit).WithProjectEnv(env))
	for tier, path := range hq.RecipeTierPaths {
		want := "SMTP_HOST: {value: \"\", sensitive: true}\n"
		if tier == hq.RecipeTierMate {
			want = "SMTP_HOST: mailpit\n"
		}
		if body := lab.hq.recipeFiles("words")[path]; !strings.Contains(body, want) {
			t.Errorf("the Draft's %s tier, want %q:\n%s", tier, want, body)
		}
	}

	// Main holds the variable from the merge on: a new part, composed when the
	// mail catcher is gone, takes it out of no tier.
	lab.hq.landOnMain(hq.RecipeRepo, lab.hq.recipeFiles("words"))
	comp, outcome, ok := composeGroupRecipe(t.Context(), recipeReconcileClient().WithProjectEnv(env), lab.hq.client(), lab.rt, lab.stateDir, lab.schemas)
	if !ok {
		t.Fatalf("the recipe did not compose: %+v", outcome)
	}
	defer comp.close()
	for _, file := range recipeTierFiles(comp.files) {
		if !bundle.TierHoldsValue(file.Body, "", "SMTP_HOST") {
			t.Errorf("composed again, %s lost the variable main holds:\n%s", file.Path, file.Body)
		}
	}
}

// A Mate that does not run the mail catcher composes from what main says of it:
// the variable stays on the AI Agent tier alone, and main's internal addresses stay.
//
// witness: internal/tools/hq_recipe.go | inputs.MainTiers[path] = listed → inputs.MainTiers[path] = nil
// witness: internal/tools/hq_recipe.go | return slices.Contains(inputs.ProjectHostnames, host) → return false
// witness: internal/ops/bundle/group_mend.go | tier.mending = true → tier.mending = false
func TestDraftValues_DVElsewhere_AMateWithoutTheServiceBringsItsAddressToNoStage(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	const page = "https://mailpit-${zeropsSubdomainHost}-8025.prg1.zerops.app"
	shared := []platform.ProjectEnvVar{{Key: "MAIL_PAGE", Content: page, Type: platform.ProjectEnvUser}}
	own := []platform.ServiceEnvVar{{Key: "SMTP_HOST", Content: "mailpit", Type: platform.ServiceEnvUser}, {Key: "SMTP_URL", Content: "smtp://mailpit:1025", Type: platform.ServiceEnvUser}}
	client := func(extra ...platform.ServiceStack) platform.Client {
		return recipeReconcileClient(extra...).
			WithProjectEnv(shared).
			WithServiceEnv("svc-appstage", own)
	}
	compose := func(client platform.Client) *groupRecipeComposition {
		t.Helper()
		comp, outcome, ok := composeGroupRecipe(t.Context(), client, lab.hq.client(), lab.rt, lab.stateDir, lab.schemas)
		if !ok {
			t.Fatalf("the recipe did not compose: %+v", outcome)
		}
		t.Cleanup(comp.close)
		return &comp
	}
	mailpit := publicBuildRuntime("svc-mailpit", "mailpit", "alpine@3.21", "https://github.com/zerops-recipe-apps/mailpit-app")
	main := map[string]string{}
	for _, file := range compose(client(mailpit)).files {
		main[file.Path] = file.Body
	}
	lab.hq.landOnMain(hq.RecipeRepo, main)

	// Two lists main does not hold yet, the mail catcher first and last.
	shared = []platform.ProjectEnvVar{
		shared[0],
		{Key: "ORIGINS", Content: page + ",https://app.example.com", Type: platform.ProjectEnvUser},
		{Key: "ORIGINS_LAST", Content: "https://app.example.com," + page, Type: platform.ProjectEnvUser},
	}
	// This Mate's own tier lists it from before: recomposed, it no longer builds it.
	for _, file := range recipeTierFiles(compose(client(publicBuildRuntime("svc-mailpit", "mailpit", "alpine@3.21", ""))).files) {
		if strings.Contains(bundle.TierVaultValue(file.Body, "appstage", "SMTP_HOST"), "mailpit") {
			t.Errorf("%s keeps the address of a mail catcher it no longer builds:\n%s", file.Path, file.Body)
		}
	}
	comp := compose(client())
	// Without its own values, main's AI Agent tier alone tells of the mail catcher.
	own = nil
	for _, composed := range []*groupRecipeComposition{comp, compose(client())} {
		for _, file := range recipeTierFiles(composed.files) {
			var values strings.Builder
			values.WriteString(bundle.TierVaultValue(file.Body, "", "MAIL_PAGE"))
			for _, key := range []string{"ORIGINS", "ORIGINS_LAST"} {
				list := bundle.TierVaultValue(file.Body, "", key)
				if !strings.Contains(list, "https://app.example.com") {
					t.Errorf("%s: %s lost the app's own origin: %q", file.Path, key, list)
				}
				values.WriteString(list)
			}
			for _, host := range bundle.TierHostnames(file.Body) {
				values.WriteString(bundle.TierVaultValue(file.Body, host, "SMTP_HOST") + bundle.TierVaultValue(file.Body, host, "SMTP_URL"))
			}
			if inMate := file.Path == hq.RecipeTierPaths[hq.RecipeTierMate]; strings.Contains(values.String(), "mailpit") != inMate {
				t.Errorf("%s names mailpit: %v, want %v:\n%s", file.Path, !inMate, inMate, file.Body)
			}
		}
	}
	stage := hq.RecipeTierPaths[hq.RecipeTierStage]
	if rest, _, _ := comp.tierWithout[stage]("smtp://mailpit:1025", nil); rest != "smtp://mailpit:1025" {
		t.Errorf("a Mate that does not run the mail catcher corrects main's value to %q", rest)
	}
}

// witness: internal/tools/draft_values.go | if configFile.MatchString(line.File) || environmentWord.MatchString(line.Text) { → if configFile.MatchString(line.File) {
func TestDraftValues_DVConstant_AConstantIsToldFromAReading(t *testing.T) {
	t.Parallel()
	const constant, read, unclear = "constant", "read", "unclear"
	for _, tt := range []struct{ file, line, want string }{
		{"pay.js", "const STRIPE_KEY = \"stripe\"", constant},
		{"pay.ts", "export const STRIPE_KEY: string = 'stripe'", constant},
		{"pay.go", "STRIPE_KEY string = \"stripe\"", constant},
		{"pay.php", "define('STRIPE_KEY', 'stripe');", constant},
		{"names.js", "STRIPE_KEY: 'stripe',", constant},
		{"pay.js", "const STRIPE_KEY = process.env.STRIPE_KEY", read},
		{"pay.py", "STRIPE_KEY = os.environ[\"STRIPE_KEY\"]", read},
		{"pay.php", "$key = getenv('STRIPE_KEY');", read},
		{"zerops.yaml", "STRIPE: ${STRIPE_KEY}", read},
		{".env.example", "STRIPE_KEY=\"\"", read},
		{"settings.py", "STRIPE_KEY: str", unclear},
		{"pay.js", "charge(STRIPE_KEY)", unclear},
		{"pay.php", "config('STRIPE_KEY', 'none')", unclear},
	} {
		got := unclear
		switch fixed, reads := mainLine(hq.Line{File: tt.file, Text: tt.line}, "STRIPE_KEY"); {
		case fixed:
			got = constant
		case reads:
			got = read
		}
		if got != tt.want {
			t.Errorf("%s: %s = %s, want %s", tt.file, tt.line, got, tt.want)
		}
	}
}

// handOverWith is handOverOn for the change on branch "words".
func (l *hqLab) handOverWith(client platform.Client) changeDescriptionResult {
	l.t.Helper()
	return l.handOverOn("words", client)
}

// handOverOn is describe-change with handover for the change on branch, its
// variables read through client.
func (l *hqLab) handOverOn(branch string, client platform.Client) changeDescriptionResult {
	l.t.Helper()
	l.snapshotMate(l.t.Context())
	res, _, err := handleDescribeChange(context.Background(), l.hq.client(), ops.LeaseDeps{SSH: l.ssh, StateDir: l.stateDir, GitRelay: l.gitRelay, Client: client}, l.rt,
		serverWork{schemas: l.schemas}, WorkflowInput{Service: "appdev", Branch: branch, Description: describedWords, Handover: true})
	if err != nil || res.IsError {
		l.t.Fatalf("hand-over = %v, %s", err, resultText(l.t, res))
	}
	var answer changeDescriptionResult
	if err := json.Unmarshal([]byte(resultText(l.t, res)), &answer); err != nil {
		l.t.Fatal(err)
	}
	return answer
}

// witness: internal/tools/draft_values.go | draftCarriesTrailer + strings.Join( → "Brought: " + strings.Join(
// witness: internal/tools/draft_values.go | text = withMarkedLines(text, draftValuesLine, lines) → _ = lines
func TestDraftValues_DVCarry_ADraftsVariablesTravelWithItAndNowhereElse(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	main := lab.hq.recipeFiles("main")
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("API_SHARED_SECRET") + labWorkerSetup, "worker.js": "fetch(process.env.WORKER_URL)\n"})
	opened, text, isError := lab.openChangeFrom("words", "Show the words")
	if isError {
		t.Fatal(text)
	}

	answer := lab.handOverWith(client)

	if got := lab.hq.recipeFiles("main"); !maps.Equal(got, main) {
		t.Error("the hand-over wrote main of the recipe repository")
	}
	if code := lab.hq.codeChangeOn(hq.RecipeRepo, "words"); code == nil || !slices.Contains(code.Joined, hq.RecipeRepo) {
		t.Fatalf("the recipe repository did not join the Draft: %+v (said %q)", code, answer.Message)
	}
	link := map[string][2]string{
		hq.RecipeTierMate: {"appstage", "http://workerstage:8080"}, hq.RecipeTierStage: {"app", "http://worker:8080"}, hq.RecipeTierProduction: {"app", "http://worker:8080"},
	}
	for tier, path := range hq.RecipeTierPaths {
		body := lab.hq.recipeFiles("words")[path]
		if got := bundle.TierVaultValue(body, "", "API_SHARED_SECRET"); !strings.Contains(got, "<@generateRandomString(") || strings.Contains(body, draftValueOwn) {
			t.Errorf("%s gives the project %q, want a secret drawn anew:\n%s", path, got, body)
		}
		if got := bundle.TierVaultValue(body, link[tier][0], "WORKER_URL"); got != link[tier][1] {
			t.Errorf("%s: WORKER_URL = %q, want %q", path, got, link[tier][1])
		}
		if bundle.TierHoldsValue(body, "", "SCRATCH_NOTE") {
			t.Errorf("%s carries a variable nothing names", path)
		}
	}
	const brings = "Brings `API_SHARED_SECRET` and `WORKER_URL` to the app's environments when it merges."
	if got := lab.hq.changeIn("appdev", opened.PullRequest).Body; !strings.Contains(got, brings) {
		t.Errorf("description = %q, want %q in it", got, brings)
	}
	if !strings.Contains(answer.Message, "None of it leaves this Mate before the merge") || !strings.Contains(answer.Message, "in the repositories this Draft touches: `SCRATCH_NOTE`.") {
		t.Errorf("answer = %q, want what travels and what is named nowhere", answer.Message)
	}

	head := lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "rev-parse", "refs/heads/words")
	lab.handOverWith(client)
	if got := lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "rev-parse", "refs/heads/words"); got != head {
		t.Error("a hand-over that brings the same wrote the branch again")
	}

	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("API_SHARED_SECRET") + labWorkerSetup, "worker.js": "\n"})
	lab.handOverWith(client)
	if body := lab.hq.recipeFiles("words")[hq.RecipeTierPaths[hq.RecipeTierStage]]; bundle.TierHoldsValue(body, "app", "WORKER_URL") || !bundle.TierHoldsValue(body, "", "API_SHARED_SECRET") {
		t.Errorf("the Draft no longer names WORKER_URL, its branch holds:\n%s", body)
	}
	if got := lab.hq.changeIn("appdev", opened.PullRequest).Body; strings.Contains(got, "WORKER_URL") || strings.Count(got, "Brings ") != 1 {
		t.Errorf("description = %q, want the dropped variable gone", got)
	}

	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("OTHER") + labWorkerSetup})
	lab.handOverWith(client)
	if got := lab.hq.recipeFiles("words"); !maps.Equal(got, main) {
		t.Error("the Draft names none of them any more, and its branch in the recipe repository differs from main")
	}
	if got := lab.hq.changeIn("appdev", opened.PullRequest).Body; strings.Contains(got, "Brings ") {
		t.Errorf("description = %q, want no variables named", got)
	}
}

// An agent sets a variable where its code runs, on the dev half: main's
// preview, Stage and Production get it with the merge as they get a stage's.
// A value the Draft's zerops.yaml gives travels in the code, one naming what
// only this Mate runs is said, and so is a secret, for this Mate's stage too.
//
// witness: internal/tools/hq_recipe.go | inputs.DevValues = true → inputs.DevValues = false
// witness: internal/tools/draft_values.go | return !n.gives[t.path][host][key] && ( → return (
// witness: internal/tools/draft_values.go | if n.at("", value.Stage).newly[value.Key] && !n.gives → if false && !n.gives
// witness: internal/tools/draft_values.go | host == unset.Host && comp.devHolding(entry) != "" { → host == unset.Host && comp.devHolding(entry) == "-" {
// witness: internal/tools/draft_values.go | if w.drawn[held] { → if false {
// witness: internal/tools/draft_values.go | with zerops_env action=\"request\" serviceHostname=%q → with zerops_propose_env secret=true service=%q
func TestDraftValues_DVDev_AValueSetOnTheDevHalfAloneReachesEachStage(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	client.(*platform.Mock).WithServiceEnv("svc-appdev", []platform.ServiceEnvVar{
		{Key: "RETURN_DAYS", Content: "30", Type: platform.ServiceEnvUser},
		{Key: "WORKER_URL", Content: "http://elsewhere", Type: platform.ServiceEnvUser},
		{Key: "GIVEN", Content: "dev", Type: platform.ServiceEnvUser},
		{Key: "DEV_LOOP", Content: "http://appdev:3000", Type: platform.ServiceEnvUser},
		{Key: "SMTP_PASSWORD", Content: draftValueOwn, Type: platform.ServiceEnvUser, Sensitive: true},
		{Key: "SESSION_SECRET", Content: draftValueOwn, Type: platform.ServiceEnvUser, Sensitive: true},
		{Key: "DEV_NOTE", Content: "x", Type: platform.ServiceEnvUser},
	})
	lab.pushBranch("words", map[string]string{
		"zerops.yaml": strings.ReplaceAll(labZeropsYAMLReading("OTHER"), "envVariables:\n", "envVariables:\n        GIVEN: 1\n"),
		"returns.js":  "days(process.env.RETURN_DAYS, process.env.GIVEN, process.env.DEV_LOOP, process.env.SMTP_PASSWORD, process.env.SESSION_SECRET, process.env.WORKER_URL)\n",
	})
	if _, text, isError := lab.openChangeFrom("words", "Take returns"); isError {
		t.Fatal(text)
	}

	answer := lab.handOverWith(client).Message

	for tier, host := range map[string]string{hq.RecipeTierMate: "appstage", hq.RecipeTierStage: "app", hq.RecipeTierProduction: "app"} {
		path := hq.RecipeTierPaths[tier]
		body := lab.hq.recipeFiles("words")[path]
		if got := bundle.TierVaultValue(body, host, "RETURN_DAYS"); got != "30" {
			t.Errorf("%s gives %s RETURN_DAYS %q, want the dev half's:\n%s", path, host, got, body)
		}
		if got := bundle.TierVaultValue(body, host, "SESSION_SECRET"); !strings.Contains(got, "<@") {
			t.Errorf("%s gives %s SESSION_SECRET %q, want one drawn anew", path, host, got)
		}
		if got := bundle.TierVaultValue(body, host, "WORKER_URL"); !strings.HasPrefix(got, "http://worker") {
			t.Errorf("%s gives %s WORKER_URL %q, want the stage's own", path, host, got)
		}
		for _, key := range []string{"GIVEN", "DEV_LOOP", "SMTP_PASSWORD", "DEV_NOTE"} {
			if bundle.TierHoldsValue(body, host, key) {
				t.Errorf("%s gives %s %s:\n%s", path, host, key, body)
			}
		}
	}
	for _, want := range []string{
		"Of these, `RETURN_DAYS` is set here on appdev and not on appstage, so what runs as appstage gets the value appdev holds",
		"`DEV_LOOP` is set on appdev and not on appstage or workerstage, and its value names appdev, which only this Mate runs",
		"The value of `SMTP_PASSWORD` is set by hand on the service app itself",
		"appdev holds `SMTP_PASSWORD` in this Mate and its main preview appstage lacks it",
		"ask the person for it there too, with zerops_env action=\"request\" serviceHostname=\"appstage\" key=\"SMTP_PASSWORD\" why=",
	} {
		if strings.Count(answer, want) != 1 {
			t.Errorf("answer = %q, want once %q", answer, want)
		}
	}
	if strings.Contains(answer, "is set by hand on the service appdev") || strings.Contains(answer, "is set by hand on the service appstage") || strings.Contains(answer, draftValueOwn) {
		t.Errorf("answer = %q, want the secret said for what every environment runs, and no value", answer)
	}
}

// Main holds the number as a constant and the Draft reads it from the variable
// of the same name instead, on that very line: the Draft brings it.
//
// witness: internal/tools/draft_values.go | bool { return onMain[key][line] || onUnder[key][line] }) → bool { return onMain[key][line] || onUnder[key][line] || len(onMain[key]) > 0 })
func TestDraftValues_DVLine_AConstantOfTheSameNameOnMainIsNoReadingOfIt(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	client.(*platform.Mock).WithServiceEnv("svc-appdev", []platform.ServiceEnvVar{{Key: "RETURN_DAYS", Content: "30", Type: platform.ServiceEnvUser}})
	lab.hq.landOnMain("appdev", map[string]string{"returns.js": "const RETURN_DAYS = 14\n"})
	lab.pushBranch("words", map[string]string{"returns.js": "const RETURN_DAYS = process.env.RETURN_DAYS\n"})
	if _, text, isError := lab.openChangeFrom("words", "Take returns"); isError {
		t.Fatal(text)
	}

	answer := lab.handOverWith(client).Message

	if got := bundle.TierVaultValue(lab.hq.recipeFiles("words")[hq.RecipeTierPaths[hq.RecipeTierStage]], "app", "RETURN_DAYS"); got != "30" {
		t.Errorf("Stage's RETURN_DAYS = %q, want the dev half's; answer = %q", got, answer)
	}
}

// Main changes the line that names a variable while a Draft that touches other
// files stays behind it: the Draft's older line is not the Draft's own, so it
// brings nothing.
//
// witness: internal/tools/draft_values.go | bool { return onBase[key][line] }) → bool { return onBase[key][line] && line.File == "" })
func TestDraftValues_DVBehind_ALineMainChangedSinceIsNotTheDrafts(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	client.(*platform.Mock).WithServiceEnv("svc-appdev", []platform.ServiceEnvVar{{Key: "RETURN_DAYS", Content: "30", Type: platform.ServiceEnvUser}})
	lab.hq.landOnMain("appdev", map[string]string{"returns.js": "days(process.env.RETURN_DAYS)\n"})
	if out, err := lab.devGit().ExecSSH(t.Context(), "appdev", "cd /var/www && git fetch -q origin main && git reset -q --hard FETCH_HEAD"); err != nil {
		t.Fatalf("starting from main: %v\n%s", err, out)
	}
	lab.pushBranch("words", map[string]string{"ui.css": "a{}\n"})
	lab.hq.landOnMain("appdev", map[string]string{"returns.js": "days(process.env.RETURN_DAYS, 1)\n"})
	if _, text, isError := lab.openChangeFrom("words", "Style the page"); isError {
		t.Fatal(text)
	}

	answer := lab.handOverWith(client).Message

	if strings.Contains(answer, "The Draft brings") || !strings.Contains(answer, "Main's code already names it") {
		t.Errorf("answer = %q, want nothing brought and the value named as main's", answer)
	}
}

// Main's code already names what an agent then set on the dev half alone: the
// hand-over says main's preview, Stage and Production run without it, and the
// way it names brings it.
//
// witness: internal/tools/draft_values.go | !tier.tookOut(entry) && comp.devHolding(entry) != "" { → false {
// witness: internal/tools/draft_values.go | r.ZeropsYAMLBody = cmp.Or(files[repo], r.ZeropsYAMLBody) → r.ZeropsYAMLBody = files[repo]
func TestDraftValues_DVDevMain_AValueMainNamesAndTheDevHalfAloneHoldsIsSaid(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	client.(*platform.Mock).WithServiceEnv("svc-appdev", []platform.ServiceEnvVar{{Key: "RETURN_DAYS", Content: "30", Type: platform.ServiceEnvUser}})
	lab.hq.landOnMain("appdev", map[string]string{"returns.js": "days(process.env.RETURN_DAYS)\n"})
	lab.pushBranch("words", map[string]string{"returns.js": "days(process.env.RETURN_DAYS)\nshow()\n"})
	if _, text, isError := lab.openChangeFrom("words", "Take returns"); isError {
		t.Fatal(text)
	}
	const said = "appdev holds `RETURN_DAYS` and appstage does not. Main's code already names it"

	if answer := lab.handOverWith(client).Message; strings.Count(answer, said) != 1 {
		t.Errorf("answer = %q, want once %q", answer, said)
	}

	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("OTHER") + "# RETURN_DAYS\n"})
	if answer := lab.handOverWith(client).Message; strings.Contains(answer, said) {
		t.Errorf("answer = %q, want it brought", answer)
	}
	if got := bundle.TierVaultValue(lab.hq.recipeFiles("words")[hq.RecipeTierPaths[hq.RecipeTierStage]], "app", "RETURN_DAYS"); got != "30" {
		t.Errorf("Stage's RETURN_DAYS = %q, want the dev half's", got)
	}
}

// Main's zerops.yaml gives a variable its value and the Draft takes that line
// out, its value set where the code runs instead: no line of the Draft names
// the variable, and the merged code needs it everywhere.
//
// witness: internal/tools/draft_values.go | n.moved[setup][key] = true → n.moved[setup][key] = false; delete(n.moved, setup)
// witness: internal/tools/draft_values.go | if setup != "" && of != setup { → if setup == "none" && of != setup {
func TestDraftValues_DVMoved_AVariableTakenOutOfTheCodesSettingsTravels(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	client.(*platform.Mock).WithServiceEnv("svc-appdev", []platform.ServiceEnvVar{{Key: "RETURN_DAYS", Content: "30", Type: platform.ServiceEnvUser}})
	taken := labZeropsYAMLReading("OTHER") + labWorkerSetup
	given := strings.ReplaceAll(taken, "envVariables:\n", "envVariables:\n        RETURN_DAYS: 14\n")
	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": given, "returns.js": "days(process.env.RETURN_DAYS)\n"})
	if out, err := lab.devGit().ExecSSH(t.Context(), "appdev", "cd /var/www && git fetch -q origin main && git reset -q --hard FETCH_HEAD"); err != nil {
		t.Fatalf("starting from main: %v\n%s", err, out)
	}
	lab.pushBranch("words", map[string]string{"ui.css": "a{}\n"})
	if _, text, isError := lab.openChangeFrom("words", "Take returns"); isError {
		t.Fatal(text)
	}
	if answer := lab.handOverWith(client).Message; strings.Contains(answer, "The Draft brings") || strings.Contains(answer, "holds `RETURN_DAYS` and appstage") {
		t.Errorf("answer = %q, want nothing said of a variable the code gives appstage", answer)
	}

	lab.pushBranch("words", map[string]string{"zerops.yaml": taken})
	answer := lab.handOverWith(client).Message

	if !strings.Contains(answer, "The Draft brings `RETURN_DAYS`") {
		t.Fatalf("answer = %q, want the variable named as brought", answer)
	}
	for tier, host := range map[string]string{hq.RecipeTierMate: "appstage", hq.RecipeTierStage: "app", hq.RecipeTierProduction: "app"} {
		body := lab.hq.recipeFiles("words")[hq.RecipeTierPaths[tier]]
		if got := bundle.TierVaultValue(body, host, "RETURN_DAYS"); got != "30" {
			t.Errorf("the %s tier gives %s RETURN_DAYS %q, want the dev half's:\n%s", tier, host, got, body)
		}
		for _, worker := range []string{"worker", "workerstage"} {
			if bundle.TierHoldsValue(body, worker, "RETURN_DAYS") {
				t.Errorf("the %s tier gives %s RETURN_DAYS, whose setup never had it:\n%s", tier, worker, body)
			}
		}
	}
}

// A person writes their own value into a tier on the Draft's branch: every
// hand-over after that leaves it, also one that changes the rest.
//
// witness: internal/tools/draft_values.go | now := state{value, held, !byZcp} → now := state{value, held, !byZcp && !placed}
// witness: internal/tools/draft_values.go | kept[e.host] = append(kept[e.host], e.key) → _ = kept
func TestDraftValues_DVKept_AValueAPersonChangedOnTheBranchStays(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("API_SHARED_SECRET"), "worker.js": "fetch(process.env.WORKER_URL)\n"})
	if _, text, isError := lab.openChangeFrom("words", "Show the words"); isError {
		t.Fatal(text)
	}
	lab.handOverWith(client)
	stage := hq.RecipeTierPaths[hq.RecipeTierStage]
	lab.editRecipeBranch(stage, func(body string) (string, error) {
		return strings.Replace(body, "http://worker:8080", "http://worker:9090", 1), nil
	})
	holds := func(when, secret string) {
		t.Helper()
		body := lab.hq.recipeFiles("words")[stage]
		if got := bundle.TierVaultValue(body, "app", "WORKER_URL"); got != "http://worker:9090" {
			t.Errorf("%s WORKER_URL = %q, want the person's:\n%s", when, got, body)
		}
		if got := bundle.TierHoldsValue(body, "", "API_SHARED_SECRET"); got != (secret == "held") {
			t.Errorf("%s API_SHARED_SECRET held = %t, want it %s", when, got, secret)
		}
	}

	lab.handOverWith(client)
	holds("after a hand-over", "held")

	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("OTHER")})
	lab.handOverWith(client)
	holds("after one that takes the secret out", "gone")

	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("API_SHARED_SECRET")})
	lab.handOverWith(client)
	holds("after one that brings it back", "held")

	client.(*platform.Mock).WithServiceEnv("svc-appstage", nil)
	answer := lab.handOverWith(client).Message
	holds("after one in a Mate that lacks the variable", "held")
	if !strings.Contains(answer, "The Draft brings `API_SHARED_SECRET` and `WORKER_URL`") {
		t.Errorf("answer = %q, want the person's value named as brought", answer)
	}

	lab.pushBranch("words", map[string]string{"worker.js": "\n"})
	lab.handOverWith(client)
	if body := lab.hq.recipeFiles("words")[stage]; bundle.TierHoldsValue(body, "app", "WORKER_URL") {
		t.Errorf("the Draft names WORKER_URL no more, its branch holds:\n%s", body)
	}
}

// A value a person wrote into one tier before zcp brought its key stays as they
// wrote it, and one they took out of a tier stays out, at every hand-over
// after; the other tiers get both.
//
// witness: internal/tools/draft_values.go | || w.leaves(t, branchEntry{host, key}) → || false
// witness: internal/tools/draft_values.go | byZcp := strings.Contains(commit.Message, "\n"+draftCarriesTrailer) → byZcp := strings.Contains(commit.Message, "\n"+draftCarriesTrailer) || commit.SHA != commits[0].SHA
func TestDraftValues_DVTheirs_ATierAPersonWroteOrTookOutOfStaysTheirs(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	worker := map[string]string{"zerops.yaml": labZeropsYAMLReading("OTHER"), "worker.js": "fetch(process.env.WORKER_URL)\n"}
	lab.pushBranch("words", worker)
	if _, text, isError := lab.openChangeFrom("words", "Show the words"); isError {
		t.Fatal(text)
	}
	lab.handOverWith(client)
	stage, production := hq.RecipeTierPaths[hq.RecipeTierStage], hq.RecipeTierPaths[hq.RecipeTierProduction]
	lab.editRecipeBranch(production, func(body string) (string, error) {
		return strings.Replace(body, "project:\n", "project:\n  vault:\n    API_SHARED_SECRET: {value: theirs, sensitive: true}\n", 1), nil
	})
	lab.editRecipeBranch(stage, func(body string) (string, error) {
		return bundle.RemoveTierVaultValues(body, "app", []string{"WORKER_URL"})
	})
	worker["zerops.yaml"] = labZeropsYAMLReading("API_SHARED_SECRET")
	lab.pushBranch("words", worker)

	for _, when := range []string{"the first hand-over", "the second"} {
		answer := lab.handOverWith(client)
		files := lab.hq.recipeFiles("words")
		if got := bundle.TierVaultValue(files[production], "", "API_SHARED_SECRET"); !strings.Contains(got, "theirs") {
			t.Errorf("%s: Production's API_SHARED_SECRET = %q, want the person's (said %q)", when, got, answer.Message)
		}
		if bundle.TierHoldsValue(files[stage], "app", "WORKER_URL") || !strings.Contains(answer.Message, "`WORKER_URL` in "+tierTitle(stage)) {
			t.Errorf("%s: Stage's WORKER_URL came back or is not named (said %q)", when, answer.Message)
		}
		if !bundle.TierHoldsValue(files[stage], "", "API_SHARED_SECRET") || !bundle.TierHoldsValue(files[production], "app", "WORKER_URL") {
			t.Errorf("%s: a tier nobody edited lacks what the Draft brings (said %q)", when, answer.Message)
		}
	}
}

// sentence: DV-KEPTINCLUDE
//
// witness: internal/tools/draft_values.go | if len(kept) > 0 { → if false {
// witness: internal/hq/scratch.go | Parents: strings.Fields(parents) → Parents: strings.Fields(parents[:0])
func TestDraftValues_DVKeptInclude_AValueAPersonChangedStaysOnceTheDraftIncludesAChange(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	lab.pushBranch("words", map[string]string{"worker.js": "fetch(process.env.WORKER_URL)\n"})
	if _, text, isError := lab.openChangeFrom("words", "Show the words"); isError {
		t.Fatal(text)
	}
	lab.handOverWith(client)
	stage := hq.RecipeTierPaths[hq.RecipeTierStage]
	lab.editRecipeBranch(stage, func(body string) (string, error) {
		return strings.Replace(body, "http://worker:8080", "http://worker:9090", 1), nil
	})
	lab.includeInRecipeBranch()

	lab.handOverWith(client)

	if body := lab.hq.recipeFiles("words")[stage]; bundle.TierVaultValue(body, "app", "WORKER_URL") != "http://worker:9090" {
		t.Errorf("the Draft that includes a change since holds WORKER_URL as\n%s\nwant the person's", body)
	}
}

// includeInRecipeBranch merges a change of main's into "words" of the recipe
// repository, as a hand-over that includes it does (carryIncluded).
func (l *hqLab) includeInRecipeBranch() {
	l.t.Helper()
	ctx, clone := l.t.Context(), filepath.Join(l.t.TempDir(), "group")
	git := func(args ...string) {
		l.hq.git(ctx, clone, append([]string{"-c", "user.name=Mate", "-c", "user.email=mate@example.invalid"}, args...)...)
	}
	l.hq.git(ctx, "", "clone", "-q", "-b", "words", l.hq.repoDir(labApp, hq.RecipeRepo), clone)
	git("checkout", "-q", "-b", "included", "origin/main")
	git("commit", "-q", "--allow-empty", "-m", zcpTierMessage("Add a part"))
	git("checkout", "-q", "words")
	git("merge", "-q", "--no-ff", "-m", zcpTierMessage("Merge #3 into words, which includes it"), "included")
	git("push", "-q", "origin", "words")
}

// editRecipeBranch is a person's commit on "words" of the recipe repository.
func (l *hqLab) editRecipeBranch(path string, edit func(body string) (string, error)) {
	l.t.Helper()
	l.editRecipeOn("words", path, edit)
}

func (l *hqLab) editRecipeOn(branch, path string, edit func(body string) (string, error)) {
	l.t.Helper()
	ctx, clone := l.t.Context(), filepath.Join(l.t.TempDir(), "group")
	l.hq.git(ctx, "", "clone", "-q", "-b", branch, l.hq.repoDir(labApp, hq.RecipeRepo), clone)
	body := l.hq.recipeFiles(branch)[path]
	edited, err := edit(body)
	if err != nil || edited == body {
		l.t.Fatalf("no edit of %s (%v):\n%s", path, err, body)
	}
	// The clone is not on disk while the lab replays its recording.
	file := filepath.Join(clone, path)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(edited), 0o600); err != nil {
		l.t.Fatal(err)
	}
	l.hq.git(ctx, clone, "-c", "user.name=Person", "-c", "user.email=person@example.invalid", "commit", "-qam", "An edit of a person's")
	l.hq.git(ctx, clone, "push", "-q", "origin", branch)
}

// The pass by itself proposes nothing a waiting Draft reads, and brings a
// link or a Shared variable once main's code names it and main's tiers lack
// it.
//
// witness: internal/tools/draft_values.go | return at.onMain[key] && (host == "" || !at.newly[key]) → return at.onMain != nil
// witness: internal/tools/hq_recipe.go | 	if handOver != nil { → 	if true {
func TestGroupRecipeFollow_DVPass_TheItselfPassLeavesADraftsVariablesToIt(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	set := json.RawMessage(`{"action":"set"}`)
	code := map[string]string{"zerops.yaml": labZeropsYAMLReading("API_SHARED_SECRET"), "worker.js": "fetch(process.env.WORKER_URL)\n"}
	lab.pushBranch("words", code)
	opened, text, isError := lab.openChangeFrom("words", "Show the words")
	if isError {
		t.Fatal(text)
	}
	before := len(lab.hq.changes)
	if said := lab.followRecipe(client, "zerops_env", set); len(lab.hq.changes) != before {
		t.Fatalf("the pass proposed a waiting Draft's variables (said %q)", said)
	}
	lab.hq.mergeChange("appdev", opened.PullRequest)
	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": code["zerops.yaml"] + "  - setup: worker\n    run:\n      base: nodejs@22\n      envVariables:\n        MAIL: ${MAIL_API_KEY}\n      start: node worker.js\n"})
	// Asked for and not saved: the person may have declined it.
	req := &ops.EnvRequestResult{Key: "MAIL_API_KEY", Scope: ops.EnvRequestScopeShared}
	if _, _, err := ops.ClaimVaultAsk(lab.stateDir, req, ops.NewVaultAsk(req, time.Now())); err != nil {
		t.Fatal(err)
	}
	said := lab.followRecipe(client, "zerops_env", set)
	if len(lab.hq.changes) != before+1 {
		t.Fatalf("main names variables its tiers lack, and the pass proposed nothing (said %q)", said)
	}
	if title := lab.hq.changes[before].Title; strings.Contains(title, "MAIL_API_KEY") || slices.ContainsFunc(said, func(line string) bool { return strings.Contains(line, "MAIL_API_KEY") }) {
		t.Errorf("the pass proposed %q (said %q), a value a person was only asked for", title, said)
	}
}

// A tier composed anew for a new shape carries what main's code needs and
// none of what a waiting Draft or nothing names.
//
// witness: internal/tools/hq_recipe_own.go | || bundle.TierGainsAddress(body, composed, host) → || false
// witness: internal/tools/hq_recipe_own.go | if file.Body, err = withoutDraftValues(ctx, comp, file.Path, mainBody, file.Body); err != nil { → if err != nil {
func TestGroupRecipe_DVAnew_ATierProposedAnewLeavesADraftsVariablesToIt(t *testing.T) {
	t.Parallel()
	lab, _ := draftValuesLab(t)
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("API_SHARED_SECRET"), "worker.js": "fetch(process.env.WORKER_URL, process.env.IMAGES_URL)\n"})
	if _, text, isError := lab.openChangeFrom("words", "Show the words"); isError {
		t.Fatal(text)
	}
	const recipes = "https://github.com/zerops-recipe-apps/"
	cache := platform.ServiceStack{ID: "svc-cache", Name: "cache", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "valkey:single@7", ServiceStackTypeCategoryName: "USER"}}
	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": labZeropsYAMLReading("cache_hostname") + "  - setup: worker\n    run:\n      base: nodejs@22\n      start: node worker.js\n"})
	outcome := lab.proposeRecipe(recipeReconcileClient(workerStage, cache,
		publicBuildRuntime("svc-imgproxy", "imgproxy", "alpine@3.21", recipes+"imgproxy-app"),
		publicBuildRuntime("svc-search", "search", "alpine@3.21", recipes+"search-app"),
	).WithProjectEnv([]platform.ProjectEnvVar{
		{Key: "API_SHARED_SECRET", Content: draftValueOwn, Type: platform.ProjectEnvUser, Sensitive: true},
		{Key: "IMAGES_URL", Content: "http://imgproxy:8080", Type: platform.ProjectEnvUser},
	}).WithServiceEnv("svc-appstage", []platform.ServiceEnvVar{
		{Key: "WORKER_URL", Content: "http://workerstage:8080", Type: platform.ServiceEnvUser},
	}))
	if !outcome.Created {
		t.Fatalf("a new service proposed no tier anew: %+v", outcome)
	}
	for _, path := range hq.RecipeTierPaths {
		body := lab.hq.recipeFiles(recipeBranch(outcome.Change))[path]
		if !strings.Contains(body, "hostname: cache") {
			t.Errorf("%s lacks the new service:\n%s", path, body)
		}
		if strings.Contains(body, "API_SHARED_SECRET") || strings.Contains(body, "WORKER_URL") || strings.Contains(body, "imgproxy:8080") || bundle.TierListsService(body, "imgproxy") {
			t.Errorf("%s carries the waiting Draft's variables, or a service only they name:\n%s", path, body)
		}
		if path == hq.RecipeTierPaths[hq.RecipeTierMate] && !bundle.TierListsService(body, "search") {
			t.Errorf("%s lost a service no value names:\n%s", path, body)
		}
	}
}

// twoRepositoriesLab is a lab whose app is two parts, each with a repository
// of its own, the second the pair dev and stage of setup web, the recipe of both
// on main, and a client over both.
func twoRepositoriesLab(t *testing.T, dev, stage string) (*hqLab, *platform.Mock) {
	t.Helper()
	lab := newRecipeLab(t)
	labHistory(t, lab.addPair(dev, stage), map[string]string{"zerops.yaml": setupsYAML("web")})
	lab.wire()
	if err := workflow.UpdateServiceMeta(lab.stateDir, dev, func(m *workflow.ServiceMeta) error {
		m.PrimarySetupName = "web"
		m.SetStageSetup(stage, "web")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": setupsYAML("api", "prod")})
	lab.hq.landOnMain(dev, map[string]string{"zerops.yaml": setupsYAML("web")})
	lab.hq.seed(hq.RecipeRepo)
	web := func(name string) platform.ServiceStack {
		service := workerStage
		service.ID, service.Name = "svc-"+name, name
		return service
	}
	client := recipeReconcileClient(web(dev), web(stage))
	if outcome := lab.proposeRecipe(client); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	return lab, client
}

// Two parts in two repositories hold variables of the same names, and a Draft
// of one part's code alone names them. The second part's names are its own, or
// one of them is, in another tier, the first part's.
//
// witness: internal/tools/draft_values.go | if from, known := n.builtFrom[path][host]; known { → if from, known := n.builtFrom[path][host]; known && from.repo == "" {
// witness: internal/tools/draft_values.go | if from, known := n.builtFrom[path][host]; known { → if from, known := n.builtFrom[hq.RecipeTierPaths[hq.RecipeTierStage]][host]; known {
// witness: internal/tools/hq_recipe_required.go | names.at(tier.ImportPath(), u.Host).brings(u.Key) → names.brings(u.Key)
// witness: internal/tools/hq_recipe.go | comp.inputs = inputs → comp.inputs.Name = inputs.Name
func TestDraftValues_DVRepo_AServicesVariableFollowsTheCodeOfItsOwnRepository(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, tt := range []struct{ name, dev, stage, there string }{
		{"names of its own", "webdev", "webstage", "web"},
		{"a name of the other part's", "appstagedev", "appstagestage", "appstage"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab, client := twoRepositoriesLab(t, tt.dev, tt.stage)
			secret := platform.ServiceEnvVar{Key: "SMTP_PASSWORD", Content: draftValueOwn, Type: platform.ServiceEnvUser, Sensitive: true}
			client.WithServiceEnv("svc-appstage", []platform.ServiceEnvVar{secret, {Key: "RETURN_DAYS", Content: "30", Type: platform.ServiceEnvUser}}).
				WithServiceEnv("svc-"+tt.stage, []platform.ServiceEnvVar{secret, {Key: "RETURN_DAYS", Content: "7", Type: platform.ServiceEnvUser}}).
				WithServiceEnv("svc-"+tt.dev, []platform.ServiceEnvVar{{Key: "API_URL", Content: "http://" + tt.dev + ":3000", Type: platform.ServiceEnvUser}})
			lab.hq.landOnMain(tt.dev, map[string]string{"mail.js": "send(process.env.SMTP_PASSWORD)\n"})
			lab.pushBranch("words", map[string]string{"zerops.yaml": setupsYAML("api", "prod"), "returns.js": "days(process.env.RETURN_DAYS, process.env.API_URL)\nsend(process.env.SMTP_PASSWORD)\n"})
			if _, text, isError := lab.openChangeFrom("words", "Take returns"); isError {
				t.Fatal(text)
			}

			answer := lab.handOverWith(client).Message

			for tier, hosts := range map[string][2]string{hq.RecipeTierMate: {"appstage", tt.stage}, hq.RecipeTierStage: {"app", tt.there}} {
				body := lab.hq.recipeFiles("words")[hq.RecipeTierPaths[tier]]
				if got := bundle.TierVaultValue(body, hosts[0], "RETURN_DAYS"); got != "30" {
					t.Errorf("%s's %s has RETURN_DAYS %q, want what its stage here holds:\n%s", tier, hosts[0], got, body)
				}
				if !bundle.TierListsService(body, hosts[1]) || bundle.TierHoldsValue(body, hosts[1], "RETURN_DAYS") {
					t.Errorf("%s's %s has a RETURN_DAYS, which no code of its own names:\n%s", tier, hosts[1], body)
				}
			}
			if strings.Contains(answer, "API_URL") {
				t.Errorf("answer = %q, want nothing of a value of the other part's its code does not name", answer)
			}

			lab.snapshotMate(t.Context())
			comp, outcome, ok := composeGroupRecipe(t.Context(), client, lab.hq.client(), lab.rt, lab.stateDir, lab.schemas)
			if !ok {
				t.Fatalf("the recipe does not compose: %+v", outcome)
			}
			defer comp.close()
			required := strings.Join(outcome.Required, "\n")
			if want := "SMTP_PASSWORD in runtime \"" + tt.there + "\""; !strings.Contains(required, want) || strings.Contains(required, "runtime \"app\"") {
				t.Errorf("required %q, want %s alone asked for: main reads it there, the Draft brings app's", required, want)
			}
		})
	}
}

// witness: internal/tools/draft_values.go | if e.host == draftProject { → if false {
func TestDraftValues_DVHostProject_AServiceNamedProjectIsNotTheProject(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	project := workerStage
	project.ID, project.Name = "svc-projectstage", "projectstage"
	if outcome := lab.proposeRecipe(addWorkerAs(t, lab, project)); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	client := recipeReconcileClient(project).
		WithProjectEnv([]platform.ProjectEnvVar{{Key: "SITE_NAME", Content: "Shop", Type: platform.ProjectEnvUser}}).
		WithServiceEnv("svc-projectstage", []platform.ServiceEnvVar{{Key: "RETURN_DAYS", Content: "30", Type: platform.ServiceEnvUser}})
	stage := hq.RecipeTierPaths[hq.RecipeTierStage]
	main := lab.hq.recipeFiles("main")[stage]
	lab.pushBranch("words", map[string]string{"returns.js": "days(process.env.RETURN_DAYS, process.env.SITE_NAME)\n"})
	if _, text, isError := lab.openChangeFrom("words", "Take returns"); isError {
		t.Fatal(text)
	}

	lab.handOverWith(client)

	body := lab.hq.recipeFiles("words")[stage]
	if got := bundle.TierVaultValue(body, "project", "RETURN_DAYS"); got != "30" || !bundle.TierHoldsValue(body, "", "SITE_NAME") {
		t.Fatalf("Stage's service project has RETURN_DAYS %q, want 30, and the project SITE_NAME:\n%s", got, body)
	}
	lab.pushBranch("words", map[string]string{"returns.js": "\n"})
	lab.handOverWith(client)
	if body := lab.hq.recipeFiles("words")[stage]; body != main {
		t.Errorf("the Draft names neither any more, its branch holds:\n%s", body)
	}
}
