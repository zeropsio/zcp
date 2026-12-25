package tools

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// DiscoverInput is the input type for zerops_discover.
//
// IncludeEnvs and IncludeEnvValues are FlexBool so the MCP schema
// accepts both JSON booleans and their stringified forms — some LLM
// agents serialize tool arguments with quoted primitives and the
// earlier bool-only schema rejected them with a non-actionable error
// (seen in the v7 post-mortem log, attempt 1 of discover failed with
// `includeEnvs has type "string", want "boolean"`). The explicit
// InputSchema below publishes a matching `oneOf: [boolean, string]`
// so the protocol-level validator agrees.
type DiscoverInput struct {
	Service          string   `json:"service,omitempty"`
	IncludeEnvs      FlexBool `json:"includeEnvs,omitempty"`
	IncludeEnvValues FlexBool `json:"includeEnvValues,omitempty"`
}

// discoverInputSchema is the explicit InputSchema for zerops_discover.
// Hand-written so we can mark the two env toggles as `oneOf: [boolean,
// string-enum]` — the reflection-based schema would have rejected the
// stringified form used by some agents. Field descriptions live here
// rather than on struct tags so the two are co-located with the schema
// types they describe.
func discoverInputSchema() *jsonschema.Schema {
	return objectSchema(map[string]*jsonschema.Schema{
		"service": {
			Type:        "string",
			Description: "Filter by service hostname. Omit to list all services in the project. When discovering env vars for multiple services, omit this parameter — one call returns all.",
		},
		"includeEnvs":      flexBoolSchema("Include env var keys (service-level and project-level), plus a live runtime's yaml-baked run.envVariables listed once and tagged source=\"zerops.yaml\" (the GUI \"from master\" layer). Returns keys and annotations only — no values."),
		"includeEnvValues": flexBoolSchema("Also include env var values, only to troubleshoot what keys alone cannot show (empty, malformed, unresolved). Sensitive values stay masked (isSensitive=true). For .env files use zerops_env generate-dotenv."),
	})
}

// RegisterDiscover registers the zerops_discover tool.
func RegisterDiscover(srv *mcp.Server, client platform.Client, projectID, stateDir string, engine *workflow.Engine) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_discover",
		Description: "Discover project and service information. Filter by service hostname or list all. Use includeEnvs=true to read env var keys. Add includeEnvValues=true only when you need actual values (troubleshooting); sensitive values are never shown.",
		InputSchema: discoverInputSchema(),
		Annotations: &mcp.ToolAnnotations{
			Title:          "Discover project and services",
			ReadOnlyHint:   true,
			IdempotentHint: true,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input DiscoverInput) (*mcp.CallToolResult, any, error) {
		// includeProjectEnvs=true: the discover tool always surfaces project
		// envs alongside scoped service envs so agents can read launch /
		// debug / env-wiring context in one call. The ops layer defaults
		// this false so zerops_env action="get" (which delegates to Discover)
		// keeps its narrow service-only contract — see env.go.
		result, err := ops.Discover(ctx, client, projectID, input.Service, input.IncludeEnvs.Bool(), input.IncludeEnvValues.Bool(), true)
		if err != nil {
			return convertError(err), nil, nil
		}
		// Fetch live in-flight activity (build/deploy/lifecycle process running
		// NOW) so a service mid-first-deploy — which reads status
		// READY_TO_DEPLOY the whole time — is not mis-steered to "adopt now".
		// Best-effort: discover stays ReadOnly/Idempotent and never fails on an
		// activity hiccup; a nil map degrades to the prior (activity-blind)
		// behavior.
		activity := fetchProjectActivity(ctx, client, projectID, result)
		enrichWithMetaStatus(result, stateDir, activity)
		nameYamlBakedSource(result, engine.RepoConfigFile())
		return jsonResult(result), nil, nil
	})
}

// fetchProjectActivity resolves the per-hostname live activity map for the
// discovered services. Returns nil on any error or when there are no resolvable
// service IDs — discover must never hard-fail because the activity probe did.
func fetchProjectActivity(ctx context.Context, client platform.Client, projectID string, result *ops.DiscoverResult) map[string][]ops.LiveOp {
	if result == nil {
		return nil
	}
	idToHost := make(map[string]string, len(result.Services))
	for _, s := range result.Services {
		if s.ServiceID != "" {
			idToHost[s.ServiceID] = s.Hostname
		}
	}
	if len(idToHost) == 0 {
		return nil
	}
	activity, err := ops.ProjectActivity(ctx, client, projectID, idToHost)
	if err != nil {
		return nil
	}
	return activity
}

// EnrichWithMetaStatus is the exported entry the Studio topology view calls to
// classify a discover result the same way the zerops_discover tool does, running
// the classification without live-activity data (the cockpit topology view does
// not surface per-service busy ops).
func EnrichWithMetaStatus(result *ops.DiscoverResult, stateDir string) {
	enrichWithMetaStatus(result, stateDir, nil)
}

// enrichWithMetaStatus classifies each service into one of eight
// AdoptionState values (adopted / resumable / adoptable / managed-dep
// / zcp-self / bootstrapping / pool / sandbox), detects SSHFS mount paths, and appends directive
// warnings to result.Warnings for adoptable and/or resumable services
// (separate warnings — each points at the correct workflow route).
//
// Plan: plans/discover-adoption-state-enum-2026-05-27.md.
//
// Classification order matches the documented precedence in the plan
// + workflow.adoptableServices / workflow.resumeOption semantics
// (internal/workflow/route.go). Each branch is mutually exclusive.
func enrichWithMetaStatus(result *ops.DiscoverResult, stateDir string, activity map[string][]ops.LiveOp) {
	// Detect mounts regardless of stateDir.
	for i := range result.Services {
		path := "/var/www/" + result.Services[i].Hostname
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			result.Services[i].MountPath = path
		}
	}

	// Attach the full live-op list to every service it references (adoptable,
	// adopted, or otherwise). A busy adopted service is surfaced (the agent sees a
	// deploy is live before pushing onto it) even though only adopt is hard-gated.
	// Idle services keep Activity nil ("surface once, don't dump").
	for i := range result.Services {
		if live := activity[result.Services[i].Hostname]; len(live) > 0 {
			result.Services[i].Activity = live
		}
	}

	// Pair-keyed meta index: both halves of a standard-mode pair
	// resolve to the shared meta (spec-workflows.md §8 E8).
	var idx map[string]*workflow.ServiceMeta
	if stateDir != "" {
		metas, err := workflow.ListServiceMetas(stateDir)
		if err == nil && len(metas) > 0 {
			idx = workflow.ManagedRuntimeIndex(metas)
		}
	}

	// PA-5/PA-6 (docs/spec-workflows.md §8 O3): overlay the persisted
	// public-access intent onto ops.Discover's observation-only PublicAccess
	// (which derived Intent from live state alone — no ServiceMeta access at
	// the ops layer). Read-only: discover is annotated ReadOnlyHint, so this
	// NEVER persists a reconciled record back to disk — only ensurePublicAccess
	// (a mutating deploy/dev-server hook) does that.
	for i := range result.Services {
		s := &result.Services[i]
		if s.PublicAccess == nil {
			continue
		}
		rec := idx[s.Hostname].PublicAccessFor(s.Hostname)
		reconciled, _ := topology.ReconcilePublicAccess(rec, s.PublicAccess.Observed)
		s.PublicAccess = ops.SummarizePublicAccess(s.Hostname, reconciled, s.PublicAccess.Observed, s.PublicAccess.URL)
		if idx[s.Hostname] == nil {
			s.PublicAccess.Note = "" // a change's preview is opened by zcp alone
		}
	}

	// Services planned by an alive bootstrap session but not yet meta-stamped
	// (the import→provision-complete window) are mid-bootstrap, not adoptable.
	inFlight := workflow.InFlightBootstrapHostnames(stateDir)

	// Classify every service into exactly one AdoptionState.
	var adoptCandidates []string
	var adoptTypes []string // parallel to adoptCandidates — live Type per candidate (D pairing predicate)
	var resumeCandidates []resumeCandidate
	for i := range result.Services {
		s := &result.Services[i]
		state, sessionID := classifyAdoptionState(s, idx, inFlight)
		s.AdoptionState = state
		s.AdoptionReason = ops.AdoptionReason(state)
		switch state {
		case ops.AdoptionAdoptable:
			adoptCandidates = append(adoptCandidates, s.Hostname)
			adoptTypes = append(adoptTypes, s.Type)
		case ops.AdoptionResumable:
			resumeCandidates = append(resumeCandidates, resumeCandidate{
				Hostname:  s.Hostname,
				SessionID: sessionID,
			})
		case ops.AdoptionAdopted, ops.AdoptionManagedDep, ops.AdoptionZCPSelf, ops.AdoptionBootstrapping,
			ops.AdoptionPool, ops.AdoptionSandbox:
			// No warning needed; per-service AdoptionState already
			// carries the agent-actionable signal. AdoptionBootstrapping
			// is silent on purpose — the agent's own alive session is
			// mid-provision on it, so neither adopt nor resume applies.
		}
	}

	// "Adopt now" fires only for IDLE adoptables — a candidate with a live
	// build/deploy/lifecycle process is mid-first-deploy (it reads
	// READY_TO_DEPLOY the whole time), so adopting it now is premature. Busy
	// candidates are instead covered by the project-level live-activity note
	// below (one signal for every busy service, adoptable or already-tracked).
	var idleAdopt, idleAdoptTypes []string
	for i, host := range adoptCandidates {
		if len(activity[host]) == 0 {
			idleAdopt = append(idleAdopt, host)
			idleAdoptTypes = append(idleAdoptTypes, adoptTypes[i])
		}
	}
	if len(idleAdopt) > 0 {
		result.Warnings = append(result.Warnings, adoptableServicesWarning(idleAdopt, idleAdoptTypes, holdsLocalStorage(result.Services)))
	}
	if len(resumeCandidates) > 0 {
		result.Warnings = append(result.Warnings, formatResumeWarning(resumeCandidates))
	}
	if note := emptyRuntimesNote(result.Services); note != "" {
		result.Notes = append(result.Notes, note)
	}

	// Project-level live-activity steer (prepended — the first thing the agent
	// reads when the project is mid-change). Fires for EVERY service carrying a
	// live process (adoptable OR already-tracked), so the agent never concludes
	// "idle / empty / done" while a build/deploy/lifecycle op is in flight, and
	// never acts (adopt/deploy) on a mid-operation target. Names each service's
	// action/status + the cancelable processId (the loop-safety escape). Single
	// owner: ops.ProjectActivity feeds this AND the adopt gate.
	if len(activity) > 0 {
		result.Warnings = append([]string{liveActivityWarning(result.Services, activity)}, result.Warnings...)
	}
}

// emptyRuntimesNote names the runtimes no code was ever deployed into
// (ServiceInfo.Deployed false) — "" when there are none. A startWithoutCode
// import leaves a runtime ACTIVE, and a checkout may already hold the
// repository's source, so without it an agent reads "active and deployed"
// and treats an empty container as a running app (a customer trial,
// 2026-09-29). The note says what the flag means and what fills the service.
func emptyRuntimesNote(services []ops.ServiceInfo) string {
	var empty []string
	for _, s := range services {
		if s.Deployed != nil && !*s.Deployed {
			empty = append(empty, s.Hostname)
		}
	}
	if len(empty) == 0 {
		return ""
	}
	return fmt.Sprintf("Nothing deployed yet in %s (deployed: false): no code was ever deployed into these services. "+
		"One imported without code still reads ACTIVE — the status only says its container is up, not that an app runs in it. "+
		"Source files already in its working directory are not a deploy either: nothing is built, installed or started until the service's first `zerops_deploy` in the develop workflow. "+
		"Adopting a service keeps it as it is.", strings.Join(empty, ", "))
}

// liveActivityWarning composes the project-level "look + wait" note: every
// service with one or more live processes right now, each service's FULL op list
// (a service can run several at once — a buildFromGit import enqueues build AND
// subdomain-enable together). Ordered by the discover service list for stable
// output; names every op's action/status/processId so the agent can wait on the
// service, wait on a specific op, or cancel a stuck one. The steer is the
// blocking wait (not a poll-yourself loop): it drains all in-flight work.
func liveActivityWarning(services []ops.ServiceInfo, activity map[string][]ops.LiveOp) string {
	parts := make([]string, 0, len(activity))
	for i := range services {
		live := activity[services[i].Hostname]
		if len(live) == 0 {
			continue
		}
		ops := make([]string, 0, len(live))
		for _, op := range live {
			ops = append(ops, fmt.Sprintf("%s %s processId=%s", op.Action, op.Status, op.ProcessID))
		}
		parts = append(parts, fmt.Sprintf("%s [%s]", services[i].Hostname, strings.Join(ops, "; ")))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Live activity in this project right now — these services have operations in flight: %s. ", strings.Join(parts, "; "))
	b.WriteString("The project is mid-change: do NOT treat these as idle/done and do NOT adopt or deploy onto one mid-operation (a service reads a resting status like \"READY_TO_DEPLOY\" or \"NEW\" the whole time it builds). ")
	b.WriteString("To act on one, block until it is done with `zerops_process action=\"wait\" service=<hostname>` (waits until the service has no live process — drains build, deploy, and any queued op like subdomain-enable), then re-run `zerops_discover`. ")
	b.WriteString("A genuinely stuck process can be canceled with `zerops_process processId=<id> action=\"cancel\"`.")
	return b.String()
}

// adoptableServicesWarning builds the adopt-route steer for live-but-untracked
// services. Both the op CLASS it names and the same-stack-pair pre-steer DERIVE
// from the facts the adopt CHECK uses, so the TELL cannot drift from it:
//   - B-fix: the op class is "every service-scoped mutate/promote call" — deploy,
//     develop, build-integration, AND launch-production — all reject with
//     ADOPT_REQUIRED. An earlier enumerated list dropped launch-production, so an
//     agent promoting to prod walked into a service-not-bootstrapped bounce with
//     no up-front warning that launch is adoption-gated too.
//   - D-fix: when two or more adoptable runtimes share a deployment stack, a bare
//     scope=[...] naming two of them is GUARANTEED to reject — the adopt handler
//     refuses to guess a standard dev/stage pair vs independent devs (adopt.go,
//     topology.CanonicalBareForm equality). Pre-steer to the explicit plan shape
//     the handler accepts instead of the scope path it will bounce — except for
//     a pair sharing a code volume, which only a scope records, named whenever
//     the project holds a local-storage service.
func adoptableServicesWarning(hostnames, types []string, localStorage bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Services with adoptionState=\"adoptable\" (they exist, but ZCP does not track them): %s. ", strings.Join(hostnames, ", "))
	b.WriteString("Run `zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"adopt\"` before any service-scoped MUTATING or PROMOTING call — `zerops_deploy`, the `develop` / `build-integration` workflows, AND `launch-production` (promote-to-prod) all reject with ADOPT_REQUIRED until adoption completes. ")
	if shared := sharedStacks(hostnames, types); len(shared) > 0 {
		fmt.Fprintf(&b, "NOTE: %s — a bare `scope=[...]` adopt naming two or more runtimes of one stack can't tell a standard dev/stage pair from independent dev containers and WILL reject; on the discover-complete call submit an explicit `plan=[...]` (one entry per standard pair, one per independent dev), not `scope`. ", strings.Join(shared, "; "))
		if localStorage {
			b.WriteString("The exception is dev services whose zerops.yaml mounts a local-storage service that already holds their repository (a shared code volume): name them and their stages in `scope` — no plan records that pair. ")
		}
	}
	b.WriteString("Read-only diagnostics work pre-adopt — for a reported URL/HTTP problem run `zerops_verify` FIRST (it carries the exact Recovery call), and `zerops_discover` / `zerops_events` / `zerops_logs` are all usable before adopting.")
	return b.String()
}

// sharedStacks names each runtime stack two or more of the adoptables share,
// compared in canonical bare form exactly as the adopt route's pairing
// question compares them, so the steer never drifts from the refusal.
func sharedStacks(hostnames, types []string) []string {
	byStack := map[string][]string{}
	var stacks []string
	for i, h := range hostnames {
		stack := topology.CanonicalBareForm(types[i])
		if _, seen := byStack[stack]; !seen {
			stacks = append(stacks, stack)
		}
		byStack[stack] = append(byStack[stack], h)
	}
	var out []string
	for _, stack := range stacks {
		if hosts := byStack[stack]; len(hosts) > 1 {
			out = append(out, fmt.Sprintf("%s share the same runtime stack (%s)", strings.Join(hosts, ", "), stack))
		}
	}
	return out
}

// holdsLocalStorage reports a project holding a local-storage service — one
// a variant-B pair could keep its repository on.
func holdsLocalStorage(services []ops.ServiceInfo) bool {
	return slices.ContainsFunc(services, func(s ops.ServiceInfo) bool { return topology.IsLocalStorageType(s.Type) })
}

// resumeCandidate carries the per-host BootstrapSession ID so the
// resume-route warning can name the exact `sessionId=<...>` value the
// `zerops_workflow action=start workflow=bootstrap route=resume`
// handler requires (`internal/tools/workflow.go:961` rejects route=
// resume without sessionId). Without naming the session ID up front,
// the agent would hit INVALID_PARAMETER on the obvious follow-up call.
type resumeCandidate struct {
	Hostname  string
	SessionID string
}

// classifyAdoptionState returns the AdoptionState bucket for a service
// plus the BootstrapSession ID when the state is Resumable (empty
// otherwise). Precedence: zcp-self first (USER category, would slip past
// IsInfrastructure), pool then sandbox (type-string kinds that read as a
// runtime / a database by platform category), managed-dep next, complete meta → adopted third,
// then `inFlight` (an alive provision-reached session owns this hostname)
// → bootstrapping — checked BEFORE incomplete-with-session → resumable so an
// alive session's own service is never sent down the route=resume dead end;
// resumable is reserved for a DEAD session's incomplete meta. Default
// adoptable last (matches workflow.adoptableServices semantics in
// internal/workflow/route.go for orphan metas).
func classifyAdoptionState(s *ops.ServiceInfo, idx map[string]*workflow.ServiceMeta, inFlight map[string]bool) (ops.AdoptionState, string) {
	if s.Type == "zcp@1" {
		return ops.AdoptionZCPSelf, ""
	}
	// A pool or Box reads like a runtime / a database to the platform category,
	// so the type string decides; neither is ever an adopt target (PS-2).
	if topology.IsPoolType(s.Type) {
		return ops.AdoptionPool, ""
	}
	if topology.IsSandboxType(s.Type) {
		return ops.AdoptionSandbox, ""
	}
	if s.IsInfrastructure {
		return ops.AdoptionManagedDep, ""
	}
	meta := idx[s.Hostname]
	if meta != nil && meta.IsComplete() {
		return ops.AdoptionAdopted, ""
	}
	// Not a completed bootstrap (no meta, orphan meta, or partial meta with a
	// BootstrapSession). If an ALIVE bootstrap session that has reached
	// provision is creating this hostname, it's mid-bootstrap on the agent's
	// OWN alive session — silent (AdoptionBootstrapping), regardless of whether
	// the provision-step partial meta has been stamped yet. This MUST be
	// checked before the meta.BootstrapSession→resumable branch: that branch
	// is route=resume territory only for a DEAD session's incomplete bootstrap
	// (resume is rejected for an alive session, so emitting it here would loop
	// the agent into a dead end).
	if inFlight[s.Hostname] {
		return ops.AdoptionBootstrapping, ""
	}
	if meta != nil && meta.BootstrapSession != "" {
		// A prior, no-longer-alive session left an incomplete bootstrap.
		return ops.AdoptionResumable, meta.BootstrapSession
	}
	// No meta, or an orphan meta with empty BootstrapSession.
	return ops.AdoptionAdoptable, ""
}

// formatResumeWarning composes the resume-route warning prose. When
// every resumable service shares one BootstrapSession ID, name it
// directly. When multiple session IDs are present, list each
// hostname=sessionId pair so the agent can call route=resume
// per-session.
func formatResumeWarning(candidates []resumeCandidate) string {
	if len(candidates) == 0 {
		return ""
	}
	sessions := map[string]bool{}
	for _, c := range candidates {
		sessions[c.SessionID] = true
	}
	hosts := make([]string, len(candidates))
	for i, c := range candidates {
		hosts[i] = c.Hostname
	}
	if len(sessions) == 1 {
		// Single session — name it once.
		one := candidates[0].SessionID
		return fmt.Sprintf(
			"Services with adoptionState=\"resumable\" (mid-bootstrap, owned by a prior session): %s. "+
				"Run `zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"resume\" sessionId=\"%s\"` "+
				"to continue the incomplete bootstrap — route=\"adopt\" would reject these as ZCP-owned, and route=\"resume\" without sessionId rejects with INVALID_PARAMETER.",
			strings.Join(hosts, ", "), one,
		)
	}
	// Multiple sessions — enumerate.
	pairs := make([]string, len(candidates))
	for i, c := range candidates {
		pairs[i] = fmt.Sprintf("%s (sessionId=%s)", c.Hostname, c.SessionID)
	}
	return fmt.Sprintf(
		"Services with adoptionState=\"resumable\" (mid-bootstrap, owned by prior sessions): %s. "+
			"Run `zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"resume\" sessionId=\"<sessionId>\"` "+
			"once per session — route=\"adopt\" would reject these as ZCP-owned.",
		strings.Join(pairs, ", "),
	)
}
