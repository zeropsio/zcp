package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// NP-FOREIGN — A plan's pool is deleted with its closed Draft only where zcp
// recorded importing it: every way a service of the pool's name can stand
// before the plan, and what the pass then does with it.
// witness: internal/tools/pooled_part.go | meta == nil || meta.DevPool == nil || meta.DevPool.ServiceID != svc.ID → meta != nil && meta.DevPool != nil && meta.DevPool.ServiceID != svc.ID
// witness: internal/tools/pooled_part.go | meta.DevPool.ServiceID != svc.ID → false
// witness: internal/tools/pooled_part.go | b.made[p.Service] = p.ServiceID → _ = p.ServiceID
// witness: internal/tools/standup.go | if sp.foreign || existing != nil → if false && existing != nil
// witness: internal/tools/standup.go | existing.DevPool.ServiceID == "" { → false {
// witness: internal/tools/draft_dropped_pool.go | if m.DevPool.ServiceID == "" { → if false {
func TestDroppedDraftPools_NPForeign_OnlyAPoolZcpImportedGoes(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}
	lab.hq.closeChange("app", 1)
	lab.snapshotMate(t.Context())
	hqc, err := hq.Open(lab.hq.client(), lab.birth.d.identity())
	if err != nil {
		t.Fatal(err)
	}
	app := labApp
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{
		{Number: 1, State: hq.ChangeClosed, Branch: "add-site", Repos: []hq.ChangeRepo{{Repo: "app"}}},
	}})
	const id = "svc-sitepool"
	recorded := func(serviceID string) *workflow.ServiceMeta {
		return &workflow.ServiceMeta{Hostname: "sitepool", HQ: &workflow.HQRepoRef{AppID: labApp, Repo: "app"}, Mode: topology.PlanModeStandard,
			DevPool: &workflow.DevPoolRef{ServiceID: serviceID}, Stages: []topology.StageRef{{Hostname: "sitestage", SetupName: "site"}}, BootstrappedAt: "2026-12-29"}
	}
	for _, tt := range []struct {
		name   string
		stood  bool
		record *workflow.ServiceMeta
		// cut: the first plan ended before its stand-up recorded the pool.
		cut, goes bool
		says      string
	}{
		{name: "no service of the name; the plan imports it", goes: true, says: "sitepool is deleted"},
		{name: "imported by a plan that was cut, then the plan again", cut: true, goes: true, says: "sitepool is deleted"},
		{name: "imported and recorded by an earlier plan", stood: true, record: recorded(id), goes: true, says: "sitepool is deleted"},
		{name: "a service zcp has no record of", stood: true, says: "no record of making it"},
		{name: "a dev service a person had zcp adopt", stood: true, record: &workflow.ServiceMeta{Hostname: "sitepool", Mode: topology.PlanModeDev, BootstrappedAt: "2026-12-29"}, says: "no record of making it"},
		{name: "a service made again under the recorded name", stood: true, record: recorded("svc-before"), says: "no record of making it"},
		{name: "kept as a person's by an earlier plan", stood: true, record: recorded(""), says: "no record of making it"},
	} {
		dir := t.TempDir()
		if tt.record != nil {
			if err := workflow.WriteServiceMeta(dir, tt.record); err != nil {
				t.Fatal(err)
			}
		}
		pool := liveRuntime(id, "sitepool", "swarm@1")
		client := platform.NewMock().WithProject(&platform.Project{ID: labMate}).WithImportResult(&platform.ImportResult{ServiceStacks: []platform.ImportedServiceStack{
			{ID: id, Name: "sitepool", Processes: []platform.Process{{ID: "p1", ActionName: "stack.create", Status: platform.ProcessStatusFinished}}},
		}}).WithProcess(&platform.Process{ID: "p1", ActionName: "stack.create", Status: platform.ProcessStatusFinished})
		if tt.stood {
			client.WithServices([]platform.ServiceStack{pool})
		}
		d := lab.birth.d
		d.batch.client, d.batch.stateDir = client, dir
		plan := func(cut bool) {
			b := &pooledBirth{d: d, draft: &planDraft{repository: "app", branch: "add-site", number: 1}, appID: labApp}
			func() {
				defer b.recordMadePools(t.Context(), lab.parts, "app")
				if err := b.importParts(t.Context(), lab.parts, nil); err != nil {
					t.Fatalf("%s: import: %v", tt.name, err)
				}
				client.WithServices([]platform.ServiceStack{pool})
			}()
			if cut {
				return
			}
			// The plan's own stand-up, then a later zerops_standup, which
			// knows of no plan.
			for _, src := range []standupSource{{appID: labApp, foreign: b.foreign}, {appID: labApp}} {
				sp := src.pair(lab.parts[0].tierPair("app", ""))
				sp.dev = &pool
				d.adopt(sp, nil)
				if sp.failed != "" {
					t.Fatalf("%s: adopt: %s", tt.name, sp.failed)
				}
			}
		}
		if tt.cut {
			plan(true)
		}
		plan(false)
		if err := workflow.UpdateServiceMeta(dir, "sitepool", func(m *workflow.ServiceMeta) error {
			m.HQ = &workflow.HQRepoRef{AppID: labApp, Repo: "app"}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		lines := droppedDraftPoolsTurn(t.Context(), client, labMate, dir, hqc, state)

		went := client.CallCount("DeleteService") == 1
		t.Logf("%-55s | Draft closed | %s", tt.name, map[bool]string{true: "goes", false: "stays"}[went])
		if went != tt.goes || len(lines) != 1 || !strings.Contains(lines[0], tt.says) {
			t.Errorf("%s: deleted = %v, want %v; lines = %q", tt.name, went, tt.goes, lines)
		}
	}
}

// importsInto is a project whose import brings services to its list.
type importsInto struct {
	*platform.Mock
	brings []platform.ServiceStack
}

func (c importsInto) ImportServices(ctx context.Context, projectID, yaml string) (*platform.ImportResult, error) {
	defer c.WithServices(c.brings)
	return c.Mock.ImportServices(ctx, projectID, yaml)
}

// NP-FOREIGN-CUT — A birth that ends after Zerops took its import records the
// pool it imported, so the same plan sent again knows it as zcp's.
// witness: internal/tools/pooled_part.go | defer b.recordMadePools(context.WithoutCancel(ctx), parts, repository) → _ = b.recordMadePools
func TestPooledPlan_NPForeignCut_ABirthCutShortRecordsThePoolItImported(t *testing.T) {
	t.Parallel()
	l := newStartLab(t)
	process := func(id, status string) platform.Process {
		return platform.Process{ID: id, ActionName: "stack.create", Status: status}
	}
	made, failed := process("p-pool", platform.ProcessStatusFinished), process("p-db", platform.ProcessStatusFailed)
	pool := liveRuntime("svc-sitepool", "sitepool", "swarm@1")
	l.mock.WithProcess(&made).WithProcess(&failed).WithImportResult(&platform.ImportResult{ServiceStacks: []platform.ImportedServiceStack{
		{ID: pool.ID, Name: pool.Name, Processes: []platform.Process{made}},
		{ID: "svc-db", Name: "db", Processes: []platform.Process{failed}},
	}})
	l.birth.d.batch.client = importsInto{l.mock, []platform.ServiceStack{pool}}
	deps := []workflow.Dependency{{Hostname: "db", Type: "postgresql@18", Mode: "NON_HA", Resolution: workflow.ResolutionCreate}}

	_, err := l.birth.ensurePooledParts(l.ctx(), l.parts, deps, "app", nil)

	if err == nil {
		t.Fatal("the birth stood though its database's creation failed")
	}
	meta, readErr := workflow.ReadServiceMeta(l.stateDir, "sitepool")
	if readErr != nil || meta == nil || meta.DevPool == nil || meta.DevPool.ServiceID != pool.ID {
		t.Errorf("record = %+v (%v), want the imported pool's id kept after %v", meta, readErr, err)
	}
}
