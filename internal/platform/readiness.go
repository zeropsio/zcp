package platform

import (
	"encoding/json"
	"time"

	"github.com/zeropsio/zerops-go/dto/output"
)

// ProcessErrorReadiness is the error code of a deploy whose readiness check
// answered and did not pass within its setup's time.
const ProcessErrorReadiness = "containerAction"

// readinessDefault is the failureTimeout of a readiness check whose setup
// gives none.
const readinessDefault = 5 * time.Minute

// unexplainedAfter is the least a readiness check ran where Zerops ends its
// deploy with its own error: the check hangs, or its setup gives it more time
// than Zerops waits. The shortest measured was 13 minutes, whatever the setup
// gave; a sooner such end is Zerops' own failure.
const unexplainedAfter = 10 * time.Minute

// readinessRanOut is the time the setup of p's version gives its readiness
// check, where p deployed that version and failed only after that time, or the
// whole minutes the check ran where Zerops gave no reason (unexplainedAfter); 0
// for any other. The time runs from the last thing before the deploy: the build, the
// runtime prepared after it, or the start of a process that deploys a version
// built before. The setup carries values of variables: nothing else of it is kept.
func readinessRanOut(p output.Process) time.Duration {
	v := p.AppVersion
	if v == nil || v.Status == nil || v.Build == nil || !ReadVersionStatus(v.Status.String()).Is(BuildStatusDeployFailed) {
		return 0
	}
	built, isBuilt := v.Build.EndDate.Get()
	failed, hasFailed := v.Build.PipelineFailed.Get()
	if v.PrepareCustomRuntime != nil {
		if prepared, ok := v.PrepareCustomRuntime.EndDate.Get(); ok && prepared.After(built) {
			built = prepared
		}
	}
	if started, ok := p.Started.Get(); ok && started.After(built) {
		built = started
	}
	yaml, hasSetup := v.ZeropsYamlJson.Get()
	var setup struct {
		Deploy struct {
			ReadinessCheck *struct {
				FailureTimeout time.Duration `json:"failureTimeout"`
			} `json:"readinessCheck"`
		} `json:"deploy"`
	}
	if !isBuilt || !hasFailed || !hasSetup || json.Unmarshal([]byte(yaml.Native()), &setup) != nil || setup.Deploy.ReadinessCheck == nil {
		return 0
	}
	ran := failed.Sub(built)
	if p.Error == nil || p.Error.Code.Native() != ProcessErrorReadiness {
		if ran < unexplainedAfter {
			return 0
		}
		return ran.Truncate(time.Minute)
	}
	within := setup.Deploy.ReadinessCheck.FailureTimeout
	if within <= 0 {
		within = readinessDefault
	}
	if ran < within {
		return 0
	}
	return within
}
