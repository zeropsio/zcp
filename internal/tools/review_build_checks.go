package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/topology"
)

// previewCheckRunner runs one declared check in a container of pool's own
// (ops.RunPoolCheck).
type previewCheckRunner func(ctx context.Context, pool string, source ops.CheckSource, check ops.Check) (ops.CheckRun, error)

// checksDeclarationStep names the check step that reports a declaration
// that does not parse.
const checksDeclarationStep = ops.ChecksPath

// checkRunner is d's runner, else ops.RunPoolCheck on the Mate's pools.
func (r *previewRun) checkRunner() previewCheckRunner {
	if r.d.checks != nil {
		return r.d.checks
	}
	deps := LeaseDepsFor(r.d.client, r.d.rt.ProjectID, r.d.stateDir, ops.NewSwarmFactory(&http.Client{Timeout: ops.LeaseCallTimeout}), nil, r.d.ssh, r.d.rt)
	return func(ctx context.Context, pool string, source ops.CheckSource, check ops.Check) (ops.CheckRun, error) {
		return ops.RunPoolCheck(ctx, deps, pool, source, check)
	}
}

// previewChecks is the verdict of an Accept's declared checks: the part
// whose check failed, with its name and reason, or why no container ran one.
type previewChecks struct {
	part        int
	failed      bool
	name        string
	reason      string
	unavailable string
	err         error
}

// startChecks runs an Accept's declared checks beside its parts' builds: a
// check needs no built part, only the Draft's head merged onto main, so a
// gate's minutes hide in the build's instead of following them. wait answers
// their verdict; stop ends them and waits until they ended.
func (r *previewRun) startChecks(ctx context.Context, parts []previewPart) (wait func() previewChecks, stop func()) {
	ids := make([]hq.PreviewPart, len(parts))
	for i, p := range parts {
		ids[i] = p.result.PreviewPart
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan previewChecks, 1)
	go func() { done <- r.runChecks(ctx, ids) }()
	wait = sync.OnceValue(func() previewChecks { return <-done })
	return wait, func() {
		cancel()
		wait()
	}
}

// runChecks runs the checks each repository of an Accept declares in
// ops.ChecksPath at the built source: each in a container of its dev pool's
// own, one after another, each a step of its part. The first failing check
// ends them with the last line of its output, kept whole for
// zerops_check_log; one that finds no container waits as an unavailable part
// does, and ends them unavailable once its tries are spent. A resumed take
// reruns only the checks whose end it never reported. It reads only parts'
// identities, copied before the parts build beside it.
func (r *previewRun) runChecks(ctx context.Context, parts []hq.PreviewPart) previewChecks {
	run := r.checkRunner()
	for _, repo := range r.repos {
		changed := slices.IndexFunc(parts, func(p hq.PreviewPart) bool {
			return p.Repo == repo.Repo && p.Role == topology.PreviewChanged
		})
		if changed < 0 {
			continue
		}
		source, ok := r.merged[repo.Repo]
		if !ok {
			continue
		}
		opened, err := source.Open(ctx, r.app+"/"+repo.Repo, repo.Main)
		if err != nil {
			return previewChecks{unavailable: fmt.Sprintf("the checks of %s could not be read: %v", repo.Repo, err)}
		}
		_ = opened.Archive.Close()
		checks, err := ops.ParseChecks(opened.ChecksJSON)
		if err != nil {
			return r.failCheck(ctx, parts, changed, checksDeclarationStep, err.Error(), "")
		}
		for _, check := range checks {
			at := slices.IndexFunc(parts, func(p hq.PreviewPart) bool {
				return p.Repo == repo.Repo && p.Role == topology.PreviewChanged && p.Part == r.pools[check.Part]
			})
			if at < 0 {
				return r.failCheck(ctx, parts, changed, check.Name, fmt.Sprintf("check %q runs in %s, no dev pool of this repository: checks need a dev pool", check.Name, check.Part), "")
			}
			part := parts[at].Part
			if r.report.checkDone(part, check.Name) {
				continue
			}
			if err := r.report.checkStep(ctx, part, check.Name, previewStarted); err != nil {
				return previewChecks{err: err}
			}
			got, err := r.runCheck(ctx, run, check, ops.CheckSource{Head: repo.Head, Main: repo.Main})
			if err != nil {
				return previewChecks{unavailable: fmt.Sprintf("check %q found no container of %s to run in: %v", check.Name, check.Part, err)}
			}
			if !got.Passed {
				return r.failCheck(ctx, parts, at, check.Name, got.Reason, got.Output)
			}
			if err := r.report.checkStep(ctx, part, check.Name, previewPassed); err != nil {
				return previewChecks{err: err}
			}
		}
	}
	return previewChecks{}
}

// runCheck runs check, waiting out a pool that has no container for it, or
// another failure to run it, on the unavailable retry clock.
func (r *previewRun) runCheck(ctx context.Context, run previewCheckRunner, check ops.Check, source ops.CheckSource) (ops.CheckRun, error) {
	for {
		got, err := run(ctx, check.Part, source, check)
		if err == nil {
			return got, nil
		}
		if r.report.log != nil {
			r.report.log(fmt.Sprintf("check %q did not run: %v", check.Name, err))
		}
		retry, waitErr := r.report.unavailableWait(ctx)
		if waitErr != nil {
			return ops.CheckRun{}, errors.Join(err, waitErr)
		}
		if !retry {
			return ops.CheckRun{}, err
		}
	}
}

// failCheck ends the check name of parts[at] failed for reason, keeping
// output for zerops_check_log, and answers the failed verdict.
func (r *previewRun) failCheck(ctx context.Context, parts []hq.PreviewPart, at int, name, reason, output string) previewChecks {
	part := parts[at].Part
	if err := r.report.checkStep(ctx, part, name, previewStarted); err != nil {
		return previewChecks{err: err}
	}
	if err := r.report.checkStep(ctx, part, name, reviewOutcomeFailed); err != nil {
		return previewChecks{err: err}
	}
	if err := keepCheckOutput(r.d.stateDir, r.work.build.ID, part, name, output); err != nil && r.report.log != nil {
		r.report.log(fmt.Sprintf("keep the output of check %q: %v", name, err))
	}
	return previewChecks{part: at, failed: true, name: name, reason: reason}
}

// applyChecks writes the checks' verdict into the build: a failed check fails
// its part at phase check, unless its build failed it first, and the build;
// checks that found no container leave a passed build unavailable.
func applyChecks(v previewChecks, parts []previewPart, result *hq.PreviewBuildFinish) error {
	switch {
	case v.err != nil:
		return v.err
	case v.failed:
		part, reason := &parts[v.part], v.reason
		if part.result.Outcome != reviewOutcomeFailed {
			part.state = partFailed
			part.result.Outcome, part.result.Phase, part.result.Reason = reviewOutcomeFailed, hq.PreviewPhaseCheck, reason
		}
		result.Outcome = hq.PreviewBuildFailed
	case v.unavailable != "" && result.Outcome == hq.PreviewBuildPassed:
		result.Outcome, result.Reason = hq.PreviewBuildUnavailable, v.unavailable
	}
	return nil
}

// checkOutputDir holds the output of the last build's failed check.
const checkOutputDir = "check-output"

// checkOutput is a failed check's kept output.
type checkOutput struct {
	Build  string `json:"build"`
	Part   string `json:"part"`
	Name   string `json:"name"`
	Output string `json:"output"`
}

// keepCheckOutput keeps one failed check's output in stateDir, replacing an
// earlier build's: zerops_check_log reads the failure the card shows.
func keepCheckOutput(stateDir, build, part, name, output string) error {
	dir := filepath.Join(stateDir, checkOutputDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("make %s: %w", dir, err)
	}
	body, err := json.Marshal(checkOutput{Build: build, Part: part, Name: name, Output: output})
	if err != nil {
		return fmt.Errorf("encode the output: %w", err)
	}
	path := filepath.Join(dir, "last.json")
	if err := os.WriteFile(path+".tmp", body, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// readCheckOutput is the kept output of build's failed check of part.
func readCheckOutput(stateDir, build, part string) (checkOutput, bool) {
	body, err := os.ReadFile(filepath.Join(stateDir, checkOutputDir, "last.json"))
	if err != nil {
		return checkOutput{}, false
	}
	var kept checkOutput
	if json.Unmarshal(body, &kept) != nil || kept.Build != build || kept.Part != part {
		return checkOutput{}, false
	}
	return kept, true
}
