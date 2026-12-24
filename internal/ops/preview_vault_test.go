package ops

import (
	"context"
	"errors"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// TestApplyPreviewVault_PWFailedRow_KeepsWhatZeropsRefusesToDelete pins the preview whose
// first build failed (env-1, 2026-12-22): its zerops.yaml's PORT reads as a
// USER row, no version is active to tell it by, and Zerops refuses its delete.
// The repaired revision builds; a refusal of a value the vault wants, or any
// other failure, is still an error.
// witness: internal/ops/preview_service.go | if !keep && hasAPICode(err, apiCodeUserDataDeleteForbidden) { → if false {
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
				WithError("DeleteUserData", tc.err)
			err := ApplyPreviewVault(context.Background(), client, "svc", tc.want)
			if (err != nil) != tc.failed {
				t.Fatalf("ApplyPreviewVault = %v, want failed %v", err, tc.failed)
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
		WithError("DeleteUserData", written).WithError("CreateServiceEnvVar", written)

	err := ApplyPreviewVault(context.Background(), client, "svc", []PreviewVaultValue{{Key: "SESSION_SECRET", Value: "another", Sensitive: true, Drawn: true}})

	if err != nil {
		t.Errorf("ApplyPreviewVault = %v, want the row it holds kept", err)
	}
}
