// Tests for: internal/ops/secret_ask.go — a Mate asks the person for a
// secret its application's stage or production needs; the card takes the
// value and writes it with the person's access, so nothing here ever holds
// one (docs/spec-mate.md §2.11, §5.8).
package ops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/preprocess"
)

// TestProposeSecretAsk_Shape pins the ask Mate's engine opens a card on: the
// key, its vault and environment as Mate's menu names it, the running
// services the card restarts (one that runs nothing is named apart), always
// hidden, never a value.
// witness: internal/ops/secret_ask.go | Environment: SecretAskEnvironment{Kind: env.Kind, ProjectID: env.ProjectID, Name: env.Name}, → Environment: SecretAskEnvironment{Kind: env.Kind, Name: env.Name},
func TestProposeSecretAsk_Shape(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   SecretAskInput
		want string
	}{
		{
			name: "a project secret in production, restarting what reads it",
			in:   SecretAskInput{Project: "production", Scope: "project", Key: "AUTH_SECRET", Reason: "v0.1.1 signs sessions with it and production has none", Restart: []string{"api", " api "}, Generate: "<@generateRandomString(<32>)>"},
			want: `{"key":"AUTH_SECRET","label":"Auth secret","why":"v0.1.1 signs sessions with it and production has none","scope":"shared","sensitive":true,"environment":{"kind":"production","projectId":"pProd","name":"Production"},"restart":[{"serviceId":"sApi","hostname":"api"}],"generate":"<@generateRandomString(<32>)>"}`,
		},
		{
			name: "a service's own secret on stage restarts that service",
			in:   SecretAskInput{Project: "pStage", Scope: "service", Service: "api", Key: "STRIPE_SECRET_KEY", Reason: "checkout needs it"},
			want: `{"key":"STRIPE_SECRET_KEY","label":"Stripe secret key","why":"checkout needs it","scope":"service","serviceHostname":"api","sensitive":true,"environment":{"kind":"stage","projectId":"pStage","name":"Client demo"},"restart":[{"serviceId":"sStageApi","hostname":"api"}]}`,
		},
		{
			name: "a stopped service is not restarted",
			in:   SecretAskInput{Project: "production", Scope: "service", Service: "worker", Key: "QUEUE_SECRET", Reason: "r", Restart: []string{"api"}},
			want: `{"key":"QUEUE_SECRET","label":"Queue secret","why":"r","scope":"service","serviceHostname":"worker","sensitive":true,"environment":{"kind":"production","projectId":"pProd","name":"Production"},"restart":[{"serviceId":"sApi","hostname":"api"}],"notRunning":["worker"]}`,
		},
		{
			name: "nothing named to restart",
			in:   SecretAskInput{Project: "Production", Scope: "project", Key: "AUTH_SECRET", Reason: "r"},
			want: `{"key":"AUTH_SECRET","label":"Auth secret","why":"r","scope":"shared","sensitive":true,"environment":{"kind":"production","projectId":"pProd","name":"Production"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ProposeSecretAsk(context.Background(), newTestApp(), tt.in)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(got.Requested)
			if err != nil {
				t.Fatal(err)
			}
			var gotDoc, wantDoc any
			_ = json.Unmarshal(raw, &gotDoc)
			if err := json.Unmarshal([]byte(tt.want), &wantDoc); err != nil {
				t.Fatalf("bad want: %v", err)
			}
			if !reflect.DeepEqual(gotDoc, wantDoc) {
				t.Errorf("ask\n got %s\nwant %s", raw, tt.want)
			}
			if !strings.Contains(got.NextActions, "never ask for the value in the chat") {
				t.Errorf("next actions %q do not keep the value out of the chat", got.NextActions)
			}
		})
	}
}

// TestProposeSecretAsk_RefusesAValue: a value, a key holding one or a reason
// holding one is refused before anything is observed, and never repeated.
// witness: internal/ops/secret_ask.go | if in.Value != "" { → if false {
func TestProposeSecretAsk_RefusesAValue(t *testing.T) {
	t.Parallel()
	const secret = "s3cr3tV4lu3AbCdEf1234567"
	tests := []struct {
		name string
		in   SecretAskInput
		want string
	}{
		{name: "a value", in: SecretAskInput{Project: "production", Scope: "project", Key: "AUTH_SECRET", Value: secret, Reason: "r"}, want: "never in the call"},
		{name: "KEY=value as the key", in: SecretAskInput{Project: "production", Scope: "project", Key: "AUTH_SECRET=" + secret, Reason: "r"}, want: "not a variable name"},
		{name: "a value in the reason", in: SecretAskInput{Project: "production", Scope: "project", Key: "AUTH_SECRET", Reason: "use " + secret}, want: "looks like a value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			app := newTestApp()
			_, err := ProposeSecretAsk(context.Background(), app, tt.in)
			words := refusalWords(t, err)
			if !strings.Contains(words, tt.want) {
				t.Errorf("refusal %q, want %q", words, tt.want)
			}
			if strings.Contains(words, secret) {
				t.Errorf("refusal repeats the value: %q", words)
			}
			if len(app.read) != 0 {
				t.Errorf("observed %v before refusing", app.read)
			}
		})
	}
}

// TestProposeSecretAsk_RefusesWhatIsNotThere: an environment that is not the
// application's, a service it lacks and a scope that does not fit are refused
// in words the agent can act on.
// witness: internal/ops/secret_ask.go | s, err := appService(p, ref) → s, err := &platform.ServiceStack{Name: ref}, error(nil)
func TestProposeSecretAsk_RefusesWhatIsNotThere(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   SecretAskInput
		want string
	}{
		{name: "not the application's", in: SecretAskInput{Project: "elsewhere", Scope: "project", Key: "AUTH_SECRET", Reason: "r"}, want: "not your application's stage or production"},
		{name: "a service production lacks", in: SecretAskInput{Project: "production", Scope: "project", Key: "AUTH_SECRET", Reason: "r", Restart: []string{"web"}}, want: `no service "web"`},
		{name: "service scope without the service", in: SecretAskInput{Project: "production", Scope: "service", Key: "AUTH_SECRET", Reason: "r"}, want: "needs the service"},
		{name: "a name Mate keeps for itself", in: SecretAskInput{Project: "production", Scope: "project", Key: "ZEROPS_TOKEN", Reason: "r"}, want: "ZEROPS_"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := ProposeSecretAsk(context.Background(), newTestApp(), tt.in)
			if words := refusalWords(t, err); !strings.Contains(words, tt.want) {
				t.Errorf("refusal %q, want %q", words, tt.want)
			}
		})
	}
	app := newTestApp()
	if _, err := ProposeSecretAsk(context.Background(), app, SecretAskInput{Project: "production", Scope: "project", Key: "AUTH_SECRET", Reason: "r"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(app.read, nil) {
		t.Errorf("services read for %v with nothing to restart, want none", app.read)
	}
}

// witness: internal/ops/secret_ask.go | case there.AsksPerson(): → case there.AsksPerson(), there.Held():
// witness: internal/ops/secret_ask.go | []held.Name{name} → []held.Name{{Key: key}}
// witness: internal/ops/secret_ask.go | case there.RecipeBrings(): → case false:
// witness: internal/ops/secret_ask.go | case there.Lacks(): → case false:
// witness: internal/ops/secret_ask.go | if as := there.As(); as != "" { → if as := there.As(); false {
func TestProposeSecretAsk_SAHeld_AHeldKeyIsAskedOfNobody(t *testing.T) {
	t.Parallel()
	project := SecretAskInput{Project: "production", Scope: "project", Key: "AUTH_SECRET", Reason: "r"}
	service := SecretAskInput{Project: "pStage", Scope: "service", Service: "api", Key: "AUTH_SECRET", Reason: "r"}
	for _, tt := range []struct {
		name, answer string
		in           SecretAskInput
		asked        bool
		says         []string
		never        string
	}{
		{"the project holds it", `{"state":"held","by":"person"}`, project, false, []string{"already set in Production", "they change it themselves in Production's variables"}, "zerops.yaml"},
		{"in another case", `{"state":"held","by":"person","as":"auth_secret"}`, project, false, []string{"already set", "have the code read auth_secret"}, ""},
		{"a line of the service's zerops.yaml", `{"state":"held","by":"recipe"}`, service, false, []string{"a line of api's zerops.yaml", "change the line with a Draft"}, "they change it themselves"},
		{"Shared, which the service reads", `{"state":"held","by":"person","shared":true}`, service, false, []string{"a Shared variable there, which api reads too", "add AUTH_SECRET on the service api itself"}, "change it themselves"},
		{"main's recipe brings it to Stage", `{"state":"missing","by":"recipe"}`, service, false, []string{"nobody was asked: main's recipe gives it one", "Update of that Stage"}, "is missing"},
		{"main's recipe brings it to Production", `{"state":"missing","by":"recipe"}`, project, false, []string{"with the next release"}, "Update of"},
		{"nothing there", `{"state":"missing","by":"person"}`, project, true, nil, "nobody was asked"},
		{"an empty one nobody left so", `{"state":"missing","by":"person","empty":true}`, service, true, nil, "nobody was asked"},
	} {
		app := newTestApp()
		app.answers = map[string]string{"pProd//AUTH_SECRET": tt.answer}
		if tt.in.Service != "" {
			app.answers = map[string]string{"pStage/api/AUTH_SECRET": tt.answer}
		}
		got, err := ProposeSecretAsk(context.Background(), app, tt.in)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if (got.Requested != nil) != tt.asked || (got.AlreadySet != nil || got.Brought != nil) == tt.asked || got.Unread != nil || got.LeftEmpty {
			t.Errorf("%s: %+v, want a person asked %t", tt.name, got, tt.asked)
		}
		for _, says := range tt.says {
			if !strings.Contains(got.NextActions, says) {
				t.Errorf("%s: %q, want %q", tt.name, got.NextActions, says)
			}
		}
		if tt.never != "" && strings.Contains(got.NextActions, tt.never) {
			t.Errorf("%s: %q, want no %q", tt.name, got.NextActions, tt.never)
		}
	}
	app := newTestApp()
	app.answers = map[string]string{"pProd//AUTH_SECRET": `{"state":"missing","by":"platform"}`}
	_, err := ProposeSecretAsk(context.Background(), app, project)
	if words := refusalWords(t, err); !strings.Contains(words, "no person can give it a value in Production") {
		t.Errorf("a name no person can set: %q", words)
	}
}

// witness: internal/ops/secret_ask.go | if !there.Known() { → if false {
// witness: internal/ops/secret_ask.go | Unread: &ask, Unanswered: unanswered → Requested: &ask, Unanswered: unanswered
func TestProposeSecretAsk_SAUnread_NobodyIsAskedForAValueNobodyCouldLookUp(t *testing.T) {
	t.Parallel()
	refused := errors.New("refused")
	for name, unread := range map[string]error{"refused": refused, "HQ does not know": nil} {
		app := newTestApp()
		app.unread, app.answers = unread, map[string]string{"pProd/api/AUTH_SECRET": `{"state":"not_known"}`}
		got, err := ProposeSecretAsk(context.Background(), app, SecretAskInput{Project: "production", Scope: "service", Service: "api", Key: "AUTH_SECRET", Reason: "r"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Unread == nil || got.Unread.Environment.Name != "Production" || got.Requested != nil || got.AlreadySet != nil || !errors.Is(got.Unanswered, unread) {
			t.Errorf("%s: %+v, want nobody asked and the ask named as unread", name, got)
		}
		if !strings.HasPrefix(got.NextActions, "Production's vault could not be read, so nobody was asked for AUTH_SECRET") {
			t.Errorf("%s: %q", name, got.NextActions)
		}
	}
}

// witness: internal/ops/secret_ask.go | if there.LeftEmpty() { → if false {
// witness: internal/ops/secret_ask.go | LeftEmpty: there.LeftEmpty() → LeftEmpty: false
// witness: internal/ops/secret_ask.go | if there.LeftEmptyByRecipe() { → if false {
func TestProposeSecretAsk_SALeftEmpty_TheAgentHearsNoValueComes(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		in     SecretAskInput
		answer string
		says   []string
	}{
		"the project's": {SecretAskInput{Project: "production", Scope: "project", Key: "AUTH_SECRET", Reason: "r"}, `{"state":"left_empty","by":"person","empty":true}`,
			[]string{"A person left AUTH_SECRET empty in Production on purpose, so nobody was asked", "they give it a value themselves in Production's variables"}},
		"Shared, which api reads": {SecretAskInput{Project: "production", Scope: "service", Service: "api", Key: "AUTH_SECRET", Reason: "r"}, `{"state":"left_empty","by":"person","empty":true,"shared":true}`,
			[]string{"A person left AUTH_SECRET empty", "they add AUTH_SECRET on the service api itself in Zerops and leave the Shared one"}},
		"main's recipe": {SecretAskInput{Project: "production", Scope: "project", Key: "AUTH_SECRET", Reason: "r"}, `{"state":"left_empty","by":"recipe","empty":true}`,
			[]string{"Main's recipe leaves AUTH_SECRET empty in Production on purpose, so nobody was asked"}},
	} {
		app := newTestApp()
		app.answers = map[string]string{"pProd/" + tt.in.Service + "/AUTH_SECRET": tt.answer}
		got, err := ProposeSecretAsk(context.Background(), app, tt.in)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Requested != nil || got.AlreadySet == nil || !got.LeftEmpty {
			t.Errorf("%s: %+v, want nobody asked and the value said to be left empty", name, got)
		}
		for _, says := range tt.says {
			if !strings.Contains(got.NextActions, says) {
				t.Errorf("%s: %q, want %q", name, got.NextActions, says)
			}
		}
	}
}

// TestSecretGenerate_AllowList: only a bare generateRandomString of 16 to
// 1024 characters or a generateRandomInt with min below max passes, made
// canonical; a modifier, a literal beside it, another function or raw bytes
// is refused without repeating what was given.
// witness: internal/ops/secret_ask.go | if err != nil || n < minSecretGenerate || n > maxSecretGenerate { → if err != nil {
func TestSecretGenerate_AllowList(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, want, refused string
	}{
		{in: "", want: ""},
		{in: " <@generateRandomString(<32>)> ", want: "<@generateRandomString(<32>)>"},
		{in: "<@generateRandomInt(<1000>,<9999>)>", want: "<@generateRandomInt(<1000>, <9999>)>"},
		{in: "<@generateRandomString(<8>)>", refused: "16 to 1024"},
		{in: "<@generateRandomString(<2048>)>", refused: "16 to 1024"},
		{in: "<@generateRandomInt(<5>, <5>)>", refused: "min below max"},
		{in: "<@generateRandomString(<32>) | sha256>", refused: "not a directive"},
		{in: "base64:<@generateRandomString(<32>)>", refused: "not a directive"},
		{in: "<@generateRandomBytes(<32>)>", refused: "not a directive"},
		{in: "hunter2hunter2hunter2", refused: "not a directive"},
	}
	for _, tt := range tests {
		got, err := SecretGenerate(tt.in)
		if tt.refused != "" {
			words := refusalWords(t, err)
			if !strings.Contains(words, tt.refused) || strings.Contains(words, strings.TrimSpace(tt.in)) {
				t.Errorf("SecretGenerate(%q) refusal %q, want %q and never the input", tt.in, words, tt.refused)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("SecretGenerate(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
}

// TestSecretGenerate_ExpandsAsTheCardMakesIt: each allowed form is one
// zParser expands to what the card's browser port makes — N characters of
// zParser's alphabet, or an integer in [min, max].
// witness: internal/ops/secret_ask.go | return fmt.Sprintf("<@generateRandomString(<%d>)>", n), nil → return fmt.Sprintf("<@generateRandomString(%d)>", n), nil
func TestSecretGenerate_ExpandsAsTheCardMakesIt(t *testing.T) {
	t.Parallel()
	expr, err := SecretGenerate("<@generateRandomString(<40>)>")
	if err != nil {
		t.Fatal(err)
	}
	out, err := preprocess.Expand(context.Background(), expr)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 40 || strings.Trim(out, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-.") != "" {
		t.Errorf("expanded %q, want 40 characters of zParser's alphabet", out)
	}
	expr, err = SecretGenerate("<@generateRandomInt(<10>, <12>)>")
	if err != nil {
		t.Fatal(err)
	}
	out, err = preprocess.Expand(context.Background(), expr)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := strconv.Atoi(out); err != nil || n < 10 || n > 12 {
		t.Errorf("expanded %q, want an integer in [10, 12]", out)
	}
}

// witness: internal/ops/secret_ask.go | Key: req.Key, Scope: req.Scope, ServiceHostname: req.ServiceHostname, → Key: req.Key, Scope: req.Scope,
// witness: internal/ops/secret_ask.go | DeclineVaultAsk(in.StateDir, req, refusedAt) → DeclineVaultAsk(in.StateDir, req, refusedAt.Add(-time.Hour))
func TestWithdrawSecretAsk_SAWithdrawn_NamesTheAskItsRequestOpened(t *testing.T) {
	t.Parallel()
	in := SecretAskInput{Project: "pStage", Scope: "service", Service: "api", Key: "PAYMENT_KEY", Reason: "checkout needs it", StateDir: t.TempDir()}
	asked, err := ProposeSecretAsk(context.Background(), newTestApp(), in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(asked.NextActions, "zerops_propose_env withdraw=true") {
		t.Errorf("the request does not say what to do on a no in the chat: %s", asked.NextActions)
	}
	got, err := WithdrawSecretAsk(context.Background(), newTestApp(), in)
	if err != nil {
		t.Fatal(err)
	}
	want := WithdrawnAsk{Key: asked.Requested.Key, Scope: asked.Requested.Scope, ServiceHostname: asked.Requested.ServiceHostname, Environment: &asked.Requested.Environment}
	if got.Requested != nil || !reflect.DeepEqual(got.Withdrawn, &want) || !strings.Contains(got.NextActions, "again=true") {
		t.Errorf("withdrawn = %+v, want %+v", got.Withdrawn, want)
	}
	if next, err := ProposeSecretAsk(t.Context(), newTestApp(), in); err != nil || next.Requested != nil || next.Declined == "" {
		t.Errorf("a repeat after a no in the chat = %+v, %v, want the time of the decline", next, err)
	}
	in.StateDir = filepath.Join(in.StateDir, "no-such\x00folder")
	if got, err := WithdrawSecretAsk(t.Context(), newTestApp(), in); err != nil || got.Withdrawn == nil || !strings.Contains(got.NextActions, "may ask for it again") {
		t.Errorf("a withdrawal that could not be recorded = %+v, %v", got, err)
	}
}

type delayedEnvironments struct {
	*testApp
	wait chan struct{}
}

func (a delayedEnvironments) Environments(ctx context.Context) (AppEnvironments, error) {
	<-a.wait
	return a.testApp.Environments(ctx)
}

// witness: internal/ops/secret_ask.go | if found && (!again || recorded.DeclinedAt.IsZero()) { → if found && !again {
// witness: internal/ops/secret_ask.go | if found && (!again || recorded.DeclinedAt.IsZero()) { → if found {
// witness: internal/ops/secret_ask.go | if !IsEnvironmentID(env.ProjectID) { → if false {
// witness: internal/ops/secret_ask.go | case scope == OrgScopeProject && hostname != "": → case false:
// witness: internal/ops/vault_ask.go | filepath.Join(stateDir, vaultAsksDir, req.Environment, name) → filepath.Join(stateDir, vaultAsksDir, name)
// witness: internal/ops/secret_ask.go | DeclineVaultAsk(in.StateDir, req, refusedAt) → DeclineVaultAsk(in.StateDir, req, refusedAt.Add(time.Second))
func TestProposeSecretAsk_SADeclined_ADeclinedOneIsAskedForAgainOnlyOnPurpose(t *testing.T) {
	t.Parallel()
	synctest.Test(t, checkSecretDecline)
}

func checkSecretDecline(t *testing.T) {
	dir := t.TempDir()
	in := SecretAskInput{Project: "production", Scope: "service", Service: "api", Key: "PAYMENT_KEY", Reason: "checkout needs it", StateDir: dir}
	ask := func(name string, in SecretAskInput, asked bool) {
		t.Helper()
		got, err := ProposeSecretAsk(context.Background(), newTestApp(), in)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if (got.Requested != nil) != asked || (got.Declined != "") == asked {
			t.Errorf("%s: %+v, want a person asked %t", name, got, asked)
			return
		}
		if !asked && (!strings.HasPrefix(got.NextActions, "The person declined PAYMENT_KEY for Production at "+got.Declined) || !strings.Contains(got.NextActions, "again=true")) {
			t.Errorf("%s: %q", name, got.NextActions)
		}
	}
	req := &EnvRequestResult{Key: in.Key, Scope: EnvRequestScopeService, ServiceHostname: "api", Environment: "pProd"}
	decline := func(opened time.Time, want bool) {
		t.Helper()
		if took, err := DeclineVaultAsk(dir, req, opened); err != nil || took != want {
			t.Errorf("the decline = %t, %v, want it taken %t", took, err, want)
		}
	}
	again := in
	again.Again = true

	ask("the first", in, true)
	first := time.Now()
	time.Sleep(2 * time.Millisecond) // a card's time is read to the millisecond
	ask("a repeat while the card is open", in, true)
	ask("again while the card is open", again, true)
	decline(first, true)
	ask("after the decline", in, false)
	asksDir := filepath.Join(dir, vaultAsksDir)
	entries, err := os.ReadDir(asksDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		path := filepath.Join(asksDir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, info.Mode().Perm()&^0o222); err != nil {
			t.Fatal(err)
		}
		ask("a readable decline with a read-only "+entry.Name(), in, false)
		if err := os.Chmod(path, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	stage, shared, service, key := in, in, in, in
	stage.Project = "pStage"
	shared.Scope, shared.Service = OrgScopeProject, ""
	service.Service = "worker"
	key.Key = "OTHER_KEY"
	ask("another environment", stage, true)
	ask("another vault", shared, true)
	ask("another service", service, true)
	ask("another key", key, true)
	mixed := in
	mixed.Scope = OrgScopeProject
	if _, err := WithdrawSecretAsk(t.Context(), newTestApp(), mixed); err == nil {
		t.Error("a withdrawal named both a service and the shared vault")
	}
	ask("the shared ask after an ambiguous withdrawal", shared, true)

	slow := delayedEnvironments{newTestApp(), make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := WithdrawSecretAsk(t.Context(), slow, in)
		done <- err
	}()
	synctest.Wait()
	time.Sleep(time.Second)
	ask("again", again, true)
	close(slow.wait)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ask("after an older withdrawal finishes", in, true)
	decline(first, false) // the first card, still on the screen
	decline(time.Now(), true)
	ask("after declining the new card", in, false)
	for _, id := range []string{"", "."} {
		app := newTestApp()
		app.envs[1].ProjectID = id
		if _, err := WithdrawSecretAsk(t.Context(), app, in); err == nil {
			t.Errorf("withdraw accepted project id %q", id)
		}
		if _, err := ProposeSecretAsk(t.Context(), app, shared); err == nil {
			t.Errorf("ask accepted project id %q", id)
		}
	}
	in.StateDir = filepath.Join(dir, "no-such\x00folder")
	ask("where nothing can be recorded", in, true)
}

// witness: internal/ops/secret_ask.go | if there.Held() && in.StateDir != "" { → if there.LeftEmpty() && in.StateDir != "" {
func TestProposeSecretAsk_SASupplied_ADeletedValueCanBeAskedForAgain(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, answer string
		wantRequest  bool
	}{
		{"supplied", `{"state":"held","by":"person"}`, true},
		{"left empty", `{"state":"left_empty","by":"person","empty":true}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := SecretAskInput{Project: "production", Scope: "service", Service: "api", Key: "PAYMENT_KEY", Reason: "checkout needs it", StateDir: t.TempDir()}
			app := newTestApp()
			if _, err := WithdrawSecretAsk(t.Context(), app, in); err != nil {
				t.Fatal(err)
			}
			if got, err := ProposeSecretAsk(t.Context(), app, in); err != nil || got.Declined == "" {
				t.Fatalf("before supply = %+v, %v, want a decline", got, err)
			}
			app.answers = map[string]string{"pProd/api/PAYMENT_KEY": tt.answer}
			if got, err := ProposeSecretAsk(t.Context(), app, in); err != nil || got.AlreadySet == nil {
				t.Fatalf("while present = %+v, %v", got, err)
			}
			app.answers = nil
			got, err := ProposeSecretAsk(t.Context(), app, in)
			if err != nil || (got.Requested != nil) != tt.wantRequest || (got.Declined != "") == tt.wantRequest {
				t.Fatalf("after deletion = %+v, %v, want request %t", got, err, tt.wantRequest)
			}
		})
	}
}

// witness: internal/ops/vault_ask.go | filepath.Join(stateDir, vaultAsksDir, req.Environment, name) → filepath.Join(stateDir, vaultAsksDir, name)
func TestSharedAsks_SANotOwn_AnEnvironmentsAskIsNotTheMatesOwn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	in := SecretAskInput{Project: "production", Scope: OrgScopeProject, Key: "PAYMENT_KEY", Reason: "r", StateDir: dir}
	if _, err := ProposeSecretAsk(context.Background(), newTestApp(), in); err != nil {
		t.Fatal(err)
	}
	req := &EnvRequestResult{Key: in.Key, Scope: EnvRequestScopeShared, Environment: "pProd"}
	for _, declined := range []bool{false, true} {
		if declined {
			if _, err := WithdrawSecretAsk(t.Context(), newTestApp(), in); err != nil {
				t.Fatal(err)
			}
		}
		if record, found, err := ReadVaultAsk(dir, req); err != nil || !found || !record.DeclinedAt.IsZero() != declined {
			t.Fatalf("environment record = %+v, found %t, %v, want declined %t", record, found, err, declined)
		}
		if shared, err := SharedAsks(dir); err != nil || len(shared) != 0 {
			t.Errorf("the Mate's own asks = %+v, %v, want none", shared, err)
		}
		if open := OpenAsks(t.Context(), platform.NewMock(), "pMate", dir); len(open) != 0 {
			t.Errorf("the Mate's own open asks = %+v, want none", open)
		}
	}
}
