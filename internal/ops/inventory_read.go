package ops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/state/leases"
)

// InventoryService names a repository and its classic checkout.
type InventoryService struct {
	Host, App, Repo, Root string
}

type inventoryTarget struct {
	host, app, repo, root string
	lease                 *leases.Record
}

// ReadInventory observes Git and running addresses within ctx's shared
// deadline. resolve supplies project access only when there are hosts to read.
func ReadInventory(ctx context.Context, stateDir string, state hq.MateRead, services []InventoryService, resolve func(context.Context) (LeaseDeps, error)) (Inventory, error) {
	records, err := readLeaseRecords(stateDir)
	if err != nil {
		return Inventory{}, fmt.Errorf("inventory: %w", err)
	}
	targets := inventoryTargets(services, records)
	if len(targets) == 0 {
		return inventoryLines(nil), nil
	}
	d, err := resolve(ctx)
	if err != nil {
		return Inventory{}, fmt.Errorf("inventory: could not resolve the project: %w", err)
	}
	return observeInventory(ctx, d, targets, state)
}

func inventoryTargets(services []InventoryService, records []leases.Record) map[string]inventoryTarget {
	targets := make(map[string]inventoryTarget)
	for _, service := range services {
		if service.Root != "" {
			targets[service.Host] = inventoryTarget{host: service.Host, app: service.App, repo: service.Repo, root: service.Root}
		}
	}
	for _, rec := range records {
		if rec.HQ != nil {
			host := rec.Alias()
			targets[host] = inventoryTarget{host: host, app: rec.HQ.AppID, repo: rec.HQ.Repo, root: LeaseWorkDir, lease: &rec}
		}
	}
	return targets
}

// errInventoryAsleep is a place that runs nothing, alone or with its pool: its
// copies stay as last reported.
var errInventoryAsleep = errors.New("the place is asleep")

type inventoryReceipt struct {
	host    string
	git     *inventoryGitRead
	servers []inventoryServer
	content *inventoryContentRead
	// silent is why the host gives no lines.
	silent error
}

func (r inventoryReceipt) apply(reads map[string]inventoryHostRead) {
	read := reads[r.host]
	switch {
	case r.silent != nil:
		read.silent = r.silent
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

func observeInventory(ctx context.Context, d LeaseDeps, targets map[string]inventoryTarget, state hq.MateRead) (Inventory, error) {
	reads := make(map[string]inventoryHostRead, len(targets))
	receipts := make(chan inventoryReceipt, 3*len(targets))
	var readers sync.WaitGroup
	for host, target := range targets {
		sources := inventoryContentSourcesFor(state, target)
		read := inventoryHostRead{app: target.app, repo: target.repo, draftBranches: sources.draftBranches}
		if target.lease != nil {
			read.leaseRoot = target.root
		}
		reads[host] = read
		readers.Go(func() { readInventoryHost(ctx, d, target, sources, receipts, &readers) })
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
	var silent []string
	for _, host := range slices.Sorted(maps.Keys(reads)) {
		read := reads[host]
		if read.answered || errors.Is(read.silent, errInventoryAsleep) {
			return inventoryLines(reads), nil
		}
		why := "no answer in time"
		if read.silent != nil {
			why = read.silent.Error()
		}
		silent = append(silent, host+": "+why)
	}
	return Inventory{}, fmt.Errorf("inventory: no host answered: %s", strings.Join(silent, "; "))
}

func readInventoryHost(ctx context.Context, d LeaseDeps, target inventoryTarget, sources inventoryContentSources, receipts chan<- inventoryReceipt, readers *sync.WaitGroup) {
	if target.lease != nil {
		lease, asleep := readInventoryLease(ctx, d, *target.lease)
		switch {
		case ctx.Err() != nil:
			return
		case lease.own.lost():
			receipts <- inventoryReceipt{host: target.host, git: &inventoryGitRead{}}
			return
		case asleep:
			receipts <- inventoryReceipt{host: target.host, silent: errInventoryAsleep}
			return
		case lease.own != leaseOurs:
			receipts <- inventoryReceipt{host: target.host, silent: errors.New(lease.why)}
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
	if err != nil {
		receipts <- inventoryReceipt{host: target.host, silent: err}
		return
	}
	receipts <- inventoryReceipt{host: target.host, git: &git}
	if heads := git.contentHeads(); len(heads) != 0 {
		backing, lane := git.crewBacking(target)
		content, err := readInventoryContent(ctx, d.SSH, target.host, target.root, sources, heads, backing, lane)
		if err == nil && ctx.Err() == nil {
			receipts <- inventoryReceipt{host: target.host, content: &content}
		}
	}
}

// readInventoryLease checks a place's reservation. A stopped pool's
// orchestrator answers nothing until the deadline, so it is not asked.
func readInventoryLease(ctx context.Context, d LeaseDeps, rec leases.Record) (lease leaseVerdict, asleep bool) {
	rp, gone, err := recordPool(ctx, d, rec)
	switch {
	case gone != "":
		return leaseVerdict{own: leaseGone, why: gone}, false
	case err != nil:
		return leaseVerdict{own: leaseUnverified, why: errorNote(err), err: err}, false
	case poolStopped(rp.svc.Status):
		return leaseVerdict{}, true
	}
	lease = renewOwnership(ctx, d, rp, rec)
	return lease, lease.own == leaseOurs && parkedContainer(lease.container)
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
