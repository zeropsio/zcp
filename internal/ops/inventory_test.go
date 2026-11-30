package ops

import (
	"reflect"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/ops/inventory.go | checkedOut[branch.name] || branch.name == leaseDefaultBranch || branch.offMain == 0 → checkedOut[branch.name] || branch.name == leaseDefaultBranch || branch.unpushed == 0
func TestInventory_INProjection_ReportsEachObservedCopyAndBranch(t *testing.T) {
	t.Parallel()
	const repo = "app"
	const path = "/tmp/feature"
	const address = "https://webdev.example.test"
	for _, tt := range []struct {
		name  string
		reads map[string]inventoryHostRead
		want  Inventory
	}{
		{
			name: "pool checkout holds unsaved files",
			reads: map[string]inventoryHostRead{
				"pool-1": {repo: repo, leaseRoot: LeaseWorkDir, answered: true, checkouts: []inventoryCheckout{
					{path: LeaseWorkDir, branch: "layout", head: "a", unsaved: 2, unpushed: 1},
				}},
			},
			want: Inventory{
				Hosts: []InventoryHost{{Host: "pool-1", Answered: true}},
				Lines: []InventoryLine{{Repo: repo, Host: "pool-1", Branch: "layout", Head: "a", Kind: "lease",
					Alias: "pool-1", Unsaved: 2, Unpushed: 1}},
			},
		},
		{
			name: "other checkouts carry their own paths",
			reads: map[string]inventoryHostRead{
				"webdev": {repo: repo, answered: true, checkouts: []inventoryCheckout{
					{path: path, branch: "layout", head: "a", unsaved: 1},
					{path: "/var/www", branch: "main", head: "b"},
				}},
			},
			want: Inventory{
				Hosts: []InventoryHost{{Host: "webdev", Answered: true}},
				Lines: []InventoryLine{
					{Repo: repo, Host: "webdev", Branch: "layout", Head: "a", Kind: "worktree", Path: path, Unsaved: 1},
					{Repo: repo, Host: "webdev", Branch: "main", Head: "b", Kind: "worktree", Path: "/var/www"},
				},
			},
		},
		{
			name: "branches off main without a checkout",
			reads: map[string]inventoryHostRead{
				"webdev": {repo: repo, answered: true,
					checkouts: []inventoryCheckout{{path: path, branch: "checked-out", head: "d"}},
					branches: []inventoryBranch{
						{name: "checked-out", head: "d", offMain: 2, unpushed: 2},
						{name: "main", head: "e", offMain: 1, unpushed: 1},
						{name: "merged", head: "b", unpushed: 1},
						{name: "pushed", head: "c", offMain: 1},
						{name: "unpublished", head: "a", offMain: 3, unpushed: 3},
					}},
			},
			want: Inventory{
				Hosts: []InventoryHost{{Host: "webdev", Answered: true}},
				Lines: []InventoryLine{
					{Repo: repo, Host: "webdev", Branch: "checked-out", Head: "d", Kind: "worktree", Path: path},
					{Repo: repo, Host: "webdev", Branch: "pushed", Head: "c", Kind: "branch"},
					{Repo: repo, Host: "webdev", Branch: "unpublished", Head: "a", Kind: "branch", Unpushed: 3},
				},
			},
		},
		{
			name: "one of two hosts does not answer",
			reads: map[string]inventoryHostRead{
				"pool-1": {repo: repo, leaseRoot: LeaseWorkDir, checkouts: []inventoryCheckout{
					{path: LeaseWorkDir, branch: "unread", head: "a", unsaved: 1},
				}},
				"webdev": {repo: repo, answered: true, branches: []inventoryBranch{
					{name: "unpublished", head: "b", offMain: 2, unpushed: 2},
				}},
			},
			want: Inventory{
				Hosts: []InventoryHost{{Host: "pool-1"}, {Host: "webdev", Answered: true}},
				Lines: []InventoryLine{{Repo: repo, Host: "webdev", Branch: "unpublished", Head: "b", Kind: "branch", Unpushed: 2}},
			},
		},
		{
			name: "released place is observed empty",
			reads: map[string]inventoryHostRead{
				"pool-1": {answered: true},
				"webdev": {answered: true},
			},
			want: Inventory{Hosts: []InventoryHost{{Host: "pool-1", Answered: true}, {Host: "webdev", Answered: true}}, Lines: []InventoryLine{}},
		},
		{
			name: "unanswered place is still named",
			reads: map[string]inventoryHostRead{
				"pool-1": {},
				"webdev": {answered: true},
			},
			want: Inventory{Hosts: []InventoryHost{{Host: "pool-1"}, {Host: "webdev", Answered: true}}, Lines: []InventoryLine{}},
		},
		{
			name: "only running copy has an address",
			reads: map[string]inventoryHostRead{
				"webdev": {repo: repo, answered: true, checkouts: []inventoryCheckout{
					{path: "/tmp/crashed", branch: "crashed", head: "c"},
					{path: "/tmp/running", branch: "running", head: "r"},
					{path: "/tmp/stopped", branch: "stopped", head: "s"},
				}, servers: []inventoryServer{
					{directory: "/tmp/crashed", state: topology.DevServerState{Status: "crashed", URL: address}},
					{directory: "/tmp/running/subdir", state: topology.DevServerState{Status: "running", URL: address}},
					{directory: "/tmp/stopped", state: topology.DevServerState{Status: "stopped", URL: address}},
				}},
			},
			want: Inventory{
				Hosts: []InventoryHost{{Host: "webdev", Answered: true}},
				Lines: []InventoryLine{
					{Repo: repo, Host: "webdev", Branch: "crashed", Head: "c", Kind: "worktree", Path: "/tmp/crashed"},
					{Repo: repo, Host: "webdev", Branch: "running", Head: "r", Kind: "worktree", Path: "/tmp/running", Address: address},
					{Repo: repo, Host: "webdev", Branch: "stopped", Head: "s", Kind: "worktree", Path: "/tmp/stopped"},
				},
			},
		},
		{
			name: "no repository has empty arrays",
			want: Inventory{Hosts: []InventoryHost{}, Lines: []InventoryLine{}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := inventoryLines(tt.reads); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("inventory = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// witness: internal/ops/inventory.go | (head == r.settledHeads[branch] || r.contentOnMain[head]) → r.contentOnMain[head]
func TestInventory_INSettled_ReportsOnlyTheWorkStillOpen(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		head        string
		unsaved     int
		checkedOut  bool
		alreadyHeld bool
		want        []InventoryLine
	}{
		{name: "settled branch with no copy", head: "settled", want: []InventoryLine{}},
		{name: "settled head in a clean worktree", head: "settled", checkedOut: true, want: []InventoryLine{}},
		{name: "squashed branch with no copy", head: "squashed", alreadyHeld: true, want: []InventoryLine{}},
		{name: "squashed head in a clean worktree", head: "squashed", alreadyHeld: true, checkedOut: true, want: []InventoryLine{}},
		{name: "new edits on the old head", head: "settled", unsaved: 1, checkedOut: true, want: []InventoryLine{
			{Repo: "app", Host: "dev", Branch: "topic", Head: "settled", Kind: "worktree", Path: "/tmp/topic", Unsaved: 1},
		}},
		{name: "new commit on the same branch", head: "new", want: []InventoryLine{
			{Repo: "app", Host: "dev", Branch: "topic", Head: "new", Kind: "branch", Unpushed: 1},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			read := inventoryHostRead{
				repo: "app", answered: true,
				settledHeads:  map[string]string{"topic": "settled"},
				contentOnMain: map[string]bool{tt.head: tt.alreadyHeld},
				branches:      []inventoryBranch{{name: "topic", head: tt.head, unpushed: 1, offMain: 1}},
			}
			if tt.checkedOut {
				read.checkouts = []inventoryCheckout{{path: "/tmp/topic", branch: "topic", head: tt.head, unsaved: tt.unsaved, unpushed: 1}}
			}
			got := inventoryLines(map[string]inventoryHostRead{"dev": read}).Lines
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("inventory lines = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// witness: internal/ops/inventory_settlement.go | !change.Settled() || hq.LatestChangeOn(state.Changes, change.Repo, change.Branch) != change { → !change.Settled() {
func TestInventory_INPrune_UsesOnlyTheNewestSettledChange(t *testing.T) {
	t.Parallel()
	app := "app"
	head := "1111111111111111111111111111111111111111"
	landed := "2222222222222222222222222222222222222222"
	merged := hq.MateChange{Repo: "code", Branch: "topic", Number: 1, State: hq.ChangeMerged, Head: &head, LandedHead: &landed}
	dropped := hq.MateChange{Repo: "code", Branch: "topic", Number: 2, State: hq.ChangeClosed, Head: &head}
	open := hq.MateChange{Repo: "code", Branch: "topic", Number: 3, State: hq.ChangeOpen, Head: &head}
	for _, tt := range []struct {
		name    string
		app     string
		changes []hq.MateChange
		want    string
	}{
		{name: "the head merged", app: app, changes: []hq.MateChange{merged}, want: landed},
		{name: "the newest head dropped", app: app, changes: []hq.MateChange{dropped, merged}, want: head},
		{name: "a newer change is open", app: app, changes: []hq.MateChange{open, merged}},
		{name: "another application", app: "other", changes: []hq.MateChange{merged}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := hq.MateState{AppID: &app, Changes: tt.changes}
			got := settledInventoryHeads(state, inventoryTarget{app: tt.app, repo: "code"})["topic"]
			if got != tt.want {
				t.Errorf("settled head = %q, want %q", got, tt.want)
			}
		})
	}
}

// witness: internal/ops/inventory_content.go | history[:fork] → history[fork:]
func TestInventory_INContent_ProvesTheBranchChangeIsAlreadyHeld(t *testing.T) {
	t.Parallel()
	const first = ":100644 100644 old new M\tfirst file"
	const second = ":100644 100644 x y M\tsecond file "
	const delta = first + "\n" + second + "\n"
	const tip = "@@ tip topic fork\n" + delta
	for _, tt := range []struct {
		name, facts string
		want        bool
	}{
		{name: "net change already on main", facts: "@@ held topic\n", want: true},
		{name: "the main tree has all the changed paths", facts: tip + "@@ tree\n" +
			"100644 blob new\tfirst file\n100644 blob y\tsecond file \n100644 blob extra\tunrelated\n", want: true},
		{name: "main has a different file mode", facts: tip + "@@ tree\n" +
			"100755 blob new\tfirst file\n100644 blob y\tsecond file \n"},
		{name: "squashed then edited again", facts: tip + "@@ landing newest squash\n" +
			":100644 100644 new later M\tfirst file\n@@ landing squash fork\n" + delta, want: true},
		{name: "only part appeared in a main commit", facts: tip + "@@ landing squash fork\n" + first + "\n"},
		{name: "same change from before this branch", facts: tip + "@@ landing after fork\n@@ landing fork before\n" +
			"@@ landing before prior\n" + delta},
		{name: "fork outside the observed history", facts: tip + "@@ landing squash other\n" + delta},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := inventoryContentOnMain(tt.facts)["topic"]; got != tt.want {
				t.Errorf("main holds the branch change = %v, want %v", got, tt.want)
			}
		})
	}
}
