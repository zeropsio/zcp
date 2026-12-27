package bundle

import (
	"slices"
	"strings"
	"testing"
)

// witness: internal/ops/bundle/group.go | 			boundProductionContainers(entry) →
// witness: internal/ops/bundle/host_containers.go | ok && most == 1 { → ok && most == 0 {
func TestBuildGroupRecipe_GSNotOne_AMatesSingleContainerStaysInTheMate(t *testing.T) {
	t.Parallel()
	one := &Scaling{MinContainers: 1, MaxContainers: 1}
	in := partsMateInputs()
	in.Runtimes[0].Stages = nil // its part runs as the dev service, held at one
	in.Runtimes[0].ZeropsYAMLBody = zeropsYAMLWithVars(setupVars{name: "apidev"}, setupVars{name: "apiprod"})
	in.Runtimes[0].Scaling, in.Runtimes[1].Stages[0].Scaling = one, one
	in.Utilities = append(in.Utilities, GroupUtility{
		Hostname: "cron", ServiceType: "go@1.22", BuildFromGit: "https://github.com/acme/app", SetupName: "apiprod", Scaling: one,
		AppBuild: &UtilityAppBuild{RepoURL: in.Runtimes[0].RepoURL, Setup: "apiprod", MainZeropsYAML: in.Runtimes[0].ZeropsYAMLBody},
	})
	in.ProjectHostnames = append(in.ProjectHostnames, "cron")
	layout, warnings, err := BuildGroupRecipe(in)
	if err != nil || len(layout.Tiers) != len(groupTierDirs) {
		t.Fatalf("BuildGroupRecipe: %v, %d tiers, warnings %v", err, len(layout.Tiers), warnings)
	}
	production := layout.Tiers[len(layout.Tiers)-1]
	for _, host := range []string{"api", "web", "cron"} {
		if line, most := containerCount(strings.Split(production.ImportYAML, "\n"), host, "maxContainers"); line < 0 || most != 2 {
			t.Errorf("%s runs %s in %d containers at most, want 2:\n%s", production.Title, host, most, production.ImportYAML)
		}
	}
}

// witness: internal/ops/bundle/host_containers.go | if most = max(most, least); most == now { → if most = max(most, least-least); most == now {
// witness: internal/ops/bundle/host_containers.go | "${1}${2}:${3}"+change.To+"${5}" → "${1}${2}:${3}"+change.To
func TestSpliceHostMaxContainers_GSMaxContainers_FollowsAndTheMinimumStays(t *testing.T) {
	t.Parallel()
	tier := func(counts ...string) string {
		return strings.Join(slices.Concat([]string{"services:", "  - hostname: web", "    type: nodejs@22"}, counts,
			[]string{"    verticalAutoscaling:", "      minRam: 0.5", "  - hostname: worker", "    minContainers: 2", "    maxContainers: 9"}), "\n")
	}
	const least, most = "    minContainers: ", "    maxContainers: "
	tests := []struct{ name, main, composed, want string }{
		{"the maximum follows", tier(least+"2", most+"10"), tier(least+"2", most+"3"), tier(least+"2", most+"3")},
		{"a minimum someone set stays", tier(least+"1", most+"10"), tier(least+"2", most+"5"), tier(least+"1", most+"5")},
		{"never below the minimum", tier(least+"3", most+"10"), tier(least+"2", most+"2"), tier(least+"3", most+"3")},
		{"a comment beside the number stays", tier(least+"2", most+"10 # budget"), tier(least+"2", most+"3"), tier(least+"2", most+"3 # budget")},
		{"a maximum written as a float", tier(least+"2", most+"3.0 # budget"), tier(least+"2", most+"5"), tier(least+"2", most+"5 # budget")},
		{"a minimum written as a float", tier(least+"3e0", most+"10"), tier(least+"2", most+"2"), tier(least+"3e0", most+"3")},
		{"a maximum main lacks", tier(least + "2"), tier(least+"2", most+"3"), tier(least+"2", most+"3")},
		{"no count main has", tier(), tier(most + "3"), tier(most + "3")},
		{"a scale nobody read", tier(least+"2", most+"10"), tier(least + "2"), tier(least+"2", most+"10")},
		{"a service the tier lacks", "services:", tier(most + "3"), "services:"},
	}
	for _, tt := range tests {
		got, changes, err := SpliceHostMaxContainers(tt.main, tt.composed, "web")
		if err != nil || got != tt.want || (len(changes) == 0) != (tt.main == tt.want) {
			t.Errorf("%s: %v, changes %+v, got\n%s\nwant\n%s", tt.name, err, changes, got, tt.want)
		}
	}
	quoted := tier(least+"2", "    \"maxContainers\": 10")
	if got, changes, err := SpliceHostMaxContainers(quoted, tier(most+"3"), "web"); err == nil || got != quoted || changes != nil {
		t.Errorf("a key the edit does not read: %v, changes %+v, got\n%s", err, changes, got)
	}
}
