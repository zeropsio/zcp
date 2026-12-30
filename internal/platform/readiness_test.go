package platform

import (
	"fmt"
	"testing"
	"time"

	"github.com/zeropsio/zerops-go/dto/output"
	"github.com/zeropsio/zerops-go/types"
	"github.com/zeropsio/zerops-go/types/enum"
)

// witness: internal/platform/readiness.go | if ran < within { → if ran < 0 {
// witness: internal/platform/readiness.go | ok && prepared.After(built) { → ok && false {
// witness: internal/platform/readiness.go | ok && started.After(built) { → ok && false {
// witness: internal/platform/readiness.go | if ran < unexplainedAfter { → if ran < time.Minute {
// witness: internal/platform/readiness.go | within = readinessDefault → within = 0
func TestMapProcess_ZFUnreadyRead_AVersionCarriesTheTimeItsCheckRanOutOf(t *testing.T) {
	t.Parallel()
	built := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	check := func(timeout time.Duration) string {
		return fmt.Sprintf(`{"deploy":{"readinessCheck":{"exec":{"command":"check"},"FailureTimeout":%d}}}`, timeout)
	}
	const minute = time.Minute
	failed, answered := enum.AppVersionStatusEnumDeployFailed, ProcessErrorReadiness
	for _, tc := range []struct {
		name, code   string
		status       enum.AppVersionStatusEnum
		setup        string
		failed, want time.Duration
		// prepared and started are when the runtime was prepared and the process began, after the build's end.
		prepared, started time.Duration
	}{
		{"the check ran out", answered, failed, check(minute), 90 * time.Second, minute, 0, 0},
		{"the setup gives no time", answered, failed, check(0), 6 * minute, 5 * minute, 0, 0},
		{"sooner than the check's time", answered, failed, check(12 * minute), minute, 0, 0, 0},
		{"Zerops stopped a check of a minute that hangs", "500", failed, check(minute), 14*minute + 31*time.Second, 14 * minute, 0, 0},
		{"Zerops stopped before the 20 minutes the setup gives", "500", failed, check(20 * minute), 13*minute + 8*time.Second, 13 * minute, 0, 0},
		{"Zerops failed it after the check's time, sooner than it stops a check", "500", failed, check(minute), 3 * minute, 0, 0, 0},
		{"Zerops failed it after a long preparation of the runtime", "500", failed, check(12 * minute), 14 * minute, 0, 10 * minute, 0},
		{"Zerops failed a later deploy of the same version", "500", failed, check(12 * minute), 14 * minute, 0, 0, 13 * minute},
		{"no check", "500", failed, `{"deploy":{}}`, time.Hour, 0, 0, 0},
		{"the build failed", "500", enum.AppVersionStatusEnumBuildFailed, check(minute), time.Hour, 0, 0, 0},
		{"a setup that does not read", "500", failed, "{", time.Hour, 0, 0, 0},
	} {
		process := mapProcess(output.Process{Started: types.NewDateTimeNull(built.Add(tc.started)), Error: &output.ErrorObject{Code: types.NewString(tc.code)}, AppVersion: &output.AppVersionJsonObject{Status: &tc.status, ZeropsYamlJson: types.NewTextNull(tc.setup),
			PrepareCustomRuntime: &output.PrepareCustomRuntime{EndDate: types.NewDateTimeNull(built.Add(tc.prepared))},
			Build:                &output.AppVersionBuild{EndDate: types.NewDateTimeNull(built), PipelineFailed: types.NewDateTimeNull(built.Add(tc.failed))}}})
		if got := process.AppVersion.ReadinessRanOut; got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}
