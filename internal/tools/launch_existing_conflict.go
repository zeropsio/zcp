package tools

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// mergeStrategySkip is the one answer a launch takes to a hostname the given
// project already uses: the entry leaves the bundle and the service stays as
// it is. No other answer exists, since the service belongs to whoever owns
// the project (docs/spec-workflows.md §8 DR-5).
const mergeStrategySkip = "skip"

// conflictKind is what the bundle would have put under a colliding hostname:
// a promoted runtime, or a managed dependency the launch reads instead.
type conflictKind string

const (
	conflictKindRuntime conflictKind = "runtime"
	conflictKindManaged conflictKind = "managed"
)

// existingProjectConflict captures one hostname collision detected at
// the existing-project gate. Hostname is the prod-side hostname (after
// derivation); ExistingType + ExistingStatus surface the target's current
// shape, so the person knows which service is meant. Kind is derived from
// the desired (bundle) source, not the existing service's type.
type existingProjectConflict struct {
	Hostname       string
	Kind           conflictKind
	ExistingType   string
	ExistingStatus string
}

// detectExistingProjectConflicts compares the prod-hostname set the
// launch bundle would create against the target project's current
// services. Returns one conflict entry per collision, in stable
// (sorted) order, tagged with the desired-side Kind (runtime vs
// managed). Empty result = no conflicts → gate clears.
func detectExistingProjectConflicts(
	promotedHostnames []string,
	managedHostnames []string,
	existingServices []platform.ServiceStack,
) []existingProjectConflict {
	if len(existingServices) == 0 {
		return nil
	}
	// Runtime wins if a hostname appears in both (it would be promoted as a
	// runtime).
	kindOf := make(map[string]conflictKind, len(promotedHostnames)+len(managedHostnames))
	for _, h := range managedHostnames {
		kindOf[h] = conflictKindManaged
	}
	for _, h := range promotedHostnames {
		kindOf[h] = conflictKindRuntime
	}
	var conflicts []existingProjectConflict
	seen := make(map[string]bool)
	for _, svc := range existingServices {
		kind, want := kindOf[svc.Name]
		if !want || seen[svc.Name] {
			continue
		}
		seen[svc.Name] = true
		conflicts = append(conflicts, existingProjectConflict{
			Hostname:       svc.Name,
			Kind:           kind,
			ExistingType:   svc.ServiceStackTypeInfo.ServiceStackTypeVersionName,
			ExistingStatus: svc.Status.String(),
		})
	}
	sort.Slice(conflicts, func(i, j int) bool {
		return conflicts[i].Hostname < conflicts[j].Hostname
	})
	return conflicts
}

// resolveExistingProjectStrategies splits the conflicts into the ones the
// caller answered with skip and the ones still open. Any other answer leaves
// its conflict open, so the prompt says what the person can do.
func resolveExistingProjectStrategies(
	conflicts []existingProjectConflict,
	mergeStrategy map[string]string,
) (skipped, unresolved []existingProjectConflict) {
	for _, c := range conflicts {
		if strings.EqualFold(strings.TrimSpace(mergeStrategy[c.Hostname]), mergeStrategySkip) {
			skipped = append(skipped, c)
			continue
		}
		unresolved = append(unresolved, c)
	}
	return skipped, unresolved
}

// dropSkippedFromBundle drops the runtime or managed dependency of every
// skipped conflict from the bundle inputs. A skipped hostname is a service
// production keeps running, so it lands in TargetHostnames: a launched
// runtime that reads it reads a service production has, and the composer's
// closure check (docs/spec-workflows.md §10.3 P-LP-19) does not refuse it.
func dropSkippedFromBundle(inputs ops.LaunchBundleInputs, skipped []existingProjectConflict) ops.LaunchBundleInputs {
	isSkipped := func(hostname string) bool {
		return slices.ContainsFunc(skipped, func(c existingProjectConflict) bool { return c.Hostname == hostname })
	}
	inputs.Runtimes = slices.DeleteFunc(slices.Clone(inputs.Runtimes), func(r ops.LaunchRuntimeInput) bool { return isSkipped(r.ProdHostname) })
	inputs.ManagedServices = slices.DeleteFunc(slices.Clone(inputs.ManagedServices), func(m ops.ManagedServiceEntry) bool { return isSkipped(m.Hostname) })
	inputs.TargetHostnames = slices.Clone(inputs.TargetHostnames)
	for _, c := range skipped {
		if !slices.Contains(inputs.TargetHostnames, c.Hostname) {
			inputs.TargetHostnames = append(inputs.TargetHostnames, c.Hostname)
		}
	}
	return inputs
}

// keepAt keeps the entries of list whose place keep accepts.
func keepAt[T any](list []T, keep func(int) bool) []T {
	kept := make([]T, 0, len(list))
	for i, entry := range list {
		if keep(i) {
			kept = append(kept, entry)
		}
	}
	return kept
}

// existingProjectConflictPromptResponse asks for an answer to every conflict
// the caller has not skipped, one blocker each.
func existingProjectConflictPromptResponse(
	corpus []workflow.KnowledgeAtom,
	input WorkflowInput,
	conflicts []existingProjectConflict,
) *mcp.CallToolResult {
	guidance := atomBody(corpus, "launch-existing-project-conflict")
	if guidance == "" {
		guidance = "The target project has services whose hostnames the launch bundle would use. The launch never replaces a service of a given project. Ask the person about each one, then re-call as its blocker says."
	}
	blockers := make([]topology.Blocker, 0, len(conflicts))
	for _, c := range conflicts {
		keep := "keep it and leave this part out of the launch"
		beside := "create this part beside it under another name with promotables=[{hostname: <source hostname>, prodHostname: <free name>}]; "
		if c.Kind == conflictKindManaged {
			keep, beside = "keep it, and the launched app uses it", ""
		}
		msg := fmt.Sprintf(
			"The target project already has service %q (type=%s, status=%s). The launch never replaces or deletes it. Ask the person which they want: %s with mergeStrategy={%q: %q}; %sor delete %q themselves in the Zerops app, with its variables and data, and then re-call the launch, which creates it anew.",
			c.Hostname, c.ExistingType, c.ExistingStatus, keep, c.Hostname, mergeStrategySkip, beside, c.Hostname,
		)
		blockers = append(blockers, topology.Blocker{
			ID:       "existing-project-conflict-" + c.Hostname,
			Severity: topology.BlockerSeverityBlock,
			Category: topology.BlockerCategoryOther,
			Message:  msg,
		})
	}
	resp := launchProductionResponse{
		Workflow: workflowLaunchProduction,
		Status:   topology.LaunchStatusExistingProjectConflictPrompt,
		Phase:    workflow.PhaseLaunchProductionActive,
		Guidance: guidance,
		Blockers: blockers,
		Inputs:   echoInputs(input),
	}
	return jsonResult(resp)
}
