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

// runChecks runs the checks each repository of an Accept declares in
// ops.ChecksPath at the built source, after its parts passed: each in a
// container of its dev pool's own, one after another, each a step of its
// part. The first failing check fails its part at phase check with the last
// line of its output, kept whole for zerops_check_log; one that finds no
// container waits as an unavailable part does, and ends the build
// unavailable once its tries are spent. A resumed take reruns only the
// checks whose end it never reported.
func (r *previewRun) runChecks(ctx context.Context, parts []previewPart, result *hq.PreviewBuildFinish) error {
	run := r.checkRunner()
	for _, repo := range r.repos {
		changed := slices.IndexFunc(parts, func(p previewPart) bool {
			return p.result.Repo == repo.Repo && p.result.Role == topology.PreviewChanged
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
			result.Outcome, result.Reason = hq.PreviewBuildUnavailable, fmt.Sprintf("the checks of %s could not be read: %v", repo.Repo, err)
			return nil
		}
		_ = opened.Archive.Close()
		checks, err := ops.ParseChecks(opened.ChecksJSON)
		if err != nil {
			return r.failCheck(ctx, &parts[changed], checksDeclarationStep, err.Error(), "", result)
		}
		for _, check := range checks {
			at := slices.IndexFunc(parts, func(p previewPart) bool {
				return p.result.Repo == repo.Repo && p.result.Role == topology.PreviewChanged && p.result.Part == r.pools[check.Part]
			})
			if at < 0 {
				return r.failCheck(ctx, &parts[changed], check.Name, fmt.Sprintf("check %q runs in %s, no dev pool of this repository: checks need a dev pool", check.Name, check.Part), "", result)
			}
			part := &parts[at]
			if r.report.checkDone(part.result.Part, check.Name) {
				continue
			}
			if err := r.report.checkStep(ctx, part.result.Part, check.Name, previewStarted); err != nil {
				return err
			}
			got, err := r.runCheck(ctx, run, check, ops.CheckSource{Head: repo.Head, Main: repo.Main})
			if err != nil {
				result.Outcome, result.Reason = hq.PreviewBuildUnavailable, fmt.Sprintf("check %q found no container of %s to run in: %v", check.Name, check.Part, err)
				return nil
			}
			if !got.Passed {
				return r.failCheck(ctx, part, check.Name, got.Reason, got.Output, result)
			}
			if err := r.report.checkStep(ctx, part.result.Part, check.Name, previewPassed); err != nil {
				return err
			}
		}
	}
	return nil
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

// failCheck ends part's check name failed for reason and fails the build
// with it, keeping output for zerops_check_log.
func (r *previewRun) failCheck(ctx context.Context, part *previewPart, name, reason, output string, result *hq.PreviewBuildFinish) error {
	if err := r.report.checkStep(ctx, part.result.Part, name, previewStarted); err != nil {
		return err
	}
	if err := r.report.checkStep(ctx, part.result.Part, name, reviewOutcomeFailed); err != nil {
		return err
	}
	if err := keepCheckOutput(r.d.stateDir, r.work.build.ID, part.result.Part, name, output); err != nil && r.report.log != nil {
		r.report.log(fmt.Sprintf("keep the output of check %q: %v", name, err))
	}
	part.state = partFailed
	part.result.Outcome, part.result.Phase, part.result.Reason = reviewOutcomeFailed, hq.PreviewPhaseCheck, reason
	result.Outcome = hq.PreviewBuildFailed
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
