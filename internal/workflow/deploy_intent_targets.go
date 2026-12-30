package workflow

import (
	"slices"

	"github.com/zeropsio/zcp/internal/topology"
)

// SnapshotsFromMetas projects the pair and its stages without live deployment facts.
func SnapshotsFromMetas(metas []*ServiceMeta) []ServiceSnapshot {
	out := make([]ServiceSnapshot, 0, len(metas)*2)
	for _, m := range metas {
		if m == nil || !m.IsComplete() {
			continue
		}
		out = append(out, ServiceSnapshot{
			Hostname:         m.Hostname,
			Mode:             m.ModeFor(m.Hostname),
			CloseDeployMode:  m.CloseDeployMode,
			GitPushState:     m.GitPushState,
			BuildIntegration: m.BuildIntegration,
			CIBuildTarget:    m.CIBuildTarget(),
			RemoteURL:        m.RemoteURL,
			TrackedRef:       m.TrackedRef,
			Stages:           slices.Clone(m.Stages),
			DevIsPool:        m.DevIsPool(),
			CodeInHQ:         m.CodeInHQ(),
			Bootstrapped:     true,
		})
		if m.Mode != topology.ModeStandard {
			continue
		}
		for _, stage := range m.Stages {
			out = append(out, ServiceSnapshot{
				Hostname:         stage.Hostname,
				Mode:             topology.ModeStage,
				CloseDeployMode:  m.CloseDeployMode,
				GitPushState:     m.GitPushState,
				BuildIntegration: m.BuildIntegration,
				CIBuildTarget:    m.CIBuildTarget(),
				RemoteURL:        m.RemoteURL,
				TrackedRef:       m.TrackedRef,
				CodeInHQ:         m.CodeInHQ(),
				Bootstrapped:     true,
			})
		}
	}
	return out
}

// ResolvedDeployTargets returns the builds that gate progress and completion.
// Without pair records, each required service gates itself. Unreadable records prevent completion.
//
// With metas, a service no pair names any more drops out: develop's scope
// admits only hostnames a pair names, so one no pair names is a service whose
// pair went — deleted, pruned, or a dev a retire re-keyed onto its pool — and
// a session of any process stops waiting on it (work sessions are per
// process; the retire cannot reach theirs). A pool keying its pair drops out
// too: nothing builds from it (Resolve), its stage gates in its own right.
func ResolvedDeployTargets(stateDir string, ws *WorkSession) []string {
	if ws == nil {
		return nil
	}
	// RC-B: only RoleRequired services gate completion. Deferred / out-of-scope
	// services stay in ws.Services (visible) but are not deploy targets.
	required := RequiredServices(ws)
	if stateDir == "" {
		return dedupStrings(required)
	}
	metas, err := ListServiceMetas(stateDir)
	if err != nil {
		return nil
	}
	if len(metas) == 0 {
		return dedupStrings(required)
	}
	snaps := SnapshotsFromMetas(metas)
	named := ManagedRuntimeIndex(metas)
	seen := map[string]bool{}
	var out []string
	for _, h := range required {
		if named[h] == nil {
			continue
		}
		target := snapshotByHostname(snaps, h)
		if target.Hostname == "" {
			target.Hostname = h
		}
		if target.DevIsPool {
			continue
		}
		for _, bt := range sessionBuildHosts(h, ResolveAfterDeploy(target, snaps), ws.Roles) {
			if !seen[bt] {
				seen[bt] = true
				out = append(out, bt)
			}
		}
	}
	return out
}

func sessionBuildHosts(host string, intent DeployIntent, roles map[string]string) []string {
	var hosts []string
	for _, build := range intent.Builds() {
		if roles[build.Hostname] != RoleOutOfScope {
			hosts = append(hosts, build.Hostname)
		}
	}
	if len(hosts) == 0 {
		return []string{host}
	}
	return hosts
}

func dedupStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
