package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// copyDomainWords names each domain of the person's own that Zerops routes to
// one of the Draft's copies (servers at their addresses), which stops
// answering once the copy closes, and where to move it; "" when none does.
func copyDomainWords(ctx context.Context, deps ops.LeaseDeps, copies []descriptionCopy, servers []topology.DevServerState) string {
	if deps.Client == nil || !slices.ContainsFunc(copies, func(c descriptionCopy) bool { return c.lease }) {
		return ""
	}
	routings, err := deps.Client.ListPublicHTTPRoutings(ctx, deps.ProjectID)
	if err != nil || len(routings) == 0 {
		return ""
	}
	urls := runningDraftURLs(servers)
	var b strings.Builder
	for _, one := range copies {
		if !one.lease {
			continue
		}
		pool, err := ops.LookupService(ctx, deps.Client, deps.ProjectID, one.pool)
		if err != nil || pool == nil {
			continue
		}
		to := "the merged app"
		if meta, err := workflow.FindServiceMeta(deps.StateDir, one.pool); err == nil && len(meta.StageHostnames()) > 0 {
			to = strings.Join(meta.StageHostnames(), " or ")
		}
		for _, domain := range domainsAt(routings, pool.ID, one.pool, urls) {
			fmt.Fprintf(&b, " The person's domain %s leads to this Draft's copy %s, which closes after the merge, and the domain then answers 502: tell them so now, and that they move it to %s in Mate's **Addresses** once this is merged.", domain, one.name, to)
		}
	}
	return b.String()
}

// domainsAt are the person's own domains of routings that lead to a port of service
// serviceID, hostname, which one of urls serves.
func domainsAt(routings []platform.PublicHTTPRouting, serviceID, hostname string, urls []string) []string {
	var domains []string
	for _, routing := range routings {
		if !slices.ContainsFunc(routing.Locations, func(l platform.PublicHTTPLocation) bool {
			return l.ServiceID == serviceID && slices.ContainsFunc(urls, func(url string) bool {
				return strings.HasPrefix(url, "https://"+hostname+"-") && strings.Contains(url, fmt.Sprintf("-%d.", l.Port))
			})
		}) {
			continue
		}
		for _, domain := range routing.Domains {
			if !ops.IsPlatformSubdomain(domain.Name) {
				domains = append(domains, domain.Name)
			}
		}
	}
	return domains
}
