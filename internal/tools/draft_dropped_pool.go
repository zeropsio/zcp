package tools

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// droppedDraftPoolsTurn is a Mate pass's turn for the new parts of a Draft a
// person dropped (docs/spec-mate.md §2.8b B-10): a pool pair of the Mate's
// application whose stage the project does not run, whose pool setup main
// of its repository lacks, and which a closed change of the Mate there
// carries and no open one does. Its stage never comes, and the recipe pass,
// which leaves such a part to its Draft, would hide it for good: the pool is
// deleted with its record. One line per pool deleted or left.
func droppedDraftPoolsTurn(ctx context.Context, client platform.Client, projectID, stateDir string, hqc hq.Client, state hq.MateState) []string {
	app, err := state.App()
	if err != nil || app == nil {
		return nil
	}
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return nil
	}
	byRepo := map[string][]*workflow.ServiceMeta{}
	for _, m := range metas {
		if m != nil && m.DevIsPool() && m.HQ != nil && m.HQ.AppID == *app && m.HQ.Repo != "" {
			byRepo[m.HQ.Repo] = append(byRepo[m.HQ.Repo], m)
		}
	}
	var lines []string
	var live []platform.ServiceStack
	for _, repo := range slices.Sorted(maps.Keys(byRepo)) {
		changes, err := state.Changes(repo)
		if err != nil || !slices.ContainsFunc(changes, func(c hq.MateChange) bool { return c.State == hq.ChangeClosed && c.Branch != "" }) {
			continue
		}
		if live == nil {
			if live, err = ops.ListProjectServicesDirect(ctx, client, projectID); err != nil {
				return nil
			}
		}
		lines = append(lines, droppedRepoPools(ctx, client, stateDir, hqc, *app, repo, byRepo[repo], changes, live)...)
	}
	return lines
}

// droppedRepoPools is droppedDraftPoolsTurn for the pools of repo.
func droppedRepoPools(ctx context.Context, client platform.Client, stateDir string, hqc hq.Client, app, repo string, pools []*workflow.ServiceMeta, changes []hq.MateChange, live []platform.ServiceStack) []string {
	var stageless []*workflow.ServiceMeta
	for _, m := range pools {
		if !slices.ContainsFunc(m.Stages, func(s topology.StageRef) bool {
			return slices.ContainsFunc(live, func(svc platform.ServiceStack) bool { return svc.Name == s.Hostname })
		}) {
			stageless = append(stageless, m)
		}
	}
	if len(stageless) == 0 {
		return nil
	}
	scratch, err := hqc.OpenScratch(ctx, app, repo)
	if err != nil {
		return nil
	}
	defer scratch.Close()
	setupsAt := func(branch string) (*ops.ZeropsYmlDoc, bool) {
		head, found, err := scratch.FetchTip(ctx, branch)
		if err != nil || !found {
			return nil, false
		}
		held, err := readSetupFiles(ctx, scratch, head)
		if err != nil {
			return nil, false
		}
		doc, err := ops.ParseZeropsYmlContent([]byte(held.zeropsYaml), "")
		return doc, err == nil
	}
	// A main whose zerops file does not parse holds no pool's setup, and a
	// pool setup main holds is main's pool unless a closed change rewrote it
	// (the agent's repair of a pool setup main cannot run, B-10): such a
	// pool is the closed Draft's alone.
	head, found, err := scratch.FetchTip(ctx, hqBase)
	if err != nil || !found {
		return nil
	}
	heldOnMain, err := readSetupFiles(ctx, scratch, head)
	if err != nil {
		return nil
	}
	main, err := ops.ParseZeropsYmlContent([]byte(heldOnMain.zeropsYaml), "")
	if err != nil {
		main = nil
	}
	onMain := func(name string) *ops.ZeropsYmlEntry {
		if main == nil {
			return nil
		}
		return main.FindEntry(name)
	}
	dropped := stageless
	// An open change carries a pool its branch holds the setup of; one whose
	// branch was not read may, and the pass leaves every pool to the next.
	// The open ones are read first: a closed branch is fetched only for a
	// pool no open change carries.
	keepOpen := func(changes []hq.MateChange) bool {
		for _, c := range changes {
			if c.State != hq.ChangeOpen || c.Branch == "" || len(dropped) == 0 {
				continue
			}
			doc, read := setupsAt(c.Branch)
			if !read {
				return false
			}
			dropped = slices.DeleteFunc(dropped, func(m *workflow.ServiceMeta) bool { return doc.FindEntry(m.Hostname) != nil })
		}
		return true
	}
	if !keepOpen(changes) {
		return nil
	}
	closed := map[string]bool{}
	for _, c := range changes {
		if c.State != hq.ChangeClosed || c.Branch == "" || len(closed) == len(dropped) {
			continue
		}
		if doc, read := setupsAt(c.Branch); read {
			for _, m := range dropped {
				if entry := doc.FindEntry(m.Hostname); entry != nil {
					if held := onMain(m.Hostname); held == nil || !reflect.DeepEqual(*held, *entry) {
						closed[m.Hostname] = true
					}
				}
			}
		}
	}
	dropped = slices.DeleteFunc(dropped, func(m *workflow.ServiceMeta) bool { return !closed[m.Hostname] })
	if len(dropped) == 0 {
		return nil
	}
	// The changes are read again before anything is deleted: the part may
	// be planned again on another Draft, which reuses its pool, since the
	// pass read them (ridingElsewhere).
	fresh, err := hqc.ReadMate(hq.MatePartChanges).Changes(repo)
	if err != nil || !keepOpen(fresh) {
		return nil
	}
	var lines []string
	for _, m := range dropped {
		held, err := poolLeases(stateDir, m.Hostname)
		if err != nil {
			lines = append(lines, fmt.Sprintf("the dev pool %s of a part only a Draft closed without merging added is kept: whether a lease holds it did not read (%v); the next pass looks again",
				m.Hostname, err))
			continue
		}
		if len(held) > 0 {
			lines = append(lines, fmt.Sprintf("the dev pool %s of a part only a Draft closed without merging added is kept while the leases %s hold it: release them, and the next pass deletes it",
				m.Hostname, strings.Join(held, ", ")))
			continue
		}
		i := slices.IndexFunc(live, func(svc platform.ServiceStack) bool { return svc.Name == m.Hostname })
		if i >= 0 {
			if m.DevPool.ServiceID == "" {
				lines = append(lines, fmt.Sprintf("the service %s is kept: a part only a closed Draft added used it as its dev pool, and zcp has no record of making it; a person deletes it in the Zerops app if nobody needs it", m.Hostname))
				continue
			}
			if live[i].ID != m.DevPool.ServiceID {
				lines = append(lines, fmt.Sprintf("the service %s is kept: zcp's record of the dev pool of a part only a closed Draft added names another service id (%q), so this service may be somebody's; a person deletes it in the Zerops app if nobody needs it",
					m.Hostname, m.DevPool.ServiceID))
				continue
			}
			if _, err := ops.DeleteByID(ctx, client, live[i].ID); err != nil {
				lines = append(lines, fmt.Sprintf("the dev pool %s of a part only a closed Draft added could not be deleted (%v); the next pass tries again", m.Hostname, err))
				continue
			}
		}
		if err := workflow.DeleteServiceMeta(stateDir, m.Hostname); err != nil {
			lines = append(lines, fmt.Sprintf("the dev pool %s of a part only a closed Draft added is deleted, and its record is not (%v)", m.Hostname, err))
			continue
		}
		lines = append(lines, fmt.Sprintf("the dev pool %s is deleted: its part was added only by a Draft that was closed without merging, so its stage never comes", m.Hostname))
	}
	return lines
}

// poolLeases are the leases zcp records of pool, by alias.
func poolLeases(stateDir, pool string) ([]string, error) {
	leases, err := ops.LeaseBranches(stateDir)
	if err != nil {
		return nil, err
	}
	var held []string
	for _, lease := range leases {
		if lease.Pool == pool {
			held = append(held, lease.Alias)
		}
	}
	return held, nil
}
