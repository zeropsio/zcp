package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A wake is a person's press on an asleep preview, a standing fact of the
// Mate's state file: every read carries the file's wakes, and the preview
// pass keeps in the state directory which it worked (wakesWorked), so a zcp
// reload or restart neither works one again nor loses one delivered while it
// was down. Starting a preview or waking a pool twice does no harm. A wake
// whose start did not finish stays unworked and the next read's pass works
// it again, at most wakeTries passes in all (docs/spec-mate.md §2.8e Sleep
// and wake).

// wakeAct is what the preview pass does for one wake: start its change's
// stopped previews, and those whose stop still ends once it has, wake the pools holding its Draft (draft, its branch), or
// nothing, outcome saying why and worked whether that settles the wake.
type wakeAct struct {
	wake    hq.MateWake
	start   []platform.ServiceStack
	draft   string
	outcome string
	worked  bool
}

// wakeDone is what the pass did with one wake: its journal line, and whether
// the wake is worked, so no later pass works it again.
type wakeDone struct {
	wake   hq.MateWake
	line   string
	worked bool
}

// previewWakes is what the preview pass does for each of app's wakes, by read: a
// wake wakes what the change's open is, never both: every stopped or stopping
// preview service of a change read lists open with previews running, the Draft of one
// it lists open with previews stopped (its open is the dev copy, whose pools
// wake, docs/spec-mate.md §2.8f), as a change's dev copies end once its Accept passes. It
// does nothing for a change read lists open no more, nor for one whose change
// read cannot tell. A preview not proven app's by changes (ownPreview) stays.
func previewWakes(read hq.MateRead, wakes []hq.MateWake, app string, previews []ops.PreviewService, changes []workflow.HQChange) []wakeAct {
	var acts []wakeAct
	for _, wake := range wakes {
		if slices.ContainsFunc(acts, func(a wakeAct) bool { return a.wake.Delivery == wake.Delivery }) {
			continue
		}
		act := wakeAct{wake: wake}
		change, err := read.Change(wake.Number)
		switch {
		case err != nil:
			act.outcome = fmt.Sprintf("not started: its change could not be read: %v", err)
		case change == nil || !hq.ChangeIsOpen(change.State):
			act.outcome, act.worked = "nothing to wake: HQ lists the change open no more", true
		case change.Previews != hq.PreviewsRun && change.Branch == "":
			act.outcome, act.worked = "nothing to wake: its previews stop and HQ names no branch of its Draft", true
		case change.Previews != hq.PreviewsRun:
			act.draft = change.Branch
		default:
			var starting, unproven []string
			for _, preview := range previews {
				svc := preview.Service
				switch {
				case !preview.Mark.Of(app, wake.Number):
				default:
					switch svc.Status.Stands() { //nolint:exhaustive // the rest asks nothing: it runs, comes back by itself, failed or is gone
					case platform.RunStopped, platform.RunStopping:
						if !ownPreview(changes, app, preview) {
							unproven = append(unproven, svc.Name)
							continue
						}
						act.start = append(act.start, svc)
					case platform.RunStarting:
						starting = append(starting, svc.Name)
					}
				}
			}
			switch {
			case len(act.start) > 0:
			case len(starting) > 0:
				act.outcome, act.worked = "nothing to start: "+strings.Join(starting, ", ")+" starting already", true
			case len(unproven) > 0:
				act.outcome, act.worked = "not started: zcp cannot tell that this application's change made "+strings.Join(unproven, ", ")+"; its next build brings it", true
			default:
				act.outcome, act.worked = "nothing to start: none of its previews sleeps", true
			}
		}
		acts = append(acts, act)
	}
	return acts
}

// previewStopWait bounds the wait for a preview's stop to end: a service
// reads STOPPING for up to half a minute after the stop's process ended
// (docs/spec-mate.md §2.8f).
const previewStopWait = 2 * time.Minute

// previewStopEvery is how often a wake reads a stopping preview.
const previewStopEvery = 2 * time.Second

// startStopped starts preview service id once it reads stopped, waiting out
// its stop when stopping, which Zerops takes no start during. It asks nothing
// of one that runs or starts by then.
func startStopped(ctx context.Context, d devGitDeps, id string, stopping bool) (*platform.Process, error) {
	if stopping {
		svc, err := stopEnded(ctx, d.client, id)
		if err != nil {
			return nil, err
		}
		switch svc.Status.Stands() { //nolint:exhaustive // any other status is one a start does not follow
		case platform.RunStopped:
		case platform.RunRunning, platform.RunStarting, platform.RunChanging:
			return nil, nil //nolint:nilnil // no process: it needs no start
		default:
			return nil, fmt.Errorf("it reads %s", svc.Status)
		}
	}
	return d.client.StartService(ctx, id)
}

// stopEnded reads preview service id until it no longer reads stopping, at
// most previewStopWait, and answers that read. Only a failure a wait waits on
// is read again.
func stopEnded(ctx context.Context, client platform.Client, id string) (*platform.ServiceStack, error) {
	ctx, cancel := context.WithTimeout(ctx, previewStopWait)
	defer cancel()
	for {
		svc, err := client.GetService(ctx, id)
		switch {
		case err != nil && !platform.ClassOf(err).WaitedOn():
			return nil, fmt.Errorf("its stop's end could not be read: %w", err)
		case err == nil && svc.Status.Stands() != platform.RunStopping:
			return svc, nil
		}
		select {
		case <-ctx.Done():
			if err != nil {
				return nil, fmt.Errorf("its stop's end could not be read: %w", err)
			}
			return nil, fmt.Errorf("it still reads %s: %w", svc.Status, ctx.Err())
		case <-time.After(previewStopEvery):
		}
	}
}

// wakePreviews works each of wakes by read (previewWakes): it starts the
// woken changes' stopped previews and wakes their Drafts' pools and standalone
// dev services, and answers for each wake what came of it. acted is whether it
// started or woke anything.
func wakePreviews(ctx context.Context, d devGitDeps, read hq.MateRead, wakes []hq.MateWake, app string, previews []ops.PreviewService, published func()) (done []wakeDone, acted bool) {
	changes, _ := workflow.ListHQChanges(d.stateDir)
	acts := previewWakes(read, wakes, app, previews, changes)
	var start []platform.ServiceStack
	var branches []string
	for _, act := range acts {
		for _, svc := range act.start {
			if !slices.ContainsFunc(start, func(s platform.ServiceStack) bool { return s.ID == svc.ID }) {
				start = append(start, svc)
			}
		}
		if act.draft != "" && !slices.Contains(branches, act.draft) {
			branches = append(branches, act.draft)
		}
	}
	var unstarted map[string]string
	if len(start) > 0 {
		stopping := map[string]bool{}
		for _, svc := range start {
			stopping[svc.ID] = svc.Status.Stands() == platform.RunStopping
		}
		_, unstarted = previewProcesses(ctx, d, start, "start", func(ctx context.Context, id string) (*platform.Process, error) {
			return startStopped(ctx, d, id, stopping[id])
		}, published)
	}
	drafts := map[string]draftWake{}
	for _, branch := range branches {
		pools, err := ops.WakeDraftPools(ctx, d.leaseDeps(), app, branch)
		draft := draftWake{pools: pools, err: err}
		if err == nil {
			draft.devs, draft.err = wakeDraftDevs(ctx, d, app, branch)
		}
		drafts[branch] = draft
		acted = acted || len(draft.pools)+len(draft.devs) > 0
	}
	for _, act := range acts {
		line, worked := wakeOutcome(act, unstarted, drafts)
		done = append(done, wakeDone{wake: act.wake, line: fmt.Sprintf("the wake of change #%d: %s", act.wake.Number, line), worked: worked})
	}
	return done, acted || len(start) > 0
}

// draftWake is what waking one Draft did: each pool's wake, each standalone
// dev service's, or why which of them hold it could not be read.
type draftWake struct {
	pools []ops.PoolWake
	devs  []devWake
	err   error
}

// devWake is the wake of one standalone dev service: why its dev server did
// not start, nil when it did or needed none.
type devWake struct {
	host string
	err  error
}

// wakeDraftDevs starts the stopped dev servers of each standalone dev service
// of app whose checkout holds branch (draftDevs), read again here. One zcp cannot reach is in
// the answer: the wake is not started then, and a later pass works it again.
func wakeDraftDevs(ctx context.Context, d devGitDeps, app, branch string) ([]devWake, error) {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return nil, fmt.Errorf("the project's dev services: %w", err)
	}
	status, err := mate.ReadStatus(mate.StatusFilePath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("the project's dev services: %w", err)
	}
	var woken []devWake
	for _, host := range draftDevs(status.Copies, metas, app, branch) {
		if d.ssh == nil {
			woken = append(woken, devWake{host: host, err: fmt.Errorf("%s: this zcp reaches no dev service", host)})
			continue
		}
		root := supervisorRoot(d.stateDir, host)
		_, on, err := ops.ReadCopyCheckout(ctx, d.ssh, host, cmp.Or(root, ops.DevRepoRoot), time.Now())
		if err != nil {
			woken = append(woken, devWake{host: host, err: fmt.Errorf("%s: %w", host, err)})
			continue
		}
		if on != branch {
			continue // it left the Draft since the status file's read
		}
		note, err := ops.WakeDevService(ctx, d.leaseDeps(), host, root)
		if note != "" {
			fmt.Fprintf(os.Stderr, "[zcp] %s\n", note)
		}
		woken = append(woken, devWake{host: host, err: err})
	}
	return woken, nil
}

// draftDevs are the standalone dev services of app whose checkout copies last
// read on branch: the dev runs a Draft without a pool has (mateDevRuns).
func draftDevs(copies *mate.CopyStatus, metas []*workflow.ServiceMeta, app, branch string) []string {
	if copies == nil || branch == leaseMainBranch {
		return nil
	}
	var hosts []string
	for _, dev := range copies.DevServices {
		if dev.Branch == nil || *dev.Branch != branch {
			continue
		}
		if slices.ContainsFunc(metas, func(meta *workflow.ServiceMeta) bool {
			return meta != nil && meta.HQ != nil && meta.HQ.AppID == app && !meta.DevIsPool() && meta.Hostname == dev.Hostname
		}) {
			hosts = append(hosts, dev.Hostname)
		}
	}
	return hosts
}

// startedOr is "not started:" with failed, the reasons, or started when none;
// worked when none failed.
func startedOr(failed []string, started string) (string, bool) {
	if len(failed) > 0 {
		return "not started: " + strings.Join(failed, "; "), false
	}
	return started, true
}

// wakesNotStarted is each of wakes not started, why: the pass could not
// reach its previews, and a later pass works it again.
func wakesNotStarted(wakes []hq.MateWake, why string) []wakeDone {
	done := make([]wakeDone, 0, len(wakes))
	for _, wake := range wakes {
		done = append(done, wakeDone{wake: wake, line: fmt.Sprintf("the wake of change #%d: not started: %s", wake.Number, why)})
	}
	return done
}

// wakeOutcome says what came of act, and whether that works it: its own
// outcome, else its starts' (unstarted: why each start that did not finish
// did not, by service id), else its Draft's pools' and standalone dev
// services' (drafts, by branch).
func wakeOutcome(act wakeAct, unstarted map[string]string, drafts map[string]draftWake) (string, bool) {
	draft := drafts[act.draft]
	switch {
	case act.outcome != "":
		return act.outcome, act.worked
	case act.draft != "" && draft.err != nil:
		return fmt.Sprintf("not started: which dev copies hold %s could not be read: %v", act.draft, draft.err), false
	case act.draft != "" && len(draft.pools)+len(draft.devs) == 0:
		return fmt.Sprintf("nothing to wake: no dev copy holds its Draft %s", act.draft), true
	case act.draft != "":
		var failed, pools, devs, woke []string
		for _, pool := range draft.pools {
			pools = append(pools, pool.Pool)
			if pool.Err != nil {
				failed = append(failed, pool.Err.Error())
			}
		}
		for _, dev := range draft.devs {
			devs = append(devs, dev.host)
			if dev.err != nil {
				failed = append(failed, dev.err.Error())
			}
		}
		if len(pools) > 0 {
			woke = append(woke, "woke the pools of its Draft: "+strings.Join(pools, ", "))
		}
		if len(devs) > 0 {
			woke = append(woke, "woke the dev services of its Draft: "+strings.Join(devs, ", "))
		}
		return startedOr(failed, strings.Join(woke, "; "))
	default:
		var failed, ok []string
		for _, svc := range act.start {
			if why, did := unstarted[svc.ID]; did {
				failed = append(failed, why)
			} else {
				ok = append(ok, svc.Name)
			}
		}
		return startedOr(failed, strings.Join(ok, ", ")+" started or runs already")
	}
}

// wakesWorkedFile is the preview pass's record of the wakes it worked, in
// zcp's state directory, replaced whole in one rename; the pass is its one
// writer.
const wakesWorkedFile = "preview-wakes.json"

// wakeTries is how many passes work a wake whose start did not finish: a
// preview that never starts must not wake its change on every read.
const wakeTries = 3

// wakesKept is how many wakes the record keeps, the latest last: twice the
// state file's 32, so every wake the file still names is in it.
const wakesKept = 64

// wakeTried is the record of one wake: how many passes worked it, and
// whether it is worked.
type wakeTried struct {
	Delivery string `json:"delivery"`
	Tries    int    `json:"tries"`
	Worked   bool   `json:"worked"`
}

// wakesWorked is the pass's record; found is false when the state directory
// holds none zcp can read.
type wakesWorked struct {
	wakes []wakeTried
	found bool
}

func readWakesWorked(stateDir string) wakesWorked {
	raw, err := os.ReadFile(filepath.Join(stateDir, wakesWorkedFile))
	if err != nil {
		return wakesWorked{}
	}
	var wakes []wakeTried
	if json.Unmarshal(raw, &wakes) != nil {
		return wakesWorked{}
	}
	return wakesWorked{wakes: wakes, found: true}
}

// due are the wakes of standing the pass works now: each not worked. With no
// record, none: zcp cannot tell a press delivered while it was down from one
// an earlier zcp worked, so it records them all worked (record).
func (w wakesWorked) due(standing []hq.MateWake) []hq.MateWake {
	if !w.found {
		return nil
	}
	var due []hq.MateWake
	for _, wake := range standing {
		if i := slices.IndexFunc(w.wakes, func(t wakeTried) bool { return t.Delivery == wake.Delivery }); i < 0 || !w.wakes[i].Worked {
			due = append(due, wake)
		}
	}
	return due
}

// record writes what the pass did with each wake (done), and, with no record
// before, standing worked. A wake not worked counts one try; its wakeTries-th
// works it. It writes nothing when nothing changed.
func (w wakesWorked) record(stateDir string, standing []hq.MateWake, done []wakeDone) error {
	if w.found && len(done) == 0 {
		return nil
	}
	wakes := slices.Clone(w.wakes)
	if !w.found {
		for _, wake := range standing {
			wakes = append(wakes, wakeTried{Delivery: wake.Delivery, Worked: true})
		}
	}
	for _, d := range done {
		i := slices.IndexFunc(wakes, func(t wakeTried) bool { return t.Delivery == d.wake.Delivery })
		if i < 0 {
			wakes, i = append(wakes, wakeTried{Delivery: d.wake.Delivery}), len(wakes)
		}
		wakes[i].Tries++
		wakes[i].Worked = wakes[i].Worked || d.worked || wakes[i].Tries >= wakeTries
	}
	if len(wakes) > wakesKept {
		wakes = wakes[len(wakes)-wakesKept:]
	}
	if wakes == nil {
		wakes = []wakeTried{}
	}
	raw, err := json.Marshal(wakes)
	if err != nil {
		return fmt.Errorf("record the worked wakes: %w", err)
	}
	path := filepath.Join(stateDir, wakesWorkedFile)
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return fmt.Errorf("record the worked wakes: %w", err)
	}
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		return fmt.Errorf("record the worked wakes: %w", err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return fmt.Errorf("record the worked wakes: %w", err)
	}
	return nil
}
