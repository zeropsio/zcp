package tools

import (
	"context"
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// dyingZcp is the client of a zcp killed in its switch-on: dies runs as it
// waits for the process, or as it asks for it when unnamed.
type dyingZcp struct {
	personAt
	unnamed bool
	dies    func()
}

func (c *dyingZcp) EnableSubdomainAccess(ctx context.Context, serviceID string) (*platform.Process, error) {
	process, err := c.personAt.EnableSubdomainAccess(ctx, serviceID)
	if c.unnamed {
		c.die()
	}
	return process, err
}

func (c *dyingZcp) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	c.die()
	return c.personAt.GetProcess(ctx, id)
}

func (c *dyingZcp) die() {
	if c.dies != nil {
		c.dies()
		c.dies = nil
	}
}

// witness: internal/tools/deploy_subdomain.go | kept = keepSteps(stateDir, projectID, keptSwitchOn, hostname) → _ = keepSteps
// witness: internal/tools/deploy_subdomain.go | if switchOnKept(stateDir, svc.Name) { → if false && switchOnKept(stateDir, svc.Name) {
// witness: internal/tools/deploy_subdomain.go | kept.name([]string{process.ID}) → _ = kept
// witness: internal/tools/switch_on_kept.go | reopened = asked == topology.SubdomainOn && newest != processIDs[0] → _, _ = asked, newest
// witness: internal/tools/switch_on_kept.go | return svc.SubdomainAccess, false, nil → return !svc.SubdomainAccess, false, nil
// witness: internal/tools/kept_finishers.go | keptSwitchOn: switchOnFinisher(d.Client, d.ProjectID, d.StateDir), → // none
// witness: internal/tools/deploy_subdomain.go | kept.release() → kept.done()
// witness: internal/tools/kept_call.go | if k != nil && k.again { → if false {
// witness: internal/tools/preview_pass.go | keptSwitchOn: switchOnFinisher(d.client, d.rt.ProjectID, d.stateDir)}}).TakeUp(ctx) → }}).TakeUp(ctx)
func TestSwitchOnKept_MRCloseKept_TheNextZcpClosesWhatAPersonClosed(t *testing.T) {
	// non-parallel: the HTTP readiness wait's bounds are the package's.
	defer ops.OverrideHTTPReadyConfigForTest(time.Millisecond, 50*time.Millisecond)()
	const own = "proc-subdomain-enable-" + autoEnableTestServiceID
	for _, tc := range []struct {
		name            string
		closed, unnamed bool   // a person closed it, zcp died before it knew the process
		newest          string // the newest switch-on's process
		service         bool   // the Mate's service takes it up, not a serve
		undoFails       bool   // zcp lives and its own undo fails
		fails           string // the call Zerops fails at the first take-up
		disable         int
		intent          topology.PublicAccessIntent
		stamped         bool
	}{
		{"closed, zcp killed in the wait", true, false, own, false, false, "", 1, topology.PublicAccessNone, true},
		{"closed, taken up by the service", true, false, own, true, false, "", 1, topology.PublicAccessNone, true},
		{"closed, zcp killed as it asked", true, true, own, false, false, "", 1, topology.PublicAccessNone, true},
		{"closed and opened again by a person", true, false, "p-person", false, false, "", 0, topology.PublicAccessSubdomain, true},
		{"closed, its zcp failed to switch it off", true, false, own, false, true, "", 1, topology.PublicAccessNone, true},
		{"closed, its end not read at first", true, false, own, false, false, "GetProjectProcessesDirect", 1, topology.PublicAccessNone, true},
		{"closed, not switched off at first", true, false, own, false, false, "DisableSubdomainAccess", 2, topology.PublicAccessNone, true},
		{"not closed", false, false, own, false, false, "", 0, topology.PublicAccessAuto, true},
		{"not closed, zcp killed as it asked", false, true, own, false, false, "", 0, topology.PublicAccessAuto, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				writeMetaWithPublicAccess(t, dir, topology.PlanModeStandard, topology.PublicAccessRecord{Intent: topology.PublicAccessAuto})
				left := t.TempDir()
				first := &dyingZcp{unnamed: tc.unnamed, personAt: personAt{Mock: autoEnableTestMock(t, false).
					WithProcess(&platform.Process{ID: "proc-subdomain-disable-" + autoEnableTestServiceID, Status: platform.ProcessStatusFinished}), call: "enable", closes: func() {
					if !tc.closed {
						return
					}
					if _, err := workflow.ChangePublicAccess(dir, autoEnableTestHostname, func(rec topology.PublicAccessRecord) topology.PublicAccessRecord {
						rec.Intent = topology.PublicAccessNone
						return rec
					}); err != nil {
						t.Error(err)
					}
				}}, dies: func() {
					if err := os.CopyFS(left, os.DirFS(dir)); err != nil {
						t.Error(err)
					}
				}}
				if tc.undoFails {
					first.WithError("DisableSubdomainAccess", errors.New("zerops failed"))
					first.dies, left = nil, dir
				}
				ensurePublicAccess(t.Context(), first, okHTTP, "proj-1", dir, autoEnableTestHostname, &ops.DeployResult{})
				if kept := keptRecords(t, dir); (len(kept) != 0) != tc.undoFails {
					t.Errorf("kept after the switch-on: %v, want one only when its undo failed", kept)
				}

				next := autoEnableTestMock(t, true).WithPushes(make(chan struct{})).
					WithProjectProcesses([]platform.Process{{ID: tc.newest, ActionName: "stack.enableSubdomainAccess", Status: platform.ProcessStatusFinished,
						Created: "2026-12-20T10:00:00Z", ServiceStacks: []platform.ServiceStackRef{{ID: autoEnableTestServiceID}}}}).
					WithProcess(&platform.Process{ID: "proc-subdomain-disable-" + autoEnableTestServiceID, Status: platform.ProcessStatusFinished})
				next.WithProcess(&platform.Process{ID: "p-person", Status: platform.ProcessStatusFinished})
				looks := func() topology.PublicAccessRecord {
					ensurePublicAccess(t.Context(), next, okHTTP, "proj-1", left, autoEnableTestHostname, &ops.DeployResult{})
					meta, err := workflow.FindServiceMeta(left, autoEnableTestHostname)
					if err != nil {
						t.Fatal(err)
					}
					return meta.PublicAccessFor(autoEnableTestHostname)
				}
				if got := looks().Intent; tc.closed && got != topology.PublicAccessNone {
					t.Errorf("before the take-up the next zcp recorded %q, want none", got)
				}
				if tc.service {
					reads := make(chan hq.MateRead, 1)
					reads <- hq.HeardMateRead(hq.MateFacts{})
					close(reads)
					d := devGitDeps{client: next, stateDir: left, rt: runtime.Info{ProjectID: "proj-1"}}
					keepMatePreviews(t.Context(), func(context.Context) (devGitDeps, bool) { return d, true }, reads, NewPreviewMains(), nil, func(string) {})
				} else {
					calls := &HandedCalls{StateDir: left, ProjectID: "proj-1", Finishers: KeptCallFinishers(KeptCallDeps{
						Client: next, HTTPClient: okHTTP, ProjectID: "proj-1", StateDir: left})}
					if tc.fails != "" {
						next.WithError(tc.fails, errors.New("zerops failed"))
						calls.TakeUp(t.Context())
						time.Sleep(time.Minute)
						next.WithError(tc.fails, nil)
						if got := looks().Intent; got != topology.PublicAccessNone {
							t.Errorf("after a failed take-up the next zcp recorded %q, want none", got)
						}
					}
					calls.TakeUp(t.Context())
				}
				time.Sleep(time.Minute) // the taken-up call ends in the bubble
				if kept := keptRecords(t, left); len(kept) != 0 {
					t.Errorf("the taken-up switch-on is still kept: %v", kept)
				}
				if got := next.CallCount("DisableSubdomainAccess"); got != tc.disable {
					t.Errorf("the next zcp switched it off %d times, want %d", got, tc.disable)
				}
				if tc.disable > 0 {
					next.WithProjectProcesses([]platform.Process{{ID: "p-off", ActionName: "stack.disableSubdomainAccess", Status: platform.ProcessStatusFinished,
						Created: "2026-12-20T10:01:00Z", ServiceStacks: []platform.ServiceStackRef{{ID: autoEnableTestServiceID}}}})
				}
				if got := looks(); got.Intent != tc.intent || (got.SubdomainEnabledByZcpAt != "") != tc.stamped {
					t.Errorf("recorded %+v, want intent %q, stamped %t", got, tc.intent, tc.stamped)
				}
			})
		})
	}
}
