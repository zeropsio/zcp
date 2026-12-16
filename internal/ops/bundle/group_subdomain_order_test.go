// Tests for: group recipe — a service a tier's runtime reads through
// ${<host>_zeropsSubdomain} is created before that runtime, since the
// reference resolves only in a container started after the service it names
// was deployed.
package bundle

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// tierPriorities reads a tier's runtimes as hostname → priority, the managed
// services left out.
func tierPriorities(t *testing.T, body string, managed ...string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for host, entry := range tierEntries(t, body) {
		if slices.Contains(managed, host) {
			continue
		}
		out[host], _ = entry["priority"].(int)
	}
	return out
}

// atlasManaged are the atlas Mate's managed services, created first at 10.
var atlasManaged = []string{"agenthome", "db", "storage"}

// TestBuildGroupRecipe_SubdomainReference_TheServiceItNamesComesFirst: a
// service's zeropsSubdomain resolves in another only when the service was
// deployed before the other's container started; a reader started with it
// or before it reads the literal ${<host>_zeropsSubdomain} until it restarts
// (live, Mate2 lab, 2026-10-28). The platform creates a tier's services a
// priority at a time, each wave deployed before the next starts, so every
// service a tier's runtime reads that way gets a higher priority than the
// runtime, in every tier: a reference a person wrote in the runtime's own
// variables, and one in the setup the tier builds for the runtime — chained
// when the service read reads another. The address the rewrite writes for
// one written out names the project's subdomain label, which exists from
// the project's creation, so it orders nothing (Mate2 lab, 2026-10-29); nor
// does a variable of the service that is no public address, or a service's
// own address. The header says so.
func TestBuildGroupRecipe_SubdomainReference_TheServiceItNamesComesFirst(t *testing.T) {
	t.Parallel()
	docs := func(in *GroupRecipeInputs) {
		// Built from the app's own repository: production carries no other code (GS-RELEASED).
		in.Utilities = []GroupUtility{{Hostname: "docs", ServiceType: "nodejs@22", BuildFromGit: in.Runtimes[0].RepoURL}}
		in.ProjectHostnames = append(in.ProjectHostnames, "docs")
		in.Runtimes[0].ZeropsYAMLBody = strings.Replace(atlasServerZeropsYAML,
			"        BETTER_AUTH_URL: ${ATLAS_PUBLIC_URL}\n",
			"        BETTER_AUTH_URL: ${ATLAS_PUBLIC_URL}\n        DOCS_URL: ${docs_zeropsSubdomain}\n", 1)
	}
	server := func(value string) func(*GroupRecipeInputs) {
		return func(in *GroupRecipeInputs) { in.Runtimes[0].Stages[1].ServiceEnvs[0].Value = value }
	}
	tests := []struct {
		name string
		edit func(*GroupRecipeInputs)
		// agent and group are the runtimes' priorities on the AI Agent tier
		// and in the group environments.
		agent, group map[string]int
	}{
		{
			name:  "atlas's case: the address the rewrite writes orders nothing",
			edit:  func(*GroupRecipeInputs) {},
			agent: map[string]int{"atlasdev": 1, "atlasstage": 1, "agentrunner": 1},
			group: map[string]int{"atlas": 1, "agentrunner": 1},
		},
		{
			name:  "a reference a person wrote",
			edit:  server("${atlasstage_zeropsSubdomain}/api"),
			agent: map[string]int{"atlasdev": 1, "atlasstage": 2, "agentrunner": 1},
			group: map[string]int{"atlas": 2, "agentrunner": 1},
		},
		{
			name: "a reference in the app's setup, chained through the app to the agent",
			edit: func(in *GroupRecipeInputs) {
				docs(in)
				server("${atlasstage_zeropsSubdomain}")(in)
			},
			agent: map[string]int{"atlasdev": 1, "atlasstage": 2, "agentrunner": 1, "docs": 3},
			group: map[string]int{"atlas": 2, "agentrunner": 1, "docs": 3},
		},
		{
			name:  "a variable that is no public address",
			edit:  server("http://${atlasstage_hostname}:5173"),
			agent: map[string]int{"atlasdev": 1, "atlasstage": 1, "agentrunner": 1},
			group: map[string]int{"atlas": 1, "agentrunner": 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			inputs := atlasChangeTwoInputs()
			tt.edit(&inputs)
			layout, warnings, err := BuildGroupRecipe(inputs)
			if err != nil {
				t.Fatalf("BuildGroupRecipe: %v", err)
			}
			for _, tier := range layout.Tiers {
				want, reader, target := tt.group, "agentrunner", "atlas"
				if tier.Title == "AI Agent" {
					want, target = tt.agent, "atlasstage"
				}
				if got := tierPriorities(t, tier.ImportYAML, atlasManaged...); !maps.Equal(got, want) {
					t.Errorf("tier %q: priorities = %v, want %v", tier.Title, got, want)
				}
				// The file lists the services in the order they are created.
				if want[target] > want[reader] && strings.Index(tier.ImportYAML, "hostname: "+target+"\n") > strings.Index(tier.ImportYAML, "hostname: "+reader+"\n") {
					t.Errorf("tier %q lists %s after %s, which reads it", tier.Title, target, reader)
				}
				header := strings.Join(strings.Fields(strings.ReplaceAll(tier.ImportYAML, "#", " ")), " ")
				if !strings.Contains(header, "whose variables name its public address") {
					t.Errorf("tier %q's header does not say a runtime comes before those naming its public address:\n%s", tier.Title, tier.ImportYAML)
				}
			}
			for _, w := range warnings {
				if strings.Contains(w, "no priority") {
					t.Errorf("an orderable reference is warned of: %s", w)
				}
			}
		})
	}
}

// TestBuildGroupRecipe_SubdomainReference_ACycleKeepsOneSideAsWritten: two
// runtimes reading each other's public address through
// ${<host>_zeropsSubdomain} cannot both come first: references a person wrote
// are theirs, both stay, and the pass says no priority orders them. Two
// addresses written out are no such pair: each is written with the project's
// subdomain label, which exists from the project's creation, so neither
// needs the other first, the pair orders nothing and the pass says nothing
// of it.
func TestBuildGroupRecipe_SubdomainReference_ACycleKeepsOneSideAsWritten(t *testing.T) {
	t.Parallel()
	const (
		agentAddress = "https://agentrunner-4ae2-8080.prg1.zerops.app"
		stageAddress = "https://atlasstage-4ae2-5173.prg1.zerops.app"
	)
	// both has the app name the agent at value, the agent the app at server,
	// and the agent serve HTTP on 8080.
	both := func(value, server string) GroupRecipeInputs {
		in := atlasChangeTwoInputs()
		in.Runtimes[0].ZeropsYAMLBody = strings.Replace(atlasServerZeropsYAML,
			"      volume:\n", "      ports:\n        - port: 8080\n          httpSupport: true\n      volume:\n", 1)
		in.Runtimes[0].Stages[0].ServiceEnvs = append(in.Runtimes[0].Stages[0].ServiceEnvs, ProjectEnvVar{Key: "AGENT_URL", Value: value})
		in.Runtimes[0].Stages[1].ServiceEnvs[0].Value = server
		return in
	}

	t.Run("addresses the rewrite writes, which order nothing", func(t *testing.T) {
		t.Parallel()
		layout, warnings, err := BuildGroupRecipe(both(agentAddress, stageAddress))
		if err != nil {
			t.Fatalf("BuildGroupRecipe: %v", err)
		}
		for _, tier := range layout.Tiers {
			app := "atlas"
			if tier.Title == "AI Agent" {
				app = "atlasstage"
			}
			agentURL, _ := tierVaultValue(t, tier.ImportYAML, app, "AGENT_URL")
			if want := "https://agentrunner-${zeropsSubdomainHost}-8080.prg1.zerops.app"; agentURL != want {
				t.Errorf("tier %q: AGENT_URL = %q, want %q", tier.Title, agentURL, want)
			}
			server, _ := tierVaultValue(t, tier.ImportYAML, "agentrunner", "ATLAS_SERVER")
			if want := "https://" + app + "-${zeropsSubdomainHost}-5173.prg1.zerops.app"; server != want {
				t.Errorf("tier %q: ATLAS_SERVER = %q, want %q", tier.Title, server, want)
			}
			if priorities := tierPriorities(t, tier.ImportYAML, atlasManaged...); priorities[app] != priorities["agentrunner"] {
				t.Errorf("tier %q: %s at %d, agentrunner at %d, want the addresses to order neither", tier.Title, app, priorities[app], priorities["agentrunner"])
			}
		}
		for _, w := range warnings {
			if strings.Contains(w, "AGENT_URL") || strings.Contains(w, "ATLAS_SERVER") {
				t.Errorf("an address written in every tier is warned of: %s", w)
			}
		}
	})

	t.Run("references a person wrote", func(t *testing.T) {
		t.Parallel()
		layout, warnings, err := BuildGroupRecipe(both("${agentrunner_zeropsSubdomain}", "${atlasstage_zeropsSubdomain}"))
		if err != nil {
			t.Fatalf("BuildGroupRecipe: %v", err)
		}
		for _, tier := range layout.Tiers {
			app := "atlas"
			if tier.Title == "AI Agent" {
				app = "atlasstage"
			}
			if got, _ := tierVaultValue(t, tier.ImportYAML, app, "AGENT_URL"); got != "${agentrunner_zeropsSubdomain}" {
				t.Errorf("tier %q: AGENT_URL = %q, want the person's reference", tier.Title, got)
			}
			if got, _ := tierVaultValue(t, tier.ImportYAML, "agentrunner", "ATLAS_SERVER"); got != "${"+app+"_zeropsSubdomain}" {
				t.Errorf("tier %q: ATLAS_SERVER = %q, want the person's reference", tier.Title, got)
			}
		}
		if !slices.ContainsFunc(warnings, func(w string) bool {
			return strings.Contains(w, "no priority") && strings.Contains(w, "_zeropsSubdomain}")
		}) {
			t.Errorf("no warning says no priority orders the references:\n%s", strings.Join(warnings, "\n"))
		}
	})
}

// TestBuildGroupRecipe_SubdomainReference_InAProjectVariable_Said: every
// service reads a project variable, so a reference to one service's public
// address there resolves only in the services started after it — no
// priority puts one service before all the others. A reference a person
// wrote there stays theirs, and the pass says so.
func TestBuildGroupRecipe_SubdomainReference_InAProjectVariable_Said(t *testing.T) {
	t.Parallel()
	inputs := atlasChangeTwoInputs()
	inputs.ProjectEnvs = []ProjectEnvVar{{Key: "ATLAS_URL", Value: "${atlasstage_zeropsSubdomain}"}}
	layout, warnings, err := BuildGroupRecipe(inputs)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	if got, _ := tierVaultValue(t, tierBody(t, layout.Tiers, "Stage"), "", "ATLAS_URL"); got != "${atlas_zeropsSubdomain}" {
		t.Errorf("Stage: ATLAS_URL = %q, want the person's reference, renamed", got)
	}
	if !slices.ContainsFunc(warnings, func(w string) bool {
		return strings.Contains(w, "ATLAS_URL") && strings.Contains(w, "every service")
	}) {
		t.Errorf("no warning says every service reads ATLAS_URL:\n%s", strings.Join(warnings, "\n"))
	}
}
