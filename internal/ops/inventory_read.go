package ops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"sync"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/topology"
)

// InventoryService names a repository from the project's service records. A
// pool has no checkout at its service hostname, so its Root is empty.
type InventoryService struct {
	Host, Repo, RemoteURL, Root string
}

type inventoryTarget struct {
	host, app, repo, root string
	lease                 *leaseRecord
}

// ReadInventory observes Git and running addresses within ctx's shared
// deadline. resolve supplies project access only when there are hosts to read.
func ReadInventory(ctx context.Context, stateDir, hqOrigin string, state hq.MateState, services []InventoryService, resolve func(context.Context) (LeaseDeps, error)) (Inventory, error) {
	records, err := readLeaseRecords(stateDir)
	if err != nil {
		return Inventory{}, fmt.Errorf("inventory: %w", err)
	}
	targets := inventoryTargets(hqOrigin, services, records)
	if len(targets) == 0 {
		return inventoryLines(nil), nil
	}
	d, err := resolve(ctx)
	if err != nil {
		return Inventory{}, fmt.Errorf("inventory: could not resolve the project: %w", err)
	}
	return observeInventory(ctx, d, targets, state)
}

func inventoryTargets(hqOrigin string, services []InventoryService, records []leaseRecord) map[string]inventoryTarget {
	targets := make(map[string]inventoryTarget)
	pools := make(map[string]InventoryService)
	for _, service := range services {
		if service.Root == "" {
			pools[service.Host] = service
		} else {
			app, _, _ := hq.RepoOfURL(hqOrigin, service.RemoteURL)
			targets[service.Host] = inventoryTarget{host: service.Host, app: app, repo: service.Repo, root: service.Root}
		}
	}
	for _, rec := range records {
		app, repo, _ := hq.RepoOfURL(hqOrigin, rec.Repo)
		pool := pools[rec.PoolHostname]
		if repo == "" && (rec.Repo == "" || topology.SameRepoURL(rec.Repo, pool.RemoteURL)) {
			repo = pool.Repo
			app, _, _ = hq.RepoOfURL(hqOrigin, pool.RemoteURL)
		}
		if repo != "" {
			host := rec.alias()
			targets[host] = inventoryTarget{host: host, app: app, repo: repo, root: LeaseWorkDir, lease: &rec}
		}
	}
	return targets
}

type inventoryReceipt struct {
	host    string
	git     *inventoryGitRead
	servers []inventoryServer
	content *inventoryContentRead
}

func (r inventoryReceipt) apply(reads map[string]inventoryHostRead) {
	read := reads[r.host]
	switch {
	case r.git != nil:
		read.answered = true
		read.checkouts = r.git.checkouts
		read.branches = r.git.branches
	case r.content != nil:
		read.content = r.content
	default:
		read.servers = r.servers
	}
	reads[r.host] = read
}

func observeInventory(ctx context.Context, d LeaseDeps, targets map[string]inventoryTarget, state hq.MateState) (Inventory, error) {
	reads := make(map[string]inventoryHostRead, len(targets))
	receipts := make(chan inventoryReceipt, 3*len(targets))
	var readers sync.WaitGroup
	for host, target := range targets {
		settlement := inventorySettlementFor(state, target)
		read := inventoryHostRead{app: target.app, repo: target.repo, settlement: settlement}
		if target.lease != nil {
			read.leaseRoot = target.root
		}
		reads[host] = read
		readers.Go(func() { readInventoryHost(ctx, d, target, settlement, receipts, &readers) })
	}
	go func() {
		readers.Wait()
		close(receipts)
	}()

observe:
	for {
		select {
		case receipt, open := <-receipts:
			if !open {
				break observe
			}
			receipt.apply(reads)
		case <-ctx.Done():
			// The workers publish only completed reads. Drain the ones that
			// arrived before the deadline even if the select noticed it first.
			for range len(receipts) {
				(<-receipts).apply(reads)
			}
			break observe
		}
	}
	for _, read := range reads {
		if read.answered {
			return inventoryLines(reads), nil
		}
	}
	return Inventory{}, errors.New("inventory: no host answered")
}

func readInventoryHost(ctx context.Context, d LeaseDeps, target inventoryTarget, settlement inventorySettlement, receipts chan<- inventoryReceipt, readers *sync.WaitGroup) {
	if target.lease != nil {
		lease := readLeaseOwnership(ctx, d, *target.lease)
		switch {
		case ctx.Err() != nil:
			return
		case lease.own.lost():
			receipts <- inventoryReceipt{host: target.host, git: &inventoryGitRead{}}
			return
		case lease.own != leaseOurs || parkedContainer(lease.container):
			return
		}
	}
	if d.SSH == nil {
		return
	}
	readers.Go(func() {
		servers := readInventoryServers(ctx, d, target)
		if ctx.Err() == nil {
			receipts <- inventoryReceipt{host: target.host, servers: servers}
		}
	})
	git, err := readInventoryGit(ctx, d.SSH, target.host, target.root)
	if err != nil || ctx.Err() != nil {
		return
	}
	receipts <- inventoryReceipt{host: target.host, git: &git}
	if heads := git.contentHeads(); len(heads) != 0 {
		backing, lane := git.crewBacking(target)
		content, err := readInventoryContent(ctx, d.SSH, target.host, target.root, settlement, heads, backing, lane)
		if err == nil && ctx.Err() == nil {
			receipts <- inventoryReceipt{host: target.host, content: &content}
		}
	}
}

func readInventoryServers(ctx context.Context, d LeaseDeps, target inventoryTarget) []inventoryServer {
	ds, err := ReadDevServers(ctx, d.SSH, target.host, target.root)
	if err != nil {
		return nil
	}
	result := DevServerResult{Hostname: target.host, Read: ds}
	if target.lease != nil {
		result.Pool = target.lease.PoolHostname
		ds.Service = result.Pool
	}
	var servers []inventoryServer
	for _, state := range DevServerStates(ctx, d.Client, d.ProjectID, &result) {
		declared, _ := ds.Server(state.Name)
		cwd := cmp.Or(ds.State.Servers[state.Name].Cwd, declared.Cwd)
		servers = append(servers, inventoryServer{directory: path.Join(target.root, cwd), state: state})
	}
	return servers
}
