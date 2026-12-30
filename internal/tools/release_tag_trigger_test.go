package tools

import (
	"regexp"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// gitHubTagFilter compiles one tags: entry the way GitHub reads it: * is any
// run without a slash, + repeats what precedes it, a range is a range, and
// every other character is itself; the whole name has to match.
func gitHubTagFilter(t *testing.T, workflowYAML string) *regexp.Regexp {
	t.Helper()
	m := regexp.MustCompile(`tags: \['([^']+)'\]`).FindStringSubmatch(workflowYAML)
	if m == nil {
		t.Fatalf("no tags filter in:\n%s", workflowYAML)
	}
	return regexp.MustCompile("^" + strings.NewReplacer(".", `\.`, "*", "[^/]*").Replace(m[1]) + "$")
}

// witness: internal/tools/workflow_release.go | releaseTagTrigger = "v[0-9]+.[0-9]+.[0-9]+" → releaseTagTrigger = "v*.*.*"
func TestProdCDTrigger_GDTags_BuildsOnlyWhatTheReleaseTags(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
		Hostname: "shop", Mode: topology.PlanModeSimple,
		GitPushState: topology.GitPushConfigured, RemoteURL: "https://github.com/acme/shop",
		BuildIntegration: topology.BuildIntegrationActions,
		FirstDeployedAt:  "2026-06-10T09:00:00Z", BootstrapSession: "test", BootstrappedAt: "2026-06-10",
	}); err != nil {
		t.Fatal(err)
	}
	block := prodCDActionsBlock(stateDir, &launchState{
		LaunchID: "3f2a9c1e00000000", TargetServiceHostname: "shop", TargetProjectID: "prod-1",
		ImportedServices: []importedServiceEntry{{ID: "prod-svc-9", Name: "shop"}},
		RuntimeProds:     []launchRuntimeProd{{ProdHostname: "shop", RepoURL: "https://github.com/acme/shop", SetupName: "shop"}},
	})
	file, _ := block["workflowFile"].(map[string]any)
	content, _ := file["content"].(string)
	filter := gitHubTagFilter(t, content)
	for _, tag := range []string{"v1.2.3", "v10.20.30", "v1.2.3-rc.1", "v2.0.0-beta", "v1.2.3.4", "v1.2", "vnext.a.b", "1.2.3"} {
		if got, want := filter.MatchString(tag), releaseTagRe.MatchString(tag); got != want {
			t.Errorf("tag %s builds production = %v, a release tag = %v", tag, got, want)
		}
	}
}
