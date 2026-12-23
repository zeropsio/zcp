package workflow

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
)

// VER-STATES — On a Mate a stage's envelope says the version it runs, by the
// name the project's service list gives it, with a commit only when a commit
// deploy named it; an unnamed version is left out, and no read is made for it.
// witness: internal/workflow/compute_envelope.go | ActiveAppVersion.Name == nil { → ActiveAppVersion.Name == nil && false {
func TestStageVersion_VERStates_ActiveVersionOnly(t *testing.T) {
	t.Parallel()
	// The recorded rows (e2e/recordings/project-service-stack.json): an
	// ACTIVE CLI-built version and a startWithoutCode placeholder.
	const (
		activeID      = "REC0000000000000000032"
		placeholderID = "REC0000000000000000044"
		devID         = "REC0000000000000000098"
		created       = "2026-01-01T00:00:00Z"
		commit        = "0123456789abcdef0123456789abcdef01234567"
		sha256Commit  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		candidateHash = "fedcba9876543210fedcba9876543210"
	)
	active := func(name string) *platform.ActiveAppVersionDigest {
		return &platform.ActiveAppVersionDigest{ID: activeID, Name: &name, Created: created, Source: "CLI", Built: true}
	}
	noName := ""
	for _, tc := range []struct {
		name   string
		mate   bool
		active *platform.ActiveAppVersionDigest
		want   *StageVersion
	}{
		{"named by a commit deploy", true, active("zcp " + commit), &StageVersion{ID: activeID, Commit: commit, At: created}},
		{"named by a commit deploy of a SHA-256 commit", true, active("zcp " + sha256Commit),
			&StageVersion{ID: activeID, Commit: sha256Commit, At: created}},
		{"named by a Review build's candidate", true, active("zcp review " + candidateHash), &StageVersion{ID: activeID, At: created}},
		{"named by its commit outside a commit deploy", true, active(commit), &StageVersion{ID: activeID, At: created}},
		{"a version without a name", true, active(""), &StageVersion{ID: activeID, At: created}},
		{"a list that does not name the active version", true,
			&platform.ActiveAppVersionDigest{ID: activeID, Created: created, Source: "CLI", Built: true}, nil},
		{"no active version", true, nil, nil},
		{"the startWithoutCode placeholder", true,
			&platform.ActiveAppVersionDigest{ID: placeholderID, Name: &noName, Created: created, Source: platform.AppVersionSourceNone}, nil},
		{"not a Mate", false, active("zcp " + commit), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := WriteServiceMeta(dir, &ServiceMeta{Hostname: "appdev", Mode: topology.PlanModeStandard,
				Stages: []topology.StageRef{{Hostname: "appstage"}}, BootstrapSession: "s", BootstrappedAt: "2026-10-02"}); err != nil {
				t.Fatal(err)
			}
			node := platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}
			devName := "zcp " + commit
			client := platform.NewMock().WithServices([]platform.ServiceStack{
				{ID: "dev-id", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: node,
					ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: devID, Name: &devName, Created: created, Source: "CLI", Built: true}},
				{ID: "stage-id", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: node, ActiveAppVersion: tc.active},
			}).WithProject(&platform.Project{ID: "proj-1", Name: "demo"}).
				WithError("ListServiceAppVersionNames", errors.New("the envelope searches no versions"))
			rt := runtime.Info{InContainer: true, ServiceName: "zcp", ProjectID: "proj-1", MateEnabled: tc.mate}

			got, err := ComputeEnvelope(context.Background(), client, dir, "proj-1", rt, fixedTime)
			if err != nil {
				t.Fatal(err)
			}
			for _, svc := range got.Services {
				want := tc.want
				if svc.Hostname != "appstage" {
					want = nil
				}
				if !reflect.DeepEqual(svc.Version, want) {
					t.Errorf("%s carries the version %+v, want %+v", svc.Hostname, svc.Version, want)
				}
			}
			if searched := client.CallCount("ListServiceAppVersionNames"); searched != 0 {
				t.Errorf("the envelope searched the versions %d times", searched)
			}
		})
	}
}
