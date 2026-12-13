// Tests for: ops/stage_check.go — a lease's end deletes the stage check
// service it left (docs/spec-mate.md §2.8e).
package ops

import (
	"context"
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/lease.go | checkNote = DeleteLeaseStageCheck(ctx, d.Client, d.ProjectID, rec.alias()) → checkNote = ""
func TestLeaseRelease_LPCheckEnd_TheReleaseDeletesItsLeasesStageCheck(t *testing.T) {
	t.Parallel()
	hf, _ := unsavedFixture(t, "", 0)
	mock, ok := hf.deps.Client.(*platform.Mock)
	if !ok {
		t.Fatal("the fixture's client is no mock")
	}
	node := platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}
	services, err := mock.ListServicesDirect(context.Background(), "p1")
	if err != nil {
		t.Fatal(err)
	}
	mock.WithServices(append(services,
		platform.ServiceStack{ID: "svc-3", Name: "devpool3abcdchk", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: node},
		platform.ServiceStack{ID: "svc-5", Name: "devpool3wxyzchk", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: node},
		platform.ServiceStack{ID: "svc-4", Name: "devpool4efghchk", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: node},
	)).
		WithServiceEnv("svc-3", []platform.ServiceEnvVar{{Key: StageCheckMarkKey, Content: "devpool-3"}}).
		WithServiceEnv("svc-5", []platform.ServiceEnvVar{{Key: StageCheckMarkKey, Content: "devpool-3"}}).
		WithServiceEnv("svc-4", []platform.ServiceEnvVar{{Key: StageCheckMarkKey, Content: "devpool-4"}}).
		WithDeleteRemovesService(true).
		WithProcess(&platform.Process{ID: "proc-delete-svc-3", Status: "FINISHED"})

	if _, err := LeaseRelease(context.Background(), hf.deps, "devpool-3", false); err != nil {
		t.Fatalf("release: %v", err)
	}
	left, err := mock.ListServicesDirect(context.Background(), "p1")
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(left))
	for _, svc := range left {
		names = append(names, svc.Name)
	}
	if slices.Contains(names, "devpool3abcdchk") || slices.Contains(names, "devpool3wxyzchk") || !slices.Contains(names, "devpool4efghchk") {
		t.Errorf("services after devpool-3's release %v, want both its checks gone and devpool-4's kept", names)
	}
}

// witness: internal/ops/stage_check.go | if _, err := FindService(services, host); err != nil { → if true {
func TestStageCheckName_MDCheckIDAgain_ARepeatedIDIsDrawnAgain(t *testing.T) {
	t.Parallel()
	services := []platform.ServiceStack{{ID: "svc-old", Name: "webpool3abcdchk", Status: platform.ReadServiceStatus("SERVICE_DELETING")}}
	ids := []string{"abcd", "efgh"}
	next := func() string {
		id := ids[0]
		ids = ids[1:]
		return id
	}
	if got := UnusedStageCheckHostname(services, "webpool-3", next); got != "webpool3efghchk" {
		t.Errorf("name over a deleting webpool3abcdchk with ids abcd, efgh = %q, want webpool3efghchk", got)
	}
}
