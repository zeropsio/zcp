package ops

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/deployend"
	"github.com/zeropsio/zcp/internal/platform"
)

// DeployBatchTarget is one entry in a batched deploy — names the source and
// target service plus the zerops.yaml setup block. Each target is deployed
// independently in its own goroutine inside DeployBatchSSH. v8.94 §5.9.
// DeploySSH derives -g / --no-git internally from source/target equality,
// so there's no includeGit knob here.
type DeployBatchTarget struct {
	SourceService string `json:"sourceService,omitempty"`
	TargetService string `json:"targetService"`
	Setup         string `json:"setup,omitempty"`
	WorkingDir    string `json:"workingDir,omitempty"`
	// SHA, when set, deploys that commit of the source's repository exactly
	// (DeploySSH's deploy-from-commit, docs/spec-workflows.md §4.9) instead
	// of its working tree — zerops_deploy's sha, per target: refused on a
	// self-deploy, resolved with `git rev-parse` in the source.
	SHA string `json:"sha,omitempty" jsonschema:"Deploy this commit of the source instead of its working tree, as zerops_deploy's sha; origin/main from a lease ships main as the lease last fetched it."`
	// ConfigFile is the config file pre-flight read from the source's repo
	// (zerops.yaml or zerops.yml); the target's failure classification
	// names it. Not an input either.
	ConfigFile string `json:"-"`
	// Prepare readies the target of a Mate's deploy (PrepareDeploy).
	Prepare bool `json:"-"`
	// Stage marks the target as a Mate's stage.
	Stage bool `json:"-"`
}

// DeployBatchEntryResult is the outcome for one target inside a batch. The
// Result pointer carries the same DeployResult shape a single zerops_deploy
// call would have produced; Error is set when the kickoff itself failed
// before the platform could return a build ID, beside the rest of the
// failure as a single zerops_deploy would carry it: its code, suggestion,
// diagnostic (zcli's whole output) and class (platform.ClassOf). Err is the
// failure itself, for in-process readers.
type DeployBatchEntryResult struct {
	Target          DeployBatchTarget   `json:"target"`
	Result          *DeployResult       `json:"result,omitempty"`
	Error           string              `json:"error,omitempty"`
	ErrorCode       string              `json:"errorCode,omitempty"`
	ErrorSuggestion string              `json:"errorSuggestion,omitempty"`
	ErrorDiagnostic string              `json:"errorDiagnostic,omitempty"`
	ErrorClass      platform.ErrorClass `json:"errorClass,omitempty"`
	Err             error               `json:"-"`
	// End is how the deploy of an entry without a Result ended; a Result has its own.
	End       deployend.End `json:"end,omitzero"`
	StartedAt string        `json:"startedAt"`
	EndedAt   string        `json:"endedAt"`
}

// failed sets the entry's failure from err.
func (e *DeployBatchEntryResult) failed(err error) {
	e.Err = err
	e.End = deployend.NotSent(e.Target.TargetService, "", err.Error(), "", time.Now())
	e.Error = err.Error()
	e.ErrorClass = platform.ClassOf(err)
	var pe *platform.PlatformError
	if errors.As(err, &pe) {
		e.ErrorCode = pe.Code
		e.ErrorSuggestion = pe.Suggestion
		e.ErrorDiagnostic = pe.Diagnostic
	}
}

// DeployBatchResult aggregates per-target outcomes for a zerops_deploy_batch
// call. Summary counts the entries by how they ended ("1 deployed, 1 still
// building").
type DeployBatchResult struct {
	BatchID   string                   `json:"batchId"`
	Entries   []DeployBatchEntryResult `json:"entries"`
	Succeeded int                      `json:"succeeded"`
	// Failed counts the entries that ended without their version up, Open those
	// whose end zcp did not see.
	Failed    int     `json:"failed"`
	Open      int     `json:"open,omitempty"`
	Summary   string  `json:"summary"`
	DurationS float64 `json:"durationSeconds"`
}

// DeployBatchSSH deploys each target in its own goroutine and blocks until
// all return. Closes the MCP STDIO serialization penalty v23 discovered: an
// agent calling zerops_deploy three times in parallel causes two to return
// "Not connected" mid-build because the channel is busy. Batch keeps the
// parallelism server-side behind a single MCP call.
//
// Failure semantics: per-target failures do NOT cancel sibling deploys —
// each target runs to completion independently. A target whose kickoff
// errors records the error in its entry and the batch continues. The
// aggregate summary counts the entries by how they ended so the agent can apply
// targeted fixes to specific failing targets rather than rolling back the
// whole cluster.
//
// Each entry deploys through DeploySSHFromListing over stateDir and services
// (the caller's one listing of the project's services; nil: each entry lists
// them): a source that is the alias of a lease zcp holds a record for pushes
// from inside that pool container (docs/spec-workflows.md §8 DP-1), and an
// entry whose target is a pool reports that it reaches only containers the
// pool creates later (DP-7).
//
// Platform-layer safety: the platform.Client is a thin HTTP wrapper safe
// for concurrent calls. Deploy fan-out is safe across distinct SOURCE
// containers; entries sharing a source serialize inside DeploySSH on a
// per-source git lock (keyed on a lease's alias) because each source
// container has one shared /var/www/.git tree. The lock covers only the git
// round trips and zcli's archive and upload; the wait on each build and
// pollBuild run outside it, so stages fed from one dev service build in
// parallel.
// RecordDeployAttempt is protected by workSessionMu in the workflow layer.
func DeployBatchSSH(
	ctx context.Context,
	client platform.Client,
	projectID string,
	sshDeployer SSHDeployer, leaseGit LeaseGitFor,
	authInfo auth.Info,
	stateDir string,
	services []platform.ServiceStack,
	targets []DeployBatchTarget,
	onProgress ProgressCallback,
	pollBuild func(context.Context, *DeployResult, ProgressCallback),
) *DeployBatchResult {
	startedAt := time.Now()
	batchID := fmt.Sprintf("batch-%d", startedAt.UnixNano())

	if len(targets) == 0 {
		return &DeployBatchResult{
			BatchID: batchID,
			Summary: "no targets",
		}
	}

	entries := make([]DeployBatchEntryResult, len(targets))
	var wg sync.WaitGroup
	together := newHandGroup(len(targets))
	for i, t := range targets {
		wg.Add(1)
		ctx, ended := together.part(ctx, i)
		go func(idx int, tgt DeployBatchTarget) {
			defer wg.Done()
			defer ended()
			entry := DeployBatchEntryResult{
				Target:    tgt,
				StartedAt: time.Now().UTC().Format(time.RFC3339),
			}
			defer func() {
				entry.EndedAt = time.Now().UTC().Format(time.RFC3339)
				entries[idx] = entry
			}()
			if tgt.Prepare {
				var target *platform.ServiceStack
				var err error
				if services == nil {
					target, err = LookupService(ctx, client, projectID, tgt.TargetService)
				} else {
					target, err = FindService(services, tgt.TargetService)
				}
				if err != nil {
					entry.failed(fmt.Errorf("resolve the deploy target: %w", err))
					return
				}
				if err := PrepareDeploy(ctx, client, projectID, target, tgt.Stage); err != nil {
					entry.failed(err)
					return
				}
			}

			result, err := DeploySSHFromListing(
				ctx, client, projectID, sshDeployer, leaseGit, authInfo, stateDir, services,
				tgt.SourceService, tgt.TargetService, tgt.Setup, tgt.WorkingDir, tgt.SHA,
			)
			if err != nil {
				entry.failed(err)
				return
			}
			if pollBuild != nil {
				pollBuild(ctx, result, onProgress)
			}
			entry.Result = result
		}(i, t)
	}
	wg.Wait()

	out := &DeployBatchResult{
		BatchID: batchID,
		Entries: entries,
	}
	ends := make([]deployend.End, 0, len(entries))
	for _, e := range entries {
		end := e.End
		if e.Result != nil {
			end = e.Result.End
		}
		ends = append(ends, end)
		switch {
		case end.Deployed():
			out.Succeeded++
		case end.Open():
			out.Open++
		default:
			out.Failed++
		}
	}
	out.DurationS = time.Since(startedAt).Seconds()
	out.Summary = deployend.Tally(ends)
	return out
}
