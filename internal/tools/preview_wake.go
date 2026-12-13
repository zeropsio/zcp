package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// A wake is a person's press on an asleep preview. zcp acts on it once, on
// the read handed with its delivery, and says what came of it, naming the
// change; nothing keeps it past that pass. A press that did not wake leaves
// the preview asleep, its Wake pressable again, and the person who pressed
// is the one who retries it (docs/spec-mate.md §2.8e Sleep and wake).

// wakeAct is what the preview pass does for one wake: start its change's
// stopped previews, wake the pools holding its Draft (draft, its branch), or
// nothing, outcome saying why.
type wakeAct struct {
	wake    hq.MateWake
	start   []platform.ServiceStack
	draft   string
	outcome string
}

// previewWakes is what the preview pass does for each wake read carries:
// every stopped preview service of a change read lists open with previews
// running, the Draft of one it lists open with previews stopped, by its
// branch (its open is the dev copy, whose pools wake, docs/spec-mate.md
// §2.8f), and nothing for any other, nor for one whose change read cannot
// tell.
func previewWakes(read hq.MateRead, previews []ops.PreviewService) []wakeAct {
	var acts []wakeAct
	for _, wake := range read.Wakes() {
		if slices.ContainsFunc(acts, func(a wakeAct) bool { return a.wake.Delivery == wake.Delivery }) {
			continue
		}
		act := wakeAct{wake: wake}
		change, err := read.Change(wake.Number)
		switch {
		case err != nil:
			act.outcome = fmt.Sprintf("not started: its change could not be read: %v", err)
		case change == nil || !hq.ChangeIsOpen(change.State):
			act.outcome = "nothing to wake: HQ lists the change open no more"
		case change.Previews != hq.PreviewsRun && change.Branch == "":
			act.outcome = "not started: its previews stop and HQ names no branch of its Draft"
		case change.Previews != hq.PreviewsRun:
			act.draft = change.Branch
		default:
			var starting []string
			for _, preview := range previews {
				svc := preview.Service
				switch {
				case preview.Mark.Number != wake.Number:
				case svc.Status.Is(platform.ServiceStatusStopped):
					act.start = append(act.start, svc)
				case svc.Status.Is(platform.ServiceStatusStarting):
					starting = append(starting, svc.Name)
				}
			}
			switch {
			case len(act.start) > 0:
			case len(starting) > 0:
				act.outcome = "nothing to start: " + strings.Join(starting, ", ") + " starting already"
			default:
				act.outcome = "nothing to start: none of its previews sleeps"
			}
		}
		acts = append(acts, act)
	}
	return acts
}

// wakePreviews acts once on each wake read carries (previewWakes): it starts
// the woken changes' stopped previews and wakes their Drafts' pools, and
// answers one line for each wake saying what came of it. acted is whether
// it started or woke anything.
func wakePreviews(ctx context.Context, d devGitDeps, read hq.MateRead, app string, previews []ops.PreviewService, published func()) (lines []string, acted bool) {
	acts := previewWakes(read, previews)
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
		_, unstarted = previewProcesses(ctx, d, start, "start", d.client.StartService, published)
	}
	held, heldErr := map[string][]string{}, map[string]error{}
	var pools []string
	for _, branch := range branches {
		holding, err := ops.LeasePoolsOfDraft(d.stateDir, app, branch)
		if err != nil {
			heldErr[branch] = err
			continue
		}
		held[branch] = holding
		for _, pool := range holding {
			if !slices.Contains(pools, pool) {
				pools = append(pools, pool)
			}
		}
	}
	woken := map[string]ops.PoolWake{}
	if len(pools) > 0 {
		for _, w := range ops.WakePools(ctx, d.leaseDeps(), pools) {
			woken[w.Pool] = w
		}
	}
	for _, act := range acts {
		lines = append(lines, fmt.Sprintf("the wake of change #%d: %s", act.wake.Number, wakeOutcome(act, unstarted, held, heldErr, woken)))
	}
	return lines, len(start) > 0 || len(pools) > 0
}

// startedOr is "not started:" with failed, the reasons, or started when none.
func startedOr(failed []string, started string) string {
	if len(failed) > 0 {
		return "not started: " + strings.Join(failed, "; ")
	}
	return started
}

// wakesNotStarted says each wake read carries not started, why: the pass
// could not act on it, and nothing keeps it.
func wakesNotStarted(read hq.MateRead, why string) []string {
	lines := make([]string, 0, len(read.Wakes()))
	for _, wake := range read.Wakes() {
		lines = append(lines, fmt.Sprintf("the wake of change #%d: not started: %s", wake.Number, why))
	}
	return lines
}

// wakeOutcome says what came of act: its own outcome, else its starts'
// (unstarted: why each start that did not finish did not, by service id), else
// its Draft's pools' (held: the pools holding each branch, heldErr: why
// those of a branch could not be read, woken: each pool's wake).
func wakeOutcome(act wakeAct, unstarted map[string]string, held map[string][]string, heldErr map[string]error, woken map[string]ops.PoolWake) string {
	switch {
	case act.outcome != "":
		return act.outcome
	case act.draft != "" && heldErr[act.draft] != nil:
		return fmt.Sprintf("not started: which pools hold %s could not be read: %v", act.draft, heldErr[act.draft])
	case act.draft != "" && len(held[act.draft]) == 0:
		return fmt.Sprintf("nothing to wake: no pool holds its Draft %s", act.draft)
	case act.draft != "":
		var failed []string
		for _, pool := range held[act.draft] {
			if err := woken[pool].Err; err != nil {
				failed = append(failed, err.Error())
			}
		}
		return startedOr(failed, "woke the pools of its Draft: "+strings.Join(held[act.draft], ", "))
	default:
		var failed, ok []string
		for _, svc := range act.start {
			if why, did := unstarted[svc.ID]; did {
				failed = append(failed, why)
			} else {
				ok = append(ok, svc.Name)
			}
		}
		return startedOr(failed, "started "+strings.Join(ok, ", "))
	}
}
