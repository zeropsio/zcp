package tools

import (
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// bootTier is an application's AI Agent tier of two pooled parts.
var bootTier = workflow.MateTier{Pairs: []workflow.MateTierPair{
	{DevPool: true, Dev: workflow.MateTierRuntime{Hostname: "apipool"}, Stages: []workflow.MateTierRuntime{{Hostname: "apistage"}}},
	{DevPool: true, Dev: workflow.MateTierRuntime{Hostname: "shoppool"}, Stages: []workflow.MateTierRuntime{{Hostname: "shopstage"}}},
}}

func bootLive(services ...platform.ServiceStack) map[string]*platform.ServiceStack {
	live := map[string]*platform.ServiceStack{}
	for i := range services {
		live[services[i].Name] = &services[i]
	}
	return live
}

func builtService(host string) platform.ServiceStack {
	return platform.ServiceStack{Name: host, Status: platform.ServiceStatusActive, ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: host + "-v1", Source: "GIT", Built: true}}
}

// witness: internal/tools/standup_boot.go | if svc := live[rt.Hostname]; svc != nil && !svc.HasDeployedCode() { → if svc := live[rt.Hostname]; svc == nil || !svc.HasDeployedCode() {
func TestStandupBoot_SBNotHeld_APartTheProjectLacksRunsNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		live map[string]*platform.ServiceStack
		want bool
	}{
		{"a part the project lacks, the other built", bootLive(builtService("apipool"), builtService("apistage")), false},
		{"every part built", bootLive(builtService("apipool"), builtService("apistage"), builtService("shoppool"), builtService("shopstage")), false},
		{"a stage the project holds with no build", bootLive(builtService("apipool"), platform.ServiceStack{Name: "apistage", Status: "READY_TO_DEPLOY"}), true},
		{"a pool the import is still creating", bootLive(platform.ServiceStack{Name: "apipool", Status: "CREATING"}, builtService("apistage")), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := pooledPartToBuild(bootTier, tc.live); got != tc.want {
				t.Errorf("the boot runs = %v, want %v", got, tc.want)
			}
		})
	}
}

// witness: internal/tools/standup.go | if svc := live[dev.Hostname]; svc != nil && ((!p.DevPool && !svc.IsLive()) || (p.DevPool && serviceBeingCreated(svc.Status))) { → if svc := live[dev.Hostname]; svc == nil || ((!p.DevPool && !svc.IsLive()) || (p.DevPool && serviceBeingCreated(svc.Status))) {
func TestStandupWait_SBNoWait_OnlyForWhatTheImportIsCreating(t *testing.T) {
	t.Parallel()
	classic := workflow.MateTier{Pairs: []workflow.MateTierPair{
		{Dev: workflow.MateTierRuntime{Hostname: "webdev"}, Stages: []workflow.MateTierRuntime{{Hostname: "webstage"}}},
	}}
	for _, tc := range []struct {
		name string
		tier workflow.MateTier
		live map[string]*platform.ServiceStack
		want []string
	}{
		{"a pooled part the project lacks", bootTier, bootLive(builtService("apipool"), builtService("apistage")), nil},
		{"a pool the import is still creating", bootTier, bootLive(platform.ServiceStack{Name: "apipool", Status: "CREATING"}, builtService("apistage"), builtService("shoppool"), builtService("shopstage")), []string{"apipool"}},
		{"a dev half the project lacks", classic, bootLive(platform.ServiceStack{Name: "webstage", Status: "READY_TO_DEPLOY"}), nil},
		{"a dev half not running yet", classic, bootLive(platform.ServiceStack{Name: "webdev", Status: "CREATING"}, platform.ServiceStack{Name: "webstage", Status: "READY_TO_DEPLOY"}), []string{"webdev"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := runtimesNotUp(tc.tier, tc.live); !slices.Equal(got, tc.want) {
				t.Errorf("waits for %v, want %v", got, tc.want)
			}
		})
	}
}
