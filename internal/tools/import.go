package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// ImportInput is the input type for zerops_import.
//
// Override is FlexBool so the MCP schema accepts both booleans and
// stringified forms — same rationale as every other MCP-boundary
// boolean input (some LLM agents serialize primitives as quoted
// strings, and the raw-bool schema would reject those at the protocol
// layer with a non-actionable error).
//
// ConfirmDestructive is the diagnose-before-destruct ack an override of a
// service that failed or never started needs: the first call is refused with
// ErrDiagnosisRequired and a wouldDestroy payload, the second echoes its
// operation and targets.
//
// Consent names the running services the person agreed to have replaced
// (docs/spec-workflows.md §8 DR-3).
type ImportInput struct {
	Content            string          `json:"content,omitempty"`
	FilePath           string          `json:"filePath,omitempty"`
	Override           FlexBool        `json:"override,omitempty"`
	ConfirmDestructive *DestructiveAck `json:"confirmDestructive,omitempty"`
	Consent            []string        `json:"consent,omitempty"`
}

const importOverrideOperation = "import-override"

// importInputSchema is the explicit InputSchema for zerops_import. Lives
// here rather than on struct tags so `override` can declare the
// `oneOf: [boolean, string]` shape needed by stringified-boolean agents.
func importInputSchema() *jsonschema.Schema {
	return objectSchema(map[string]*jsonschema.Schema{
		"content": {
			Type:        "string",
			Description: "Inline import YAML content. Provide either content or filePath.",
		},
		"filePath": {
			Type:        "string",
			Description: "Path to a YAML file containing the import definition. Provide either filePath or content.",
		},
		"override": flexBoolSchema("Replace the existing services the document names, for example to bring a READY_TO_DEPLOY service up with startWithoutCode: true. What runs in a replaced service and the files on its containers are lost; its variables and subdomain stay. Replacing a service that runs or ever ran needs the person's consent, and a database, a store or a storage is never replaced."),
		"consent": {
			Type:        "array",
			Items:       &jsonschema.Schema{Type: "string"},
			Description: "Hostnames of the running services the import replaces, only once the person agreed to replace each by name.",
		},
		"confirmDestructive": {
			Type:        "object",
			Description: "Acknowledgment that override=true may proceed. REQUIRED on the second call when the first call refused with code=DIAGNOSIS_REQUIRED + a structured wouldDestroy payload (services with failed appVersion history). Set operation to wouldDestroy.operation and acknowledgedTargets to the same hostname set wouldDestroy.targets carries. Read zerops_logs / zerops_events for the affected services before acknowledging.",
			Properties: map[string]*jsonschema.Schema{
				"operation": {
					Type:        "string",
					Description: "Must equal wouldDestroy.operation from the first-call refusal (e.g. \"import-override\").",
				},
				"acknowledgedTargets": {
					Type:        "array",
					Items:       &jsonschema.Schema{Type: "string"},
					Description: "Service hostnames being acknowledged for destruction. Must match wouldDestroy.targets as a set (order-insensitive, no extras, no missing).",
				},
				"diagnosedFailureClass": {
					Type:        "string",
					Description: "Optional: the topology FailureClass observed via zerops_events (e.g. \"build\", \"start\"). Future-proofing for stricter enforcement.",
				},
			},
		},
	})
}

// RegisterImport registers the zerops_import tool. WithBoxSetup makes it
// finish the setup of every Zerops Box it creates.
//
// Takes no client-side type catalog — the Zerops API is the single
// validator for everything the import YAML declares. Field / mode / type
// errors come back with structured apiMeta via the error surface
// established by the validation-plumbing plan.
func RegisterImport(srv *mcp.Server, client platform.Client, projectID string, engine *workflow.Engine, stateDir string, recipeProbe RecipeSessionProbe, rt runtime.Info, opts ...ImportOption) {
	registerImport(srv, client, projectID, engine, stateDir, recipeProbe, rt, nil, opts...)
}

// RegisterImportSteered is RegisterImport for a Mate: steer is asked, for
// each service an override replaced, once the import landed — an override
// writes the scale its YAML names (GroupRecipeSteer).
func RegisterImportSteered(srv *mcp.Server, client platform.Client, projectID string, engine *workflow.Engine, stateDir string, recipeProbe RecipeSessionProbe, rt runtime.Info, steer GroupRecipeSteer, opts ...ImportOption) {
	registerImport(srv, client, projectID, engine, stateDir, recipeProbe, rt, steer, opts...)
}

// registerImport is RegisterImport with the steer of RegisterImportSteered
// (nil for none).
func registerImport(srv *mcp.Server, client platform.Client, projectID string, engine *workflow.Engine, stateDir string, recipeProbe RecipeSessionProbe, rt runtime.Info, steer GroupRecipeSteer, opts ...ImportOption) {
	var cfg importConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	var boxDeps *ops.BoxDeps
	if cfg.box != nil && cfg.box.Box != nil {
		d := *cfg.box
		if d.Client == nil {
			d.Client = client
		}
		if d.ProjectID == "" {
			d.ProjectID = projectID
		}
		boxDeps = &d
	}
	addFollowedTool(srv, &mcp.Tool{
		Name:        "zerops_import",
		Description: "REQUIRES active workflow context (zerops_workflow bootstrap/develop), or a held working copy. Import services from YAML into the project. project.vault applies the project's values first; other project.* fields are rejected. A secret-shaped name without its own `sensitive` goes in sensitive, project and services alike. The API validates and returns apiMeta on errors. Blocks until all processes complete; returns final statuses (FINISHED/FAILED).",
		InputSchema: importInputSchema(),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Import services from YAML",
			DestructiveHint: boolPtr(true),
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input ImportInput) (*mcp.CallToolResult, any, error) {
		// The document is read once: every check below and the import
		// itself read the same bytes, so a file replaced between them
		// changes none of them.
		filePath := input.FilePath
		if input.FilePath != "" {
			resolved, err := ops.ResolveImportInput(input.Content, input.FilePath)
			if err != nil {
				return convertError(err), nil, nil
			}
			input.Content, input.FilePath = resolved, ""
		}
		if blocked := refuseSecondMate(rt, input); blocked != nil {
			return blocked, nil, nil
		}
		if blocked := refuseGitBuildInAMate(rt, input); blocked != nil {
			return blocked, nil, nil
		}
		if blocked := refuseBoxOutsideItsRegion(ctx, client, projectID, input); blocked != nil {
			return blocked, nil, nil
		}
		// After the refusals above: a document no workflow can import is not
		// worth starting one for.
		if !importDuringEdit(rt, stateDir) {
			if blocked := requireWorkflowContext(engine, stateDir, recipeProbe); blocked != nil {
				return blocked, nil, nil
			}
		}
		plan, err := ops.PrepareImport(ctx, client, projectID, input.Content, input.Override.Bool())
		if err != nil {
			return convertError(err, WithRecoveryStatus()), nil, nil
		}
		overridden := plan.Replacements()
		for _, svc := range overridden {
			if err := refuseKeptService(ctx, client, projectID, stateDir, rt.MateEnabled, svc.Name, ""); err != nil {
				return convertError(err), nil, nil
			}
		}
		var saves ops.CopySaves
		defer saves.Close()
		copies := cfg.copies
		if copies != nil {
			copies = func() ops.LeaseDeps { return saves.ReadWith(cfg.copies()) }
		}
		if blocked, gateErr := gateOverride(ctx, client, projectID, input, filePath, overridden, copies); gateErr != nil {
			return convertError(gateErr, WithRecoveryStatus()), nil, nil
		} else if blocked != nil {
			return blocked, nil, nil
		}
		var kept string
		plan.BeforeSend = func(ctx context.Context) (err error) {
			kept, err = saves.Save(ctx)
			return err
		}
		result, err := plan.ApplyImport(ctx, bearerService(rt))
		if err = saves.Sent(ctx, err); err != nil {
			return convertError(err, WithRecoveryStatus()), nil, nil
		}

		if kept != "" {
			result.Warnings = append(result.Warnings, kept)
		}
		steps := importSteps{Result: result, Override: len(overridden) > 0}
		steps.Boxes, _ = ops.ImportedBoxServices(input.Content, input.FilePath) // the import read it
		if boxDeps != nil && len(steps.Boxes) > 0 {
			ctx = context.WithoutCancel(ctx) // a caller gone leaves no step undone
			ids := make([]string, 0, len(result.Processes))
			for _, p := range result.Processes {
				ids = append(ids, p.ProcessID)
			}
			defer keepCall(ctx, keptImport, steps, ids...).done()
		}
		return finishImport(ctx, client, projectID, stateDir, rt, steer, boxDeps, steps, buildProgressCallback(ctx, req)), nil, nil
	})
}

// keptImport is the tool of a kept import's record.
const keptImport = "zerops_import"

// importSteps is an import once its processes run: what the setup of its Boxes
// and the answer need. Its YAML may hold a value, so it is not among them.
type importSteps struct {
	Result   *ops.ImportResult `json:"result"`
	Boxes    []string          `json:"boxes,omitempty"`
	Override bool              `json:"override,omitempty"`
}

// finishImport follows an import's processes to their end and sets up the
// Boxes it created; boxDeps nil sets up none.
func finishImport(ctx context.Context, client platform.Client, projectID, stateDir string, rt runtime.Info, steer GroupRecipeSteer, boxDeps *ops.BoxDeps, steps importSteps, onProgress ops.ProgressCallback) *mcp.CallToolResult {
	result := steps.Result
	pollImportProcesses(ctx, client, result, onProgress)
	result.Warnings = append(result.Warnings, ops.BoxRegionWarnings(steps.Boxes, result.Processes)...)

	resp := importResponse{ImportResult: result}
	if boxDeps != nil {
		// A Box starts with no base and no domain: finish its setup
		// before the call returns (docs/spec-workflows.md §8 PS-11).
		resp.BoxSetup = boxSetupAfterImport(ctx, *boxDeps, steps.Boxes, result)
	}
	resp.Envelope = freshEnvelope(ctx, stateDir, client, projectID, rt)
	if steps.Override && steer != nil {
		resp.GroupRecipe = overrideRecipeSteer(ctx, steer, result)
	}
	return jsonResult(resp)
}

// bearerService is the service an import writes the bearer reference of each
// pool it creates on. Only a Mate writes it, on zcp's own service.
func bearerService(rt runtime.Info) string {
	if !rt.InContainer || !rt.MateEnabled {
		return ""
	}
	return rt.ServiceID
}

// refuseSecondMate refuses an import into a Mate's project that declares a
// zcp service: the project holds one, this container, and a second would be
// a second Mate HQ refuses to link (spec-mate §6.6). A document that does
// not read is left to the import's own error.
func refuseSecondMate(rt runtime.Info, input ImportInput) *mcp.CallToolResult {
	if !rt.MateEnabled {
		return nil
	}
	hostnames, err := ops.ImportedZcpServices(input.Content, input.FilePath)
	if err != nil || len(hostnames) == 0 {
		return nil
	}
	return convertError(platform.NewPlatformError(platform.ErrInvalidImportYml,
		fmt.Sprintf("This import declares a zcp service (%s); a project holds one Mate, and this project's is this container. Nothing was imported.", strings.Join(hostnames, ", ")),
		"Remove the zcp service from the import, then import again."))
}

// refuseGitBuildInAMate refuses, inside a Mate, an import whose runtime
// service builds from a git address of its own (buildFromGit), any host:
// such a service is neither answer to where its code is kept, and Mate's
// Code, Drafts and Stage know nothing of it. A part in a Mate is born by the
// plan from a repository of the application, after the person says where the
// code is kept (zerops_origin). It runs before ops.PrepareImport, so nothing of the
// document, its project block included, applies.
func refuseGitBuildInAMate(rt runtime.Info, input ImportInput) *mcp.CallToolResult {
	if !rt.MateEnabled {
		return nil
	}
	builds := ops.ImportedGitBuilds(input.Content)
	if len(builds) == 0 {
		return nil
	}
	// The refusal names the services alone: a build address can carry a
	// credential, and every reader of the conversation reads this.
	return convertError(platform.NewPlatformError(platform.ErrInvalidImportYml,
		fmt.Sprintf("This import builds %s straight from git; in a Mate a part is built from a repository of the application, so its code, Drafts and Stage are the Mate's. Nothing was imported.", strings.Join(builds, ", ")),
		"Ask where the code is kept first: zerops_origin action=request url=<the repository's https address as the person gave it, without a token> repo=<the plan's repository> why=<one line>. Then plan the part with zerops_workflow bootstrap and bring the asked branch in through the repository."))
}

// gateOverride decides what an override may replace (docs/spec-workflows.md
// §8 DR-3, R1, R2), by the one classification of each target,
// ops.ComputeRecoveryState. A service with a version that is or was active is
// replaced only with the person's consent to that name, whatever its status
// reads now. One that failed or never started needs the diagnosis
// acknowledged first. Work only the containers of a pool or a dev service hold
// is named with its mark and acknowledged in the same confirmation, also for a
// service that runs. PrepareImport leaves out services that hold data.
//
// blocked is the refusal, nil when the import may go on.
func gateOverride(
	ctx context.Context,
	client platform.Client,
	projectID string,
	input ImportInput,
	filePath string,
	overridden []platform.ServiceStack,
	copies func() ops.LeaseDeps,
) (blocked *mcp.CallToolResult, err error) {
	var unasked []platform.ServiceStack
	var failedTargets, targets []string
	var loss DestructionLoss
	var diagnoses []TargetDiagnosis
	allRetrySafe := true
	var firstFailedState ops.RecoveryState
	for _, svc := range overridden {
		target := svc.Name
		if copies != nil {
			held, err := deletedCopies(ctx, copies(), &svc)
			if err != nil {
				return nil, err
			}
			if len(held.Loss.UnsavedWork) > 0 {
				targets = append(targets, held.Targets...)
				loss.Containers = append(loss.Containers, held.Loss.Containers...)
				loss.UnsavedWork = append(loss.UnsavedWork, held.Loss.UnsavedWork...)
				if held.Operation == deleteDevOperation {
					target = "" // named above, with its mark
				}
			}
		}
		state, stateErr := ops.ComputeRecoveryState(ctx, client, nil, projectID, svc.Name, svc.Status)
		if stateErr != nil {
			return nil, stateErr
		}
		if state.Shape == topology.RecoveryHealthy {
			if !svc.Status.Is(platform.ServiceStatusNew) && !slices.Contains(input.Consent, svc.Name) {
				unasked = append(unasked, svc)
			}
			continue
		}

		ran, ranErr := ops.EverRan(ctx, client, svc)
		if ranErr != nil {
			return nil, ranErr
		}
		if ran && !slices.Contains(input.Consent, svc.Name) {
			unasked = append(unasked, svc)
		}
		failedTargets = append(failedTargets, svc.Name)
		if target != "" {
			targets = append(targets, target)
		}
		if len(failedTargets) == 1 {
			firstFailedState = state
		}
		if !retrySafeOnOverride(state) {
			allRetrySafe = false
		}
		// R6-P3: the gate's own verdict per target. Without an ACTIVE version
		// an override alone lands the service in READY_TO_DEPLOY again.
		diag := TargetDiagnosis{Hostname: svc.Name, NeedsStartWithoutCode: !svc.IsLive()}
		if state.FailureClass != "" {
			diag.FailureClass = string(state.FailureClass)
			diag.Cause = state.Cause
		}
		diagnoses = append(diagnoses, diag)
	}

	// The person is asked last, once the agent knows why a service failed.
	askThePerson := func() *mcp.CallToolResult {
		if len(unasked) == 0 {
			return nil
		}
		return convertError(overrideConsentRequired(unasked, input.Consent))
	}
	if len(targets) == 0 {
		return askThePerson(), nil
	}

	loss.ServiceStacks = failedTargets
	expected := DiagnosedDestruction{
		Operation: importOverrideOperation,
		Targets:   targets,
		Loss:      loss,
		Diagnoses: diagnoses,
	}
	var recovery []ErrorOption
	if len(failedTargets) > 0 {
		// Failed import targets never started a process — their diagnosis
		// is the build/process failure timeline in zerops_events, not the
		// (structurally empty) runtime log stream (B7). The old pointer at
		// zerops_logs sent the agent into a 30-byte dead end.
		recovery = append(recovery, WithRecovery(&RecoveryHint{
			Tool:   "zerops_events",
			Action: "fetch",
			Args: map[string]string{
				"serviceHostname": failedTargets[0],
			},
		}))
	}
	switch {
	case len(failedTargets) == 0:
		expected.Retry = buildImportRetryCall(input, filePath, targets, nil)
	case allRetrySafe:
		// R2 (amended): the ready-made re-import retry is emitted for
		// fresh-misconfigured targets (no code/history exists to lose) AND
		// for failed-build/stuck-building on a git-provisioned target with
		// no container (nothing deployed is lost either — no version was
		// ever activated; the platform has no in-place git rebuild route).
		expected.Retry = buildImportRetryCall(input, filePath, targets, diagnoses)
		// Fresh-misconfigured carries no Then — the retry alone recovers,
		// nothing to fix first. The git-no-container failed-build/stuck-
		// building shape DOES: ComputeRecoveryState's Then names the
		// "fix the cause, then re-import" sequence the retry completes.
		if firstFailedState.Shape != topology.RecoveryFreshMisconfigured {
			expected.Then = firstFailedState.Then
		}
	default:
		// R2: every other failed-*/stuck-building shape reads-first via
		// zerops_events, then the corrective ComputeRecoveryState already
		// derived (Then) — the never-gated appVersion redeploy for a
		// never-activated failed-init service, or the plain zerops_deploy
		// fallback. Never a re-import here — a container (or unrecoverable
		// facts) means override would destroy something the corrective
		// doesn't need destroyed.
		expected.Next = firstFailedState.Next
		expected.Then = firstFailedState.Then
	}

	if validateErr := ValidateDestructiveAck(input.ConfirmDestructive, expected); validateErr != nil {
		return convertError(validateErr, append(recovery, WithWouldDestroy(&expected))...), nil
	}
	return askThePerson(), nil
}

// overrideConsentRequired refuses to replace services that ran before the
// person agreed to each by name, and says what they would lose.
func overrideConsentRequired(ran []platform.ServiceStack, consented []string) error {
	names := make([]string, 0, len(ran))
	described := make([]string, 0, len(ran))
	for _, svc := range ran {
		names = append(names, svc.Name)
		described = append(described, fmt.Sprintf("%s (%s, %s)", svc.Name, svc.ServiceStackTypeInfo.ServiceStackTypeVersionName, svc.Status))
	}
	all := slices.Concat(consented, names)
	for i, name := range all {
		all[i] = strconv.Quote(name)
	}
	return platform.NewPlatformError(
		platform.ErrConsentRequired,
		fmt.Sprintf("Nothing was imported: it would replace %s, and that needs the person's explicit consent by name. Lost would be its deployed version and every file on its containers, uncommitted work included; its variables and subdomain stay.", strings.Join(described, ", ")),
		fmt.Sprintf("Tell the person what would be lost and ask whether to replace %s. Only after they agree, send the same call with consent=[%s]. To import without replacing, take the service or its override out of the document. A new version of its code goes out with zerops_deploy, its scale with zerops_scale.", strings.Join(names, ", "), strings.Join(all, ", ")),
	)
}

// retrySafeOnOverride reports whether a target's RecoveryState shape is one
// R2 (amended) allows the gate to offer a ready-made zerops_import
// override=true retry for: fresh-misconfigured (no history to lose) or a
// failed-build/stuck-building appVersion on a git-provisioned service with
// no container (no version was ever activated, so nothing deployed is
// lost — the platform's only recovery for that shape IS re-import; there
// is no in-place git rebuild route). Every other shape (a container
// exists, or the artifact-redeploy shape applies instead) is NOT
// retry-safe — override would destroy something the corrective doesn't
// need destroyed.
func retrySafeOnOverride(state ops.RecoveryState) bool {
	switch state.Shape {
	case topology.RecoveryFreshMisconfigured:
		return true
	case topology.RecoveryFailedBuild, topology.RecoveryStuckBuilding:
		return state.GitProvisioned && !state.HasContainer
	case topology.RecoveryHealthy, topology.RecoveryFailedInit:
		return false
	}
	return false
}

// buildImportRetryCall constructs the complete corrective for the import-override
// gate (R6-P4): the SAME zerops_import call — referencing the agent's own
// filePath/content, never regenerated YAML — with the call's own override + a pre-filled
// confirmDestructive, plus per-target patch hints (startWithoutCode:true where
// the target's live status lacks an ACTIVE version). Pasted back with the named
// edits applied, it clears the gate and reaches ACTIVE in one call rather than
// re-landing in READY_TO_DEPLOY (the double-reimport the laravel agent hit).
func buildImportRetryCall(input ImportInput, filePath string, targets []string, diagnoses []TargetDiagnosis) *RetryCall {
	args := map[string]any{
		"confirmDestructive": map[string]any{
			"operation":           importOverrideOperation,
			"acknowledgedTargets": append([]string{}, targets...),
		},
	}
	// An override of the whole call would replace the services only an entry
	// left alone.
	if input.Override.Bool() {
		args["override"] = true
	}
	if len(input.Consent) > 0 {
		args["consent"] = input.Consent
	}
	var hints []string
	// NON-AUTHORING: reference the agent's own source, never re-emit YAML. A
	// filePath is directly re-executable as an arg; inline content is NOT echoed
	// into args (a placeholder string there would fail YAML parse if pasted
	// literally) — the agent re-sends its own `content`, named in a patch hint
	// outside the executable args.
	if filePath != "" {
		args["filePath"] = filePath
	} else {
		hints = append(hints, "Re-send the same `content` import YAML you submitted, with the edits below applied.")
	}
	for _, d := range diagnoses {
		if d.NeedsStartWithoutCode {
			hints = append(hints, fmt.Sprintf(
				"Add `startWithoutCode: true` to the services[] entry for %q — its live status lacks an ACTIVE version, so override alone re-lands it in READY_TO_DEPLOY.",
				d.Hostname))
		}
	}
	return &RetryCall{Tool: "zerops_import", Args: args, PatchHints: hints}
}

// pollImportProcesses polls each import process until completion, updating
// the result's process statuses and summary in-place.
func pollImportProcesses(
	ctx context.Context,
	client platform.Client,
	result *ops.ImportResult,
	onProgress ops.ProgressCallback,
) {
	finished := 0
	failed := 0
	var unseen, unread, ids []string
	var followed []*ops.ImportProcessOutput
	var started []ops.StartedProcess
	for i := range result.Processes {
		if proc := &result.Processes[i]; proc.ProcessID != "" {
			ids = append(ids, proc.ProcessID)
			followed = append(followed, proc)
			started = append(started, ops.StartedProcess{ProcessID: proc.ProcessID, Action: proc.ActionName, Status: proc.Status, Service: proc.Service})
		}
	}
	ops.TellStarted(ctx, started...)
	ops.FollowEach(ctx, client, ids, onProgress, func(i int, finalProc *platform.Process, err error) string {
		proc := followed[i]
		if err != nil {
			line := fmt.Sprintf("%s (%s %s: %s)", proc.ProcessID, proc.ActionName, proc.Service, platform.WordsOf(err))
			var running *ops.StillRunningError
			if errors.As(err, &running) {
				// Not seen to end: its last status stays and the summary names it.
				unseen = append(unseen, line)
			} else {
				// Not read at all: no claim it runs, its error is said.
				unread = append(unread, line)
			}
			return ""
		}
		proc.Status = finalProc.Status
		proc.FailReason = finalProc.FailReason
		switch ops.ProcessOutcomeOf(finalProc.Status) {
		case ops.ProcessFinished:
			finished++
		case ops.ProcessFailed, ops.ProcessCanceled:
			failed++
		case ops.ProcessRunning, ops.ProcessUnknown:
		}
		return strings.TrimSpace(proc.ActionName + " " + proc.Service + " " + proc.Status)
	})

	slices.Sort(unseen) // named in one order, whichever follow stopped first
	slices.Sort(unread)
	total := len(result.Processes)
	if total == 0 {
		return
	}
	notSeen := ""
	if len(unseen) > 0 {
		notSeen = fmt.Sprintf("; %d not seen to end, still running at Zerops: %s", len(unseen), strings.Join(unseen, "; "))
	}
	if len(unread) > 0 {
		notSeen += fmt.Sprintf("; %d not read: %s", len(unread), strings.Join(unread, "; "))
	}
	switch {
	case failed > 0:
		result.Summary = fmt.Sprintf("%d/%d processes completed, %d failed%s", finished, total, failed, notSeen)
		result.NextActions = nextActionImportPartial
	case len(unseen) > 0 || len(unread) > 0:
		result.Summary = fmt.Sprintf("%d/%d processes completed%s", finished, total, notSeen)
		result.NextActions = nextActionImportUnseen
	default:
		result.Summary = fmt.Sprintf("All %d processes completed successfully", total)
		result.NextActions = nextActionImportSuccess
	}
}

// importResponse carries the import result verbatim (embedded, so every
// existing field keeps its name and shape) plus the post-import lifecycle
// envelope. docs/spec-mate.md §1.3.
type importResponse struct {
	*ops.ImportResult
	// GroupRecipe is the group recipe's steer for each service an override
	// replaced (GroupRecipeSteer); absent when there is nothing to say.
	GroupRecipe []string `json:"groupRecipe,omitempty"`
	// BoxSetup is the setup of each Zerops Box the import created — base,
	// sandbox domain, every failure with its fix, and what to do next
	// (docs/spec-workflows.md §8 PS-11); absent when the import created none.
	BoxSetup []ops.BoxSetupResult `json:"boxSetup,omitempty"`
	// Envelope is the post-mutation lifecycle state (docs/spec-mate.md §1.3).
	// Absent when its computation failed — the rest of the response is
	// unaffected.
	Envelope *workflow.StateEnvelope `json:"envelope,omitempty"`
}

// overrideRecipeSteer asks steer once per service the override replaced
// whose every process finished — a failed or canceled change landed nothing
// — and keeps what it said.
func overrideRecipeSteer(ctx context.Context, steer GroupRecipeSteer, result *ops.ImportResult) []string {
	var lines, asked []string
	for _, p := range result.Processes {
		if p.Service == "" || slices.Contains(asked, p.Service) {
			continue
		}
		asked = append(asked, p.Service)
		landed := !slices.ContainsFunc(result.Processes, func(q ops.ImportProcessOutput) bool {
			return q.Service == p.Service && ops.ProcessOutcomeOf(q.Status) != ops.ProcessFinished
		})
		if !landed {
			continue
		}
		if line := steer(ctx, p.Service); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}
