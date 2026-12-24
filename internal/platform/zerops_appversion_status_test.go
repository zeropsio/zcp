package platform

import (
	"testing"

	"github.com/zeropsio/zerops-go/dto/output"
	"github.com/zeropsio/zerops-go/types/enum"
)

// witness: internal/platform/version_status.go | got = versionWords[AppVersionStatusCanceled] → got = statusCancelled
func TestMapAppVersion_AVCANCELED_EveryReadSpellsCanceled(t *testing.T) {
	t.Parallel()
	cancelled := enum.AppVersionStatusEnumCancelled
	process := mapProcess(output.Process{AppVersion: &output.AppVersionJsonObject{Status: &cancelled}})
	if process.AppVersion == nil {
		t.Fatal("the process lost its embedded app version")
	}
	for read, got := range map[string]string{
		"direct":  mapDirectAppVersion(output.GetAppVersion{Status: cancelled}).Status.String(),
		"search":  mapEsAppVersionEvent(output.EsAppVersion{Status: cancelled}).Status.String(),
		"process": process.AppVersion.Status.String(),
	} {
		if got != AppVersionStatusCanceled.String() {
			t.Errorf("%s read of a cancelled version = %q, want %q", read, got, AppVersionStatusCanceled)
		}
	}
}
