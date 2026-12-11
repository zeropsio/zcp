package ops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/inventory_git.go | GIT_OPTIONAL_LOCKS=0 → GIT_OPTIONAL_LOCKS=1
func TestInventory_INRead_ObservesWorkWithoutTakingLeaseLocks(t *testing.T) {
	t.Parallel()
	const alias = "devpool-3"
	const head = "1111111111111111111111111111111111111111"
	app, draftHead := "app", inventoryLandedTip
	leased := InventoryLine{Repo: "app", Host: alias, Kind: "lease", Alias: alias, Branch: "feat", Head: head, Unsaved: 2, Unpushed: 1}
	plain := InventoryLine{Repo: "app", Host: "webdev", Kind: "worktree", Path: DevRepoRoot, Branch: "feat", Head: head, Unsaved: 2, Unpushed: 1}
	for _, tt := range []struct {
		name        string
		lease       bool
		released    bool
		silent      string
		plain       bool
		slowContent bool
		draft       bool
		wantHosts   []InventoryHost
		wantLines   []InventoryLine
	}{
		{
			name: "held lease is read while its record lock is held", lease: true,
			wantHosts: []InventoryHost{{Host: alias, Answered: true}}, wantLines: []InventoryLine{leased},
		},
		{
			name: "released lease is observed empty", lease: true, released: true,
			wantHosts: []InventoryHost{{Host: alias, Answered: true}}, wantLines: []InventoryLine{},
		},
		{
			name: "one deadline leaves an unanswered lease", lease: true, silent: alias, plain: true,
			wantHosts: []InventoryHost{{Host: alias}, {Host: "webdev", Answered: true}}, wantLines: []InventoryLine{plain},
		},
		{
			name: "the only host never answers", plain: true, silent: "webdev",
		},
		{
			name: "slow content comparison keeps the observed checkout", plain: true, slowContent: true,
			wantHosts: []InventoryHost{{Host: "webdev", Answered: true}}, wantLines: []InventoryLine{plain},
		},
		{
			name:  "a patch-copied experiment is represented by its Draft",
			plain: true, draft: true,
			wantHosts: []InventoryHost{{Host: "webdev", Answered: true}}, wantLines: []InventoryLine{},
		},
		{
			name:      "no repository needs no project access",
			wantHosts: []InventoryHost{}, wantLines: []InventoryLine{},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx := newLeaseFixture(t)
			var services []InventoryService
			if tt.lease {
				rec := leaseRecord{
					PoolHostname: testPoolHost, PoolServiceID: "svc-pool", ContainerID: "c-3", ContainerNumber: 3,
					ContainerHostname: "node-id-3.runtime.devpool.zerops", Lease: testLease, Branch: "feat",
					HQ: &hq.RepoRef{AppID: app, Repo: "app"},
				}
				// Seed the private fixture before the reader or any lease lock exists.
				if err := writeLeaseRecordLocked(fx.stateDir, rec); err != nil {
					t.Fatal(err)
				}
				if !tt.released {
					fx.swarm.containers = []platform.SwarmContainer{reservedContainer("c-3", 3)}
				}
			}
			if tt.plain {
				services = append(services, InventoryService{Host: "webdev", App: app, Repo: "app", Root: DevRepoRoot})
			}
			var state hq.MateState
			if tt.draft {
				state.AppID = &app
				state.Changes = []hq.MateChange{{Branch: "combined", State: hq.ChangeOpen, Number: 7, Repos: []hq.ChangeRepo{{Repo: "app", Head: &draftHead}}}}
			}
			ssh := &ctxSSH{fn: func(ctx context.Context, host, cmd string) ([]byte, error) {
				if tt.released {
					t.Error("inventory read a released place over SSH")
				}
				if strings.Contains(cmd, "@@zcp-devsup declaration") {
					return []byte("@@zcp-devsup version 127\n@@zcp-devsup listen 0\n@@zcp-devsup declaration 1\n"), nil
				}
				if !strings.Contains(cmd, "GIT_OPTIONAL_LOCKS=0") || strings.Contains(cmd, " fetch ") {
					t.Error("inventory's Git read could acquire a lock or fetch")
					return nil, errors.New("unexpected Git command")
				}
				if host == tt.silent {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				if strings.Contains(cmd, "@@ tip") {
					if tt.draft {
						if !strings.HasSuffix(cmd, " '"+draftHead+"' '' '' '"+head+"'") {
							t.Errorf("inventory did not address HQ's Draft head")
						}
						return []byte(inventoryCopiedPatch + strings.Replace(inventoryExperimentPatch, inventoryFollowupTip, head, 2)), nil
					}
					if tt.slowContent {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					return nil, nil
				}
				files := "2"
				if tt.draft {
					files = "0"
				}
				return []byte(strings.Join([]string{"@@ inventory", DevRepoRoot, "feat", head, files, "1", "@@ branches", "feat", head, "1", "1", "@@ done", ""}, "\x00")), nil
			}}
			fx.deps.SSH = ssh
			var before []leaseRecord
			if tt.lease {
				var err error
				before, err = readLeaseRecords(fx.stateDir)
				if err != nil {
					t.Fatal(err)
				}
			}
			synctest.Test(t, func(t *testing.T) {
				if tt.lease && !tt.released {
					unlock, err := lockLeaseRecord(fx.stateDir, alias)
					if err != nil {
						t.Fatal(err)
					}
					defer unlock()
				}
				const budget = 3 * time.Second
				start := time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), budget)
				defer cancel()
				got, err := ReadInventory(ctx, fx.stateDir, hq.HeardMateRead(state), services, func(context.Context) (LeaseDeps, error) {
					if len(services) == 0 && !tt.lease {
						t.Error("an empty inventory resolved project access")
					}
					return fx.deps, nil
				})
				if (err != nil) != (tt.wantHosts == nil) || !reflect.DeepEqual(got.Hosts, tt.wantHosts) || !reflect.DeepEqual(got.Lines, tt.wantLines) {
					t.Errorf("inventory = %+v, error = %v, want %+v %+v", got, err, tt.wantHosts, tt.wantLines)
				}
				if (tt.silent != "" || tt.slowContent) && time.Since(start) != budget {
					t.Errorf("an unanswered host took %s, want %s", time.Since(start), budget)
				}
			})
			after, err := readLeaseRecords(fx.stateDir)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("inventory changed the lease records")
			}
			if !tt.lease || tt.released {
				if _, err := os.Stat(filepath.Join(fx.stateDir, leaseLocksDir)); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("inventory created a lease lock")
				}
			}
			swarm := fx.swarm
			if len(swarm.acquireReqs)+len(swarm.releases)+len(swarm.starts)+len(swarm.stops)+len(swarm.deletes)+swarm.rollouts != 0 {
				t.Fatal("inventory changed a container's reservation or state")
			}
		})
	}
}
