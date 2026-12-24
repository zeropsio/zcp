package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/platform"
)

// witness: cmd/zcp/studio.go | case !event.Status.Runs(): → case event.Status.Runs() && result.TimedOut:
func TestStudioDeploy_STDEPFailed_AVersionThatDoesNotRunIsAnError(t *testing.T) {
	bin := t.TempDir()
	installFakeExecutable(t, filepath.Join(bin, "zcli"), "#!/bin/sh\necho 'Deploying service' >&2\nexit 1\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	_, workingDir := writeDeployFixture(t, nil, devProdYAML)

	for _, status := range []string{"BUILD_FAILED", "BUILD_VALIDATION_FAILED", "DEPLOY_FAILED", "CANCELED"} {
		client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "app"}}).
			WithServiceAppVersions("svc-1", []platform.AppVersionEvent{{ID: "av-1", ServiceStackID: "svc-1", Sequence: 9, Status: platform.ReadVersionStatus(status), Build: &platform.BuildInfo{}}})
		key := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}
		result, err := deployStudioAndWait(t.Context(), client, "proj-1", key, "app", "prod", workingDir, nil)
		if err == nil || !strings.Contains(err.Error(), "av-1") || !strings.Contains(err.Error(), status) {
			t.Errorf("%s: deploy = %+v, %v, want an error naming av-1 and its status", status, result, err)
		}
		if client.CallCounts["EnableSubdomainAccess"] != 0 {
			t.Errorf("%s: the service's address was opened", status)
		}
	}
}
