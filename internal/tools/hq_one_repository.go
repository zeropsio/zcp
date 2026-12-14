package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A monorepo is one repository in HQ (docs/spec-mate.md §10.10, "One
// repository per monorepo"), at every door that asks HQ for a repository: a
// Mate's pass (passHQPair) and the plain-project door (passProjectPair). Both
// name a new repository after the pair's dev hostname, so a dev service per
// part — each holding a checkout of the same repository — would split one
// repository into as many as there are dev services, each a stray copy a
// person has to delete in HQ. Each door therefore compares a pair's checkout
// with the checkouts of the pairs already wired before it asks HQ for a new
// one (hqOneRepositoryRefusal).

// planStagesFallback is what a plan refusal names in place of the plan made
// from it when that plan cannot be marshalled.
const planStagesFallback = "runtime.stages listing {hostname, setupName} for every part"

// hqRootsReadTimeout bounds each root-commit read the one-repository check
// makes over SSH: a dev service that does not answer costs a pass no more
// than this, and is no evidence.
const hqRootsReadTimeout = 20 * time.Second

// readPairRoots reads the root commits carrying code of host's checkout at
// workingDir (ops.ReadRepositoryRoots), bounded by hqRootsReadTimeout; nil
// when it cannot be read.
func readPairRoots(ctx context.Context, sshDeployer ops.SSHDeployer, host, workingDir string) []string {
	readCtx, cancel := context.WithTimeout(ctx, hqRootsReadTimeout)
	defer cancel()
	roots, err := ops.ReadRepositoryRoots(readCtx, sshDeployer, host, workingDir)
	if err != nil {
		return nil
	}
	return roots
}

// hqRepositoryDoor is a door through which a pass asks HQ for a pair's
// repository: what it counts as a wired pair, and the way out it can name.
type hqRepositoryDoor struct {
	// wiredTo is the repository in HQ the pair is wired to through this
	// door, "" when it is wired to none.
	wiredTo func(m *workflow.ServiceMeta) string
	// poolMigrate: pool-migrate can then give each part a dev pool of its
	// own. A plain-door pair has no origin pool-migrate moves work through
	// (docs/spec-workflows.md §13 PM-9), so that door names none.
	poolMigrate bool
}

// mateRepositoryDoor is a Mate's: a pair is wired by its HQ record.
var mateRepositoryDoor = hqRepositoryDoor{
	wiredTo: func(m *workflow.ServiceMeta) string {
		if hqPairWired(m) {
			return m.HQ.Repo
		}
		return ""
	},
	poolMigrate: true,
}

// projectRepositoryDoor is the plain-project door of the HQ at hqOrigin: a
// pair is wired by the remote on that HQ its record keeps
// (docs/spec-mate.md §6.7).
func projectRepositoryDoor(hqOrigin string) hqRepositoryDoor {
	return hqRepositoryDoor{wiredTo: func(m *workflow.ServiceMeta) string {
		if m == nil || !ops.IsHQRemote(m.RemoteURL, hqOrigin) {
			return ""
		}
		return hqRemoteRepoName(m.RemoteURL)
	}}
}

// hqOneRepositoryRefusal is why a pass gives the pair m no repository of
// its own in HQ through door: m is not wired yet, so wiring it would ask HQ
// for a new repository, and its dev checkout holds the repository a pair
// already wired checks out — the two share a root commit carrying code. Such
// a pair stays unwired, and the line names both dev services, the wired
// pair's repository and the way out: one dev service with a stage per part.
// "" for a pair already wired (it is wired again to the repository its
// record names), when no wired pair's checkout shares a root with m's, and
// when m's checkout cannot be read or has no root carrying code — no
// evidence, so the pair is wired as before. A wired pair whose checkout
// cannot be read is skipped, and a pair keyed by its dev pool is never
// compared: a pool holds no checkout of its own.
func hqOneRepositoryRefusal(ctx context.Context, sshDeployer ops.SSHDeployer, stateDir string, m *workflow.ServiceMeta, door hqRepositoryDoor) string {
	if m == nil || door.wiredTo(m) != "" {
		return ""
	}
	// Read now, not with the pass's list: a pair this pass wired is wired.
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return ""
	}
	var wired []*workflow.ServiceMeta
	for _, other := range metas {
		if other.Hostname != m.Hostname && door.wiredTo(other) != "" && !other.DevIsPool() {
			wired = append(wired, other)
		}
	}
	if len(wired) == 0 {
		return ""
	}
	sort.Slice(wired, func(i, j int) bool { return wired[i].Hostname < wired[j].Hostname })
	roots := readPairRoots(ctx, sshDeployer, m.Hostname, hqPairWorkingDir(m))
	if len(roots) == 0 {
		return ""
	}
	for _, other := range wired {
		if ops.RepositoryRootsShared(roots, readPairRoots(ctx, sshDeployer, other.Hostname, hqPairWorkingDir(other))) {
			return oneRepositoryLine(m, other, door.wiredTo(other), door.poolMigrate)
		}
	}
	return ""
}

// oneRepositoryLine is the pass's line for the pair m whose checkout holds
// repo, the repository the pair kept is wired to; poolMigrate names the
// flow that then gives each part a dev pool of its own.
func oneRepositoryLine(m, kept *workflow.ServiceMeta, repo string, poolMigrate bool) string {
	takes := fmt.Sprintf("%s's part becomes a stage of %s's pair", m.Hostname, kept.Hostname)
	switch stages := m.StageHostnames(); len(stages) {
	case 0:
	case 1:
		takes = fmt.Sprintf("%s's pair takes %s's stage %s", kept.Hostname, m.Hostname, quotedList(stages))
	default:
		takes = fmt.Sprintf("%s's pair takes %s's stages %s", kept.Hostname, m.Hostname, quotedList(stages))
	}
	line := fmt.Sprintf("gets no repository in HQ: its checkout holds the same repository as %s's, which is wired to %q, and a monorepo is one repository, never one per dev service. "+
		"Keep one dev service with a stage per part — %s, %s's work goes onto a branch of %q, and %s then serves no part",
		kept.Hostname, repo, takes, m.Hostname, repo, m.Hostname)
	if !poolMigrate {
		return line
	}
	return fmt.Sprintf("%s — then zerops_workflow workflow=\"pool-migrate\" service=%q gives each part a dev pool of its own (zerops_knowledge uri=\"zerops://playbooks/monorepo\")",
		line, kept.Hostname)
}

// oneRepositoryPlanError refuses a Mate's bootstrap plan pairing two existing
// dev services whose checkouts are one repository — they share a root commit
// carrying code (ops.ReadRepositoryRoots): every pair a Mate plans gets a
// repository of its own in HQ, so the plan would split one repository. The
// refusal carries the plan made from it: the first of those dev services, in
// plan order, keeps every stage of the pairs holding its repository, the
// others leave the plan, and pool-migrate then gives each part a dev pool of
// its own. Only existing standard pairs are read — a dev service the plan
// creates holds no checkout yet — and only when the plan has two of them; a
// checkout that cannot be read, or has no root carrying code, is no
// evidence. nil outside a container or a Mate.
func oneRepositoryPlanError(ctx context.Context, plan []workflow.BootstrapTarget, ssh ops.SSHDeployer, rt runtime.Info) *platform.PlatformError {
	if !rt.InContainer || !rt.MateEnabled || ssh == nil {
		return nil
	}
	var existing []int
	for i, target := range plan {
		if target.Runtime.IsExisting && target.Runtime.EffectiveMode() == topology.PlanModeStandard {
			existing = append(existing, i)
		}
	}
	if len(existing) < 2 {
		return nil
	}
	roots := make(map[int][]string, len(existing))
	for _, i := range existing {
		roots[i] = readPairRoots(ctx, ssh, plan[i].Runtime.DevHostname, topology.CodeMountRoot)
	}
	fixed := make([]workflow.BootstrapTarget, 0, len(plan))
	merged := map[int]bool{}
	var reasons, kept, dropped []string
	for i, target := range plan {
		if merged[i] {
			continue
		}
		group := []int{i}
		if len(roots[i]) > 0 {
			for _, j := range existing {
				if j > i && !merged[j] && ops.RepositoryRootsShared(roots[i], roots[j]) {
					group = append(group, j)
					merged[j] = true
				}
			}
		}
		if len(group) == 1 {
			fixed = append(fixed, target)
			continue
		}
		var devs []string
		var stages []topology.StageRef
		for _, j := range group {
			devs = append(devs, plan[j].Runtime.DevHostname)
			for _, s := range plan[j].Runtime.StageRefs() {
				if !slices.ContainsFunc(stages, func(have topology.StageRef) bool { return have.Hostname == s.Hostname }) {
					stages = append(stages, s)
				}
			}
		}
		reasons = append(reasons, fmt.Sprintf("targets %s hold one repository — their checkouts share a first commit — and a monorepo is one repository: in a Mate every pair gets a repository of its own in HQ, so they are one pair", quotedList(devs)))
		kept = append(kept, devs[0])
		dropped = append(dropped, devs[1:]...)
		r := target.Runtime
		r.ExplicitStage, r.StageSetupName, r.Stages = "", "", stages
		target.Runtime = r
		fixed = append(fixed, target)
	}
	if len(reasons) == 0 {
		return nil
	}
	planText := planStagesFallback
	if planJSON, err := json.Marshal(fixed); err == nil {
		planText = "plan=" + string(planJSON)
	}
	migrate := make([]string, 0, len(kept))
	for _, dev := range kept {
		migrate = append(migrate, fmt.Sprintf("zerops_workflow workflow=\"pool-migrate\" service=%q", dev))
	}
	pe := platform.NewPlatformError(platform.ErrInvalidParameter,
		"Plan validation failed: "+strings.Join(reasons, "; "),
		fmt.Sprintf("Re-submit the plan with one pair per repository: %s with isExisting and every part's stage in \"stages\", %s left out of it. Once bootstrap closes, %s gives each part a dev pool of its own (zerops_knowledge uri=\"zerops://playbooks/monorepo\"). %s",
			quotedList(kept), quotedList(dropped), strings.Join(migrate, ", then "), planText))
	pe.Subcode = platform.SubcodeWorkerPlanShape
	return pe
}
