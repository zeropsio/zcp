// Tests for: internal/ops/app_proposal.go — a Mate proposes a change to its
// application's stage or production; the person decides on the card and
// nothing runs from here (docs/spec-mate.md §2.11).
package ops

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/held"
	"github.com/zeropsio/zcp/internal/platform"
)

// testApp is an application as HQ observes it for a Mate: its stage and
// production, each with its own services.
type testApp struct {
	envs     []AppEnvironment
	cut      bool
	services map[string][]platform.ServiceStack
	read     []string
	// answers are HQ's, as it writes them, by "<project>/<service>/<key>";
	// a name it does not hold is a person's to give.
	answers map[string]string
	unread  error
}

func (a *testApp) Environments(context.Context) (AppEnvironments, error) {
	return AppEnvironments{List: a.envs, Truncated: a.cut}, nil
}

func (a *testApp) ValuesHeld(_ context.Context, projectID string, names []held.Name) (held.Answers, error) {
	if a.unread != nil {
		return nil, a.unread
	}
	answers := held.Answers{}
	for _, name := range names {
		var there held.Answer
		said := cmp.Or(a.answers[projectID+"/"+name.Service+"/"+name.Key], `{"state":"missing","by":"person"}`)
		if err := json.Unmarshal([]byte(said), &there); err != nil {
			return nil, err
		}
		answers[name] = there
	}
	return answers, nil
}

func (a *testApp) Services(_ context.Context, projectID string) ([]platform.ServiceStack, error) {
	a.read = append(a.read, projectID)
	return a.services[projectID], nil
}

// deployed is a running version: the service is an app, which reads values.
var deployed = &platform.ActiveAppVersionDigest{ID: "v1"}

func newTestApp() *testApp {
	return &testApp{
		envs: []AppEnvironment{
			{ProjectID: "pStage", Name: "client demo", Kind: "stage"},
			{ProjectID: "pProd", Name: "shop-production", Kind: "production"},
		},
		services: map[string][]platform.ServiceStack{
			"pStage": {
				{ID: "sStageApi", Name: "api", Status: platform.ReadServiceStatus("ACTIVE"), ActiveAppVersion: deployed},
				{ID: "sZcp", Name: "zcp", Status: platform.ReadServiceStatus("ACTIVE"), Ports: []platform.Port{{Port: 8081, Scheme: "http"}}, ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "zcp@1"}},
			},
			"pProd": {
				{ID: "sApi", Name: "api", Status: platform.ReadServiceStatus("ACTIVE"), ActiveAppVersion: deployed, Ports: []platform.Port{{Port: 8080, Scheme: "http"}, {Port: 9100, Scheme: "tcp"}}},
				{ID: "sWorker", Name: "worker", Status: platform.ReadServiceStatus("STOPPED")},
				{ID: "sFiles", Name: "files", Status: platform.ReadServiceStatus("ACTIVE")},
			},
		},
	}
}

// TestProposeAppAction_Shape pins the proposal a Mate's card is drawn from:
// the same document the Chief's tools return, named by the environment; a
// value carries the running services its card restarts once it is set.
// witness: internal/ops/app_proposal.go | if env.ProjectID == ref { → if false {
// witness: internal/ops/org_proposal_domain.go | port = ports[0] → port = 0
func TestProposeAppAction_Shape(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		more []AppEnvironment
		in   OrgActionInput
		want string
	}{
		{
			name: "an exact projectId picks one of two stages",
			more: []AppEnvironment{{ProjectID: "pQA", Name: "qa", Kind: "stage"}},
			in:   OrgActionInput{Kind: ProposalServiceStop, Project: "pStage", Service: "api", Reason: "unused this week"},
			want: `{"proposal":{"id":"11111111-2222-3333-4444-555555555555","kind":"service.stop","summary":"Stop api in Client demo","reason":"unused this week","projectId":"pStage","projectName":"Client demo","serviceId":"sStageApi","serviceName":"api","params":{}},"note":"` + ProposalNote + `"}`,
		},
		{
			name: "service.restart by the environment's title",
			in:   OrgActionInput{Kind: ProposalServiceRestart, Project: "Production", Service: "api", Reason: "502s since the release"},
			want: `{"proposal":{"id":"11111111-2222-3333-4444-555555555555","kind":"service.restart","summary":"Restart api in Production","reason":"502s since the release","projectId":"pProd","projectName":"Production","serviceId":"sApi","serviceName":"api","params":{}},"note":"` + ProposalNote + `"}`,
		},
		{
			name: "service.start by project and service id",
			in:   OrgActionInput{Kind: ProposalServiceStart, Project: "pProd", Service: "sWorker", Reason: "the queue backs up"},
			want: `{"proposal":{"id":"11111111-2222-3333-4444-555555555555","kind":"service.start","summary":"Start worker in Production","reason":"the queue backs up","projectId":"pProd","projectName":"Production","serviceId":"sWorker","serviceName":"worker","params":{}},"note":"` + ProposalNote + `"}`,
		},
		{
			name: "service.stop on stage, by its kind",
			in:   OrgActionInput{Kind: ProposalServiceStop, Project: "stage", Service: "api", Reason: "unused this week"},
			want: `{"proposal":{"id":"11111111-2222-3333-4444-555555555555","kind":"service.stop","summary":"Stop api in Client demo","reason":"unused this week","projectId":"pStage","projectName":"Client demo","serviceId":"sStageApi","serviceName":"api","params":{}},"note":"` + ProposalNote + `"}`,
		},
		{
			name: "domain.add on production takes the service's one web port",
			in:   OrgActionInput{Kind: ProposalDomainAdd, Project: "production", Service: "api", Domains: []string{"Contoso.com", "www.contoso.com"}, Reason: "the shop is ready for its own name"},
			want: `{"proposal":{"id":"11111111-2222-3333-4444-555555555555","kind":"domain.add","summary":"Put Production on contoso.com and www.contoso.com","reason":"the shop is ready for its own name","projectId":"pProd","projectName":"Production","serviceId":"sApi","serviceName":"api","params":{"domains":["contoso.com","www.contoso.com"],"port":8080}},"note":"` + ProposalNote + `"}`,
		},
		{
			name: "env.set on a service",
			in:   OrgActionInput{Kind: ProposalEnvSet, Project: "production", Service: "api", Scope: "service", Key: "LOG_LEVEL", Value: "debug", Reason: "find the 502s"},
			want: `{"proposal":{"id":"11111111-2222-3333-4444-555555555555","kind":"env.set","summary":"Set LOG_LEVEL on api in Production","reason":"find the 502s","projectId":"pProd","projectName":"Production","serviceId":"sApi","serviceName":"api","params":{"scope":"service","key":"LOG_LEVEL","value":"debug","secret":false,"restart":[{"serviceId":"sApi","hostname":"api"}]}},"note":"` + ProposalNote + `"}`,
		},
		{
			name: "env.set on the project, by HQ's name",
			in:   OrgActionInput{Kind: ProposalEnvSet, Project: "shop-production", Scope: "project", Key: "APP_URL", Value: "https://shop.example.com", Reason: "the new domain"},
			want: `{"proposal":{"id":"11111111-2222-3333-4444-555555555555","kind":"env.set","summary":"Set APP_URL in Production","reason":"the new domain","projectId":"pProd","projectName":"Production","params":{"scope":"project","key":"APP_URL","value":"https://shop.example.com","secret":false}},"note":"` + ProposalNote + `"}`,
		},
		{
			name: "env.set on the project restarts the running readers named, and names the stopped ones",
			in:   OrgActionInput{Kind: ProposalEnvSet, Project: "production", Scope: "project", Key: "AUTH_HOSTS", Value: "shop.example.com", Reason: "sign-in on the new domain", Restart: []string{"api", "worker", " api "}},
			want: `{"proposal":{"id":"11111111-2222-3333-4444-555555555555","kind":"env.set","summary":"Set AUTH_HOSTS in Production","reason":"sign-in on the new domain","projectId":"pProd","projectName":"Production","params":{"scope":"project","key":"AUTH_HOSTS","value":"shop.example.com","secret":false,"restart":[{"serviceId":"sApi","hostname":"api"}],"notRunning":["worker"]}},"note":"` + ProposalNote + `"}`,
		},
		{
			name: "env.set on a stopped service restarts nothing",
			in:   OrgActionInput{Kind: ProposalEnvSet, Project: "production", Service: "worker", Scope: "service", Key: "QUEUE", Value: "jobs", Reason: "r"},
			want: `{"proposal":{"id":"11111111-2222-3333-4444-555555555555","kind":"env.set","summary":"Set QUEUE on worker in Production","reason":"r","projectId":"pProd","projectName":"Production","serviceId":"sWorker","serviceName":"worker","params":{"scope":"service","key":"QUEUE","value":"jobs","secret":false,"notRunning":["worker"]}},"note":"` + ProposalNote + `"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			app := newTestApp()
			app.envs = append(app.envs, tt.more...)
			got, err := ProposeAppAction(context.Background(), app, fixedID, tt.in)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			var gotDoc, wantDoc any
			_ = json.Unmarshal(raw, &gotDoc)
			if err := json.Unmarshal([]byte(tt.want), &wantDoc); err != nil {
				t.Fatalf("bad want: %v", err)
			}
			if !reflect.DeepEqual(gotDoc, wantDoc) {
				t.Errorf("proposal\n got %s\nwant %s", raw, tt.want)
			}
		})
	}
}

// TestProposeAppAction_ReadsOnlyTheTarget_OneEnvironment: a proposal reads the
// services of the environment it names and no other, so it spends one of
// HQ's bounded observations, not one per environment.
func TestProposeAppAction_ReadsOnlyTheTarget_OneEnvironment(t *testing.T) {
	t.Parallel()
	app := newTestApp()
	if _, err := ProposeAppAction(context.Background(), app, fixedID, OrgActionInput{
		Kind: ProposalServiceRestart, Project: "production", Service: "api", Reason: "stuck",
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(app.read, []string{"pProd"}) {
		t.Errorf("services read for %v, want only [pProd]", app.read)
	}
}

// TestProposeAppAction_Refuses: what is not the application's stage or
// production, a service it lacks, an action its state makes pointless, or a
// kind beyond a Mate's is refused with a plain error naming zerops_observe —
// never the Chief's tools.
// witness: internal/ops/app_proposal.go | case len(named) > 1: → case len(named) > 9:
// witness: internal/ops/app_proposal.go | case envs.Truncated: → case false:
func TestProposeAppAction_Refuses(t *testing.T) {
	t.Parallel()
	production := AppEnvironment{ProjectID: "pProd", Name: "shop-production", Kind: "production"}
	tests := []struct {
		name string
		envs []AppEnvironment
		cut  bool
		in   OrgActionInput
		want string
	}{
		{name: "a stage asked of an application without one says none is listed", envs: []AppEnvironment{production}, in: OrgActionInput{Kind: ProposalServiceRestart, Project: "stage", Service: "api", Reason: "r"}, want: "Your application has no stage listed"},
		{name: "two stages asked for as stage are refused with both listed", envs: []AppEnvironment{{ProjectID: "pStage", Name: "client demo", Kind: "stage"}, {ProjectID: "pQA", Name: "qa", Kind: "stage"}, production}, in: OrgActionInput{Kind: ProposalServiceRestart, Project: "stage", Service: "api", Reason: "r"}, want: `"stage" names 2 of your application's environments: stage "Client demo" (projectId pStage), stage "Qa" (projectId pQA)`},
		{name: "a stage beyond a cut-short list is never called missing", envs: []AppEnvironment{production}, cut: true, in: OrgActionInput{Kind: ProposalServiceRestart, Project: "stage", Service: "api", Reason: "r"}, want: "its list was cut short"},
		{name: "no environment", in: OrgActionInput{Kind: ProposalServiceRestart, Service: "api", Reason: "r"}, want: "zerops_observe"},
		{name: "another project", in: OrgActionInput{Kind: ProposalServiceRestart, Project: "Northwind - production", Service: "api", Reason: "r"}, want: "zerops_observe"},
		{name: "no such service", in: OrgActionInput{Kind: ProposalServiceRestart, Project: "production", Service: "db", Reason: "r"}, want: "zerops_observe"},
		{name: "no service named", in: OrgActionInput{Kind: ProposalServiceRestart, Project: "production", Reason: "r"}, want: "zerops_observe"},
		{name: "start a running service", in: OrgActionInput{Kind: ProposalServiceStart, Project: "production", Service: "api", Reason: "r"}, want: "already running"},
		{name: "stop a stopped service", in: OrgActionInput{Kind: ProposalServiceStop, Project: "production", Service: "worker", Reason: "r"}, want: "already stopped"},
		{name: "restart a stopped service", in: OrgActionInput{Kind: ProposalServiceRestart, Project: "production", Service: "worker", Reason: "r"}, want: "propose service.start"},
		{name: "no reason", in: OrgActionInput{Kind: ProposalServiceRestart, Project: "production", Service: "api"}, want: "reason"},
		{name: "a bad variable name", in: OrgActionInput{Kind: ProposalEnvSet, Project: "production", Scope: "project", Key: "1X", Value: "v", Reason: "r"}, want: "not a variable name"},
		{name: "a service variable without the service", in: OrgActionInput{Kind: ProposalEnvSet, Project: "production", Scope: "service", Key: "X", Value: "v", Reason: "r"}, want: "needs the service"},
		{name: "a value's reader the environment lacks", in: OrgActionInput{Kind: ProposalEnvSet, Project: "production", Scope: "project", Key: "X", Value: "v", Reason: "r", Restart: []string{"web"}}, want: "zerops_observe"},
		{name: "a storage named as a value's reader", in: OrgActionInput{Kind: ProposalEnvSet, Project: "production", Scope: "project", Key: "X", Value: "v", Reason: "r", Restart: []string{"files"}}, want: "runs no code of yours"},
		{name: "a kind beyond a Mate's", in: OrgActionInput{Kind: ProposalAccessSet, Project: "production", Service: "api", Reason: "r"}, want: "service.restart"},
		{name: "a domain on a service without a web port", in: OrgActionInput{Kind: ProposalDomainAdd, Project: "production", Service: "worker", Domains: []string{"contoso.com"}, Reason: "r"}, want: "zerops_observe action=status"},
		{name: "a domain on a Stage's own Mate", in: OrgActionInput{Kind: ProposalDomainAdd, Project: "stage", Service: "zcp", Domains: []string{"contoso.com"}, Reason: "r"}, want: "Mate's own container"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			app := newTestApp()
			if tt.envs != nil {
				app.envs, app.cut = tt.envs, tt.cut
			}
			_, err := ProposeAppAction(context.Background(), app, fixedID, tt.in)
			if err == nil {
				t.Fatal("want a refusal")
			}
			var pe *platform.PlatformError
			if !errors.As(err, &pe) {
				t.Fatalf("err = %v, want a platform error the agent can act on", err)
			}
			text := pe.Message + " " + pe.Suggestion
			if !strings.Contains(text, tt.want) {
				t.Errorf("refusal %q, want it to mention %q", text, tt.want)
			}
			if strings.Contains(text, "zerops_org_") {
				t.Errorf("refusal %q names the Chief's tools", text)
			}
		})
	}
}

func proposalJSON(t *testing.T, got *OrgProposalResult, want string) {
	t.Helper()
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var gotDoc, wantDoc any
	_ = json.Unmarshal(raw, &gotDoc)
	if err := json.Unmarshal([]byte(want), &wantDoc); err != nil {
		t.Fatalf("bad want: %v", err)
	}
	if !reflect.DeepEqual(gotDoc, wantDoc) {
		t.Errorf("proposal\n got %s\nwant %s", raw, want)
	}
}

func refusalWords(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("want a refusal")
	}
	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want a platform error the agent can act on", err)
	}
	return pe.Message + " " + pe.Suggestion
}

// TestProposeRelease_WhatWaits_ShapeAndNothing: a release ask carries the
// head HQ pins what waits at and the version it suggests, from the Mate's own
// project; with nothing waiting it is refused, and so is one without a reason.
// witness: internal/ops/app_proposal.go | if offer == nil || strings.TrimSpace(offer.Head) == "" { → if offer == nil {
// witness: internal/ops/app_proposal.go | case ReleaseOutside: → case ReleaseGap(-1):
func TestProposeRelease_WhatWaits_ShapeAndNothing(t *testing.T) {
	t.Parallel()
	offer := &ReleaseOfferParams{Head: "4444444444444444444444444444444444444444", Suggestion: "v1.4.0"}
	got, err := ProposeRelease("pMate", "Tea Shop", fixedID, offer, ReleaseNothingWaits, "The three changes you asked for are merged")
	if err != nil {
		t.Fatal(err)
	}
	proposalJSON(t, got, `{"proposal":{"id":"11111111-2222-3333-4444-555555555555","kind":"release.offer","summary":"Release v1.4.0 to production","reason":"The three changes you asked for are merged","projectId":"pMate","projectName":"Tea Shop","params":{"head":"4444444444444444444444444444444444444444","suggestion":"v1.4.0"}},"note":"`+ProposalNote+ReleaseNote+`"}`)

	for name, refused := range map[string]struct {
		offer  *ReleaseOfferParams
		gap    ReleaseGap
		reason string
		want   string
	}{
		"nothing waits":           {nil, ReleaseNothingWaits, "r", "Nothing waits for release"},
		"an offer pinned nowhere": {&ReleaseOfferParams{Suggestion: "v1.4.0"}, ReleaseNothingWaits, "r", "Nothing waits for release"},
		"no production yet":       {nil, ReleaseNoProduction, "r", "it merges nothing itself, so the work and the project's setup have to be on main first"},
		"production outside Mate": {nil, ReleaseOutside, "r", "gets there the way they deploy it themselves"},
		"no reason":               {offer, ReleaseNothingWaits, " ", "reason"},
	} {
		_, err := ProposeRelease("pMate", "Tea Shop", fixedID, refused.offer, refused.gap, refused.reason)
		if text := refusalWords(t, err); !strings.Contains(text, refused.want) {
			t.Errorf("%s: refusal %q, want it to mention %q", name, text, refused.want)
		}
	}
}
