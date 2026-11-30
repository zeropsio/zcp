package ops

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// VersionRunRecord binds a request to its run for replay, including after it ends.
type VersionRunRecord struct {
	Run     topology.VersionRun `json:"run"`
	Request string              `json:"request"`
	// Places carries the Swarm receipts. Only Run is projected outside ops.
	Places []leaseRecord `json:"places,omitempty"`
}

type VersionRunEvent uint8

const (
	// The run verb owns admission, placement, checkout and install.
	VersionRunAdmitted VersionRunEvent = iota + 1
	VersionRunPlaced
	VersionRunCheckedOut
	VersionRunInstalled
	// The dev servers' start result owns the move to running. A failed step
	// of the run can end it at any start phase.
	VersionRunServersStarted
	VersionRunStartFailed
	// The stop operation owns this event, including a stop during replacement.
	// It ends startup before the stop operation hands back the places.
	VersionRunStopped
)

// AdvanceVersionRun applies one lifecycle event. Stale events leave the
// record untouched, including a start result that arrives after a stop.
func AdvanceVersionRun(run topology.VersionRun, event VersionRunEvent, reason string) (topology.VersionRun, bool) {
	state, phase := run.State, run.Phase
	starting := state == topology.VersionRunStarting
	var allowed bool
	switch event {
	case VersionRunAdmitted:
		allowed = state == ""
		state, phase = topology.VersionRunStarting, topology.VersionRunPlace
	case VersionRunPlaced:
		allowed = starting && phase == topology.VersionRunPlace
		phase = topology.VersionRunCheckout
	case VersionRunCheckedOut:
		allowed = starting && phase == topology.VersionRunCheckout
		phase = topology.VersionRunInstall
	case VersionRunInstalled:
		allowed = starting && phase == topology.VersionRunInstall
		phase = topology.VersionRunStart
	case VersionRunServersStarted:
		allowed = starting && phase == topology.VersionRunStart
		state = topology.VersionRunRunning
	case VersionRunStartFailed:
		allowed = starting
		state = topology.VersionRunFailed
	case VersionRunStopped:
		allowed = versionRunActive(run)
		state = topology.VersionRunStopped
	}
	if !allowed {
		return run, false
	}
	run.State, run.Phase = state, phase
	if state == topology.VersionRunFailed {
		run.Reason = reason
	}
	return run, true
}

func versionRunActive(run topology.VersionRun) bool {
	return run.State == topology.VersionRunStarting || run.State == topology.VersionRunRunning
}

type VersionRunStart struct {
	Target           VersionRunTarget
	Person, Origin   string
	Request, Replace string
	Change, Version  int
}

type VersionRunDeps struct {
	LeaseDeps
	StatusPath string
	// OpenTree reads the kept ref in the selected repository and the pools
	// its dev-server declaration names.
	OpenTree func(context.Context, VersionRunTarget) (VersionRunSource, error)
}

type VersionRunRefusalError struct {
	Code       string           `json:"code"`
	Message    string           `json:"message"`
	Suggestion string           `json:"suggestion"`
	RunID      string           `json:"run,omitempty"`
	Pools      []VersionRunPool `json:"pools,omitempty"`
}

func (e *VersionRunRefusalError) Error() string { return e.Message }

type VersionRunCheck struct {
	Snapshot        *hq.PreviewBuildSnapshot `json:"snapshot"`
	Pools           []VersionRunPool         `json:"pools"`
	LockfileDiffers bool                     `json:"lockfileDiffers"`
}

// CheckVersionRun uses only reads, including when a pool's bearer is missing.
func CheckVersionRun(ctx context.Context, d VersionRunDeps, target VersionRunTarget, snapshot func(context.Context) (*hq.PreviewBuildSnapshot, error)) (VersionRunCheck, error) {
	src, err := d.OpenTree(ctx, target)
	if err != nil {
		return VersionRunCheck{}, fmt.Errorf("read accepted version: %w", err)
	}
	defer src.close()
	members, err := resolveVersionRunPools(ctx, d.LeaseDeps, src.Pools)
	if err != nil {
		return VersionRunCheck{}, fmt.Errorf("resolve run pools: %w", err)
	}
	pools, err := versionRunPools(ctx, d.LeaseDeps, members)
	if err != nil {
		return VersionRunCheck{}, fmt.Errorf("read run pool occupancy: %w", err)
	}
	digest, differs := versionRunImageLockfiles(ctx, d.LeaseDeps, src, members)
	today, err := snapshot(ctx)
	if err != nil {
		return VersionRunCheck{}, fmt.Errorf("read current environment: %w", err)
	}
	today.LockfileDigest = digest
	return VersionRunCheck{Snapshot: today, Pools: pools, LockfileDiffers: differs}, nil
}

// LaunchVersionRun records the request before the first acquire. A repeat
// reads that record even if the original command is still placing or starting.
func LaunchVersionRun(ctx context.Context, d VersionRunDeps, in VersionRunStart, reserveBy time.Time) (*topology.VersionRun, error) {
	d.reserveBy = reserveBy
	startCtx, cancel := d.reservationStartContext(ctx)
	defer cancel()
	// An archive's stop by origin waits until this launch has recorded its
	// run or ended, so it stops a run its chat started during preflight.
	unlockOrigin, err := lockVersionRunOrigin(startCtx, d.StateDir, in.Origin)
	if err != nil {
		return nil, versionRunAdmissionError(startCtx, err)
	}
	placement, answer, err := preflightVersionRun(startCtx, d, in)
	unlockOrigin()
	if err != nil || placement.id == "" {
		return answer, err
	}
	defer placement.src.close()
	defer placement.launch()
	rec, err := placeVersionRun(ctx, startCtx, d, placement)
	if err != nil {
		return nil, err
	}
	rec, err = startVersionRun(ctx, d, rec, placement.src)
	if err != nil {
		return nil, err
	}
	return &rec.Run, nil
}

func preflightVersionRun(startCtx context.Context, d VersionRunDeps, in VersionRunStart) (versionRunPlacement, *topology.VersionRun, error) {
	req := VersionRunRequest{Person: in.Person, Request: in.Request, Replace: in.Replace}
	records, err := readVersionRuns(d.StateDir)
	if err != nil {
		return versionRunPlacement{}, nil, fmt.Errorf("read version runs: %w", err)
	}
	if answer, done, err := versionRunEarly(req, records); done {
		return versionRunPlacement{}, answer, err
	}
	src, sourceErr := d.OpenTree(startCtx, in.Target)
	placement, answer, err := admitVersionRun(startCtx, d, in, req, src, sourceErr)
	if err != nil || placement.id == "" {
		src.close()
		return versionRunPlacement{}, answer, err
	}
	placement.src = src
	return placement, nil, nil
}

// StopVersionRun pins the decision to one ID before locking it. In particular,
// a stop on a stale ID can never act on a replacement.
func StopVersionRun(ctx context.Context, d VersionRunDeps, req VersionRunRequest) (*topology.VersionRun, error) {
	if req.StopOrigin != "" {
		unlock, err := lockVersionRunOrigin(ctx, d.StateDir, req.StopOrigin)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	records, err := readVersionRuns(d.StateDir)
	if err != nil {
		return nil, fmt.Errorf("read version runs: %w", err)
	}
	decision := DecideVersionRun(req, records, nil)
	if decision.Action == VersionRunStop {
		return stopVersionRun(ctx, d, decision.RunID)
	}
	if decision.Action == VersionRunReturn {
		return &versionRunByID(records, decision.RunID).Run, nil
	}
	return nil, nil //nolint:nilnil // no matching run is a successful JSON null
}

type versionRunPlacement struct {
	id      string
	members []*groupMember
	src     VersionRunSource
	launch  func()
}

func admitVersionRun(startCtx context.Context, d VersionRunDeps, in VersionRunStart, req VersionRunRequest, src VersionRunSource, sourceErr error) (versionRunPlacement, *topology.VersionRun, error) {
	requestKey := fmt.Sprintf("request-%x", sha256.Sum256([]byte(in.Request)))
	unlockRequest, err := lockVersionRun(startCtx, d.StateDir, requestKey)
	if err != nil {
		return versionRunPlacement{}, nil, versionRunAdmissionError(startCtx, err)
	}
	defer unlockRequest()
	key := fmt.Sprintf("person-%x", sha256.Sum256([]byte(in.Person)))
	unlockPerson, err := lockVersionRun(startCtx, d.StateDir, key)
	if err != nil {
		return versionRunPlacement{}, nil, versionRunAdmissionError(startCtx, err)
	}
	defer unlockPerson()
	records, err := readVersionRuns(d.StateDir)
	if err != nil {
		return versionRunPlacement{}, nil, fmt.Errorf("read version runs: %w", err)
	}
	if answer, done, err := versionRunEarly(req, records); done {
		return versionRunPlacement{}, answer, err
	}
	if sourceErr != nil {
		var refusal *VersionRunRefusalError
		if errors.As(sourceErr, &refusal) {
			return versionRunPlacement{}, nil, refusal
		}
		return versionRunPlacement{}, failedVersionRunPreflight(in, "Could not read the accepted tree from Git. Check the repository connection."), nil
	}
	members, err := resolveVersionRunPools(startCtx, d.LeaseDeps, src.Pools)
	if err != nil {
		if platform.ClassOf(err) == platform.ClassRefused {
			return versionRunPlacement{}, nil, err
		}
		return versionRunPlacement{}, failedVersionRunPreflight(in, "Could not read the version's dev pools. Check the project connection."), nil
	}
	// Only version admissions share these keys. Swarm arbitrates the
	// reservation itself, including competition from working copies.
	unlockPools, err := lockLeaseKeys(startCtx, d.StateDir, "", "version run admission", src.Pools)
	if err != nil {
		return versionRunPlacement{}, nil, versionRunAdmissionError(startCtx, err)
	}
	pools, err := versionRunPools(startCtx, d.LeaseDeps, members)
	if err != nil {
		unlockPools()
		return versionRunPlacement{}, failedVersionRunPreflight(in, "Could not read the dev pool's places. Check that the pool is running."), nil
	}
	decision := DecideVersionRun(req, records, pools)
	unlockPools()
	if decision.Action == VersionRunRefuse {
		return versionRunPlacement{}, nil, versionRunDenial(decision)
	}
	if err := startCtx.Err(); err != nil {
		return versionRunPlacement{}, nil, versionRunAdmissionError(startCtx, err)
	}
	if decision.Action == VersionRunReplace {
		if _, err := stopVersionRun(startCtx, d, decision.RunID); err != nil {
			return versionRunPlacement{}, nil, fmt.Errorf("stop the run being replaced: %w", err)
		}
	}
	rec := newVersionRun(in)
	launch, err := lockVersionRunLaunch(startCtx, d.StateDir, rec.Run.ID)
	if err != nil {
		return versionRunPlacement{}, nil, versionRunAdmissionError(startCtx, err)
	}
	if err := createVersionRun(d, rec); err != nil {
		launch()
		return versionRunPlacement{}, nil, fmt.Errorf("record the run before reserving: %w", err)
	}
	return versionRunPlacement{id: rec.Run.ID, members: members, launch: launch}, nil, nil
}

func placeVersionRun(ctx, startCtx context.Context, d VersionRunDeps, placement versionRunPlacement) (*VersionRunRecord, error) {
	id := placement.id
	if full, err := reserveVersionRunPlaces(startCtx, d, placement); err != nil {
		rec, failure := finishVersionRunFailure(ctx, d, id, err)
		if failure == nil && rec.Run.State == topology.VersionRunFailed && len(full) > 0 && len(rec.Places) == 0 {
			if occupied, readErr := versionRunPools(ctx, d.LeaseDeps, full); readErr == nil {
				// A refusal leaves no run, as one before admission does: the
				// same request may try again.
				if err := dropVersionRun(d, id); err != nil {
					return nil, err
				}
				return nil, versionRunDenial(VersionRunDecision{Code: PoolFullCode, Full: occupied})
			}
		}
		return rec, failure
	}
	rec, err := updateVersionRun(d, id, true, func(current *VersionRunRecord) bool {
		next, allowed := AdvanceVersionRun(current.Run, VersionRunPlaced, "")
		if !allowed {
			return false
		}
		slices.SortFunc(current.Places, func(a, b leaseRecord) int { return strings.Compare(a.PoolHostname, b.PoolHostname) })
		next.Parts = versionRunPlaceAliases(current.Places)
		current.Run = next
		return true
	})
	if err != nil {
		return finishVersionRunFailure(ctx, d, id, err)
	}
	return rec, nil
}

func versionRunEarly(req VersionRunRequest, records []VersionRunRecord) (*topology.VersionRun, bool, error) {
	decision := DecideVersionRun(req, records, nil)
	if decision.Action == VersionRunReturn {
		return &versionRunByID(records, decision.RunID).Run, true, nil
	}
	if decision.Action == VersionRunRefuse {
		return nil, true, versionRunDenial(decision)
	}
	return nil, false, nil
}

func versionRunDenial(d VersionRunDecision) *VersionRunRefusalError {
	switch d.Code {
	case RunExistsCode:
		return &VersionRunRefusalError{Code: d.Code, RunID: d.RunID, Message: "You already have a version running on this Mate.",
			Suggestion: "Stop it first or replace that run."}
	case PoolFullCode:
		return &VersionRunRefusalError{Code: d.Code, Pools: d.Full, Message: "The requested dev pools have no free places.",
			Suggestion: "Free a place in each full pool before starting the version."}
	default:
		return &VersionRunRefusalError{Code: d.Code, Message: "That request ID already belongs to another person.",
			Suggestion: "Use a new request ID to start a run."}
	}
}

func versionRunAdmissionError(ctx context.Context, err error) error {
	if reservationStartEnded(ctx) {
		return &VersionRunRefusalError{Code: platform.ErrAPITimeout, Message: "The run's reservation could not start in time.",
			Suggestion: "Try Run this version again."}
	}
	return err
}

func newVersionRun(in VersionRunStart) VersionRunRecord {
	run, _ := AdvanceVersionRun(topology.VersionRun{
		ID: rand.Text(), Person: in.Person, Change: in.Change, Version: in.Version, Origin: in.Origin,
		Commit: in.Target.Tree, Parts: []topology.VersionRunPart{},
	}, VersionRunAdmitted, "")
	return VersionRunRecord{Run: run, Request: in.Request}
}

// failedVersionRunPreflight answers a launch that failed before admission.
// It reserved nothing, so no row records it: a retry of the request tries
// again.
func failedVersionRunPreflight(in VersionRunStart, reason string) *topology.VersionRun {
	rec := newVersionRun(in)
	rec.Run, _ = AdvanceVersionRun(rec.Run, VersionRunStartFailed, reason)
	return &rec.Run
}

func reserveVersionRunPlaces(ctx context.Context, d VersionRunDeps, placement versionRunPlacement) ([]*groupMember, error) {
	runMembers(placement.members, func(m *groupMember) {
		m.err = reserveVersionRunPlace(ctx, d, placement.id, m)
	})
	var reasons []error
	var full []*groupMember
	for _, m := range placement.members {
		if m.err != nil {
			reasons = append(reasons, m.err)
			var refusal *VersionRunRefusalError
			if errors.As(m.err, &refusal) && refusal.Code == PoolFullCode {
				full = append(full, m)
			}
		}
	}
	if len(full) != len(reasons) {
		full = nil
	}
	return full, errors.Join(reasons...)
}

func reserveVersionRunPlace(ctx context.Context, d VersionRunDeps, id string, m *groupMember) error {
	rec, err := readVersionRun(d.StateDir, id)
	if err != nil {
		return fmt.Errorf("read run before reserving %s: %w", m.pool, err)
	}
	if !versionRunActive(rec.Run) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return versionRunAdmissionError(ctx, err)
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), LeaseCallTimeout)
	if err := d.holdPoolMemoryToAcquire(callCtx, m.rp); err != nil {
		cancel()
		return err
	}
	got, err := m.rp.api.Acquire(callCtx, platform.SwarmAcquireRequest{Start: true, Clean: true})
	cancel()
	if err == nil && (got.Container.ID == "" || got.Lease.Secret() == "") {
		err = errors.New("the reservation reply had no container or lease")
	}
	if err != nil {
		return versionRunAcquireError(m.pool, err)
	}
	place := receivedPlace(m.rp, got)
	rec, err = updateVersionRun(d, id, false, func(current *VersionRunRecord) bool {
		current.Places = append(current.Places, place)
		return true
	})
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), versionRunReleaseBudget)
		defer cancel()
		return errors.Join(err, returnVersionRunPlace(cleanup, d.LeaseDeps, place))
	}
	if !versionRunActive(rec.Run) {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), versionRunReleaseBudget)
		defer cancel()
		if _, err := releaseVersionRun(cleanup, d, id, m.pool); err != nil {
			return fmt.Errorf("return late reservation in %s: %w", m.pool, err)
		}
		return nil
	}
	if !isLeaseAliasShape(place.alias()) || platform.ValidateContainerHostname(place.ContainerHostname) != nil {
		return fmt.Errorf("pool %s returned an invalid place identity", m.pool)
	}
	return nil
}

func versionRunPlaceAliases(places []leaseRecord) []topology.VersionRunPart {
	parts := make([]topology.VersionRunPart, 0, len(places))
	for _, place := range places {
		parts = append(parts, topology.VersionRunPart{Pool: place.PoolHostname, Alias: place.alias()})
	}
	return parts
}

func versionRunAcquireError(pool string, err error) error {
	var reply *platform.SwarmError
	if errors.As(err, &reply) && reply.Status < 500 {
		if reply.Reason == platform.SwarmReasonAllReserved {
			return &VersionRunRefusalError{Code: PoolFullCode, Message: fmt.Sprintf("Pool %s has no free place.", pool)}
		}
		return fmt.Errorf("pool %s refused the reservation. Check the pool's status before starting a new run", pool)
	}
	return fmt.Errorf("pool %s did not confirm its reservation and a place may be held as unknown-holder until a pool admin releases it", pool)
}

func startVersionRun(ctx context.Context, d VersionRunDeps, rec *VersionRunRecord, src VersionRunSource) (*VersionRunRecord, error) {
	steps := []struct {
		event VersionRunEvent
		do    func(context.Context, VersionRunDeps, *VersionRunRecord, VersionRunSource) error
	}{
		{VersionRunCheckedOut, checkoutVersionRun},
		{VersionRunInstalled, installVersionRun},
		{VersionRunServersStarted, serveVersionRun},
	}
	id := rec.Run.ID
	for _, step := range steps {
		if _, allowed := AdvanceVersionRun(rec.Run, step.event, ""); !allowed {
			return rec, nil
		}
		completed := rec
		if stepErr := step.do(ctx, d, completed, src); stepErr != nil {
			return finishVersionRunFailure(ctx, d, id, stepErr)
		}
		updated, err := updateVersionRun(d, id, true, func(current *VersionRunRecord) bool {
			next, allowed := AdvanceVersionRun(current.Run, step.event, "")
			if !allowed {
				return false
			}
			next.Parts = completed.Run.Parts
			current.Run, current.Places = next, completed.Places
			return true
		})
		if err != nil {
			return finishVersionRunFailure(ctx, d, id, err)
		}
		rec = updated
	}
	return rec, nil
}

func finishVersionRunFailure(ctx context.Context, d VersionRunDeps, id string, stepErr error) (*VersionRunRecord, error) {
	reason := strings.ReplaceAll(stepErr.Error(), "\n", " ")
	failed := false
	rec, err := updateVersionRun(d, id, true, func(current *VersionRunRecord) bool {
		failed = endVersionRun(current, VersionRunStartFailed, reason)
		if !failed && current.Run.State == topology.VersionRunStopped && current.Run.Phase == topology.VersionRunPlace {
			// A reservation can outlive Stop. Preserve a lost-reply or
			// hand-back warning on the ended run without reviving it.
			current.Run.Reason = reason
			return true
		}
		return failed
	})
	if err != nil || !failed {
		return rec, err
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), versionRunReleaseBudget)
	defer cancel()
	rec, err = releaseVersionRun(cleanup, d, id, "")
	if err == nil {
		return rec, nil
	}
	return updateVersionRun(d, id, true, func(current *VersionRunRecord) bool {
		current.Run.Reason += ". " + err.Error()
		return true
	})
}

func endVersionRun(rec *VersionRunRecord, event VersionRunEvent, reason string) bool {
	next, allowed := AdvanceVersionRun(rec.Run, event, reason)
	if !allowed {
		return false
	}
	if next.Phase == topology.VersionRunPlace {
		next.Parts = versionRunPlaceAliases(rec.Places)
	}
	for i := range next.Parts {
		next.Parts[i].Address = ""
	}
	rec.Run = next
	return true
}

const versionRunReleaseBudget = 150 * time.Second

func stopVersionRun(ctx context.Context, d VersionRunDeps, id string) (*topology.VersionRun, error) {
	rec, err := updateVersionRun(d, id, true, func(current *VersionRunRecord) bool {
		return endVersionRun(current, VersionRunStopped, "")
	})
	if err != nil {
		return nil, fmt.Errorf("record stopped run: %w", err)
	}
	if len(rec.Places) == 0 {
		return &rec.Run, nil
	}
	ended, err := releaseVersionRun(ctx, d, id, "")
	if err != nil {
		return &rec.Run, err
	}
	return &ended.Run, nil
}

// Only hand-backs wait on each other. Keep receipts recorded until the reset
// answers, and merge their removals with any reservation that answered late.
func releaseVersionRun(ctx context.Context, d VersionRunDeps, id, pool string) (*VersionRunRecord, error) {
	unlock, err := lockVersionRun(ctx, d.StateDir, "return-"+id)
	if err != nil {
		return nil, fmt.Errorf("lock run hand-back: %w", err)
	}
	defer unlock()
	rec, err := readVersionRun(d.StateDir, id)
	if err != nil {
		return nil, fmt.Errorf("read run for hand-back: %w", err)
	}
	released, releaseErr := returnVersionRunPlaces(ctx, d.LeaseDeps, rec.Places, pool)
	if len(released) == 0 {
		return rec, releaseErr
	}
	rec, err = updateVersionRun(d, id, false, func(current *VersionRunRecord) bool {
		current.Places = slices.DeleteFunc(current.Places, func(place leaseRecord) bool {
			return slices.Contains(released, place.PoolHostname)
		})
		return true
	})
	return rec, errors.Join(err, releaseErr)
}

func returnVersionRunPlaces(ctx context.Context, d LeaseDeps, places []leaseRecord, pool string) ([]string, error) {
	type release struct {
		place leaseRecord
		err   error
	}
	attempts := make([]*release, 0, len(places))
	for _, place := range places {
		if pool == "" || place.PoolHostname == pool {
			attempts = append(attempts, &release{place: place})
		}
	}
	runMembers(attempts, func(r *release) { r.err = returnVersionRunPlace(ctx, d, r.place) })
	var released, kept []string
	for _, r := range attempts {
		if r.err != nil {
			kept = append(kept, r.place.alias())
		} else {
			released = append(released, r.place.PoolHostname)
		}
	}
	if len(kept) > 0 {
		return released, fmt.Errorf("use Stop again to return the places still held at %s", strings.Join(kept, ", "))
	}
	return released, nil
}

func returnVersionRunPlace(ctx context.Context, d LeaseDeps, rec leaseRecord) error {
	rp, gone, err := recordPool(ctx, d, rec)
	if err != nil || gone != "" {
		return err
	}
	result, err := releaseReservedPlace(ctx, d, rp, rec, rec.alias(), true)
	if err != nil {
		return fmt.Errorf("reset run place: %w", err)
	}
	if !result.needsDelete {
		return nil
	}
	err = rp.api.Delete(ctx, rec.ContainerID, rec.Lease)
	var sw *platform.SwarmError
	if errors.As(err, &sw) && (sw.Reason == platform.SwarmReasonUnknownLease || sw.Reason == platform.SwarmReasonContainerNotFound) {
		return nil
	}
	if v, held := heldByOtherAsked(ctx, d, rp, rec, err); held && v.own.lost() {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete unresettable run place %s: %w", rec.alias(), err)
	}
	return nil
}

func resolveVersionRunPools(ctx context.Context, d LeaseDeps, pools []string) ([]*groupMember, error) {
	members, err := resolveGroupPools(ctx, d, pools, nil)
	if err != nil {
		return nil, fmt.Errorf("resolve pools for this version: %w", err)
	}
	for _, m := range members {
		if m.missing != nil {
			return nil, m.missing.refusal()
		}
	}
	return members, nil
}

func versionRunPools(ctx context.Context, d LeaseDeps, members []*groupMember) ([]VersionRunPool, error) {
	working, err := readLeaseRecords(d.StateDir)
	if err != nil {
		return nil, fmt.Errorf("read working copies: %w", err)
	}
	runs, err := readVersionRuns(d.StateDir)
	if err != nil {
		return nil, fmt.Errorf("read run places: %w", err)
	}
	pools := make([]VersionRunPool, 0, len(members))
	for _, m := range members {
		limits, err := d.poolLimits(ctx, m.rp)
		if err != nil {
			return nil, fmt.Errorf("read limits of %s: %w", m.pool, err)
		}
		containers, err := d.containers(ctx, m.rp)
		if err != nil {
			return nil, fmt.Errorf("read places in %s: %w", m.pool, err)
		}
		pool := VersionRunPool{Pool: m.pool, Capacity: min(limits.MaximumContainerCount, devsup.PoolContainerCeiling), Holders: []VersionRunHolder{}}
		for _, c := range containers {
			switch {
			case leasedContainer(c):
				pool.Holders = append(pool.Holders, versionRunHolder(m.rp, c, working, runs))
			case stuckContainer(c):
				pool.Holders = append(pool.Holders, VersionRunHolder{Kind: "unavailable", Alias: fmt.Sprintf("%s-%d", m.pool, c.Number)})
			}
		}
		pool.Free = max(0, pool.Capacity-len(pool.Holders))
		pools = append(pools, pool)
	}
	return pools, nil
}

const poolHolderRun = "run"

func versionRunHolder(pool *resolvedPool, c platform.SwarmContainer, working []leaseRecord, runs []VersionRunRecord) VersionRunHolder {
	matches := func(place leaseRecord) bool { return place.PoolServiceID == pool.svc.ID && place.ContainerID == c.ID }
	for _, place := range working {
		if matches(place) {
			kind := "draft"
			if place.HolderID != "" {
				kind = "crew"
			}
			return VersionRunHolder{Kind: kind, Alias: place.alias(), Branch: place.Branch}
		}
	}
	for _, run := range runs {
		if i := slices.IndexFunc(run.Places, matches); i >= 0 {
			return VersionRunHolder{Kind: poolHolderRun, Alias: run.Places[i].alias(), RunID: run.Run.ID}
		}
	}
	return VersionRunHolder{Kind: LeaseStateUnknownHolder, Alias: leaseAlias(pool.svc.Name, c.Number)}
}

func versionRunsPath(stateDir string) string { return filepath.Join(stateDir, "version-runs.json") }

func readVersionRuns(stateDir string) ([]VersionRunRecord, error) {
	raw, err := os.ReadFile(versionRunsPath(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read version run records: %w", err)
	}
	var records []VersionRunRecord
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil, fmt.Errorf("decode version run records: %w", err)
	}
	return records, nil
}

func versionRunByID(records []VersionRunRecord, id string) *VersionRunRecord {
	for i := range records {
		if records[i].Run.ID == id {
			return &records[i]
		}
	}
	return nil
}

func readVersionRun(stateDir, id string) (*VersionRunRecord, error) {
	records, err := readVersionRuns(stateDir)
	if err != nil {
		return nil, fmt.Errorf("read records: %w", err)
	}
	if rec := versionRunByID(records, id); rec != nil {
		return rec, nil
	}
	return nil, fmt.Errorf("unknown run %s", id)
}

func lockVersionRunOrigin(ctx context.Context, stateDir, origin string) (func(), error) {
	return lockVersionRun(ctx, stateDir, fmt.Sprintf("origin-%x", sha256.Sum256([]byte(origin))))
}

// lockVersionRunLaunch is held by the process launching run id from before it
// records the run until its launch returns. The kernel drops it when that
// process dies, so a starting run whose lock is free lost its launcher
// (FailOrphanedVersionRuns).
func lockVersionRunLaunch(ctx context.Context, stateDir, id string) (func(), error) {
	return lockVersionRun(ctx, stateDir, "launch-"+id)
}

func lockVersionRun(ctx context.Context, stateDir, key string) (func(), error) {
	dir := filepath.Join(stateDir, leaseLocksDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create version run lock directory: %w", err)
	}
	unlock, err := lockLeaseKey(ctx, filepath.Join(dir, "version-run-"+key+".lock"))
	if err != nil {
		return nil, fmt.Errorf("lock version run: %w", err)
	}
	return unlock, nil
}

func createVersionRun(d VersionRunDeps, rec VersionRunRecord) error {
	return editVersionRuns(d, true, func(records *[]VersionRunRecord) (bool, error) {
		for _, previous := range *records {
			if previous.Request == rec.Request {
				return false, versionRunDenial(VersionRunDecision{Code: platform.ErrInvalidUsage})
			}
		}
		*records = pruneVersionRuns(append([]VersionRunRecord{rec}, *records...))
		return true, nil
	})
}

// pruneVersionRuns bounds the ledger, newest first: it keeps each person's
// latest ended run for replay and stop, and every run that is active or
// still holds places.
func pruneVersionRuns(records []VersionRunRecord) []VersionRunRecord {
	ended := map[string]bool{}
	return slices.DeleteFunc(records, func(rec VersionRunRecord) bool {
		if versionRunActive(rec.Run) || len(rec.Places) > 0 {
			return false
		}
		drop := ended[rec.Run.Person]
		ended[rec.Run.Person] = true
		return drop
	})
}

// dropVersionRun removes a run that ended holding no place.
func dropVersionRun(d VersionRunDeps, id string) error {
	err := editVersionRuns(d, true, func(records *[]VersionRunRecord) (bool, error) {
		before := len(*records)
		*records = slices.DeleteFunc(*records, func(rec VersionRunRecord) bool {
			return rec.Run.ID == id && !versionRunActive(rec.Run) && len(rec.Places) == 0
		})
		return len(*records) != before, nil
	})
	if err != nil {
		return fmt.Errorf("remove the refused run: %w", err)
	}
	return nil
}

// updateVersionRun reads the current row under the same lock that writes it.
// The edit and publication touch local files only.
func updateVersionRun(d VersionRunDeps, id string, publish bool, edit func(*VersionRunRecord) bool) (*VersionRunRecord, error) {
	var rec *VersionRunRecord
	err := editVersionRuns(d, publish, func(records *[]VersionRunRecord) (bool, error) {
		rec = versionRunByID(*records, id)
		if rec == nil {
			return false, fmt.Errorf("unknown run %s", id)
		}
		return edit(rec), nil
	})
	return rec, err
}

func editVersionRuns(d VersionRunDeps, publish bool, edit func(*[]VersionRunRecord) (bool, error)) error {
	file := versionRunsPath(d.StateDir)
	unlock, err := lockLeaseFileWithin(file+".lock", leaseRecordLockWait)
	if err != nil {
		return fmt.Errorf("lock version run records: %w", err)
	}
	defer unlock()
	records, err := readVersionRuns(d.StateDir)
	if err != nil {
		return fmt.Errorf("read version run records: %w", err)
	}
	changed, err := edit(&records)
	if !changed || err != nil {
		return err
	}
	raw, err := json.Marshal(records)
	if err != nil {
		return fmt.Errorf("encode version run records: %w", err)
	}
	if err := atomicWriteFile(file, raw); err != nil {
		return fmt.Errorf("write version run records: %w", err)
	}
	if publish {
		if err := publishMateVersionRuns(d.StateDir, d.StatusPath); err != nil {
			return fmt.Errorf("publish version runs: %w", err)
		}
	}
	return nil
}
