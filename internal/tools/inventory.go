package tools

import (
	"cmp"
	"fmt"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/workflow"
)

// InventoryServices lists the dev hosts where zcp can observe repositories.
func InventoryServices(stateDir, origin string) ([]ops.InventoryService, error) {
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return nil, fmt.Errorf("list repositories: %w", err)
	}
	var services []ops.InventoryService
	for _, meta := range metas {
		_, repo, _ := hq.RepoOfURL(origin, meta.RemoteURL)
		if meta.HQ != nil {
			repo = cmp.Or(meta.HQ.Repo, repo)
		}
		if repo == "" {
			continue
		}
		service := ops.InventoryService{Host: meta.Hostname, Repo: repo, RemoteURL: meta.RemoteURL}
		switch {
		case meta.DevIsPool():
			services = append(services, service)
		case meta.IsOneContainerDev(meta.Hostname):
			// A pair's code volume has one Git directory. Its designated dev
			// service owns the checkout even when other runtimes mount it.
			service.Root = cmp.Or(meta.WorkingDirFor(meta.Hostname), ops.DevRepoRoot)
			services = append(services, service)
		}
	}
	return services, nil
}
