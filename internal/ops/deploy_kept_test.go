package ops

import (
	"encoding/json"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/progress.go | return namedBuild(versions, query.BuildID), nil → return &versions[0], nil
// witness: internal/ops/progress.go | deploy.buildSeen(told) → _ = told
func TestKeptDeploy_PFKeptBuild_GoesOnWithItsOwnBuildBesideANewerOne(t *testing.T) {
	t.Parallel()
	version := func(id, status string, sequence int) platform.AppVersionEvent {
		return platform.AppVersionEvent{ID: id, ServiceStackID: "svc-1", Source: "CLI", Status: platform.ReadVersionStatus(status), Sequence: sequence, Build: &platform.BuildInfo{}}
	}
	var record []byte
	first := &DeployResult{TargetServiceID: "svc-1", buildFrom: 8}
	first.Keep(func(kept KeptDeploy) {
		raw, err := json.Marshal(kept)
		if err != nil {
			t.Errorf("record: %v", err)
		}
		record = raw
	})
	own := platform.NewMock().WithServiceAppVersions("svc-1", []platform.AppVersionEvent{version("av-own", "ACTIVE", 8)})
	if _, err := pollBuildFollowing(t.Context(), own, first, nil, testConfig()); err != nil {
		t.Fatal(err)
	}

	var kept KeptDeploy
	if err := json.Unmarshal(record, &kept); err != nil {
		t.Fatalf("record %q once the build appeared: %v", record, err)
	}
	later := platform.NewMock().WithServiceAppVersions("svc-1", []platform.AppVersionEvent{
		version("av-newer", platform.BuildStatusBuildFailed.String(), 9), version("av-own", "BACKUP", 8)})
	build, err := pollBuildFollowing(t.Context(), later, kept.Resumed(), nil, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	if build.ID != "av-own" {
		t.Errorf("follows %s %s, want its own build", build.ID, build.Status)
	}
}
