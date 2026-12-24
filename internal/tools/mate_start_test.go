package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// startCall sends one start of a Mate's new parts, as zerops_workflow does.
func (f *pooledPlanFixture) startCall(t *testing.T, engine *workflow.Engine, input WorkflowInput) (string, bool) {
	t.Helper()
	input.Action, input.Workflow = "start", workflowBootstrap
	if !startsMatePlan(input, f.rt) {
		t.Fatal("a Mate's start is not taken as its one call")
	}
	steps := bootstrapSteps{client: f.client, projectID: "p1", stateDir: f.dir, rt: f.rt}
	result := handleMateStart(context.Background(), engine, input, steps, f.birth)
	return extractText(result), result.IsError
}

// shortParts is a plan as the start's guide writes it: a pool and its type.
func shortParts(names ...string) []workflow.BootstrapTarget {
	plan := make([]workflow.BootstrapTarget, 0, len(names))
	for _, n := range names {
		plan = append(plan, workflow.BootstrapTarget{Runtime: workflow.RuntimeTarget{DevHostname: n + "pool", Type: "nodejs@22"}})
	}
	return plan
}

// witness: internal/tools/mate_start.go | case classic && (!atDiscover || state.Intent == input.Intent): → case false:
func TestMateStart_MSOneCall_ThePlanInTheStartRunsTheBirth(t *testing.T) {
	t.Parallel()
	f := newPooledPlanFixture(t)
	engine := workflow.NewMateEngine(f.dir, workflow.EnvContainer, nil)
	call := WorkflowInput{Route: "classic", Intent: "two parts", Repository: "l2fmono", Code: codeNew, Plan: shortParts("lfa", "lfb")}
	var session string
	for n := 1; n <= 2; n++ {
		text, isError := f.startCall(t, engine, call)
		if !isError || !strings.Contains(text, "HQ did not ensure the repository") {
			t.Fatalf("call %d did not reach the birth:\n%s", n, text)
		}
		if hqCalls, _ := f.calls(); hqCalls != n {
			t.Fatalf("after call %d the birth asked HQ %d times", n, hqCalls)
		}
		state, err := engine.GetState()
		if err != nil || state.Intent != "two parts" || state.Bootstrap.CurrentStepName() != workflow.StepDiscover {
			t.Fatalf("call %d left the bootstrap at %+v: %v", n, state, err)
		}
		if n == 2 && engine.SessionID() != session {
			t.Errorf("the same call opened another bootstrap: %s after %s", engine.SessionID(), session)
		}
		session = engine.SessionID()
	}
	outside := f.rt
	outside.MateEnabled = false
	if startsMatePlan(WorkflowInput{Workflow: workflowBootstrap}, outside) || startsMatePlan(WorkflowInput{Workflow: workflowBootstrap, Route: "adopt"}, f.rt) {
		t.Error("a start outside a Mate, or an adoption, is taken as the one call")
	}
}

// witness: internal/tools/mate_start.go | if len(input.Plan) == 0 { → if false {
func TestMateStart_MSGuide_AStartWithoutAPlanOpensNothing(t *testing.T) {
	t.Parallel()
	f := newPooledPlanFixture(t)
	engine := workflow.NewMateEngine(f.dir, workflow.EnvContainer, nil)
	text, isError := f.startCall(t, engine, WorkflowInput{Intent: "a guest book"})
	if isError || !strings.Contains(text, "Nothing has started") || !strings.Contains(text, "New parts start by one call") {
		t.Fatalf("the start without a plan does not answer the call that carries it:\n%s", text)
	}
	if !strings.Contains(text, `"completed":0`) {
		t.Errorf("the guide reads as an app set up:\n%s", text)
	}
	if strings.Contains(text, "routeOptions") {
		t.Errorf("the start answers a menu:\n%s", text)
	}
	if engine.SessionID() != "" {
		t.Errorf("a bootstrap %s was opened", engine.SessionID())
	}
}

// witness: internal/tools/mate_start.go | if err := workflow.DropInterruptedBootstraps(engine.StateDir(), targets); err != nil { → if err := error(nil); err != nil {
// witness: internal/workflow/interrupted_drop.go | return slices.ContainsFunc(targetHostnames(t), func(h string) bool { return slices.Contains(planned, h) }) → return true
func TestMateStart_MSTakeOver_TheSamePartsOfAnInterruptedBootstrapStart(t *testing.T) {
	t.Parallel()
	f := newPooledPlanFixture(t)
	other := startedMateEngine(t, f.dir)
	completedPooledDiscover(t, other, pooledParts("site"), "site")
	otherID := interrupted(t, other)
	first := startedMateEngine(t, f.dir)
	completedPooledDiscover(t, first, pooledParts("lfa", "lfb"), "l2fmono")
	firstID := interrupted(t, first)

	text, isError := f.startCall(t, workflow.NewMateEngine(f.dir, workflow.EnvContainer, nil),
		WorkflowInput{Intent: "two parts", Repository: "l2fmono", Code: codeNew, Plan: shortParts("lfa", "lfb")})
	if !isError || !strings.Contains(text, "HQ did not ensure the repository") {
		t.Fatalf("the start did not take the interrupted parts over:\n%s", text)
	}
	interruptedNow := workflow.InterruptedBootstraps(f.dir)
	left := make([]string, 0, len(interruptedNow))
	for _, s := range interruptedNow {
		left = append(left, s.SessionID)
	}
	if len(left) != 1 || left[0] != otherID {
		t.Errorf("interrupted bootstraps left %v, want only %s (not %s)", left, otherID, firstID)
	}
}

// finishedStart is a Mate engine whose bootstrap of lfa and lfb has ended.
func finishedStart(t *testing.T, dir string) *workflow.Engine {
	t.Helper()
	engine := startedMateEngine(t, dir)
	completedPooledDiscover(t, engine, pooledParts("lfa", "lfb"), "l2fmono")
	for _, step := range []string{workflow.StepProvision, workflow.StepClose} {
		if _, err := engine.BootstrapComplete(context.Background(), step, "the parts stand", nil); err != nil {
			t.Fatalf("complete %s: %v", step, err)
		}
	}
	return engine
}

// servicesNamed are active services of these hostnames.
func servicesNamed(names ...string) []platform.ServiceStack {
	services := make([]platform.ServiceStack, 0, len(names))
	for _, n := range names {
		services = append(services, platform.ServiceStack{ID: "s-" + n, Name: n})
	}
	return services
}

// witness: internal/tools/mate_start.go | 			if !live[h] { → 			if false {
// witness: internal/tools/mate_start.go | if stand, err = plannedPartsStand(ctx, steps, targets); err != nil { → if stand, err = plannedPartsStand(ctx, steps, targets); false {
func TestMateStart_MSGone_AFinishedStartIsNoAnswerForDeletedParts(t *testing.T) {
	t.Parallel()
	call := WorkflowInput{Intent: "two parts", Repository: "l2fmono", Code: codeNew, Plan: shortParts("lfa", "lfb")}

	f := newPooledPlanFixture(t)
	f.client.WithServices(servicesNamed("lfapool", "lfastage", "lfbpool"))
	text, isError := f.startCall(t, finishedStart(t, f.dir), call)
	if hqCalls, _ := f.calls(); !isError || hqCalls == 0 {
		t.Errorf("a stage deleted since: the birth did not run again (%d HQ calls):\n%s", hqCalls, text)
	}

	unread := newPooledPlanFixture(t)
	unread.client.WithError("ListServicesDirect", errors.New("the platform did not answer"))
	text, isError = unread.startCall(t, finishedStart(t, unread.dir), call)
	if hqCalls, imports := unread.calls(); !isError || hqCalls != 0 || imports != 0 || !strings.Contains(text, "did not read") {
		t.Errorf("services not read: %d HQ calls, %d imports, want a refusal that says so:\n%s", hqCalls, imports, text)
	}
}

// witness: internal/tools/mate_start.go | if err != nil && engine.SessionID() != "" { → if false {
func TestMateStart_MSUnread_ABootstrapThatDoesNotReadIsNotNone(t *testing.T) {
	t.Parallel()
	f := newPooledPlanFixture(t)
	engine := startedMateEngine(t, f.dir)
	if err := os.WriteFile(filepath.Join(f.dir, "sessions", engine.SessionID()+".json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	text, isError := f.startCall(t, engine, WorkflowInput{Intent: "two parts", Repository: "l2fmono", Code: codeNew, Plan: shortParts("lfa", "lfb")})
	if hqCalls, imports := f.calls(); !isError || hqCalls != 0 || imports != 0 || !strings.Contains(text, "did not read") {
		t.Errorf("%d HQ calls, %d imports, want a refusal that says it did not read:\n%s", hqCalls, imports, text)
	}
}

// witness: internal/tools/mate_start.go | same := samePooledPlan(state.Bootstrap.Plan, targets, repository) → same := false
func TestMateStart_MSReplay_AFinishedStartAnswersItselfAgain(t *testing.T) {
	t.Parallel()
	f := newPooledPlanFixture(t)
	f.client.WithServices(servicesNamed("lfapool", "lfastage", "lfbpool", "lfbstage"))
	engine := finishedStart(t, f.dir)

	text, isError := f.startCall(t, engine, WorkflowInput{Intent: "two parts", Repository: "l2fmono", Plan: shortParts("lfa", "lfb")})
	if isError || !strings.Contains(text, "lfapool") || strings.Contains(text, `"current":{`) {
		t.Fatalf("the same start again is not the finished bootstrap:\n%s", text)
	}
	if hqCalls, imports := f.calls(); hqCalls != 0 || imports != 0 {
		t.Fatalf("the replay made %d HQ calls and %d imports, want none", hqCalls, imports)
	}
}

// witness: internal/tools/hq_pair.go | 				rt.ExplicitStage = stage → 				_ = stage
// witness: internal/tools/hq_pair.go | dep.Resolution = "SHARED" → dep.Resolution = "CREATE"
func TestMateStart_MSShort_WhatHasOneAnswerIsFilledIn(t *testing.T) {
	t.Parallel()
	database := func(resolution string) []workflow.Dependency {
		return []workflow.Dependency{{Hostname: "db", Type: "postgresql:single@18", Resolution: resolution}}
	}
	plan := shortParts("web", "api")
	plan[0].Dependencies, plan[1].Dependencies = database(""), database("")
	plan[1].Runtime.ExplicitStage = "backend"
	got := completedMatePlan(plan)
	for i, want := range []struct{ stage, resolution string }{{"webstage", workflow.ResolutionCreate}, {"backend", workflow.ResolutionShared}} {
		rt := got[i].Runtime
		if rt.ExplicitStage != want.stage || rt.BootstrapMode != topology.PlanModeStandard || got[i].Dependencies[0].Resolution != want.resolution {
			t.Errorf("part %d = %+v, want stage %s and db %s", i, got[i], want.stage, want.resolution)
		}
	}
	existing := shortParts("web")
	existing[0].Dependencies = database(workflow.ResolutionExists)
	if r := completedMatePlan(existing)[0].Dependencies[0].Resolution; r != workflow.ResolutionExists {
		t.Errorf("a service the project has became %s", r)
	}
}

// witness: internal/tools/mate_start.go | case code == codeNew, namesFile(code): → case namesFile(code):
// witness: internal/tools/mate_start.go | if len(named) != 1 { → if false {
func TestMateStart_MSCode_AnAddressOutsideGitHubIsKeptWithoutAsking(t *testing.T) {
	t.Parallel()
	const model, outside = "https://github.com/acme/model", "https://gitlab.com/acme/shop"
	if got := codeAddresses("like "+model, codeNew); len(got) != 0 {
		t.Errorf("new code comes from %v", got)
	}
	if got := codeAddresses("like "+model, outside); len(got) != 1 || got[0].URL != outside {
		t.Errorf("the code named comes from %v, want %s", got, outside)
	}
	if got := codeAddresses("bring "+model, ""); len(got) != 1 || got[0].URL != model {
		t.Errorf("a call without code reads %v, want the task's %s", got, model)
	}

	stateDir := t.TempDir()
	if err := workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: outside, Repo: "shop"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := takeOutsideCode(stateDir, "shop", outside); err != nil {
			t.Fatal(err)
		}
	}
	if kept, err := keptOutsideGitHub(stateDir, "acme/shop", "shop"); err != nil || kept == nil || kept.URL != outside {
		t.Errorf("kept %+v: %v, want %s", kept, err, outside)
	}
	if _, open, _ := workflow.ReadHQOriginAsk(stateDir, "shop"); open {
		t.Error("the person's card stayed open")
	}
	if err := takeOutsideCode(stateDir, "web", model); err != nil {
		t.Errorf("an address on GitHub: %v", err)
	}
	if asks, err := workflow.HQOriginAsks(stateDir); err != nil || len(asks) != 0 {
		t.Errorf("asks %v: %v, want none", asks, err)
	}
	var refused *platform.PlatformError
	if err := takeOutsideCode(stateDir, "web", "the shop on GitLab"); !errors.As(err, &refused) || !strings.Contains(refused.Suggestion, "code=\"new\"") {
		t.Errorf("a code that is no address: %v", err)
	}
}

// witness: internal/tools/mate_start.go | case code == codeNew, namesFile(code): → case code == codeNew:
// witness: internal/tools/mate_start.go | if errors.As(err, &file) && file.NoHistory { → if false {
// witness: internal/tools/mate_start.go | if err := workflow.DropHQOriginFiles(stateDir, repository); err != nil { → if err := error(nil); err != nil {
func TestMateStart_MSFile_AnAttachedHistoryIsTheCode(t *testing.T) {
	t.Parallel()
	dir, stateDir := t.TempDir(), t.TempDir()
	bundle, page := filepath.Join(dir, "thread#1.bundle"), filepath.Join(dir, "page.zip")
	for path, body := range map[string]string{bundle: "# v2 git bundle\n", page: "PK\x05\x06" + strings.Repeat("\x00", 18)} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := codeAddresses("like https://github.com/acme/model", bundle); len(got) != 0 {
		t.Errorf("an attached file comes from %v", got)
	}
	var refused *platform.PlatformError
	if err := takeOutsideCode(stateDir, "app", page); !errors.As(err, &refused) || !strings.Contains(refused.Suggestion, "code=\"new\" and bring its files") {
		t.Errorf("a zip without a history: %v", err)
	}
	if err := takeOutsideCode(stateDir, "app", filepath.Join(dir, "gone.bundle")); !errors.As(err, &refused) || !strings.Contains(refused.Suggestion, "git bundle create") {
		t.Errorf("a file that is not there: %v", err)
	}
	for code, ref := range map[string]string{bundle: "", bundle + "#pages": "pages"} {
		if err := takeOutsideCode(stateDir, "app", code); err != nil {
			t.Fatal(err)
		}
		kept, err := keptOutsideGitHub(stateDir, "acme/app", "app")
		if err != nil || kept == nil {
			t.Fatalf("%s: kept %+v: %v", code, kept, err)
		}
		if path, ok := kept.HistoryFile(); !ok || path != bundle || kept.Ref != ref {
			t.Errorf("%s: kept %+v, want %s at %q", code, kept, bundle, ref)
		}
	}
	if err := takeOutsideCode(stateDir, "app", codeNew); err != nil {
		t.Fatal(err)
	}
	if kept, err := keptOutsideGitHub(stateDir, "acme/app", "app"); err != nil || kept != nil {
		t.Errorf("new code still comes from %+v: %v", kept, err)
	}
}

// witness: internal/tools/mate_start.go | if !errors.As(err, &open) { → if true {
// witness: internal/tools/mate_start.go | resp.Current, resp.AvailableStacks = nil, "" → resp.AvailableStacks = ""
func TestMateStart_MSWaits_AnOpenQuestionIsAnAnswerAndNoFailure(t *testing.T) {
	t.Parallel()
	const shop = "https://github.com/acme/shop"
	engine := startedMateEngine(t, t.TempDir())
	heard := stateReadRepos{read: hq.HeardMateRead(hq.MateFacts{})}
	asked := t.TempDir()
	if err := workflow.RecordHQOriginAsk(asked, workflow.HQOriginAsk{URL: shop, Repo: "shop"}); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"never asked":    originNamedFirst(t.TempDir(), heard, "shop", repositoryAddresses(shop), time.Now()),
		"which of two":   originNamedFirst(t.TempDir(), heard, "shop", repositoryAddresses(shop+" "+shop+"-api"), time.Now()),
		"not yet picked": awaitOriginAnswer(asked, heard, "acme/shop", "shop"),
	} {
		waits := mateStartWaits(engine, err)
		if waits == nil || waits.IsError {
			t.Errorf("%s: %v is answered as a failure", name, err)
			continue
		}
		if text := extractText(waits); !strings.Contains(text, "The start waits.") || !strings.Contains(text, "github.com/acme/shop") ||
			!strings.Contains(text, `"completed":0`) || strings.Contains(text, `"current":{`) {
			t.Errorf("%s: not the bootstrap at its plan:\n%s", name, text)
		}
	}
	unread := originNamedFirst(t.TempDir(), stateReadRepos{read: hq.MateRead{Cause: errors.New("never read")}}, "shop", repositoryAddresses(shop), time.Now())
	if waits := mateStartWaits(engine, unread); waits != nil {
		t.Errorf("a state that did not read is answered as a question: %s", extractText(waits))
	}
}
