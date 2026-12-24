package ops

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/ops/inventory.go | copy.path == read.leaseRoot && copy.unsaved == 0 && read.content != nil && read.content.crewBacking → false
// witness: internal/ops/inventory.go | copy.unsaved == 0 && copy.path != read.leaseRoot → copy.unsaved == 0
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
			name: "a lease keeps its line when its work is on main",
			reads: map[string]inventoryHostRead{
				"pool-1": {repo: repo, leaseRoot: LeaseWorkDir, answered: true,
					content: &inventoryContentRead{held: map[string]inventoryContentProof{"a": inventoryPatchesHeld}},
					checkouts: []inventoryCheckout{
						{path: LeaseWorkDir, branch: "layout", head: "a", unpushed: 1},
						{path: path, branch: "beside", head: "a", unpushed: 1},
					},
				},
			},
			want: Inventory{
				Hosts: []InventoryHost{{Host: "pool-1", Answered: true}},
				Lines: []InventoryLine{{Repo: repo, Host: "pool-1", Branch: "layout", Head: "a", Kind: "lease", Alias: "pool-1"}},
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

// witness: internal/ops/inventory.go | !r.draftBranches[branch] && r.content.inDraft[head] → false
func TestInventory_INSettled_ReportsGitHeads(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, head, facts string
		unsaved           int
		checkedOut        bool
		open              bool
		want              []InventoryLine
	}{
		{name: "settled branch with no copy", head: inventorySettledTip, want: []InventoryLine{
			{Repo: "app", Host: "dev", Branch: "topic", Head: inventorySettledTip, Kind: "branch", Unpushed: 1},
		}},
		{name: "settled head in a clean worktree", head: inventorySettledTip, checkedOut: true, want: []InventoryLine{
			{Repo: "app", Host: "dev", Branch: "topic", Head: inventorySettledTip, Kind: "worktree", Path: "/tmp/topic", Unpushed: 1},
		}},
		{name: "squashed branch with no copy", head: inventorySettledTip, facts: "@@ held " + inventorySettledTip + "\n", want: []InventoryLine{}},
		{name: "squashed head in a clean worktree", head: inventorySettledTip, facts: "@@ held " + inventorySettledTip + "\n", checkedOut: true, want: []InventoryLine{}},
		{name: "branch one past the settled head landed in a second change", head: inventoryFollowupTip, facts: inventorySplitPatches, want: []InventoryLine{}},
		{name: "new edits on the old head", head: inventorySettledTip, unsaved: 1, checkedOut: true, want: []InventoryLine{
			{Repo: "app", Host: "dev", Branch: "topic", Head: inventorySettledTip, Kind: "worktree", Path: "/tmp/topic", Unsaved: 1, Unpushed: 1},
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
			app, settledHead, draftHead := "app-id", inventorySettledTip, inventoryLandedTip
			state := hq.MateFacts{AppID: &app, Changes: []hq.MateChange{
				{Branch: "topic", Number: 1, State: hq.ChangeMerged, Repos: []hq.ChangeRepo{{Repo: "app", Head: &settledHead}}},
				{Branch: "combined", Number: 2, State: hq.ChangeOpen, Repos: []hq.ChangeRepo{{Repo: "app", Head: &draftHead}}},
			}}
			if tt.open {
				state.Changes = append(state.Changes, hq.MateChange{Branch: "topic", Number: 3, State: hq.ChangeOpen, Repos: []hq.ChangeRepo{{Repo: "app", Head: &tt.head}}})
			}
			gitFacts := []string{"@@ inventory"}
			if tt.checkedOut {
				gitFacts = append(gitFacts, "/tmp/topic", "topic", tt.head, strconv.Itoa(tt.unsaved), "1")
			}
			gitFacts = append(gitFacts, "@@ branches", "topic", tt.head, "1", "1", "@@ done", "")
			ssh := &ctxSSH{fn: func(_ context.Context, _, cmd string) ([]byte, error) {
				switch {
				case strings.Contains(cmd, "@@ inventory"):
					return []byte(strings.Join(gitFacts, "\x00")), nil
				case strings.Contains(cmd, "@@ tip"):
					return []byte(tt.facts), nil
				default:
					return nil, nil
				}
			}}
			targets := map[string]inventoryTarget{"dev": {host: "dev", app: app, repo: "app", root: "/tmp/topic"}}
			got, err := observeInventory(t.Context(), LeaseDeps{SSH: ssh}, targets, hq.HeardMateRead(state))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Lines, tt.want) {
				t.Errorf("inventory lines = %+v, want %+v", got.Lines, tt.want)
			}
			t.Logf("inventory lines = %+v", got.Lines)
		})
	}
}

// witness: internal/ops/inventory_settlement.go | return appErr → return nil
func TestInventory_INPrune_UsesHQBranchAnswers(t *testing.T) {
	t.Parallel()
	const repo, branch = "code", "topic"
	app := "app"
	head, landed, merge := inventoryLandedTip, inventorySettledTip, "4444444444444444444444444444444444444444"
	merged := hq.InventoryBranch{Repo: repo, Branch: branch, State: hq.ChangeMerged, Head: &landed}
	closed := hq.InventoryBranch{Repo: repo, Branch: branch, State: hq.ChangeClosed, Head: &head}
	open := hq.InventoryBranch{Repo: repo, Branch: branch, State: hq.ChangeOpen, Head: &head}
	unknown := hq.InventoryBranch{Repo: repo, Branch: branch, State: hq.InventoryBranchUnknown}
	otherRepo := hq.InventoryBranch{Repo: "other", Branch: branch, State: hq.ChangeMerged, Head: &landed}
	const candidate = "@@ branch topic " + inventoryFollowupTip + "\n"
	recent := []hq.MateChange{{Branch: branch, Number: 1, State: hq.ChangeMerged, Repos: []hq.ChangeRepo{{Repo: repo, Head: &head, LandedHead: &landed, MergedSha: &merge}}}}
	var later []hq.MateChange
	for number := 12; number >= 2; number-- {
		later = append(later, hq.MateChange{Branch: "later-" + strconv.Itoa(number), Number: number, State: hq.ChangeMerged, Repos: []hq.ChangeRepo{{Repo: repo, Head: &head}}})
	}
	for _, tt := range []struct {
		name, facts, want string
		answer            *hq.InventoryBranch
		changes           []hq.MateChange
		down, otherApp    bool
	}{
		{name: "merged beyond recent changes", answer: &merged, changes: later, want: landed},
		{name: "closed", answer: &closed, want: head},
		{name: "HQ unavailable", answer: &merged, down: true},
		{name: "recent change with no answer", changes: recent, facts: candidate + inventorySplitPatches},
		{name: "eleven later settlements with no answer", changes: later},
		{name: "open even after the patches landed", answer: &open, changes: recent, facts: candidate + inventorySplitPatches},
		{name: "settled head with later patches on the branch", answer: &merged, changes: recent, facts: candidate + inventorySplitPatches, want: landed},
		{name: "unknown and every patch landed", answer: &unknown, changes: recent, facts: candidate + inventorySplitPatches, want: inventoryFollowupTip},
		{name: "unknown and some work remains", answer: &unknown, changes: recent, facts: candidate + inventoryFollowupPatches + inventorySplitHistory + inventoryFirstLanding},
		{name: "unknown and only the tree matches", answer: &unknown, changes: recent, facts: candidate + "@@ held " + inventoryFollowupTip + "\n"},
		{name: "another repository", answer: &otherRepo},
		{name: "another application", answer: &merged, otherApp: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := hq.MateFacts{AppID: &app, Changes: tt.changes}
			if tt.answer != nil {
				state.InventoryBranches = []hq.InventoryBranch{*tt.answer}
			}
			read := hq.HeardMateRead(state)
			if tt.down {
				read = hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
			}
			service := InventoryService{Host: "dev", App: app, Repo: repo, Root: "/checkout"}
			if tt.otherApp {
				service.App = "other"
			}
			ssh := &mockSSHDeployer{output: []byte(tt.facts)}
			err := PruneInventoryBranches(t.Context(), LeaseDeps{SSH: ssh, StateDir: t.TempDir()}, read, []InventoryService{service})
			if tt.down {
				if !hq.IsUnavailable(err) {
					t.Errorf("read HQ did not answer: %v, want HQ unavailable", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			var deletes []sshCall
			for _, call := range ssh.calls {
				if strings.Contains(call.command, "update-ref --no-deref -d") {
					deletes = append(deletes, call)
				}
			}
			if tt.want == "" {
				if len(deletes) != 0 {
					t.Fatalf("cleanup deleted a ref without evidence: %+v", deletes)
				}
				return
			}
			wantArgs := " 'refs/heads/topic' '" + tt.want + "'"
			if len(deletes) != 1 || deletes[0].hostname != "dev" || !strings.HasSuffix(deletes[0].command, wantArgs) {
				t.Errorf("cleanup calls = %+v, want one deletion on dev ending in %s", deletes, wantArgs)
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
