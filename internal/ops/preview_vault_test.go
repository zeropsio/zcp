package ops

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// TestApplyPreviewVault_PWFailedRow_KeepsWhatZeropsRefusesToDelete pins the preview whose
// first build failed (env-1, 2026-12-22): its zerops.yaml's PORT reads as a
// USER row, no version is active to tell it by, and Zerops refuses its delete.
// The repaired revision builds; a refusal of a value the vault wants, or any
// other failure, is still an error, and the preview keeps what it held.
// witness: internal/ops/preview_service.go | if err != nil && !hasAPICode(err, apiCodeUserDataDeleteForbidden) { → if err != nil {
func TestApplyPreviewVault_PWFailedRow_KeepsWhatZeropsRefusesToDelete(t *testing.T) {
	t.Parallel()
	refused := platform.NewPlatformError(platform.ErrAPIError, "Deleting a system environment variable is forbidden.", "")
	refused.APICode = apiCodeUserDataDeleteForbidden
	for _, tc := range []struct {
		name   string
		want   []PreviewVaultValue
		err    error
		failed bool
	}{
		{name: "the failed build's own variable", err: refused},
		{name: "a value the vault wants", want: []PreviewVaultValue{{Key: "PORT", Value: "4000"}}, err: refused, failed: true},
		{name: "another failure", err: errors.New("no answer"), failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().
				WithServices([]platform.ServiceStack{{ID: "svc", Name: "appc7"}}).
				WithServiceEnv("svc", []platform.ServiceEnvVar{{ID: "row", Key: "PORT", Content: "3000", Type: platform.ServiceEnvUser}}).
				WithError("DeleteUserData", tc.err).WithError("UpdateServiceEnvVar", tc.err)
			err := ApplyPreviewVault(context.Background(), client, "svc", tc.want)
			if (err != nil) != tc.failed {
				t.Fatalf("ApplyPreviewVault = %v, want failed %v", err, tc.failed)
			}
			if tc.want != nil && client.CallCount("DeleteUserData") != 0 {
				t.Error("the held value was deleted before its replacement was stored")
			}
		})
	}
}

// PW-DRAWN — A secret drawn for a preview whose part no environment runs yet
// stays the first one the preview got at every later build.
// witness: internal/ops/preview_service.go | (v.Shared || v.Drawn) → v.Shared
func TestApplyPreviewVault_PWDrawn_ALaterBuildKeepsTheSecretDrawnFirst(t *testing.T) {
	t.Parallel()
	written := errors.New("the secret was written again")
	client := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc", Name: "appc7"}}).
		WithServiceEnv("svc", []platform.ServiceEnvVar{{ID: "row", Key: "SESSION_SECRET", Content: platform.MaskedEnvValue, Masked: true, Sensitive: true, Type: platform.ServiceEnvUser}}).
		WithError("UpdateServiceEnvVar", written).WithError("DeleteUserData", written).WithError("CreateServiceEnvVar", written)

	err := ApplyPreviewVault(context.Background(), client, "svc", []PreviewVaultValue{{Key: "SESSION_SECRET", Value: "another", Sensitive: true, Drawn: true}})

	if err != nil {
		t.Errorf("ApplyPreviewVault = %v, want the row it holds kept", err)
	}
}

// goneVersion is a client whose read of app version "gone" fails with err.
type goneVersion struct {
	*platform.Mock
	err error
}

func (c goneVersion) GetAppVersionUserData(ctx context.Context, id string) ([]platform.ServiceEnvVar, error) {
	if id == "gone" {
		return nil, c.err
	}
	return c.Mock.GetAppVersionUserData(ctx, id)
}

// PW-GONEVERSION — A service whose appVersionId names a version Zerops deleted
// is read with its active version's variables alone; any other failure to read
// the named version is still an error.
// witness: internal/ops/env_effective.go | if hasAPICode(err, apiCodeAppVersionNotFound) { → if false {
func TestFetchServiceUserEnvs_PWGoneVersion_ADeletedVersionStopsNoRead(t *testing.T) {
	t.Parallel()
	deleted := platform.NewPlatformError(platform.ErrAPIError, "App version not found", "")
	deleted.APICode = "appVersionNotFound"
	for _, tc := range []struct {
		name   string
		err    error
		want   []string
		failed bool
	}{
		{name: "a deleted version", err: deleted, want: []string{"OWN"}},
		{name: "a version Zerops does not answer for", err: errors.New("no answer"), failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			baked := platform.ServiceEnvVar{Key: "PORT", Content: "3000", Type: platform.ServiceEnvUser}
			client := goneVersion{err: tc.err, Mock: platform.NewMock().
				WithServices([]platform.ServiceStack{{ID: "svc", Name: "apistage", ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "active"}}}).
				WithAppVersionUserData("active", []platform.ServiceEnvVar{baked}).
				WithServiceEnv("svc", []platform.ServiceEnvVar{
					{Key: "appVersionId", Content: "gone", Type: platform.ServiceEnvSystem}, baked, {Key: "OWN", Content: "x", Type: platform.ServiceEnvUser},
				})}
			rows, err := FetchServiceUserEnvs(t.Context(), client, "svc")
			if (err != nil) != tc.failed {
				t.Fatalf("FetchServiceUserEnvs = %v, want failed %v", err, tc.failed)
			}
			got := make([]string, 0, len(rows))
			for _, row := range rows {
				got = append(got, row.Key)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("the service's own variables = %v, want %v", got, tc.want)
			}
		})
	}
}
