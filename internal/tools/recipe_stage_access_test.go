package tools

import (
	"cmp"
	"errors"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// stageAccessYAML is a main that builds a part serving HTTP, one that serves
// none, one still on the template's page, and one whose service's type says what
// it runs on.
const stageAccessYAML = `zerops:
  - setup: app
    run:
      base: nodejs@24
      ports:
        - port: 3000
          httpSupport: true
  - setup: worker
    run:
      base: nodejs@24
      start: node worker.js
  - setup: page
    build:
      deployFiles: .zcp/stage-placeholder/~
    run:
      base: nodejs@24
  - setup: untyped
    run:
      documentRoot: public
`

// stageAt is what Zerops and the kept calls say of a part's stage.
type stageAt struct {
	name    string
	runs    string // its type, nodejs@24 when empty
	dev     string // the type of a dev service beside it, a pool when empty
	stopped bool   // the project does not run it
	on      bool
	noPort  bool
	asked   string // the newest request in the project's history
	running bool   // that request still runs
	domain  bool   // a custom domain is routed to it
	undo    bool   // zcp's own switch-on waits for its undo
	unread  string // the read that fails
}

// opens answers what a tier composed now says of the part of appstage, built
// as setup, recorded as rec: open, closed, or not composed.
func (s stageAt) opens(t *testing.T, setup string, rec *topology.PublicAccessRecord) string {
	t.Helper()
	const id = "svc-appstage"
	dir := t.TempDir()
	m := &workflow.ServiceMeta{Hostname: "apppool", Stages: []topology.StageRef{{Hostname: "appstage", SetupName: setup}}}
	runs := cmp.Or(s.runs, "nodejs@24")
	stack := liveRuntime(id, "appstage", runs)
	stack.SubdomainAccess = s.on
	if !s.noPort {
		stack.Ports = []platform.Port{{Port: 3000, Protocol: "tcp", Scheme: "http"}}
	}
	client := platform.NewMock().WithServices([]platform.ServiceStack{stack}).WithService(&stack)
	if rec != nil {
		m.SetPublicAccess("appstage", *rec)
	}
	if s.domain {
		client.WithPublicHTTPRoutings(platform.PublicHTTPRouting{ID: "r1",
			Domains:   []platform.PublicHTTPDomain{{Name: "shop.example.com"}},
			Locations: []platform.PublicHTTPLocation{{Path: "/", Port: 3000, ServiceID: id}}})
	}
	if s.asked != "" {
		status := platform.ProcessStatusFinished
		if s.running {
			status = platform.ProcessStatusRunning
		}
		client.WithProjectProcesses([]platform.Process{{ID: "p-asked", ActionName: "stack." + s.asked + "SubdomainAccess", Status: status,
			Created: "2026-12-20T10:00:00Z", ServiceStacks: []platform.ServiceStackRef{{ID: id}}}})
	}
	if s.undo {
		keepSteps(dir, "p1", keptSwitchOn, "appstage").release()
	}
	if s.unread != "" {
		client.WithError(s.unread, errors.New("zerops did not answer"))
	}
	live := map[string]ops.ServiceInfo{}
	if !s.stopped {
		live["appstage"] = ops.ServiceInfo{Hostname: "appstage", ServiceID: id, Type: runs, SubdomainEnabled: s.on}
	}
	dev := groupDevHalf{hostname: "app", svc: ops.ServiceInfo{Type: s.dev}, pool: s.dev == ""}
	if dev.pool {
		dev.svc.Type = "php-nginx-pool"
	}
	open, closed, err := groupStageOpen(t.Context(), client, "p1", dir, m, m.Stages[0], dev, live, stageAccessYAML)
	switch {
	case err != nil:
		return "not composed"
	case open:
		return "open"
	case closed:
		return "closed"
	}
	return "no address"
}

// TestGroupStageOpen_RCStageOpen_ThePartsRecordedAccessDecides (spec-mate
// §2.8a): every state of a part's stage against its recorded public access.
// It broke when a running stage's subdomain alone was read: a recipe composed
// before zcp switched it on gave every environment the part with no address.
// witness: internal/tools/hq_recipe_inputs.go | if !running || svc.SubdomainEnabled == open { → if !running || true {
// witness: internal/tools/hq_recipe_inputs.go | return open, !open, err → return svc.SubdomainEnabled, !svc.SubdomainEnabled, err
func TestGroupStageOpen_RCStageOpen_ThePartsRecordedAccessDecides(t *testing.T) {
	t.Parallel()
	const stamp = "2026-12-19T10:00:00Z"
	records := []*topology.PublicAccessRecord{
		nil,
		{Intent: topology.PublicAccessAuto},
		{Intent: topology.PublicAccessAuto, SubdomainEnabledByZcpAt: stamp},
		{Intent: topology.PublicAccessSubdomain, SubdomainEnabledByZcpAt: stamp},
		{Intent: topology.PublicAccessNone}, // with a custom domain
		{Intent: topology.PublicAccessNone},
	}
	for _, tc := range []struct {
		stage stageAt
		// want is per record above.
		want [6]string
	}{
		{stageAt{name: "does not run", stopped: true}, [6]string{"open", "open", "open", "open", "closed", "closed"}},
		{stageAt{name: "runs a version with no port", noPort: true}, [6]string{"open", "open", "open", "open", "closed", "closed"}},
		{stageAt{name: "is on", on: true}, [6]string{"open", "open", "open", "open", "open", "open"}},
		{stageAt{name: "is on, a person's switch-off runs", on: true, asked: "disable", running: true}, [6]string{"open", "open", "open", "open", "closed", "closed"}},
		{stageAt{name: "is being switched on", asked: "enable", running: true}, [6]string{"open", "open", "open", "open", "closed", "closed"}},
		{stageAt{name: "is off, the history says nothing"}, [6]string{"open", "open", "closed", "closed", "closed", "closed"}},
		{stageAt{name: "is off, zcp's switch-on sent, its answer lost", asked: "enable"}, [6]string{"open", "open", "open", "open", "closed", "closed"}},
		{stageAt{name: "is off, a person switched it off", asked: "disable"}, [6]string{"closed", "closed", "closed", "closed", "closed", "closed"}},
		{stageAt{name: "is off, its history not read", unread: "GetProjectProcessesDirect"}, [6]string{"not composed", "not composed", "not composed", "not composed", "closed", "closed"}},
		{stageAt{name: "is off, the stage not read", unread: "GetService"}, [6]string{"not composed", "not composed", "not composed", "not composed", "closed", "closed"}},
		{stageAt{name: "is on, its history not read", on: true, unread: "GetProjectProcessesDirect"}, [6]string{"open", "open", "open", "open", "not composed", "not composed"}},
	} {
		for i, rec := range records {
			tc.stage.domain = i == 4
			if got := tc.stage.opens(t, "app", rec); got != tc.want[i] {
				t.Errorf("a stage that %s, recorded %+v, is composed %s, want %s", tc.stage.name, rec, got, tc.want[i])
			}
		}
	}
	undone := stageAt{on: true, asked: "enable", undo: true}
	if got := undone.opens(t, "app", records[5]); got != "closed" {
		t.Errorf("a closed part whose stage zcp still switches off again is composed %s, want closed", got)
	}
}

// TestGroupStageOpen_RCStageServes_APartWithNoHTTPIsClosed: what main builds
// the part as comes before its record, and nobody kept it closed.
// witness: internal/tools/hq_recipe_inputs.go | if declared && !takesAddress { → if false && !takesAddress {
// witness: internal/tools/hq_recipe_inputs.go | if portless && !declared { → if false {
// witness: internal/tools/hq_recipe_inputs.go | runsOn := svc.Type → runsOn := ""
// witness: internal/tools/hq_recipe_inputs.go | if !running && !dev.pool { → if false {
// witness: internal/ops/preview_service.go | return entry.deploysPlaceholder() || slices.ContainsFunc(SetupPorts(*entry, serviceType), IsHTTPPort), true → return slices.ContainsFunc(SetupPorts(*entry, serviceType), IsHTTPPort), true
func TestGroupStageOpen_RCStageServes_APartWithNoHTTPIsClosed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		setup string
		stage stageAt
		want  string
	}{
		{"worker", stageAt{stopped: true}, "no address"},
		{"worker", stageAt{noPort: true, unread: "GetService"}, "no address"},
		{"page", stageAt{stopped: true}, "open"},
		{"page", stageAt{noPort: true}, "open"},
		{"unnamed", stageAt{stopped: true}, "open"},
		{"unnamed", stageAt{noPort: true}, "no address"},
		{"unnamed", stageAt{}, "open"},
		{"untyped", stageAt{runs: "php-nginx@8.4", on: true}, "open"},
		{"untyped", stageAt{runs: "nodejs@24"}, "no address"},
		{"untyped", stageAt{stopped: true, dev: "php-nginx@8.4"}, "open"},
		{"untyped", stageAt{stopped: true}, "no address"},
	} {
		if got := tc.stage.opens(t, tc.setup, nil); got != tc.want {
			t.Errorf("setup %s with its stage %+v is composed %s, want %s", tc.setup, tc.stage, got, tc.want)
		}
	}
}

// TestGroupDevClosed_RCDevClosed_ADevHalfRecordedNoneIsClosed.
// witness: internal/tools/hq_recipe_inputs.go | if dev.svc.SubdomainEnabled || m.PublicAccessFor(m.Hostname).Intent != topology.PublicAccessNone { → if m.PublicAccessFor(m.Hostname).Intent != topology.PublicAccessNone {
// witness: internal/tools/hq_recipe_inputs.go | return dev.pool || takesAddress || !declared → return takesAddress || !declared
// witness: internal/tools/hq_recipe_inputs.go | return dev.pool || takesAddress || !declared → return dev.pool || takesAddress || !declared || true
func TestGroupDevClosed_RCDevClosed_ADevHalfRecordedNoneIsClosed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		setup          string
		intent         topology.PublicAccessIntent
		pool, on, want bool
	}{
		{"app", topology.PublicAccessNone, false, false, true},
		{"app", topology.PublicAccessNone, true, false, true},
		{"app", topology.PublicAccessNone, false, true, false},
		{"app", topology.PublicAccessAuto, false, false, false},
		{"worker", topology.PublicAccessNone, false, false, false},
		{"worker", topology.PublicAccessNone, true, false, true},
		{"unnamed", topology.PublicAccessNone, false, false, true},
	} {
		m := &workflow.ServiceMeta{Hostname: "app", Stages: []topology.StageRef{{Hostname: "appstage"}}}
		m.SetPublicAccess("app", topology.PublicAccessRecord{Intent: tc.intent})
		dev := groupDevHalf{hostname: "app", setup: tc.setup, pool: tc.pool, svc: ops.ServiceInfo{Type: "nodejs@24", SubdomainEnabled: tc.on}}
		if got := groupDevClosed(m, dev, stageAccessYAML); got != tc.want {
			t.Errorf("%+v is closed %v, want %v", tc, got, tc.want)
		}
	}
}
