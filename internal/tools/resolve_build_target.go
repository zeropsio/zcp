package tools

import (
	"github.com/zeropsio/zcp/internal/workflow"
)

// resolveBuildTargetForHost redirects verification and deploy records to the runtime built by a configured push.
// For other deliveries the caller keeps the original hostname.
func resolveBuildTargetForHost(stateDir, host string) (string, string) {
	meta, _ := workflow.FindServiceMeta(stateDir, host)
	if meta == nil || !meta.IsComplete() {
		return "", ""
	}
	snap := workflow.ServiceSnapshot{
		Hostname:        host,
		Mode:            pushSourceMode(meta, host),
		CloseDeployMode: meta.CloseDeployMode,
		GitPushState:    meta.GitPushState,
		CodeInHQ:        meta.CodeInHQ(),
		CIBuildTarget:   meta.CIBuildTarget(),
		SetupName:       meta.SetupNameFor(host),
		Stages:          meta.Stages,
		// A pool keying its pair builds nothing (Resolve): no redirect off it.
		DevIsPool: meta.DevIsPool() && host == meta.Hostname,
	}
	snaps := workflow.SnapshotsFromMetas([]*workflow.ServiceMeta{meta})
	intent := workflow.ResolveAfterDeploy(snap, snaps)
	if intent.Delivery != workflow.DeployDeliveryGitPush {
		// Direct / manual delivery: no redirect. The input host IS the
		// build target (self-deploy semantics); returning empty signals
		// the caller to keep the input.
		return "", ""
	}
	return intent.BuildTarget, intent.BuildSetup
}
