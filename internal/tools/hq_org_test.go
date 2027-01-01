package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/testhttp"
	"github.com/zeropsio/zcp/internal/workflow"
)

// orgClient is an HQ client of an identity that names orgID (or none, ""):
// the organisation travels on the client, never on the process.
func orgClient(t *testing.T, orgID string) hq.Client {
	t.Helper()
	client, err := hq.Open(testhttp.Own(t), hq.Identity{Origin: "https://hq.example", Key: "k", ProjectID: "p", OrgID: orgID})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func orgPair(mode string) *workflow.ServiceMeta {
	return &workflow.ServiceMeta{Hostname: "appdev", HQ: &workflow.HQRepoRef{AppID: "a1", Repo: "appdev", Origin: &workflow.HQOrigin{Mode: mode, URL: "https://github.com/o/r"}}}
}

// A container whose organisation is unknown is told so wherever HQ's Git
// address is built; it is never read as nothing to move.
func TestHQRepositoryAddress_WithoutOrganisation_IsReportedNotSkipped(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		orgID   string
		mode    string
		want    string
		wantErr error
	}{
		{"kept in HQ, organization known", "org-1", workflow.HQOriginNone, "https://hq.example/git/org-1/a1/appdev.git", nil},
		{"kept in HQ, organization unknown", "", workflow.HQOriginNone, "", hq.ErrNoOrganisation},
		{"followed, organization unknown", "", hq.OriginFollowed, "", hq.ErrNoOrganisation},
		{"kept on GitHub, organization unknown", "", hq.OriginOnGitHub, "", hq.ErrNoOrganisation},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hqc := orgClient(t, tt.orgID)
			got, err := hqPairOriginTarget(hqc.Address(), hqc.OrgID(), orgPair(tt.mode))
			if !errors.Is(err, tt.wantErr) || got != tt.want {
				t.Fatalf("hqPairOriginTarget = %q, %v; want %q, %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

// TestHQPairOriginTarget_EveryWayTheCodeIsKept_IsItsRepositoryInHQ: a wired
// pair's checkout's origin is its repository in HQ whichever way HQ says the
// person keeps the code — on GitHub too, which HQ mirrors and alone pushes
// to — and is left alone only while the record does not say.
//
// witness: internal/tools/hq_origin_kept.go | case hq.OriginOnGitHub, workflow.HQOriginStopped, hq.OriginFollowed, workflow.HQOriginNone: → case workflow.HQOriginStopped, hq.OriginFollowed, workflow.HQOriginNone:
// witness: internal/tools/hq_origin_kept.go | case hq.OriginOnGitHub, workflow.HQOriginStopped, hq.OriginFollowed, workflow.HQOriginNone: → case hq.OriginOnGitHub, hq.OriginFollowed, workflow.HQOriginNone:
func TestHQPairOriginTarget_EveryWayTheCodeIsKept_IsItsRepositoryInHQ(t *testing.T) {
	t.Parallel()
	const inHQ = "https://hq.example/git/org-1/a1/appdev.git"
	hqc := orgClient(t, "org-1")
	for _, tt := range []struct {
		name string
		pair *workflow.ServiceMeta
		want string
	}{
		{"kept on GitHub", orgPair(hq.OriginOnGitHub), inHQ},
		{"kept on GitHub, which HQ cannot reach", orgPair(workflow.HQOriginStopped), inHQ},
		{"followed", orgPair(hq.OriginFollowed), inHQ},
		{"in HQ alone", orgPair(workflow.HQOriginNone), inHQ},
		{"a record naming no way", orgPair(""), ""},
		{"not read yet", &workflow.ServiceMeta{Hostname: "appdev", HQ: &workflow.HQRepoRef{AppID: "a1", Repo: "appdev"}}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := hqPairOriginTarget(hqc.Address(), hqc.OrgID(), tt.pair)
			if err != nil || got != tt.want {
				t.Fatalf("hqPairOriginTarget = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestHQPairLines_WithoutOrganisation_NameTheCause(t *testing.T) {
	t.Parallel()
	hqc := orgClient(t, "")
	m := orgPair(workflow.HQOriginNone)
	// No ssh deployer: a pass that reaches for the checkout has gone past the
	// address it could not build.
	for name, line := range map[string]string{
		"origin": hqPairOrigin(t.Context(), nil, t.TempDir(), hqc, m),
		"main":   hqPairMain(t.Context(), nil, nil, runtime.Info{}, hqc, m),
	} {
		if !strings.Contains(line, hq.ErrNoOrganisation.Error()) {
			t.Errorf("%s line = %q; want it to name %q", name, line, hq.ErrNoOrganisation)
		}
	}
}
