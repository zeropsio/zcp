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
		if meta.DevIsPool() || !meta.IsOneContainerDev(meta.Hostname) {
			continue
		}
		ref, placed := copyRepo(meta, nil)
		if !placed {
			app, repo, ok := hq.RepoOfURL(origin, meta.RemoteURL)
			if !ok {
				continue
			}
			ref = hq.RepoRef{AppID: app, Repo: repo}
		}
		if ref.Repo == "" {
			continue
		}
		// Its designated dev service owns the Git directory even when other runtimes mount it.
		services = append(services, ops.InventoryService{
			Host: meta.Hostname, App: ref.AppID, Repo: ref.Repo,
			Root: cmp.Or(meta.WorkingDirFor(meta.Hostname), ops.DevRepoRoot),
		})
	}
	return services, nil
}
