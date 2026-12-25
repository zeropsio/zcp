// Tests for: the person's own domains on a Draft's copies (hq_copy_domains.go).
package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/tools/hq_copy_domains.go | if !ops.IsPlatformSubdomain(domain.Name) → if domain.Name != ""
// witness: internal/tools/hq_change_description.go | others = append(others, descriptionCopy{name: lease.Alias, root: ops.LeaseWorkDir, branch: lease.Branch, lease: true, pool: lease.Pool → others = append(others, descriptionCopy{name: lease.Alias, root: ops.LeaseWorkDir, branch: lease.Branch, lease: true
// witness: internal/tools/hq_copy_domains.go | return l.ServiceID == serviceID && → return l.ServiceID != serviceID &&
func TestCopyDomains_HCCopyDomain_NamesThePersonsDomainOnAClosingCopy(t *testing.T) {
	t.Parallel()
	routing := func(id, domain, service string, port int) platform.PublicHTTPRouting {
		return platform.PublicHTTPRouting{ID: id, Domains: []platform.PublicHTTPDomain{{Name: domain}},
			Locations: []platform.PublicHTTPLocation{{Path: "/", Port: port, ServiceID: service}}}
	}
	client := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-pool", Name: "apppool", ProjectID: "p1", Status: platform.ReadServiceStatus("ACTIVE")},
			{ID: "svc-stage", Name: "appstage", ProjectID: "p1", Status: platform.ReadServiceStatus("ACTIVE")},
		}).
		WithPublicHTTPRoutings(
			routing("r1", "shop.example.com", "svc-pool", 4001),
			routing("r2", "other-draft.example.com", "svc-pool", 4002),
			routing("r3", "live.example.com", "svc-stage", 4001),
			routing("r4", "apppool-1ca1-4001.prg1.zerops.app", "svc-pool", 4001),
		)
	deps := ops.LeaseDeps{Client: client, ProjectID: "p1", StateDir: t.TempDir()}
	servers := []topology.DevServerState{{Status: string(devsup.StatusRunning), URL: "https://apppool-1ca1-4001.prg1.zerops.app"}}

	got := copyDomainWords(t.Context(), deps, []descriptionCopy{{name: "apppool-1", pool: "apppool", lease: true}}, servers)
	if !strings.Contains(got, "shop.example.com") || !strings.Contains(got, "apppool-1") || !strings.Contains(got, "**Addresses**") {
		t.Errorf("words = %q, want the domain on this copy and where to move it", got)
	}
	if strings.Contains(got, "other-draft.example.com") || strings.Contains(got, "live.example.com") || strings.Contains(got, "zerops.app") {
		t.Errorf("words = %q name a domain that leads elsewhere or is Zerops' own", got)
	}
	writeHQLeaseRecord(t, deps.StateDir, "apppool", 1, targetHQ+"/git/org/app-1/shop.git", "f/shop")
	writeHQLeaseRecord(t, deps.StateDir, "webpool", 1, targetHQ+"/git/org/app-1/shop.git", "f/shop")
	others, _, err := branchLeases(deps.StateDir, "app-1", "shop", descriptionCopy{name: "webpool-1", pool: "webpool", branch: "f/shop", lease: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := copyDomainWords(t.Context(), deps, others, servers); !strings.Contains(got, "shop.example.com") {
		t.Errorf("words for the branch's other copy = %q, want its domain", got)
	}
	if got := copyDomainWords(t.Context(), deps, []descriptionCopy{{name: "app", pool: "apppool"}}, servers); got != "" {
		t.Errorf("words for a copy that does not close = %q, want none", got)
	}
}
