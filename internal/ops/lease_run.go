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
	"sync"
	"time"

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
	// It is emitted after the places have been released.
	VersionRunStopFinished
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
	case VersionRunStopFinished:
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
	req := VersionRunRequest{Person: in.Person, Request: in.Request, Replace: in.Replace}
	records, err := readVersionRuns(d.StateDir)
	if err != nil {
		return nil, fmt.Errorf("read version runs: %w", err)
	}
	if answer, done, err := versionRunEarly(req, records); done {
		return answer, err
	}
	src, sourceErr := d.OpenTree(startCtx, in.Target)
	defer src.close()
	rec, answer, err := admitVersionRun(ctx, startCtx, d, in, req, src, sourceErr)
	if err != nil || rec == nil {
		return answer, err
	}
	return startVersionRun(ctx, d, rec.Run.ID, src)
}

// StopVersionRun pins the decision to one ID before locking it. In particular,
// a stop on a stale ID can never act on a replacement.
func StopVersionRun(ctx context.Context, d VersionRunDeps, req VersionRunRequest) (*topology.VersionRun, error) {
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

func admitVersionRun(ctx, startCtx context.Context, d VersionRunDeps, in VersionRunStart, req VersionRunRequest, src VersionRunSource, sourceErr error) (*VersionRunRecord, *topology.VersionRun, error) {
	requestKey := fmt.Sprintf("request-%x", sha256.Sum256([]byte(in.Request)))
	unlockRequest, err := lockVersionRun(startCtx, d.StateDir, requestKey)
	if err != nil {
		return nil, nil, versionRunAdmissionError(startCtx, err)
	}
	defer unlockRequest()
	key := fmt.Sprintf("person-%x", sha256.Sum256([]byte(in.Person)))
	unlockPerson, err := lockVersionRun(startCtx, d.StateDir, key)
	if err != nil {
		return nil, nil, versionRunAdmissionError(startCtx, err)
	}
	defer unlockPerson()
	records, err := readVersionRuns(d.StateDir)
	if err != nil {
		return nil, nil, fmt.Errorf("read version runs: %w", err)
	}
	if answer, done, err := versionRunEarly(req, records); done {
		return nil, answer, err
	}
	if sourceErr != nil {
		var refusal *VersionRunRefusalError
		if errors.As(sourceErr, &refusal) {
			return nil, nil, refusal
		}
		run, err := failVersionRunPreflight(ctx, d, in, "Could not read the accepted tree from Git. Check the repository connection.")
		return nil, run, err
	}
	members, err := resolveVersionRunPools(startCtx, d.LeaseDeps, src.Pools)
	if err != nil {
		if platform.ClassOf(err) == platform.ClassRefused {
			return nil, nil, err
		}
		run, err := failVersionRunPreflight(ctx, d, in, "Could not read the version's dev pools. Check the project connection.")
		return nil, run, err
	}
	unlockPools, err := lockPoolReservations(startCtx, d.StateDir, src.Pools)
	if err != nil {
		return nil, nil, versionRunAdmissionError(startCtx, err)
	}
	defer unlockPools()
	pools, err := versionRunPools(startCtx, d.LeaseDeps, members)
	if err != nil {
		run, err := failVersionRunPreflight(ctx, d, in, "Could not read the dev pool's places. Check that the pool is running.")
		return nil, run, err
	}
	decision := DecideVersionRun(req, records, pools)
	if decision.Action == VersionRunRefuse {
		return nil, nil, versionRunDenial(decision)
	}
	if err := startCtx.Err(); err != nil {
		return nil, nil, versionRunAdmissionError(startCtx, err)
	}
	if decision.Action == VersionRunReplace {
		if _, err := stopVersionRun(startCtx, d, decision.RunID); err != nil {
			return nil, nil, fmt.Errorf("stop the run being replaced: %w", err)
		}
	}
	rec := newVersionRun(in)
	unlockRun, err := lockVersionRun(startCtx, d.StateDir, rec.Run.ID)
	if err != nil {
		return nil, nil, versionRunAdmissionError(startCtx, err)
	}
	defer unlockRun()
	if err := storeVersionRun(d, rec, true); err != nil {
		return nil, nil, fmt.Errorf("record the run before reserving: %w", err)
	}
	if full, err := reserveVersionRunPlaces(startCtx, d, members, &rec); err != nil {
		run, failure := finishVersionRunFailure(ctx, d, &rec, err)
		if failure == nil && len(full) > 0 && len(rec.Places) == 0 {
			if occupied, readErr := versionRunPools(ctx, d.LeaseDeps, full); readErr == nil {
				return nil, nil, versionRunDenial(VersionRunDecision{Code: PoolFullCode, Full: occupied})
			}
		}
		return nil, run, failure
	}
	rec.Run, _ = AdvanceVersionRun(rec.Run, VersionRunPlaced, "")
	if err := storeVersionRun(d, rec, true); err != nil {
		run, err := finishVersionRunFailure(ctx, d, &rec, err)
		return nil, run, err
	}
	return &rec, nil, nil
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

func failVersionRunPreflight(ctx context.Context, d VersionRunDeps, in VersionRunStart, reason string) (*topology.VersionRun, error) {
	rec := newVersionRun(in)
	return finishVersionRunFailure(ctx, d, &rec, errors.New(reason))
}

func reserveVersionRunPlaces(ctx context.Context, d VersionRunDeps, members []*groupMember, rec *VersionRunRecord) ([]*groupMember, error) {
	var save sync.Mutex
	runMembers(members, func(m *groupMember) {
		if err := ctx.Err(); err != nil {
			m.err = versionRunAdmissionError(ctx, err)
			return
		}
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), LeaseCallTimeout)
		got, err := m.rp.api.Acquire(callCtx, platform.SwarmAcquireRequest{Start: true, Clean: true})
		cancel()
		if err == nil && (got.Container.ID == "" || got.Lease.Secret() == "") {
			err = errors.New("the reservation reply had no container or lease")
		}
		if err != nil {
			m.err = versionRunAcquireError(m.pool, err)
			return
		}
		place := receivedPlace(m.rp, got)
		save.Lock()
		defer save.Unlock()
		rec.Places = append(rec.Places, place)
		m.err = storeVersionRun(d, *rec, false)
		if !isLeaseAliasShape(place.alias()) || platform.ValidateContainerHostname(place.ContainerHostname) != nil {
			m.err = fmt.Errorf("pool %s returned an invalid place identity", m.pool)
		}
	})
	var reasons []error
	var full []*groupMember
	for _, m := range members {
		if m.err != nil {
			reasons = append(reasons, m.err)
			var refusal *VersionRunRefusalError
			if errors.As(m.err, &refusal) && refusal.Code == PoolFullCode {
				full = append(full, m)
			}
		}
	}
	slices.SortFunc(rec.Places, func(a, b leaseRecord) int { return strings.Compare(a.PoolHostname, b.PoolHostname) })
	for _, place := range rec.Places {
		rec.Run.Parts = append(rec.Run.Parts, topology.VersionRunPart{Pool: place.PoolHostname, Alias: place.alias()})
	}
	if len(full) != len(reasons) {
		full = nil
	}
	return full, errors.Join(reasons...)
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

func startVersionRun(ctx context.Context, d VersionRunDeps, id string, src VersionRunSource) (*topology.VersionRun, error) {
	steps := []struct {
		event VersionRunEvent
		do    func(context.Context, VersionRunDeps, *VersionRunRecord, VersionRunSource) error
	}{
		{VersionRunCheckedOut, checkoutVersionRun},
		{VersionRunInstalled, installVersionRun},
		{VersionRunServersStarted, serveVersionRun},
	}
	var answer *topology.VersionRun
	for _, step := range steps {
		lockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), versionRunReleaseBudget)
		unlock, err := lockVersionRun(lockCtx, d.StateDir, id)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("lock run %s: %w", id, err)
		}
		rec, err := readVersionRun(d.StateDir, id)
		if err != nil {
			unlock()
			return nil, fmt.Errorf("read run %s: %w", id, err)
		}
		next, allowed := AdvanceVersionRun(rec.Run, step.event, "")
		if !allowed {
			unlock()
			return &rec.Run, nil
		}
		if err := step.do(ctx, d, rec, src); err != nil {
			defer unlock()
			return finishVersionRunFailure(ctx, d, rec, err)
		}
		updated := *rec
		updated.Run.State, updated.Run.Phase = next.State, next.Phase
		err = storeVersionRun(d, updated, true)
		if err != nil {
			defer unlock()
			return finishVersionRunFailure(ctx, d, rec, err)
		}
		unlock()
		answer = &updated.Run
	}
	return answer, nil
}

func finishVersionRunFailure(ctx context.Context, d VersionRunDeps, rec *VersionRunRecord, stepErr error) (*topology.VersionRun, error) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), versionRunReleaseBudget)
	defer cancel()
	reason := strings.ReplaceAll(stepErr.Error(), "\n", " ")
	if err := returnVersionRunPlaces(cleanup, d.LeaseDeps, rec); err != nil {
		reason += " " + err.Error()
	}
	for i := range rec.Run.Parts {
		rec.Run.Parts[i].Address = ""
	}
	rec.Run, _ = AdvanceVersionRun(rec.Run, VersionRunStartFailed, reason)
	if err := storeVersionRun(d, *rec, true); err != nil {
		return nil, fmt.Errorf("record failed run: %w", err)
	}
	return &rec.Run, nil
}

const versionRunReleaseBudget = 150 * time.Second

func stopVersionRun(ctx context.Context, d VersionRunDeps, id string) (*topology.VersionRun, error) {
	unlock, err := lockVersionRun(ctx, d.StateDir, id)
	if err != nil {
		return nil, fmt.Errorf("lock run %s: %w", id, err)
	}
	defer unlock()
	rec, err := readVersionRun(d.StateDir, id)
	if err != nil {
		return nil, fmt.Errorf("read run %s: %w", id, err)
	}
	if !versionRunActive(rec.Run) && len(rec.Places) == 0 {
		return &rec.Run, nil
	}
	releaseErr := returnVersionRunPlaces(ctx, d.LeaseDeps, rec)
	if releaseErr == nil {
		rec.Run, _ = AdvanceVersionRun(rec.Run, VersionRunStopFinished, "")
	}
	if err := storeVersionRun(d, *rec, true); err != nil {
		return nil, fmt.Errorf("record stopped run: %w", err)
	}
	return &rec.Run, releaseErr
}

func returnVersionRunPlaces(ctx context.Context, d LeaseDeps, rec *VersionRunRecord) error {
	type release struct {
		place leaseRecord
		err   error
	}
	places := make([]*release, 0, len(rec.Places))
	for _, place := range rec.Places {
		places = append(places, &release{place: place})
	}
	runMembers(places, func(r *release) { r.err = returnVersionRunPlace(ctx, d, r.place) })
	rec.Places = nil
	var kept []string
	for _, r := range places {
		if r.err != nil {
			rec.Places = append(rec.Places, r.place)
			kept = append(kept, r.place.alias())
		}
	}
	for i := range rec.Run.Parts {
		pool := rec.Run.Parts[i].Pool
		if !slices.ContainsFunc(rec.Places, func(p leaseRecord) bool { return p.PoolHostname == pool }) {
			rec.Run.Parts[i].Address = ""
		}
	}
	if len(kept) > 0 {
		return fmt.Errorf("use Stop again to return the places still held at %s", strings.Join(kept, ", "))
	}
	return nil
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
		pool := VersionRunPool{Pool: m.pool, Capacity: min(limits.MaximumContainerCount, poolContainerCeiling), Holders: []VersionRunHolder{}}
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
			return VersionRunHolder{Kind: "run", Alias: run.Places[i].alias(), RunID: run.Run.ID}
		}
	}
	return VersionRunHolder{Kind: "unknown-holder", Alias: fmt.Sprintf("%s-%d", pool.svc.Name, c.Number)}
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

func storeVersionRun(d VersionRunDeps, rec VersionRunRecord, publish bool) error {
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
	if previous := versionRunByID(records, rec.Run.ID); previous != nil {
		*previous = rec
	} else {
		for _, previous := range records {
			if previous.Request == rec.Request {
				return versionRunDenial(VersionRunDecision{Code: platform.ErrInvalidUsage})
			}
		}
		records = append([]VersionRunRecord{rec}, records...)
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
