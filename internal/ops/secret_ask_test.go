// Tests for: internal/ops/secret_ask.go — a Mate asks the person for a
// secret its application's stage or production needs; the card takes the
// value and writes it with the person's access, so nothing here ever holds
// one (docs/spec-mate.md §2.11, §5.8).
package ops

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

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

// TestProposeSecretAsk_SAHeld_AHeldKeyIsAskedOfNobody: a card's answer would replace
// the value the environment runs on, so a key it holds opens none; names that
// could not be read ask as if it were not held.
// witness: internal/ops/secret_ask.go | err == nil && held.holds { → err != nil && held.holds {
// witness: internal/ops/secret_ask.go | src.VariableKeys(ctx, projectID, services[i].ID); → src.VariableKeys(ctx, projectID, "");
// witness: internal/ops/bundle/group_env.go | !hasKey(held[place].Empty, key) → !(false && hasKey(held[place].Empty, key))
// witness: internal/ops/bundle/group_env.go | if hasKey(held[host].Keys, key) { → if hasKey(held[host].Keys, key) && !hasKey(held[host].Empty, key) {
// witness: internal/ops/secret_ask.go | names[""] = shared → _ = shared
func TestProposeSecretAsk_SAHeld_AHeldKeyIsAskedOfNobody(t *testing.T) {
	t.Parallel()
	project := SecretAskInput{Project: "production", Scope: "project", Key: "AUTH_SECRET", Reason: "r"}
	service := SecretAskInput{Project: "pStage", Scope: "service", Service: "api", Key: "AUTH_SECRET", Reason: "r"}
	for _, tt := range []struct {
		name        string
		in          SecretAskInput
		keys, empty map[string][]string
		err         error
		held        bool
	}{
		{"the project holds it", project, map[string][]string{"pProd": {"auth_secret"}}, nil, nil, true},
		{"the service holds it", service, map[string][]string{"sStageApi": {"AUTH_SECRET"}}, nil, nil, true},
		{"Shared holds it, which the service reads", service, map[string][]string{"pStage": {"AUTH_SECRET"}}, nil, nil, true},
		{"another service holds it", service, map[string][]string{"sStageWeb": {"AUTH_SECRET"}}, nil, nil, false},
		{"unread", project, map[string][]string{"pProd": {"AUTH_SECRET"}}, nil, errors.New("refused"), false},
		{"the project holds it empty", project, map[string][]string{"pProd": {"AUTH_SECRET"}}, map[string][]string{"pProd": {"auth_secret"}}, nil, false},
		{"the service's own empty one hides the Shared one", service, map[string][]string{"sStageApi": {"AUTH_SECRET"}, "pStage": {"AUTH_SECRET"}}, map[string][]string{"sStageApi": {"AUTH_SECRET"}}, nil, false},
	} {
		app := newTestApp()
		app.keys, app.empty, app.keysErr = tt.keys, tt.empty, tt.err
		got, err := ProposeSecretAsk(context.Background(), app, tt.in)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if held := got.AlreadySet != nil; got.LeftEmpty || held != tt.held || held == (got.Requested != nil) || held != strings.Contains(got.NextActions, "nobody was asked") {
			t.Errorf("%s: %+v, want held %t", tt.name, got, tt.held)
		}
		if ofService := tt.held && tt.keys["sStageApi"] != nil; ofService != strings.Contains(got.NextActions, "a line of api's zerops.yaml") {
			t.Errorf("%s: %q, want a service's key said to be maybe a declared line", tt.name, got.NextActions)
		}
		if ofShared := tt.held && tt.keys["pStage"] != nil; ofShared != strings.Contains(got.NextActions, "a Shared variable there, which api reads too") {
			t.Errorf("%s: %q, want a Shared key said to be one the service reads", tt.name, got.NextActions)
		} else if ofShared == strings.Contains(got.NextActions, "change it themselves") && tt.held {
			t.Errorf("%s: %q, want a Shared value other services read left alone", tt.name, got.NextActions)
		}
	}
}

// witness: internal/ops/secret_ask.go | if held.leftEmpty { → if false {
// witness: internal/ops/secret_ask.go | LeftEmpty: held.leftEmpty → LeftEmpty: false
// witness: internal/ops/bundle/group_env.go | return lists && hasKey(held[place].LeftEmpty, key) → return lists && place == host && hasKey(held[place].LeftEmpty, key)
func TestProposeSecretAsk_SALeftEmpty_TheAgentHearsNoValueComes(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		in   SecretAskInput
		give string
	}{
		"the project's":           {SecretAskInput{Project: "production", Scope: "project", Key: "AUTH_SECRET", Reason: "r"}, "they give it a value themselves in Production's variables"},
		"Shared, which api reads": {SecretAskInput{Project: "production", Scope: "service", Service: "api", Key: "AUTH_SECRET", Reason: "r"}, "they add AUTH_SECRET on the service api itself in Zerops and leave the Shared one"},
	} {
		app := newTestApp()
		app.keys, app.leftEmpty = map[string][]string{"pProd": {"AUTH_SECRET"}}, map[string][]string{"pProd": {"auth_secret"}}
		got, err := ProposeSecretAsk(context.Background(), app, tt.in)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Requested != nil || !got.LeftEmpty || !strings.Contains(got.NextActions, "left AUTH_SECRET empty in Production on purpose, so nobody was asked") || !strings.Contains(got.NextActions, tt.give) {
			t.Errorf("%s: %+v, want nobody asked, the value said to be left empty and %q", name, got, tt.give)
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
func TestWithdrawSecretAsk_SAWithdrawn_NamesTheAskItsRequestOpened(t *testing.T) {
	t.Parallel()
	in := SecretAskInput{Project: "pStage", Scope: "service", Service: "api", Key: "STRIPE_SECRET_KEY", Reason: "checkout needs it"}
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
	if got.Requested != nil || !reflect.DeepEqual(*got.Withdrawn, want) {
		t.Errorf("withdrawn = %+v, want %+v", got.Withdrawn, want)
	}
}
