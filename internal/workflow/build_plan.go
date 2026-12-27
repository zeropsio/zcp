package workflow

import (
	"cmp"
	"slices"

	"github.com/zeropsio/zcp/internal/deployend"
	"github.com/zeropsio/zcp/internal/topology"
)

// BuildPlan is the single entry point for producing the typed Plan from an
// envelope. Pure — no I/O, no state, deterministic given the input JSON.
//
// Branching; first match wins:
//
//  1. develop-closed-auto    → close + start-next
//  2. develop-active, a deploy open, failed or missing → its next step
//  3. develop-active, verify pending anywhere → verify
//  4. develop-active, all green                → close (explicit)
//  5. bootstrap-active                         → continue-bootstrap (route-specific)
//  6. idle, no services                        → start-bootstrap
//     (only Swarm pools as runtimes            → lease a container + add services)
//  7. idle, bootstrapped services              → start-develop + alternatives
//  8. idle, only unmanaged services            → adopt-via-develop
//
// The recipe route progresses under bootstrap-active (branch 5); there is no
// separate PhaseRecipeActive branch.
//
// Within branches 2 and 3 a deploy still open comes first, then one that
// failed, then a service with no deploy, then a verify (serviceStep).
//
// Any branch whose precondition is not met falls through — no fallbacks,
// no defaults. If the envelope hits no branch, an empty Plan is returned,
// signalling a bug in envelope construction.
func BuildPlan(env StateEnvelope) Plan {
	switch env.Phase {
	case PhaseDevelopClosed:
		return planDevelopClosed()
	case PhaseDevelopActive:
		return planDevelopActive(env)
	case PhaseBootstrapActive:
		return planBootstrapActive()
	case PhaseIdle:
		return planIdle(env)
	case PhaseDevelopEdit, PhaseStrategySetup, PhaseExportActive, PhaseLaunchProductionActive, PhasePoolMigrateActive:
		// Strategy-setup, export, launch-production and pool-migrate phases
		// don't drive a plan — the handlers for those paths emit their own
		// guidance directly. Fall through to the empty Plan so the caller knows
		// there's nothing to suggest.
	}
	return Plan{}
}

func planDevelopClosed() Plan {
	return Plan{
		Primary: NextAction{
			Label:     "Close current develop session",
			Tool:      "zerops_workflow",
			Args:      map[string]string{"action": "close", "workflow": "develop"},
			Rationale: "All services deployed and verified — close to reclaim the slot.",
		},
		Secondary: &NextAction{
			Label:     "Start next develop task",
			Tool:      "zerops_workflow",
			Args:      map[string]string{"action": "start", "workflow": "develop", "intent": "..."},
			Rationale: "After closing, begin the next task to keep momentum.",
		},
	}
}

// planDevelopActive handles the develop-active phase. PerService lists every
// service with a step left; green services are omitted.
func planDevelopActive(env StateEnvelope) Plan {
	steps := developSteps(env)
	if len(steps) == 0 {
		// Every service deployed + verified but the session isn't auto-closed
		// (can happen with a mixed attempt history). Fall back to explicit close.
		return Plan{
			Primary: NextAction{
				Label:     "Close develop session",
				Tool:      "zerops_workflow",
				Args:      map[string]string{"action": "close", "workflow": "develop"},
				Rationale: "All scope services are deployed and verified.",
			},
		}
	}
	perService := make(map[string]NextAction, len(steps))
	for _, step := range steps {
		perService[step.host] = step.action
	}
	return Plan{Primary: steps[0].action, PerService: perService}
}

// stepKind orders the steps of a task: an open deploy may still change what
// follows it, and there is nothing to verify before a deploy.
type stepKind int

const (
	stepOpen stepKind = iota
	stepEnded
	stepDeploy
	stepVerify
)

// serviceStep is what one service of the task needs next.
type serviceStep struct {
	host     string
	kind     stepKind
	end      deployend.End
	action   NextAction
	required bool
}

// developSteps is the next step of every planned service that has one left,
// the task's first: required services before deferred ones, then by kind.
func developSteps(env StateEnvelope) []serviceStep {
	if env.WorkSession == nil {
		return nil
	}
	var steps []serviceStep
	for _, host := range plannedHosts(env) {
		if step, left := developStep(host.name, env); left {
			step.required = host.required
			steps = append(steps, step)
		}
	}
	slices.SortStableFunc(steps, func(a, b serviceStep) int {
		if a.required != b.required {
			if a.required {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.kind, b.kind)
	})
	return steps
}

// developStep is what host needs next, false when it is deployed and verified.
func developStep(host string, env StateEnvelope) (serviceStep, bool) {
	ws := env.WorkSession
	step := serviceStep{host: host}
	deploys, verifies := ws.Deploys[host], ws.Verifies[host]
	switch last := lastOf(deploys); {
	case len(deploys) == 0:
		step.kind, step.action = stepDeploy, deployActionFor(host, "No successful deploy recorded for this service.", env)
	case last.End.Open():
		tool, args := last.End.Call()
		step.kind, step.end = stepOpen, last.End
		step.action = NextAction{Label: "Learn how the deploy of " + host + " ended", Tool: tool, Args: args, Rationale: last.End.Line() + ". " + last.End.Next()}
	case last.End.Cancelled():
		step.kind, step.end = stepEnded, last.End
		step.action = NextAction{Label: last.End.Next(), Rationale: last.End.Line() + "."}
	case !last.End.Deployed():
		step.kind, step.end = stepEnded, last.End
		step.action = deployActionFor(host, last.End.Line()+". "+last.End.Next(), env)
	case !lastOf(verifies).Success || staleVerify(deploys, verifies):
		step.kind, step.action = stepVerify, verifyActionFor(host, lastOf(verifies))
	default:
		return serviceStep{}, false
	}
	return step, true
}

// plannedHosts is the session's services a plan may point at, with whether the
// task needs each. A service that is only pushed from stands as the services
// its pushes build, as in ResolvedDeployTargets. One left out of scope ("leave
// the stage as it is", RC-B) is no step, nor is a pool that is its pair's dev
// half: its stage deploys from a lease of it.
func plannedHosts(env StateEnvelope) []plannedHost {
	ws := env.WorkSession
	hosts := make([]plannedHost, 0, len(ws.Services))
	for _, host := range ws.Services {
		target := snapshotByHostname(env.Services, host)
		if ws.Roles[host] == RoleOutOfScope || target.DevIsPool {
			continue
		}
		required := ws.Roles[host] == "" || ws.Roles[host] == RoleRequired
		built := []string{host}
		if builds := Resolve(target, env.Services).Builds(); len(builds) > 0 {
			built = built[:0]
			for _, build := range builds {
				built = append(built, build.Hostname)
			}
		}
		for _, name := range built {
			at := slices.IndexFunc(hosts, func(h plannedHost) bool { return h.name == name })
			if at < 0 {
				hosts = append(hosts, plannedHost{name: name, required: required})
				continue
			}
			hosts[at].required = hosts[at].required || required
		}
	}
	return hosts
}

type plannedHost struct {
	name     string
	required bool
}

// lastOf is the most recent attempt, zero when there is none.
func lastOf[T any](attempts []T) T {
	if len(attempts) == 0 {
		var none T
		return none
	}
	return attempts[len(attempts)-1]
}

// staleVerify reports whether the latest passing verify predates the latest
// successful deploy — i.e. a later deploy invalidated the verified state. A
// redeploy replaces the container and kills the dev server, so a verify that
// passed before it no longer describes what is running; the auto-close gate,
// the develop verify-needed branch, and the progress render all treat such a
// verify as "needs re-verify" (B3/F60).
//
// Strict Before, so a same-RFC3339-second tie counts as CURRENT: timestamp
// granularity is 1s, the legitimate verify-immediately-after-deploy order is
// plausible, and the dangerous inverse (a verify asked for within the same
// second a multi-second build+poll returns) is vanishingly rare and self-heals
// via a re-verify. Compares .At via the envelope projection
// (deployAttemptsToInfo / verifyAttemptsToInfo): when the deploy landed and
// when the verify was asked for. Both-zero .At (no parseable stamps) is not stale.
func staleVerify(deploys []DeployInfo, verifies []VerifyInfo) bool {
	return lastOf(verifies).At.Before(lastOf(deploys).At)
}

// planBootstrapActive points at action=status: it answers the current step's
// guide, and the step advances by action=complete step=<it>.
func planBootstrapActive() Plan {
	return Plan{
		Primary: NextAction{
			Label:     "Continue bootstrap",
			Tool:      "zerops_workflow",
			Args:      map[string]string{"action": "status"},
			Rationale: "Bootstrap session is in progress — status gives the current step's guide; complete that step to advance.",
		},
	}
}

// planIdle handles the idle sub-cases:
//   - no services at all → bootstrap
//   - no app runtime, but Swarm pools → lease a container of them, adding
//     services the alternative (docs/spec-workflows.md §8 DP-29). A pool
//     beside an app runtime may be infrastructure that app uses, so no other
//     branch names a lease.
//   - bootstrapped services present → develop (primary) + optional adopt / add
//   - only unmanaged runtimes → adopt via develop
//
// Stale ServiceMetas (orphans) used to surface a dedicated reset primary;
// E3 (engine plan 2026-04-27) folds that cleanup into bootstrap-start as a
// transparent side-effect, so the orphan-only case now reaches the
// `start bootstrap` branch like any other empty project.
func planIdle(env StateEnvelope) Plan {
	bootstrapped, adoptable := countIdleServices(env)

	if bootstrapped == 0 && adoptable == 0 {
		if pools := idlePools(env); len(pools) > 0 {
			return Plan{Primary: LeaseAcquireAction(pools), Alternatives: []NextAction{addServicesAction()}}
		}
		return Plan{Primary: startBootstrapAction()}
	}

	if bootstrapped > 0 {
		plan := Plan{Primary: startDevelopAction()}
		if adoptable > 0 {
			plan.Alternatives = append(plan.Alternatives, adoptRuntimesAction())
		}
		plan.Alternatives = append(plan.Alternatives, addServicesAction())
		return plan
	}

	// Only unmanaged runtimes exist — adoption is the gate to develop.
	return Plan{Primary: adoptRuntimesAction()}
}

// countIdleServices partitions the envelope's services for idle-phase plan
// dispatch. `bootstrapped` is the count with complete ServiceMeta; `adoptable`
// is unmanaged runtimes without complete meta. Managed services, pools and
// Boxes count toward neither.
func countIdleServices(env StateEnvelope) (bootstrapped, adoptable int) {
	for _, svc := range env.Services {
		switch svc.RuntimeClass {
		case topology.RuntimeManaged, topology.RuntimePool, topology.RuntimeSandbox:
			// Infrastructure, not an app runtime: nothing to bootstrap or adopt
			// (docs/spec-workflows.md §8 PS-2).
			continue
		case topology.RuntimeDynamic, topology.RuntimeStatic, topology.RuntimeImplicitWeb, topology.RuntimeUnknown:
		}
		if svc.Bootstrapped {
			bootstrapped++
			continue
		}
		adoptable++
	}
	return bootstrapped, adoptable
}

// idlePools is the envelope's Swarm pools, by hostname.
func idlePools(env StateEnvelope) []string {
	var pools []string
	for _, svc := range env.Services {
		if svc.RuntimeClass == topology.RuntimePool {
			pools = append(pools, svc.Hostname)
		}
	}
	slices.Sort(pools)
	return pools
}

// Action constructors — plain constants dressed up as functions so the plan
// text is centralized. Every Args map uses explicit strings (not constants)
// to match the MCP wire format literally.

// deployActionFor returns the deploy NextAction of host, rationale saying why
// it is due.
//
// Stage half of a standard pair (Mode=stage AND a matching dev half exists
// in services with StageHostname=host) emits a CROSS-deploy:
// sourceService=<dev host>, targetService=host, setup="prod" — matching
// the cadence pinned by the develop-close-mode-auto-standard atom (and
// the develop-first-deploy-promote-stage atom for the never-deployed
// case). Without the cross-deploy framing the agent would see a SELF-
// deploy of stage in the typed Plan (no sourceService) which DM-2 would
// then reject with `ErrInvalidZeropsYml` because stage's `deployFiles`
// is post-build-tree (cherry-picked), not the full source tree.
//
// Args + tool come from the typed DeployIntent resolver
// (`workflow.Resolve`) so build_plan, auto-close gate (Phase 2), build-
// integration response targeting (Phase 3), and verify/record-deploy
// (Phase 4) all read from a single source of truth instead of duplicating
// the (mode, deploy-class, source, target, setup) inference. The previous
// inline implementation predates the resolver — see plan
// `plans/git-push-deploy-flow-redesign-2026-05-19.md` for the redesign.
//
// A stage whose pair's dev half is a pool deploys from a held lease of the
// pool (env.Leases); with none held the step is acquiring one, and with
// several held it is choosing the work's lease — never a deploy from the pool.
func deployActionFor(host, rationale string, env StateEnvelope) NextAction {
	target := snapshotByHostname(env.Services, host)
	intent := ResolveWithLeases(target, env.Services, env.LeaseList())
	if stageKeptByMate(target, intent, env) && intent.Delivery != DeployDeliveryManual {
		return mateStageAction(host, intent)
	}
	if intent.SourcePool != "" && intent.PushSource == "" && intent.Delivery != DeployDeliveryManual {
		if len(intent.SourceChoices) > 0 {
			return NextAction{
				Label:     "Choose the source lease of " + intent.SourcePool + " for " + host,
				Rationale: "Several leases are held: choose the one holding this work, then deploy it with sourceService=<lease alias> targetService=" + host + ".",
			}
		}
		return leaseFirstAction(host, intent.SourcePool)
	}
	if intent.SourcePool != "" && intent.PushSource != "" {
		rationale += " It deploys from " + intent.PushSource + ", a lease of its dev pool " + intent.SourcePool + "."
	}
	return NextAction{
		Label:     "Deploy " + host,
		Tool:      intent.DeployTool,
		Args:      intent.DeployArgs,
		Rationale: rationale,
	}
}

// stageKeptByMate reports whether the step of target would deploy a stage in a
// Mate, where zcp alone deploys a stage (tools' keptStageRefusal). A pair's
// git-push to a remote of its own still runs: it starts at the dev half.
func stageKeptByMate(target ServiceSnapshot, intent DeployIntent, env StateEnvelope) bool {
	return env.Mate && target.Mode == topology.ModeStage && intent.Delivery != DeployDeliveryGitPush
}

// mateStageAction is the step for host, a Mate's stage: the copy the work is
// tried in, a lease or the pair's dev half, never a deploy.
func mateStageAction(host string, intent DeployIntent) NextAction {
	rule := "zcp alone deploys " + host + ": "
	switch {
	case intent.PushSource != "":
		return NextAction{
			Label:     rule + "try the work at the Draft address of " + intent.PushSource + ", then hand the Draft over",
			Tool:      "zerops_dev_server",
			Args:      map[string]string{"action": "status", "hostname": intent.PushSource},
			Rationale: "The status names the Draft address of " + intent.PushSource + ".",
		}
	case len(intent.SourceChoices) > 0:
		return NextAction{
			Label:     "Choose the lease of " + intent.SourcePool + " that holds this work",
			Rationale: rule + "try the work at its own lease's Draft address, then hand the Draft over.",
		}
	case intent.SourcePool == "":
		return NextAction{Label: rule + "hand the work over as a Draft"}
	default:
		return NextAction{
			Label:     "Lease a container of " + intent.SourcePool,
			Tool:      "zerops_lease",
			Args:      map[string]string{"action": "acquire", "pool": intent.SourcePool},
			Rationale: rule + "the work is done in a lease of " + intent.SourcePool + ". Acquire one on the work's branch.",
		}
	}
}

// snapshotByHostname returns the ServiceSnapshot for host or a zero-value
// snapshot carrying just the hostname when no match exists. The zero-value
// path preserves today's deployActionFor behavior for scope hostnames that
// don't appear in env.Services (rare, but ResolveIntent must still produce
// usable args for the existing tests that drive build_plan with synthetic
// scopes).
func snapshotByHostname(services []ServiceSnapshot, host string) ServiceSnapshot {
	for _, svc := range services {
		if svc.Hostname == host {
			return svc
		}
	}
	return ServiceSnapshot{Hostname: host}
}

// leaseFirstAction is the step before a deploy of host, a stage whose pair's
// dev half is the dev pool named pool, while zcp holds no lease of that pool:
// acquiring one.
func leaseFirstAction(host, pool string) NextAction {
	return NextAction{
		Label:     "Lease a container of " + pool,
		Tool:      "zerops_lease",
		Args:      map[string]string{"action": "acquire", "pool": pool},
		Rationale: host + " deploys from a lease of its dev pool " + pool + ", never from the pool itself: acquire one on the work's branch, then deploy with sourceService=<alias> targetService=" + host + ".",
	}
}

// findDevHalfForStage returns the dev hostname of the standard pair when
// host is a stage of one. Empty when host is not a stage. The dev half is
// the snapshot whose pair stages include host. ServiceSnapshot for a stage
// does NOT carry the paired dev hostname directly — only the dev half
// lists its stages — so the lookup is a forward scan over services.
func findDevHalfForStage(host string, services []ServiceSnapshot) string {
	dev, _ := pairDevHalf(host, services)
	return dev.Hostname
}

// pairDevHalf is the snapshot of the dev half of the pair host is a stage
// of — a standard pair's dev service, or a pool keying its pair
// (DevIsPool) — and whether there is one.
func pairDevHalf(host string, services []ServiceSnapshot) (ServiceSnapshot, bool) {
	for _, svc := range services {
		if (svc.Mode == topology.ModeStandard || svc.DevIsPool) && slices.Contains(svc.PairStageHostnames(), host) {
			return svc, true
		}
	}
	return ServiceSnapshot{}, false
}

// verifyActionFor mirrors deployActionFor for verify attempts. When the
// last verify carries Reason + FailureClass, the Rationale names the
// failing check class so the LLM picks targeted recovery (e.g. "verify
// failed — http_root: 502" → check the route, not the start command).
func verifyActionFor(host string, last VerifyInfo) NextAction {
	return NextAction{
		Label:     "Verify " + host,
		Tool:      "zerops_verify",
		Args:      map[string]string{"serviceHostname": host},
		Rationale: verifyRationale(last),
	}
}

func verifyRationale(last VerifyInfo) string {
	if last.At.IsZero() {
		return "Deploy succeeded but verify has not passed yet."
	}
	if last.Success {
		// Reachable BY DESIGN since B3: needsVerify now also fires when the
		// last verify PASSED but predates the latest deploy (staleVerify). The
		// redeploy replaced the container, so the prior PASS is stale.
		return "Last verify passed before the latest deploy — the deploy replaced the container, so re-verify the new one."
	}
	prefix := failureClassPrefix(last.FailureClass)
	if last.Reason == "" {
		return prefix + "."
	}
	return prefix + ": " + last.Reason + ". Investigate and re-verify."
}

// failureClassPrefix maps a FailureClass to a short human-readable phrase
// for the verify Rationale. Unknown / unset returns the generic
// "Last attempt failed" — the Reason text still carries the actionable
// content so the agent isn't blocked on missing classification.
func failureClassPrefix(class topology.FailureClass) string {
	switch class {
	case topology.FailureClassBuild:
		return "Last attempt: build failed (timeout, compile, or dependency install)"
	case topology.FailureClassStart:
		return "Last attempt: container didn't start"
	case topology.FailureClassVerify:
		return "Last attempt: verify check failed"
	case topology.FailureClassNetwork:
		return "Last attempt: network/transport error"
	case topology.FailureClassConfig:
		return "Last attempt: config validation failed"
	case topology.FailureClassCredential:
		return "Last attempt: credential/auth rejected"
	case topology.FailureClassOther:
		return "Last attempt failed"
	default:
		return "Last attempt failed"
	}
}

func startBootstrapAction() NextAction {
	return NextAction{
		Label:     "Create services",
		Tool:      "zerops_workflow",
		Args:      map[string]string{"action": "start", "workflow": "bootstrap"},
		Rationale: "Project has no services yet.",
	}
}

func startDevelopAction() NextAction {
	return NextAction{
		Label:     "Start a develop task",
		Tool:      "zerops_workflow",
		Args:      map[string]string{"action": "start", "workflow": "develop", "intent": "..."},
		Rationale: "Bootstrapped services are ready for code tasks.",
	}
}

func adoptRuntimesAction() NextAction {
	// H2 root fix: adoption is a bootstrap route per `route.go:23`
	// (BootstrapRouteAdopt) and per `router.go:62-69` (FlowOffering for
	// unmanaged runtimes routes through bootstrap). The previous
	// emission `workflow=develop intent=adopt` clashed with develop's
	// own PREREQUISITE_MISSING rejection ("Run bootstrap first... route=
	// adopt"), forcing every adopt-only scenario through a wasted
	// develop-rejection round-trip. Eval evidence:
	// existing-standard-appdev-only-reminders + verify-subdomain-recovery
	// + recover-failed-buildfromgit-missing-dep in suite 20260505-151844.
	return NextAction{
		Label:     "Adopt unmanaged runtimes",
		Tool:      "zerops_workflow",
		Args:      map[string]string{"action": "start", "workflow": "bootstrap", "route": "adopt"},
		Rationale: "Existing runtime services have no bootstrap metadata yet.",
	}
}

// LeaseAcquireAction is the step that leases a container of pools — Swarm
// pools whose work is a lease, one container per branch
// (docs/spec-workflows.md §8 DP-29): `pool` for one, `pools` for several (one
// acquire, all or none). The branch is the agent's to pass; the repository is
// the one the pool's stand-up recorded.
func LeaseAcquireAction(pools []string) NextAction {
	sorted := slices.Sorted(slices.Values(pools))
	rationale := "A part's dev pool is worked on in a container leased on the work's branch: pass branch; the pool's repository is the one its stand-up recorded."
	if len(sorted) == 1 {
		return NextAction{
			Label:     "Lease a container of " + sorted[0],
			Tool:      "zerops_lease",
			Args:      map[string]string{"action": "acquire", "pool": sorted[0]},
			Rationale: rationale,
		}
	}
	return NextAction{
		Label:     "Lease one container per part the branch edits and runs",
		Tool:      "zerops_lease",
		Args:      map[string]string{"action": "acquire", "pools": ListArg(sorted)},
		Rationale: rationale + " Keep only the pools of the parts the change edits and runs.",
	}
}

func addServicesAction() NextAction {
	return NextAction{
		Label:     "Add more services",
		Tool:      "zerops_workflow",
		Args:      map[string]string{"action": "start", "workflow": "bootstrap"},
		Rationale: "Add additional managed or runtime services to the project.",
	}
}
