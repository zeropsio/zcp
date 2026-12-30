// Tests for: internal/tools/app_propose.go — a Mate proposes restarting a
// service or setting a variable in its application's stage or production,
// checked against HQ's observation; nothing runs from here.
package tools

import (
	"cmp"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/held"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
)

// appHeld is what appObserveHQ's production holds, as HQ answers it by
// "<service>/<key>".
var appHeld = map[string]string{
	"/LOG_LEVEL": hqHeld, "/log_level": `{"state":"held","by":"person","as":"LOG_LEVEL"}`, "api/LOG_LEVEL": `{"state":"held","by":"person","shared":true}`,
	"web/LOG_LEVEL": `{"state":"held","by":"person","shared":true,"noService":true}`, "api/DATABASE_PASSWORD": hqHeld,
	"/MAIL_KEY": hqEmpty, "/mail_key": `{"state":"missing","by":"person","empty":true,"as":"MAIL_KEY"}`,
	"api/blank_key": `{"state":"left_empty","by":"person","empty":true,"shared":true,"as":"BLANK_KEY"}`,
	"/BROUGHT_KEY":  hqBrings, "/UNREAD_KEY": `{"state":"not_known"}`,
}

// HQ's answers as it writes them: a person's value, an empty variable nobody
// left so, one a person left empty, one HQ writes from main's recipe.
const (
	hqHeld      = `{"state":"held","by":"person"}`
	hqEmpty     = `{"state":"missing","by":"person","empty":true}`
	hqLeftEmpty = `{"state":"left_empty","by":"person","empty":true}`
	hqBrings    = `{"state":"missing","by":"recipe"}`
)

// hqValues is HQ's values member on names: answers', else a person's to give.
func hqValues(t *testing.T, answers map[string]string, names []held.Name) string {
	t.Helper()
	values := make([]map[string]any, 0, len(names))
	for _, name := range names {
		said := cmp.Or(answers[name.Service+"/"+name.Key], `{"state":"missing","by":"person"}`)
		values = append(values, map[string]any{"service": name.Service, "key": name.Key, "answer": json.RawMessage(said)})
	}
	raw, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// hqAnswer decodes one of them.
func hqAnswer(said string) held.Answer {
	var there held.Answer
	if err := json.Unmarshal([]byte(said), &there); err != nil {
		panic(err)
	}
	return there
}

// witness: internal/tools/app_propose.go | said[value.Name] = value.Answer → said[held.Name{Key: value.Key}] = value.Answer
// witness: internal/tools/app_propose.go | if !answered { → if !answered && false {
func TestValuesHeld_HDNamed_AnAnswerIsOfTheNameItCarries(t *testing.T) {
	// non-parallel: the Mate's identity and profile are the process environment.
	observeTestProfile(t)
	shared, api, web := held.Name{Key: "MAIL"}, held.Name{Service: "api", Key: "MAIL"}, held.Name{Service: "web", Key: "MAIL"}
	const (
		ofShared = `{"service":null,"key":"MAIL","answer":` + hqLeftEmpty + `}`
		ofAPI    = `{"service":"api","key":"MAIL","answer":` + hqHeld + `}`
		ofWeb    = `{"service":"web","key":"MAIL","answer":` + hqEmpty + `}`
		ofOther  = `{"service":"worker","key":"MAIL","answer":` + hqHeld + `}`
	)
	for name, tc := range map[string]struct {
		values string
		fails  bool
	}{
		"as asked":              {ofShared + "," + ofAPI + "," + ofWeb, false},
		"in another order":      {ofWeb + "," + ofShared + "," + ofAPI, false},
		"another name for one":  {ofShared + "," + ofAPI + "," + ofOther, true},
		"one name is not there": {ofShared + "," + ofAPI, true},
	} {
		t.Run(name, func(t *testing.T) {
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(observeTestWire(t, "variables", `{"projectId":"P_PROD","variables":[],"values":[`+tc.values+`]}`, http.StatusOK)))
			}))
			defer fake.Close()
			hqtest.Link(t, fake.URL, "P_MATE", "good")
			app := observedApp{doer: fake.Client(), projectID: "P_MATE", rt: runtime.Info{InContainer: true, MateEnabled: true}}
			got, err := app.ValuesHeld(t.Context(), "P_PROD", []held.Name{shared, api, web})
			if tc.fails {
				if err == nil {
					t.Errorf("read %v, want a failed read", got)
				}
				return
			}
			want := held.Answers{shared: hqAnswer(hqLeftEmpty), api: hqAnswer(hqHeld), web: hqAnswer(hqEmpty)}
			if err != nil || !maps.Equal(got, want) {
				t.Errorf("read %v, %v; want %v", got, err, want)
			}
		})
	}
}

// appObserveHQ answers a Mate's observations of its application: stage and
// production, production's services and the keys of production's variables;
// stage's variables it refuses as an HQ that reads none would. It records
// each observation asked, and what production holds is appHeld.
// It also answers the production tier of the recipe on main, which declares
// the api production runs and a db it lacks.
func appObserveHQ(t *testing.T, environments ...string) (*httptest.Server, func() []string) {
	t.Helper()
	envs := `{"environments":[{"projectId":"P_STAGE","name":"stage","tier":"stage"},{"projectId":"P_PROD","name":"production","tier":"production"}],"siblingMates":[]}`
	if len(environments) > 0 {
		envs = environments[0]
	}
	var mu sync.Mutex
	var asked []string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/mate/recipe/production" {
			_, _ = w.Write([]byte(`{"state":"present","mainHead":"4444444444444444444444444444444444444444","importYaml":"services:\n  - hostname: api\n    type: nodejs@22\n  - hostname: db\n    type: postgresql@18\n"}`))
			return
		}
		if r.URL.Path == "/api/mate/state" { // no Draft: what an open one refuses is TestAppPropose_DVSecret's
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/mate/observe" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var in struct {
			Action    string      `json:"action"`
			ProjectID string      `json:"projectId"`
			Values    []held.Name `json:"values"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}
		mu.Lock()
		asked = append(asked, strings.TrimSpace(in.Action+" "+in.ProjectID))
		mu.Unlock()
		var body string
		switch in.Action {
		case "environments":
			body = observeTestWire(t, "environments", envs, http.StatusOK)
		case "status":
			body = observeTestWire(t, "status", `{"environment":{"projectId":"`+in.ProjectID+`","name":"production","tier":"production"},"services":[{"id":"S_API","name":"api","status":"ACTIVE","activeVersion":{"id":"V_API","activatedAt":null}}]}`, http.StatusOK)
		case "variables":
			if in.ProjectID != "P_PROD" {
				w.WriteHeader(http.StatusBadRequest)
				body = `{"code":"invalid"}`
				break
			}
			body = observeTestWire(t, "variables", `{"projectId":"P_PROD","variables":[],"values":`+hqValues(t, appHeld, in.Values)+`}`, http.StatusOK)
		default:
			t.Errorf("unexpected observation %q", in.Action)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(fake.Close)
	return fake, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(asked)
	}
}

func appProposal(t *testing.T, result *mcp.CallToolResult) map[string]any {
	t.Helper()
	text := result.Content[0].(*mcp.TextContent).Text
	if result.IsError {
		t.Fatalf("tool error: %s", text)
	}
	var doc struct {
		Proposal map[string]any `json:"proposal"`
		Note     string         `json:"note"`
	}
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("result is not a proposal: %v\n%s", err, text)
	}
	if !strings.HasPrefix(doc.Note, ops.ProposalNote) {
		t.Errorf("note = %q, want it to start with the proposal note", doc.Note)
	}
	return doc.Proposal
}

// TestAppPropose_OverMCP_ProposesFromObservationAndRunsNothing: each tool
// reads the environments and the target's services through HQ's observation,
// and answers a proposal of the Chief's shape — a card the person decides.
// witness: internal/tools/app_propose.go | Truncated: out.Coverage.Truncated && len(out.Environments) >= observeListLimit} → Truncated: out.Coverage.Truncated}
func TestAppPropose_OverMCP_ProposesFromObservationAndRunsNothing(t *testing.T) {
	// non-parallel: the Mate's identity and profile are the process environment.
	tests := []struct {
		name string
		tool string
		args map[string]any
		want map[string]any
		// envs is HQ's environments answer when not the default; refusal the
		// words of a refusal wanted instead of a proposal.
		envs, refusal string
	}{
		{
			name:    "a list HQ cut short among its sibling Mates still says production is not there",
			tool:    "zerops_propose_service",
			args:    map[string]any{"project": "production", "service": "api", "action": "restart", "reason": "r"},
			envs:    `{"environments":[{"projectId":"P_STAGE","name":"stage","tier":"stage"}],"siblingMates":[],"truncated":true}`,
			refusal: "Your application has no production listed",
		},
		{
			name: "a restart in production",
			tool: "zerops_propose_service",
			args: map[string]any{"project": "production", "service": "api", "action": "restart", "reason": "502s since the release"},
			want: map[string]any{"kind": "service.restart", "summary": "Restart api in Production", "projectId": "P_PROD", "serviceId": "S_API"},
		},
		{
			name: "a variable on production",
			tool: "zerops_propose_env",
			args: map[string]any{"project": "P_PROD", "scope": "project", "key": "LOG_LEVEL", "value": "debug", "reason": "find the 502s"},
			want: map[string]any{"kind": "env.set", "summary": "Set LOG_LEVEL in Production", "projectId": "P_PROD"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fake *httptest.Server
			var asked func() []string
			if tt.envs != "" {
				fake, asked = appObserveHQ(t, tt.envs)
			} else {
				fake, asked = appObserveHQ(t)
			}
			hqtest.Link(t, fake.URL, "P_MATE", "good")
			observeTestProfile(t)
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			RegisterAppPropose(srv, fake.Client(), "P_MATE", runtime.Info{InContainer: true, MateEnabled: true}, "")
			if tt.refusal != "" {
				result := callTool(t, srv, tt.tool, tt.args)
				if text := result.Content[0].(*mcp.TextContent).Text; !result.IsError || !strings.Contains(text, tt.refusal) {
					t.Errorf("answer %q, want a refusal saying %q", text, tt.refusal)
				}
				return
			}
			proposal := appProposal(t, callTool(t, srv, tt.tool, tt.args))
			for key, want := range tt.want {
				if proposal[key] != want {
					t.Errorf("proposal.%s = %v, want %v", key, proposal[key], want)
				}
			}
			if id, _ := proposal["id"].(string); id == "" {
				t.Error("proposal has no id")
			}
			if got := asked(); !slices.Equal(got, []string{"environments", "status P_PROD"}) {
				t.Errorf("observations = %v, want the environments, then production's status only", got)
			}
		})
	}
}

// TestAppPropose_NoObserveAuthorization_SaysSoWithoutARequest: a Mate the
// person has not authorized to observe proposes nothing and says why, as
// zerops_observe does.
func TestAppPropose_NoObserveAuthorization_SaysSoWithoutARequest(t *testing.T) {
	// non-parallel: isolates the fixed profile path and project environment.
	t.Setenv("HOME", t.TempDir())
	var reads atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reads.Add(1) }))
	defer fake.Close()
	hqtest.Link(t, fake.URL, "P_MATE", "good")
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	RegisterAppPropose(srv, fake.Client(), "P_MATE", runtime.Info{InContainer: true, MateEnabled: true}, "")
	result := callTool(t, srv, "zerops_propose_service", map[string]any{"project": "production", "service": "api", "action": "restart", "reason": "stuck"})
	text := result.Content[0].(*mcp.TextContent).Text
	if !result.IsError || reads.Load() != 0 {
		t.Fatalf("want a refusal before any request; error=%v requests=%d: %s", result.IsError, reads.Load(), text)
	}
	if !strings.Contains(text, "observe_authorization_required") || !strings.Contains(text, "its owner opens this Mate in the Mate app") || strings.Contains(text, "good") {
		t.Errorf("refusal = %q, want it to say who authorizes observation, and where, without the key", text)
	}
}

// TestRevealPropose_OverMCP_ProposesANameNeverAValue: zerops_propose_reveal
// answers an env.reveal proposal naming the key and where it lives, read
// through HQ's observation, with a note that the agent is never shown it,
// once HQ's variable keys show the place holds the key; a key the place does
// not hold is refused, and a place whose keys HQ did not answer is offered
// with a note saying so; a call that hands it a value is refused before
// anything is read.
func TestRevealPropose_OverMCP_ProposesANameNeverAValue(t *testing.T) {
	// non-parallel: the Mate's identity and profile are the process environment.
	fake, asked := appObserveHQ(t)
	hqtest.Link(t, fake.URL, "P_MATE", "good")
	observeTestProfile(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	RegisterAppPropose(srv, fake.Client(), "P_MATE", runtime.Info{InContainer: true, MateEnabled: true}, "")

	result := callTool(t, srv, "zerops_propose_reveal", map[string]any{
		"environment": "production", "service": "api", "key": "DATABASE_PASSWORD", "label": "the database password", "reason": "to connect from the laptop",
	})
	text := result.Content[0].(*mcp.TextContent).Text
	if result.IsError {
		t.Fatalf("tool error: %s", text)
	}
	var doc struct {
		Proposal map[string]any `json:"proposal"`
		Note     string         `json:"note"`
	}
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("result is not a proposal: %v\n%s", err, text)
	}
	for key, want := range map[string]any{"kind": "env.reveal", "summary": "Show the database password", "projectId": "P_PROD", "serviceId": "S_API"} {
		if doc.Proposal[key] != want {
			t.Errorf("proposal.%s = %v, want %v", key, doc.Proposal[key], want)
		}
	}
	if doc.Note != ops.RevealNote || strings.Contains(text, `"value"`) {
		t.Errorf("result %s, want the reveal's note alone, and no value", text)
	}
	if got := asked(); !slices.Equal(got, []string{"environments", "status P_PROD", "variables P_PROD"}) {
		t.Errorf("observations = %v, want the environments, production's status, then its variable keys", got)
	}

	missing := callTool(t, srv, "zerops_propose_reveal", map[string]any{
		"environment": "production", "service": "api", "key": "ADMIN_TOKEN", "label": "the admin token", "reason": "r",
	})
	if text := missing.Content[0].(*mcp.TextContent).Text; !missing.IsError || !strings.Contains(text, "api of Production holds no ADMIN_TOKEN") {
		t.Errorf("a key production's api lacks: %s, want a refusal naming the place and the key", text)
	}
	unread := callTool(t, srv, "zerops_propose_reveal", map[string]any{
		"environment": "stage", "key": "ADMIN_TOKEN", "label": "the admin token", "reason": "r",
	})
	if text := unread.Content[0].(*mcp.TextContent).Text; unread.IsError || !strings.Contains(text, "could not be read") {
		t.Errorf("a place whose keys HQ did not answer: %s, want the card with a note saying so", text)
	}
	read := len(asked())

	secret := strings.Join([]string{"hK7q", "2mVz", "P9xR"}, "-")
	refused := callTool(t, srv, "zerops_propose_reveal", map[string]any{
		"environment": "production", "key": "DATABASE_PASSWORD", "label": "the database password", "value": secret, "reason": "r",
	})
	if !refused.IsError || len(asked()) != read {
		t.Errorf("a call with a value: error=%v observations=%v, want a refusal before any read", refused.IsError, asked()[read:])
	}
}

// witness: internal/tools/app_propose.go | if ask.Unanswered != nil { → if false {
// witness: internal/tools/app_propose.go | observeFailure(ask.Unanswered, ".").Message → ask.Unanswered.Error()
func TestSecretAsk_SAWhy_TheAgentHearsWhyHQCouldNotRead(t *testing.T) {
	// non-parallel: the Mate's identity and profile are the process environment.
	fake, asked := appObserveHQ(t)
	hqtest.Link(t, fake.URL, "P_MATE", "good")
	observeTestProfile(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	RegisterAppPropose(srv, fake.Client(), "P_MATE", runtime.Info{InContainer: true, MateEnabled: true}, "")

	result := callTool(t, srv, "zerops_propose_env", map[string]any{"project": "stage", "scope": "project", "key": "LOG_LEVEL", "secret": true, "reason": "r"})
	var said map[string]any
	if err := json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &said); err != nil || result.IsError {
		t.Fatalf("the ask answered %v: %v", result.Content, err)
	}
	next, _ := said["nextActions"].(string)
	if said["requested"] != nil || said["unread"] == nil || !strings.HasPrefix(next, "Stage's vault could not be read, so nobody was asked for LOG_LEVEL") || !strings.Contains(next, "HQ refused this") {
		t.Errorf("the ask answered %v, want no card, the vault said to be unread, and why HQ did not read it", said)
	}
	if got := asked(); !slices.Equal(got, []string{"environments", "variables P_STAGE"}) {
		t.Errorf("observations = %v, want the environments, then stage's variables", got)
	}
}

// TestAppPropose_CreateService_OverMCP_ProposesWhatProductionLacks:
// zerops_propose_create_service answers a service.create proposal for a
// service the production tier on main declares and production's observed
// status lacks, with the recipe head the tier was read at, and refuses one
// production already has by its name.
// witness: internal/tools/app_propose.go | ops.CreateServiceInput{Services: in.Services, Reason: in.Reason} → ops.CreateServiceInput{Reason: in.Reason}
func TestAppPropose_CreateService_OverMCP_ProposesWhatProductionLacks(t *testing.T) {
	// non-parallel: the Mate's identity and profile are the process environment.
	fake, asked := appObserveHQ(t)
	hqtest.Link(t, fake.URL, "P_MATE", "good")
	observeTestProfile(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	RegisterAppPropose(srv, fake.Client(), "P_MATE", runtime.Info{InContainer: true, MateEnabled: true}, "")

	proposal := appProposal(t, callTool(t, srv, "zerops_propose_create_service", map[string]any{
		"services": []string{"db"}, "reason": "The People change keeps invitations in a database",
	}))
	for key, want := range map[string]any{"kind": "service.create", "summary": "Create db in Production", "projectId": "P_PROD", "projectName": "Production"} {
		if proposal[key] != want {
			t.Errorf("proposal.%s = %v, want %v", key, proposal[key], want)
		}
	}
	wantParams := map[string]any{"services": []any{"db"}, "recipeHead": "4444444444444444444444444444444444444444"}
	if !reflect.DeepEqual(proposal["params"], wantParams) {
		t.Errorf("proposal.params = %v, want %v", proposal["params"], wantParams)
	}
	if got := asked(); !slices.Equal(got, []string{"environments", "status P_PROD"}) {
		t.Errorf("observations = %v, want the environments, then production's status only", got)
	}

	refused := callTool(t, srv, "zerops_propose_create_service", map[string]any{"services": []string{"api"}, "reason": "r"})
	if text := refused.Content[0].(*mcp.TextContent).Text; !refused.IsError || !strings.Contains(text, "api is already in production") {
		t.Errorf("a service production has: error=%v %s, want a refusal naming it", refused.IsError, text)
	}
}

// TestAppPropose_Release_OverMCP_ProposesWhatWaitsOrSaysNothingDoes:
// zerops_propose_release answers a release.offer proposal carrying the head
// and the suggested version of HQ's Mate state, from the Mate's own project
// under its application's name, without an observation; while HQ names no
// release offer it says nothing waits, and while HQ's facts name no production it says how it is put live instead,
// and where production runs outside Mate that Mate releases nothing there.
// witness: internal/tools/app_propose.go | gap = ops.ReleaseNoProduction → gap = ops.ReleaseNothingWaits
// witness: internal/tools/app_propose.go | gap = ops.ReleaseOutside → gap = ops.ReleaseNothingWaits
// witness: internal/tools/app_propose.go | offer = &ops.ReleaseOfferParams{Head: o.Head, Suggestion: o.Suggestion} → offer = &ops.ReleaseOfferParams{Head: o.Head}
func TestAppPropose_Release_OverMCP_ProposesWhatWaitsOrSaysNothingDoes(t *testing.T) {
	// non-parallel: the Mate's identity is the process environment.
	tests := []struct {
		name    string
		facts   string
		offer   string
		want    map[string]any
		refusal string
	}{
		{
			name:  "a release waits",
			offer: `,"releaseOffer":{"head":"4444444444444444444444444444444444444444","suggestion":"v1.4.0"}`,
			want:  map[string]any{"kind": "release.offer", "summary": "Release v1.4.0 to production", "projectId": "P_MATE", "projectName": "Tea Shop", "reason": "The three changes are merged"},
		},
		{name: "nothing waits", refusal: "Nothing waits for release"},
		{name: "no production yet", facts: `,"mates":1,"production":null`, refusal: "putting it live makes one, out of what main already holds"},
		{name: "production outside Mate", facts: `,"mates":1,"production":"outside"`, refusal: "Production runs outside Mate"},
		{name: "a production, nothing waits", facts: `,"mates":1,"production":"zerops"`, refusal: "Nothing waits for release"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := httptest.NewServer(hqtest.StateRoute(`{"rev":1,"projectId":"P_MATE","appId":"a1","appName":"Tea Shop"`+tt.facts+`,"repos":[],"changes":[],"chief":null}`, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/mate/recipe/production" {
					_, _ = w.Write([]byte(`{"state":"absent"}`))
					return
				}
				if r.Method != http.MethodGet || r.URL.Path != "/api/mate/release-offer" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(`{` + strings.TrimPrefix(tt.offer, ",") + `}`))
			})))
			defer fake.Close()
			t.Setenv("HOME", t.TempDir())
			hqtest.Link(t, fake.URL, "P_MATE", "good")
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			RegisterAppPropose(srv, fake.Client(), "P_MATE", runtime.Info{InContainer: true, MateEnabled: true}, "")
			result := callTool(t, srv, "zerops_propose_release", map[string]any{"reason": "The three changes are merged"})
			if tt.refusal != "" {
				if text := result.Content[0].(*mcp.TextContent).Text; !result.IsError || !strings.Contains(text, tt.refusal) {
					t.Fatalf("error=%v %s, want a refusal saying %q", result.IsError, text, tt.refusal)
				}
				return
			}
			proposal := appProposal(t, result)
			for key, want := range tt.want {
				if proposal[key] != want {
					t.Errorf("proposal.%s = %v, want %v", key, proposal[key], want)
				}
			}
			wantParams := map[string]any{"head": "4444444444444444444444444444444444444444", "suggestion": "v1.4.0"}
			if !reflect.DeepEqual(proposal["params"], wantParams) {
				t.Errorf("proposal.params = %v, want %v", proposal["params"], wantParams)
			}
		})
	}
}

// witness: internal/tools/app_propose.go | StateDir: stateDir, Again: in.Again, → Again: in.Again,
// witness: internal/tools/app_propose.go | StateDir: stateDir, Again: in.Again, → StateDir: stateDir,
func TestSecretAsk_SADeclinedTold_ARepeatAsksNobodyUntilAgain(t *testing.T) {
	// non-parallel: the Mate's identity and profile are the process environment.
	fake, _ := appObserveHQ(t)
	hqtest.Link(t, fake.URL, "P_MATE", "good")
	observeTestProfile(t)
	stateDir := t.TempDir()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	RegisterAppPropose(srv, fake.Client(), "P_MATE", runtime.Info{InContainer: true, MateEnabled: true}, stateDir)
	ask := func(again bool) ops.SecretAskResult {
		t.Helper()
		var got ops.SecretAskResult
		text := resultText(t, callTool(t, srv, "zerops_propose_env", map[string]any{"project": "production", "scope": "project", "key": "mail_key", "secret": true, "again": again, "reason": "r"}))
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("%v: %s", err, text)
		}
		return got
	}

	if got := ask(false); got.Requested == nil {
		t.Fatalf("the first ask = %+v, want a person asked", got)
	}
	if got, err := AskDeclined(stateDir, AskedValue{Key: "mail_key", Environment: "P_PROD"}, time.Now()); err != nil || !got.Declined {
		t.Fatalf("the decline = %+v, %v", got, err)
	}
	if got := ask(false); got.Requested != nil || got.Declined == "" {
		t.Errorf("a repeat after the decline = %+v, want nobody asked", got)
	}
	if got := ask(true); got.Requested == nil {
		t.Errorf("again=true = %+v, want a fresh ask", got)
	}
}
