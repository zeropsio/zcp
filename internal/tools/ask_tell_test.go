// Tests for: tools/ask_tell.go, tools/draft_values.go: what the Mate server
// asks and tells zcp of its open value cards, and what a hand-over says of the
// values it leaves behind (recipe_parts_SENTENCES.md).
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// witness: internal/tools/ask_tell.go | Held: found && now.AlreadySet && ask.AnsweredBy(now) → Held: found && now.AlreadySet && (true || ask.AnsweredBy(now))
// witness: internal/tools/ask_tell.go | Held: found && now.AlreadySet && → Held: found &&
// witness: internal/ops/vault_ask.go | _ = rewriteVaultAsk(stateDir, req, now) → _ = removeVaultAsk(stateDir, req)
// witness: internal/tools/env_request.go | ops.MarkVaultAskAnswered(options.stateDir, req, recorded) → _ = ops.ReplaceVaultAsk(options.stateDir, req, recorded)
// witness: internal/tools/ask_tell.go | if !there.Known() || there.NoService() { → if !there.Known() {
// witness: internal/tools/ask_tell.go | if !there.Known() || there.NoService() { → if there.NoService() {
// witness: internal/tools/ask_tell.go | Held: !there.Lacks(), → Held: there.Held(),
// witness: internal/tools/ask_tell.go | LeftEmpty: there.LeftEmpty(), → LeftEmpty: false,
// witness: internal/tools/ask_tell.go | Recipe: there.RecipeBrings()} → Recipe: false && there.RecipeBrings()}
func TestAskHeld_AskHeld_AMetAskIsSeenWhoeverSetTheValue(t *testing.T) {
	const key = "KIOSK_GOOGLE_CLIENT_ID"
	fake, _ := appObserveHQ(t)
	hqtest.Link(t, fake.URL, "P_MATE", "good")
	observeTestProfile(t)
	stateDir := t.TempDir()
	deps := AskDeps{Client: kioskMock(), HTTP: fake.Client(), RT: runtime.Info{InContainer: true, MateEnabled: true, ProjectID: "P_MATE"}, StateDir: stateDir}
	replaced := &ops.EnvRequestResult{Key: key, Scope: ops.EnvRequestScopeShared, AlreadySet: true, HeldID: "p-kiosk", HeldChanged: kioskChangedAt}
	if _, _, err := ops.ClaimVaultAsk(stateDir, replaced, ops.NewVaultAsk(replaced, time.Now())); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name  string
		asked AskedValue
		held  bool
		fails bool
	}{
		{"the Mate's own, set", AskedValue{Key: key}, true, false},
		{"the Mate's own, not set", AskedValue{Key: "OTHER"}, false, false},
		{"a new value over the one it replaces", AskedValue{Key: key, Replace: true}, false, false},
		{"an environment's", AskedValue{Key: "log_level", Environment: "P_PROD"}, true, false},
		{"an environment service's", AskedValue{Key: "DATABASE_PASSWORD", Service: "api", Environment: "P_PROD"}, true, false},
		{"a Shared one the service reads too", AskedValue{Key: "LOG_LEVEL", Service: "api", Environment: "P_PROD"}, true, false},
		{"an environment's with no value", AskedValue{Key: "mail_key", Environment: "P_PROD"}, false, false},
		{"one a person said stays empty", AskedValue{Key: "blank_key", Service: "api", Environment: "P_PROD"}, true, false},
		{"neither the service's nor Shared", AskedValue{Key: "OTHER", Service: "api", Environment: "P_PROD"}, false, false},
		{"a key too long for its own label", AskedValue{Key: "OTHER_" + strings.Repeat("LONG_", 13) + "KEY"}, false, false},
		{"one HQ could not look up", AskedValue{Key: "UNREAD_KEY", Environment: "P_PROD"}, false, true},
		{"one HQ writes from main's recipe", AskedValue{Key: "BROUGHT_KEY", Environment: "P_PROD"}, false, false},
		{"an environment that could not be read", AskedValue{Key: "LOG_LEVEL", Environment: "P_STAGE"}, false, true},
		{"a service not listed", AskedValue{Key: "LOG_LEVEL", Service: "web", Environment: "P_PROD"}, false, true},
	} {
		got, err := AskHeld(t.Context(), deps, tt.asked)
		if got.Held != tt.held || (err != nil) != tt.fails {
			t.Errorf("%s = %+v, %v; want held %t, failing %t", tt.name, got, err, tt.held, tt.fails)
		}
		if leftEmpty := tt.asked.Key == "blank_key"; got.LeftEmpty != leftEmpty {
			t.Errorf("%s = %+v; want left empty %t", tt.name, got, leftEmpty)
		}
		if recipe := tt.asked.Key == "BROUGHT_KEY"; got.Recipe != recipe {
			t.Errorf("%s = %+v; want given by the recipe %t", tt.name, got, recipe)
		}
	}
	old := *replaced
	old.HeldChanged = kioskChangedAt.Add(-time.Hour)
	for name, sees := range map[string]func(dir string){
		"a call that names what waits": func(dir string) {
			if open := ops.OpenAsks(t.Context(), deps.Client, "P_MATE", dir); len(open) != 0 {
				t.Errorf("an answered ask still waits: %+v", open)
			}
		},
		"the agent's repeat": func(dir string) {
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterEnv(srv, deps.Client, "P_MATE", "", WithVaultAsks(dir))
			callTool(t, srv, "zerops_env", kioskRequest(nil))
		},
	} {
		seen := deps
		seen.StateDir = t.TempDir()
		if _, _, err := ops.ClaimVaultAsk(seen.StateDir, &old, ops.NewVaultAsk(&old, time.Now())); err != nil {
			t.Fatal(err)
		}
		sees(seen.StateDir)
		if got, err := AskHeld(t.Context(), seen, AskedValue{Key: key, Replace: true}); err != nil || !got.Held {
			t.Errorf("after %s saw the new value the card reads %+v, %v; want it held", name, got, err)
		}
		seen.Client = platform.NewMock()
		if got, err := AskHeld(t.Context(), seen, AskedValue{Key: key, Replace: true}); err != nil || got.Held {
			t.Errorf("after %s saw the new value and the person removed it the card reads %+v, %v; want it not held", name, got, err)
		}
	}
}

// askedAnewAfter lets another process ask anew once the vault was read.
type askedAnewAfter struct {
	platform.Client
	ask func()
}

func (c askedAnewAfter) GetProjectEnv(ctx context.Context, projectID string) ([]platform.ProjectEnvVar, error) {
	envs, err := c.Client.GetProjectEnv(ctx, projectID)
	c.ask()
	return envs, err
}

// witness: internal/ops/vault_ask.go | !a.AskedAt.Before(req.readAt) → false
func TestAskHeld_ASKNEWER_AnOlderReadingOfTheVaultAnswersNoNewerAsk(t *testing.T) {
	t.Parallel()
	const key = "KIOSK_GOOGLE_CLIENT_ID"
	for name, sees := range map[string]func(client platform.Client, dir string){
		"the agent's repeat": func(client platform.Client, dir string) {
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterEnv(srv, client, "P_MATE", "", WithVaultAsks(dir))
			callTool(t, srv, "zerops_env", kioskRequest(nil))
		},
		"the card's question": func(client platform.Client, dir string) {
			got, err := AskHeld(t.Context(), AskDeps{Client: client, RT: runtime.Info{ProjectID: "P_MATE"}, StateDir: dir}, AskedValue{Key: key, Replace: true})
			if err != nil || got.Held {
				t.Errorf("the card reads %+v, %v; want it open", got, err)
			}
		},
	} {
		dir := t.TempDir()
		saved := &ops.EnvRequestResult{Key: key, Scope: ops.EnvRequestScopeShared, AlreadySet: true, HeldID: "p-saved-since", HeldChanged: kioskChangedAt.Add(time.Hour)}
		sees(askedAnewAfter{kioskMock(), func() {
			if _, _, err := ops.ClaimVaultAsk(dir, saved, ops.NewVaultAsk(saved, time.Now())); err != nil {
				t.Error(err)
			}
		}}, dir)
		if ask, found, err := ops.ReadVaultAsk(dir, saved); err != nil || !found || !ask.AnsweredAt.IsZero() {
			t.Errorf("after %s the newer ask is %+v, %t, %v; want it open", name, ask, found, err)
		}
	}
}

// witness: internal/ops/vault_ask.go | || ask.AskedAt.Truncate(time.Millisecond).After(opened) { → {
// witness: internal/ops/vault_ask.go | ask.AskedAt.Truncate(time.Millisecond).After(opened) → ask.AskedAt.After(opened)
// witness: internal/tools/env_request.go | if declined { → if false {
// witness: internal/tools/env_request.go | if wasAsked && (isHeld || ask.DeclinedAt.IsZero()) { → if wasAsked && (isHeld || ask.DeclinedAt.IsZero() || wasAsked) {
// witness: internal/tools/env_request.go | err //nolint:wrapcheck // it names the ask → nil //
// witness: internal/ops/vault_ask.go | || !now.DeclinedAt.Equal(ask.DeclinedAt) { → {
// witness: internal/tools/env_request.go | if wasAsked && !isHeld { → if wasAsked && !isHeld && !ask.DeclinedAt.IsZero() {
func TestAskDeclined_AskDeclined_ADeclinedValueIsAskedForAgainOnlyOnPurpose(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterEnv(srv, platform.NewMock(), "proj-1", "", WithVaultAsks(stateDir))
	before := time.Now().Add(-time.Minute)
	callTool(t, srv, "zerops_env", kioskRequest(nil))
	asked := AskedValue{Key: "KIOSK_GOOGLE_CLIENT_ID"}
	tell := func(at time.Time, want bool) {
		t.Helper()
		if got, err := AskDeclined(stateDir, asked, at); err != nil || got.Declined != want {
			t.Fatalf("the decline = %+v, %v, want it taken %t", got, err, want)
		}
	}

	tell(before, false) // of the card of an ask before this one, whenever it was pressed
	first, _, _ := ops.ReadVaultAsk(stateDir, asked.request())
	tell(first.AskedAt.Truncate(time.Millisecond), true)
	tell(time.Now(), false)

	var answer envRequestResult
	if err := json.Unmarshal([]byte(resultText(t, callTool(t, srv, "zerops_env", kioskRequest(nil)))), &answer); err != nil {
		t.Fatal(err)
	}
	if answer.Requested != nil || answer.Declined == "" || !strings.Contains(answer.NextActions, "again=true") {
		t.Errorf("a repeat after the decline = %+v, want nobody asked", answer)
	}
	callTool(t, srv, "zerops_env", map[string]any{"action": "delete", "project": true, "variables": []string{asked.Key}})
	if ask, found, err := ops.ReadVaultAsk(stateDir, asked.request()); err != nil || !found || ask.DeclinedAt.IsZero() {
		t.Errorf("after the agent's delete the ask = %+v, %t, %v, want it still declined", ask, found, err)
	}
	if got := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(map[string]any{"again": true}))); got.Requested == nil || got.AlreadyAsked != "" {
		t.Errorf("again=true = %+v, want a fresh ask", got)
	}
	tell(first.AskedAt, false) // the first card, still on the screen
	if _, err := AskDeclined(stateDir, AskedValue{Key: "K", Service: "../x"}, time.Now()); err == nil {
		t.Error("a service that is a path was taken")
	}
	// The person saves the value while the agent's delete runs.
	for during, first := range map[string]func(dir string, vault *platform.Mock, srv *mcp.Server){
		"an ask made anew": func(_ string, _ *platform.Mock, srv *mcp.Server) {
			callTool(t, srv, "zerops_env", kioskRequest(map[string]any{"again": true}))
		},
		"a failed read": func(_ string, vault *platform.Mock, _ *mcp.Server) {
			vault.WithError("GetProjectEnv", errors.New("the project did not answer"))
		},
		"a failed removal of the record": func(dir string, _ *platform.Mock, _ *mcp.Server) {
			if err := os.Mkdir(filepath.Join(dir, "vault-asks", ".lock"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		dir, vault, reads := t.TempDir(), platform.NewMock(), 0
		asks := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		RegisterEnv(asks, platform.NewMock(), "proj-1", "", WithVaultAsks(dir))
		callTool(t, asks, "zerops_env", kioskRequest(nil))
		deletes := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		RegisterEnv(deletes, duringEnvRead{vault, func() {
			if reads++; reads == 1 {
				first(dir, vault, asks)
				return
			}
			vault.WithError("GetProjectEnv", nil).WithProjectEnv([]platform.ProjectEnvVar{{ID: "saved", Key: asked.Key, Content: "the person's"}})
		}}, "proj-1", "", WithVaultAsks(dir))
		answer := callTool(t, deletes, "zerops_env", map[string]any{"action": "delete", "project": true, "variables": []string{asked.Key}})
		told := strings.Contains(resultText(t, answer), "`"+asked.Key+"` was only asked for when this delete began, and it exists now")
		if deleted := vault.CallCounts["DeleteProjectEnv"]; deleted != 0 || answer.IsError == told || told != (during == "an ask made anew") {
			t.Errorf("after %s the agent's delete of an open ask deleted %d saved values and answered %s", during, deleted, resultText(t, answer))
		}
		if _, found, err := ops.ReadVaultAsk(dir, asked.request()); during == "an ask made anew" && (err != nil || !found) {
			t.Errorf("the ask made anew while the delete ran is recorded %t, %v; want it kept", found, err)
		}
	}
	declines := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterEnv(declines, duringEnvRead{platform.NewMock(), func() { _, _ = AskDeclined(stateDir, asked, time.Now()) }}, "proj-1", "", WithVaultAsks(stateDir))
	callTool(t, declines, "zerops_env", map[string]any{"action": "delete", "project": true, "variables": []string{asked.Key}})
	if ask, found, err := ops.ReadVaultAsk(stateDir, asked.request()); err != nil || !found || ask.DeclinedAt.IsZero() {
		t.Errorf("declined while the agent's delete read the vault, the ask = %+v, %t, %v, want it declined", ask, found, err)
	}
}

// duringEnvRead does what another process does while the project's variables are read.
type duringEnvRead struct {
	platform.Client
	do func()
}

func (c duringEnvRead) GetProjectEnv(ctx context.Context, projectID string) ([]platform.ProjectEnvVar, error) {
	c.do()
	return c.Client.GetProjectEnv(ctx, projectID)
}

// witness: internal/tools/hq_recipe_inputs.go | if ask.DeclinedAt.IsZero() { → if true {
// witness: internal/tools/draft_values.go | return !n.newly[key] || tiers.hold(key) }) → return !n.newly[key] || !tiers.hold(key) })
func TestDraftValues_DVDeclinedTold_ATellAloneTakesTheValueFromTheDraft(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	main := lab.hq.recipeFiles("main")
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("MAIL_API_KEY") + labWorkerSetup})
	if _, text, isError := lab.openChangeFrom("words", "Mail the words"); isError {
		t.Fatal(text)
	}
	req := &ops.EnvRequestResult{Key: "MAIL_API_KEY", Scope: ops.EnvRequestScopeShared}
	if _, _, err := ops.ClaimVaultAsk(lab.stateDir, req, ops.NewVaultAsk(req, time.Now())); err != nil {
		t.Fatal(err)
	}
	lab.handOverWith(client)
	if got, err := AskDeclined(lab.stateDir, AskedValue{Key: "MAIL_API_KEY"}, time.Now()); err != nil || !got.Declined {
		t.Fatalf("the decline = %+v, %v", got, err)
	}

	answer := lab.handOverWith(client)

	if got := lab.hq.recipeFiles("words"); !maps.Equal(got, main) {
		t.Error("the Draft still brings a value the person declined")
	}
	if !strings.Contains(answer.Message, "The person declined `MAIL_API_KEY`, which this Draft's code still names") {
		t.Errorf("answer = %q, want the declined value the code names said", answer.Message)
	}
}

// witness: internal/tools/draft_values.go | n.onMain[key] && !n.newly[key] && !reads[key] → false && !n.newly[key] && !reads[key]
// witness: internal/tools/draft_values.go | if unset.Host != "" && n.carries( → if false && n.carries(
func TestDraftValues_DVLeft_WhatNoTierBringsIsSaidAtTheHandOver(t *testing.T) {
	t.Parallel()
	lab, _ := draftValuesLab(t)
	client := recipeReconcileClient(workerStage).WithProjectEnv([]platform.ProjectEnvVar{
		{Key: "API_SHARED_SECRET", Content: draftValueOwn, Type: platform.ProjectEnvUser, Sensitive: true},
	}).WithServiceEnv("svc-appstage", []platform.ServiceEnvVar{
		{Key: "SMTP_PASSWORD", Content: draftValueOwn, Type: platform.ServiceEnvUser, Sensitive: true},
	})
	lab.hq.landOnMain("appdev", map[string]string{"index.js": "sign(process.env.API_SHARED_SECRET)\n"})
	lab.pushBranch("words", map[string]string{
		"index.js": "sign(process.env.API_SHARED_SECRET)\nshow()\n",
		"mail.js":  "send(process.env.SMTP_PASSWORD)\n",
	})
	if _, text, isError := lab.openChangeFrom("words", "Mail the words"); isError {
		t.Fatal(text)
	}

	answer := lab.handOverWith(client).Message

	for _, want := range []string{
		"named in main's code, while the app's environments lack it and nothing brings it to them: `API_SHARED_SECRET`.",
		"The value of `SMTP_PASSWORD` is set by hand on the service app itself and is copied nowhere",
		"zerops_propose_env secret=true scope=\"service\" service=\"app\" key=\"SMTP_PASSWORD\"",
	} {
		if strings.Count(answer, want) != 1 {
			t.Errorf("answer = %q, want once %q", answer, want)
		}
	}
	if strings.Contains(answer, draftValueOwn) {
		t.Error("the answer holds a value")
	}
	if body := lab.hq.recipeFiles("main")[hq.RecipeTierPaths[hq.RecipeTierStage]]; !strings.Contains(body, "hostname: app\n") {
		t.Errorf("the Stage tier names the service otherwise:\n%s", body)
	}
}

// witness: internal/tools/hq_recipe_unset.go | return slices.Contains(declined, key) || → return
func TestGroupRecipeFollow_NPUnsetDeclined_NoStepAsksForADeclinedValue(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	lab.proposeRecipe(recipeReconcileClient().WithProjectEnv([]platform.ProjectEnvVar{
		{ID: "row-1", Key: "PARTNER_TOKEN", Content: draftValueOwn, Type: platform.ProjectEnvUser, Sensitive: true},
	}))
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	req := &ops.EnvRequestResult{Key: "PARTNER_TOKEN", Scope: ops.EnvRequestScopeShared}
	if _, _, err := ops.ClaimVaultAsk(lab.stateDir, req, ops.NewVaultAsk(req, time.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := AskDeclined(lab.stateDir, AskedValue{Key: "PARTNER_TOKEN"}, time.Now()); err != nil {
		t.Fatal(err)
	}

	lab.followRecipe(recipeReconcileClient(), "zerops_env", json.RawMessage(`{"action":"set"}`))

	if steps := readRecipeRecord(lab.stateDir).Required; slices.ContainsFunc(steps, func(step string) bool { return strings.Contains(step, "PARTNER_TOKEN") }) {
		t.Errorf("required = %q, want a declined value asked for no more", steps)
	}
}

// witness: internal/tools/env_request.go | ops.DeclineVaultAsk(options.stateDir, req, time.Now()) → ops.DeclineVaultAsk(options.stateDir, req, time.Time{})
// witness: internal/tools/env_request.go | Scope: req.Scope, ServiceHostname: req.ServiceHostname}, → Scope: req.Scope},
func TestEnvWithdraw_AskWithdrawn_ANoInTheChatClosesTheRequest(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterEnv(srv, platform.NewMock(), "proj-1", "zcp", WithVaultAsks(stateDir))
	asked := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(nil)))
	if !strings.Contains(asked.NextActions, `action="withdraw"`) {
		t.Errorf("the request does not say what to do on a no in the chat: %s", asked.NextActions)
	}

	withdraw := func(args map[string]any) envWithdrawResult {
		t.Helper()
		args["action"] = "withdraw"
		var got envWithdrawResult
		if err := json.Unmarshal([]byte(resultText(t, callTool(t, srv, "zerops_env", args))), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got, want := withdraw(map[string]any{"project": true, "key": "KIOSK_GOOGLE_CLIENT_ID"}).Withdrawn, (ops.WithdrawnAsk{Key: "KIOSK_GOOGLE_CLIENT_ID", Scope: ops.EnvRequestScopeShared}); got != want {
		t.Errorf("withdrawn = %+v, want %+v", got, want)
	}
	if got, want := withdraw(map[string]any{"mate": true, "key": "TEST_PASSWORD"}).Withdrawn, (ops.WithdrawnAsk{Key: "TEST_PASSWORD", Scope: ops.EnvRequestScopeService, ServiceHostname: "zcp"}); got != want {
		t.Errorf("withdrawn = %+v, want %+v", got, want)
	}
	if got := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(nil))); got.Requested != nil {
		t.Errorf("a repeat after the withdraw asked the person: %+v", got)
	}
	if got := parseRequest(t, callTool(t, srv, "zerops_env", kioskRequest(map[string]any{"again": true}))); got.Requested == nil {
		t.Errorf("again=true = %+v, want a fresh ask", got)
	}
}
