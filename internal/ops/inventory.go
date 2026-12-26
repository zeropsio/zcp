package ops

import (
	"maps"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/topology"
)

// Inventory is one observation of the repositories' working copies and branches.
type Inventory struct {
	Hosts []InventoryHost `json:"hosts"`
	Lines []InventoryLine `json:"lines"`
}

// InventoryHost says whether a host's Git facts were observed.
type InventoryHost struct {
	Host     string `json:"host"`
	Answered bool   `json:"answered"`
}

// InventoryLine describes one checkout or a local branch without a checkout.
type InventoryLine struct {
	Repo     string `json:"repo"`
	Host     string `json:"host"`
	Branch   string `json:"branch"`
	Head     string `json:"head"`
	Kind     string `json:"kind"`
	Alias    string `json:"alias,omitempty"`
	Path     string `json:"path,omitempty"`
	Unsaved  int    `json:"unsaved"`
	Unpushed int    `json:"unpushed"`
	Address  string `json:"address,omitempty"`
}

type inventoryHostRead struct {
	app, repo, leaseRoot string
	answered             bool
	silent               error
	checkouts            []inventoryCheckout
	branches             []inventoryBranch
	servers              []inventoryServer
	draftBranches        map[string]bool
	content              *inventoryContentRead
}

type inventoryCheckout struct {
	path, branch, head string
	unsaved, unpushed  int
}

type inventoryBranch struct {
	name, head        string
	unpushed, offMain int
}

type inventoryServer struct {
	directory string
	state     topology.DevServerState
}

func (r inventoryHostRead) contentCovers(branch, head string) bool {
	return head != "" && r.content != nil && (r.content.held[head] != 0 ||
		!r.draftBranches[branch] && r.content.inDraft[head])
}

type inventoryBranchIdentity struct {
	app, repo, branch, head string
}

func inventoryLines(reads map[string]inventoryHostRead) Inventory {
	out := Inventory{Hosts: make([]InventoryHost, 0, len(reads)), Lines: []InventoryLine{}}
	represented := make(map[inventoryBranchIdentity]bool)
	for _, read := range reads {
		if !read.answered {
			continue
		}
		for _, copy := range read.checkouts {
			if copy.head != "" {
				represented[inventoryBranchIdentity{read.app, read.repo, copy.branch, copy.head}] = true
			}
		}
	}
	for _, host := range slices.Sorted(maps.Keys(reads)) {
		read := reads[host]
		out.Hosts = append(out.Hosts, InventoryHost{Host: host, Answered: read.answered})
		if !read.answered {
			continue
		}

		checkedOut := make(map[string]bool, len(read.checkouts))
		addresses := inventoryAddresses(read.checkouts, read.servers)
		for i, copy := range read.checkouts {
			checkedOut[copy.branch] = true
			if copy.path == read.leaseRoot && copy.unsaved == 0 && read.content != nil && read.content.crewBacking {
				continue
			}
			if read.contentCovers(copy.branch, copy.head) {
				// HQ answers only for the branches lines name, and a lease on a
				// finished branch is released on that answer (releaseSettledLeases).
				if copy.unsaved == 0 && copy.path != read.leaseRoot {
					continue
				}
				copy.unpushed = 0
			}
			line := InventoryLine{Repo: read.repo, Host: host, Branch: copy.branch, Head: copy.head,
				Kind: "worktree", Path: copy.path, Unsaved: copy.unsaved, Unpushed: copy.unpushed, Address: addresses[i]}
			if copy.path == read.leaseRoot {
				line.Kind, line.Alias, line.Path = "lease", host, ""
			}
			out.Lines = append(out.Lines, line)
		}
		for _, branch := range read.branches {
			if checkedOut[branch.name] || branch.name == leaseDefaultBranch || branch.offMain == 0 {
				continue
			}
			if read.contentCovers(branch.name, branch.head) {
				continue
			}
			identity := inventoryBranchIdentity{read.app, read.repo, branch.name, branch.head}
			if represented[identity] {
				continue
			}
			represented[identity] = true
			out.Lines = append(out.Lines, InventoryLine{Repo: read.repo, Host: host, Branch: branch.name,
				Head: branch.head, Kind: "branch", Unpushed: branch.unpushed})
		}
	}
	return out
}

// A server belongs to the deepest checkout containing its working directory.
func inventoryAddresses(checkouts []inventoryCheckout, servers []inventoryServer) []string {
	addresses := make([]string, len(checkouts))
	for _, server := range servers {
		if server.state.Status != string(devsup.StatusRunning) || server.state.URL == "" {
			continue
		}
		best := -1
		for i, copy := range checkouts {
			if server.directory == copy.path || strings.HasPrefix(server.directory, strings.TrimSuffix(copy.path, "/")+"/") {
				if best < 0 || len(copy.path) > len(checkouts[best].path) {
					best = i
				}
			}
		}
		if best >= 0 && addresses[best] == "" {
			addresses[best] = server.state.URL
		}
	}
	return addresses
}
