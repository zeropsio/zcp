package ops

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/ops/inventory.go | copy.path == read.leaseRoot && copy.unsaved == 0 && read.content != nil && read.content.crewBacking → false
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
			name: "a crew worktree represents its covered backing copy",
			reads: map[string]inventoryHostRead{
				"pool-1": {repo: repo, leaseRoot: LeaseWorkDir, answered: true,
					content: &inventoryContentRead{crewBacking: true},
					checkouts: []inventoryCheckout{
						{path: LeaseWorkDir, branch: "crewtree/markup", head: "a", unpushed: 1},
						{path: LeaseWorkDir + "/.crew/markup", branch: "crew/markup", head: "b", unpushed: 2},
					},
				},
				"webdev": {repo: repo, answered: true, branches: []inventoryBranch{
					{name: "crew/markup", head: "b", offMain: 2, unpushed: 2},
					{name: "crew/markup", head: "c", offMain: 2, unpushed: 2},
				}},
			},
			want: Inventory{
				Hosts: []InventoryHost{{Host: "pool-1", Answered: true}, {Host: "webdev", Answered: true}},
				Lines: []InventoryLine{
					{Repo: repo, Host: "pool-1", Branch: "crew/markup", Head: "b", Kind: "worktree", Path: LeaseWorkDir + "/.crew/markup", Unpushed: 2},
					{Repo: repo, Host: "webdev", Branch: "crew/markup", Head: "c", Kind: "branch", Unpushed: 2},
				},
			},
		},
		{
			name: "dirty backing contains independent work",
			reads: map[string]inventoryHostRead{
				"pool-1": {repo: repo, leaseRoot: LeaseWorkDir, answered: true,
					content: &inventoryContentRead{crewBacking: true},
					checkouts: []inventoryCheckout{
						{path: LeaseWorkDir, branch: "crewtree/markup", head: "a", unsaved: 1},
						{path: LeaseWorkDir + "/.crew/markup", branch: "crew/markup", head: "b", unpushed: 2},
					},
				},
			},
			want: Inventory{
				Hosts: []InventoryHost{{Host: "pool-1", Answered: true}},
				Lines: []InventoryLine{
					{Repo: repo, Host: "pool-1", Branch: "crewtree/markup", Head: "a", Kind: "lease", Alias: "pool-1", Unsaved: 1},
					{Repo: repo, Host: "pool-1", Branch: "crew/markup", Head: "b", Kind: "worktree", Path: LeaseWorkDir + "/.crew/markup", Unpushed: 2},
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
			} else {
				t.Logf("inventory lines = %+v", got.Lines)
			}
		})
	}
}

const (
	inventorySettledTip  = "1111111111111111111111111111111111111111"
	inventoryFollowupTip = "2222222222222222222222222222222222222222"
	inventoryLandedTip   = "3333333333333333333333333333333333333333"
	inventoryFirstPatch  = "4444444444444444444444444444444444444444"
	inventoryNextPatch   = "5555555555555555555555555555555555555555"

	inventoryFollowupPatches = "@@ tip-patches " + inventoryFollowupTip + " fork 2\n" +
		inventoryFirstPatch + " " + inventorySettledTip + "\n" + inventoryNextPatch + " " + inventoryFollowupTip + "\n"
	inventoryFirstLanding  = "@@ merged-patches first\n" + inventoryFirstPatch + " " + inventorySettledTip + "\n"
	inventorySecondLanding = "@@ merged-patches second\n" + inventoryNextPatch + " " + inventoryLandedTip + "\n"
	inventorySplitHistory  = "@@ landing edit second\n@@ landing second first\n@@ landing first fork\n"
	inventorySplitPatches  = inventoryFollowupPatches + inventorySplitHistory + inventoryFirstLanding + inventorySecondLanding

	inventoryCopiedPatch = "@@ draft-tip " + inventoryLandedTip + " fork\n:100644 100644 base changed M\tsite.html\n" +
		"@@ draft-patches " + inventoryLandedTip + " fork\n" + inventoryFirstPatch + " " + inventoryLandedTip + "\n"
	inventoryExperimentPatch = "@@ draft-source " + inventoryFollowupTip + " fork 1\n" + inventoryFirstPatch + " " + inventoryFollowupTip + "\n"
	inventoryExperimentMore  = "@@ draft-source " + inventoryFollowupTip + " fork 2\n" +
		inventoryFirstPatch + " " + inventorySettledTip + "\n" + inventoryNextPatch + " " + inventoryFollowupTip + "\n"
)

// witness: internal/ops/inventory.go | !r.settlement.open[branch] && r.content.inDraft[head] → false
func TestInventory_INSettled_ReportsOnlyTheWorkStillOpen(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, head, facts string
		unsaved           int
		checkedOut        bool
		open              bool
		want              []InventoryLine
	}{
		{name: "settled branch with no copy", head: inventorySettledTip, want: []InventoryLine{}},
		{name: "settled head in a clean worktree", head: inventorySettledTip, checkedOut: true, want: []InventoryLine{}},
		{name: "squashed branch with no copy", head: "squashed", facts: "@@ held squashed\n", want: []InventoryLine{}},
		{name: "squashed head in a clean worktree", head: "squashed", facts: "@@ held squashed\n", checkedOut: true, want: []InventoryLine{}},
		{name: "branch one past the settled head landed in a second change", head: inventoryFollowupTip, facts: inventorySplitPatches, want: []InventoryLine{}},
		{name: "new edits on the old head", head: inventorySettledTip, unsaved: 1, checkedOut: true, want: []InventoryLine{
			{Repo: "app", Host: "dev", Branch: "topic", Head: inventorySettledTip, Kind: "worktree", Path: "/tmp/topic", Unsaved: 1},
		}},
		{name: "new commit on the same branch", head: inventoryFollowupTip, facts: inventoryFollowupPatches + inventorySplitHistory + inventoryFirstLanding, want: []InventoryLine{
			{Repo: "app", Host: "dev", Branch: "topic", Head: inventoryFollowupTip, Kind: "branch", Unpushed: 1},
		}},
		{name: "experiment copied at another commit into a Draft", head: inventoryFollowupTip, checkedOut: true,
			facts: inventoryCopiedPatch + inventoryExperimentPatch, want: []InventoryLine{}},
		{name: "another Draft has the patch but this branch has its own Draft", head: inventoryFollowupTip, checkedOut: true, open: true,
			facts: inventoryCopiedPatch + inventoryExperimentPatch, want: []InventoryLine{
				{Repo: "app", Host: "dev", Branch: "topic", Head: inventoryFollowupTip, Kind: "worktree", Path: "/tmp/topic", Unpushed: 1},
			}},
		{name: "unpushed experiment follow-up stays", head: inventoryFollowupTip, facts: inventoryCopiedPatch + inventoryExperimentMore, want: []InventoryLine{
			{Repo: "app", Host: "dev", Branch: "topic", Head: inventoryFollowupTip, Kind: "branch", Unpushed: 1},
		}},
		{name: "unsaved experiment follow-up stays", head: inventoryFollowupTip, checkedOut: true, unsaved: 1,
			facts: inventoryCopiedPatch + inventoryExperimentPatch, want: []InventoryLine{
				{Repo: "app", Host: "dev", Branch: "topic", Head: inventoryFollowupTip, Kind: "worktree", Path: "/tmp/topic", Unsaved: 1},
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			content := inventoryContentOnMain(tt.facts)
			read := inventoryHostRead{
				repo: "app", answered: true,
				settlement: inventorySettlement{heads: map[string]string{"topic": inventorySettledTip}, open: map[string]bool{"topic": tt.open}},
				content:    &content,
				branches:   []inventoryBranch{{name: "topic", head: tt.head, unpushed: 1, offMain: 1}},
			}
			if tt.checkedOut {
				read.checkouts = []inventoryCheckout{{path: "/tmp/topic", branch: "topic", head: tt.head, unsaved: tt.unsaved, unpushed: 1}}
			}
			got := inventoryLines(map[string]inventoryHostRead{"dev": read}).Lines
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("inventory lines = %+v, want %+v", got, tt.want)
			}
			t.Logf("inventory lines = %+v", got)
		})
	}
}

// witness: internal/ops/inventory_settlement.go | if !settlement.open[branch] && read.held[head] == inventoryPatchesHeld { → if read.held[head] == inventoryPatchesHeld {
func TestInventory_INPrune_UsesOnlyTheNewestSettledChange(t *testing.T) {
	t.Parallel()
	app := "app"
	head, landed := inventoryLandedTip, inventorySettledTip
	merged := hq.MateChange{Repo: "code", Branch: "topic", Number: 1, State: hq.ChangeMerged, Head: &head, LandedHead: &landed}
	dropped := hq.MateChange{Repo: "code", Branch: "topic", Number: 2, State: hq.ChangeClosed, Head: &head}
	open := hq.MateChange{Repo: "code", Branch: "topic", Number: 3, State: hq.ChangeOpen, Head: &head}
	const candidate = "@@ branch topic " + inventoryFollowupTip + "\n"
	const reportedMerged = `{"inventoryBranches":[{"repo":"code","branch":"topic","state":"merged","head":"` + inventorySettledTip + `"}]}`
	recent := make([]hq.MateChange, 0, 10)
	for number := 11; number >= 2; number-- {
		recent = append(recent, hq.MateChange{Repo: "code", Branch: "later-" + strconv.Itoa(number), Number: number, State: hq.ChangeMerged, Head: &head})
	}
	for _, tt := range []struct {
		name, app, facts string
		changes          []hq.MateChange
		reported         string
		want             string
		checkPrune       bool
	}{
		{name: "the head merged", app: app, changes: []hq.MateChange{merged}, want: landed},
		{name: "the newest head dropped", app: app, changes: []hq.MateChange{dropped, merged}, want: head},
		{name: "all work landed across two changes", app: app, changes: []hq.MateChange{merged}, facts: candidate + inventorySplitPatches, want: inventoryFollowupTip},
		{name: "a later commit is still new", app: app, changes: []hq.MateChange{merged}, facts: candidate + inventoryFollowupPatches + inventorySplitHistory + inventoryFirstLanding, want: landed},
		{name: "the tree alone matches", app: app, changes: []hq.MateChange{merged}, facts: candidate + "@@ held " + inventoryFollowupTip + "\n", want: landed},
		{name: "a newer change is open", app: app, changes: []hq.MateChange{open, merged}, facts: candidate + inventorySplitPatches},
		{name: "the eleventh-latest merged branch", app: app, changes: recent, reported: reportedMerged, want: landed, checkPrune: true},
		{name: "reported dropped branch", app: app, changes: recent, reported: `{"inventoryBranches":[{"repo":"code","branch":"topic","state":"closed","head":"` + inventoryLandedTip + `"}]}`, want: head},
		{name: "reported unknown branch", app: app, reported: `{"inventoryBranches":[{"repo":"code","branch":"topic","state":"unknown","head":null}]}`},
		{name: "reported branch in another repository", app: app, reported: `{"inventoryBranches":[{"repo":"other","branch":"topic","state":"merged","head":"` + inventorySettledTip + `"}]}`},
		{name: "another application", app: "other", changes: []hq.MateChange{merged}, reported: reportedMerged},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := hq.MateState{AppID: &app, Changes: tt.changes}
			if tt.reported != "" {
				if err := json.Unmarshal([]byte(tt.reported), &state); err != nil {
					t.Fatal(err)
				}
			}
			settlement := inventoryPruneSettlementFor(state, inventoryTarget{app: tt.app, repo: "code"})
			got := inventoryPruneHeads(settlement, inventoryContentOnMain(tt.facts))["topic"]
			if got != tt.want {
				t.Errorf("head authorized for deletion = %q, want %q", got, tt.want)
			}
			if tt.checkPrune {
				const origin = "https://hq.example.test"
				ssh := &mockSSHDeployer{}
				service := InventoryService{Host: "dev", Repo: "code", Root: "/checkout", RemoteURL: origin + "/git/org/app/code.git"}
				if err := PruneInventoryBranches(t.Context(), LeaseDeps{SSH: ssh}, origin, state, []InventoryService{service}); err != nil {
					t.Fatal(err)
				}
				wantArgs := " 'refs/heads/topic' '" + tt.want + "'"
				if len(ssh.calls) != 1 || ssh.calls[0].hostname != "dev" || !strings.HasSuffix(ssh.calls[0].command, wantArgs) {
					t.Errorf("cleanup calls = %+v, want one call to dev ending in %s", ssh.calls, wantArgs)
				}
			}
		})
	}
}

// witness: internal/ops/inventory_content.go | return !exists || at >= fork → return exists && at >= fork
func TestInventory_INContent_ProvesTheBranchChangeIsAlreadyHeld(t *testing.T) {
	t.Parallel()
	const first = ":100644 100644 old new M\tfirst file"
	const second = ":100644 100644 x y M\tsecond file "
	const delta = first + "\n" + second + "\n"
	const tip = "@@ tip topic fork\n" + delta
	for _, tt := range []struct {
		name, facts, head string
		want              inventoryContentProof
	}{
		{name: "net change already on main", facts: "@@ held topic\n", want: inventoryTreeHeld},
		{name: "the main tree has all the changed paths", facts: tip + "@@ tree\n" +
			"100644 blob new\tfirst file\n100644 blob y\tsecond file \n100644 blob extra\tunrelated\n", want: inventoryTreeHeld},
		{name: "main has a different file mode", facts: tip + "@@ tree\n" +
			"100755 blob new\tfirst file\n100644 blob y\tsecond file \n"},
		{name: "squashed then edited again", facts: tip + "@@ landing newest squash\n" +
			":100644 100644 new later M\tfirst file\n@@ landing squash fork\n" + delta, want: inventoryTreeHeld},
		{name: "only part appeared in a main commit", facts: tip + "@@ landing squash fork\n" + first + "\n"},
		{name: "same change from before this branch", facts: tip + "@@ landing after fork\n@@ landing fork before\n" +
			"@@ landing before prior\n" + delta},
		{name: "fork outside the observed history", facts: tip + "@@ landing squash other\n" + delta},
		{name: "patches landed across two squashes", facts: inventorySplitPatches, head: inventoryFollowupTip, want: inventoryPatchesHeld},
		{name: "one patch has no landing", facts: inventoryFollowupPatches + inventorySplitHistory + inventoryFirstLanding, head: inventoryFollowupTip},
		{name: "a patch match from before the fork", facts: inventoryFollowupPatches + "@@ landing first fork\n@@ landing fork second\n@@ landing second parent\n" +
			inventoryFirstLanding + inventorySecondLanding, head: inventoryFollowupTip},
		{name: "source is missing a blob", facts: inventorySplitPatches + "incomplete\n", head: inventoryFollowupTip},
		{name: "not every commit produced a patch", facts: "@@ tip-patches " + inventoryFollowupTip + " fork 2\n" +
			inventoryFirstPatch + " " + inventorySettledTip + "\n" + inventorySplitHistory + inventoryFirstLanding, head: inventoryFollowupTip},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			head := tt.head
			if head == "" {
				head = "topic"
			}
			if got := inventoryContentOnMain(tt.facts).held[head]; got != tt.want {
				t.Errorf("content proof = %v, want %v", got, tt.want)
			}
		})
	}
}
