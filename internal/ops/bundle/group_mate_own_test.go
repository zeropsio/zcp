// Tests for: group recipe — what serves a Mate itself stays on the AI Agent
// tier its project is made from, a stage of a pair among it.
package bundle

import (
	"slices"
	"strings"
	"testing"
)

// atlasZeropsYAML is atlas's zerops.yaml: the dev loop, the app's production
// setup reading the database and the object storage, and the owner's cloud
// agent, built from the same repository and keeping its home on agenthome.
const atlasZeropsYAML = `zerops:
  - setup: atlasdev
    build:
      base: nodejs@22
    run:
      base: nodejs@22
      start: npm run dev
      envVariables:
        DATABASE_URL: ${db_connectionString}
        S3_ENDPOINT: ${storage_apiUrl}
  - setup: prod
    build:
      base: nodejs@22
      buildCommands:
        - npm ci
      deployFiles: ./
    run:
      base: nodejs@22
      start: npm start
      envVariables:
        DATABASE_URL: ${db_connectionString}
        S3_ENDPOINT: ${storage_apiUrl}
  - setup: agentrunner
    build:
      base: ubuntu@24.04
      deployFiles: ./runner
    run:
      base: ubuntu@24.04
      start: ./runner/agent-runner
      volume:
        hostname: agenthome
        mountPath: /home/agent
`

// atlasStudioInputs is the atlas.studio Mate's project as it ran on
// 2026-10-28: the atlasdev pair with two stages — atlasstage, the app, and
// agentrunner, the owner's cloud agent, its ATLAS_SERVER the Mate's own dev
// address and its token a secret zcp can only generate — beside the
// database and object storage the app reads, and agenthome, the local
// storage the agent keeps its home on.
func atlasStudioInputs() GroupRecipeInputs {
	return GroupRecipeInputs{
		Name:              "atlas",
		Title:             "atlas",
		MateProjectName:   "atlas-studio",
		MateSubdomainHost: "1df2.prg1.zerops.app",
		Runtimes: []GroupRuntime{{
			DevHostname: "atlasdev",
			Stages: []GroupStage{
				{Hostname: "atlasstage", SetupName: "prod", ServiceType: "nodejs@22", SubdomainEnabled: true},
				{Hostname: "agentrunner", SetupName: "agentrunner", ServiceType: "ubuntu@24.04", ServiceEnvs: []ProjectEnvVar{
					{Key: "ATLAS_SERVER", Value: "https://atlasdev-1df2-3000.prg1.zerops.app"},
					{Key: "CLAUDE_CODE_OAUTH_TOKEN", Value: "sk-ant-oat01-Xq3vR8pLm2", Sensitive: true},
				}},
			},
			ServiceType:      "nodejs@22",
			RepoURL:          "https://hq.example/git/org/atlas/atlasdev.git",
			SetupName:        "atlasdev",
			ZeropsYAMLBody:   atlasZeropsYAML,
			SubdomainEnabled: true,
		}},
		ManagedServices: []ManagedServiceEntry{
			{Hostname: "agenthome", Type: "local-storage"},
			{Hostname: "db", Type: "postgresql:single@18"},
			{Hostname: "storage", Type: "object-storage", QuotaGBytes: 2},
		},
		ProjectHostnames: []string{"agentrunner", "agenthome", "storage", "db", "atlasdev", "atlasstage", "zcp", "core"},
	}
}

// TestBuildGroupRecipe_MateWiredStage_OnlyInTheAIAgentTier is atlas.studio's
// group recipe (2026-10-28) as the project really is: the owner's cloud
// agent is no utility but a stage of the atlasdev pair, built from atlas's own
// repository by its own setup, which mounts agenthome, and its ATLAS_SERVER
// names atlasdev, the pair's dev service. A stage whose own variables name
// the address of a service of the Mate's own project no group environment
// runs is wired to that Mate, as a utility is: it and the volume only it
// uses stay on the AI Agent tier, and Stage and Small Production carry the
// app — its part, the database and the object storage it reads — and say
// what they left out.
func TestBuildGroupRecipe_MateWiredStage_OnlyInTheAIAgentTier(t *testing.T) {
	t.Parallel()
	layout, warnings, err := BuildGroupRecipe(atlasStudioInputs())
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	if len(layout.Tiers) != len(groupTierDirs) {
		t.Fatalf("tiers = %d, want %d", len(layout.Tiers), len(groupTierDirs))
	}
	for _, tier := range layout.Tiers {
		types := tierServiceTypes(t, tier.ImportYAML)
		agent := tier.Title == "AI Agent"
		for _, host := range []string{"agentrunner", "agenthome"} {
			if _, carried := types[host]; carried != agent {
				t.Errorf("tier %q carries %s = %v, want it on the AI Agent tier alone:\n%s", tier.Title, host, carried, tier.ImportYAML)
			}
		}
		app := []string{"db", "storage", "atlas"}
		if agent {
			app = []string{"db", "storage", "atlasdev", "atlasstage"}
		}
		for _, host := range app {
			if _, carried := types[host]; !carried {
				t.Errorf("tier %q does not carry %s:\n%s", tier.Title, host, tier.ImportYAML)
			}
		}
		if !agent && strings.Contains(tier.ImportYAML, "-1df2-") {
			t.Errorf("tier %q names an address of the Mate's own project:\n%s", tier.Title, tier.ImportYAML)
		}
	}
	said := strings.Join(warnings, "\n")
	for _, want := range []string{`"agentrunner" stays on the AI Agent tier only`, "ATLAS_SERVER", `"agenthome" stays on the AI Agent tier only`} {
		if !strings.Contains(said, want) {
			t.Errorf("warnings do not say %q:\n%s", want, said)
		}
	}
}

// TestBuildGroupRecipe_StageWiring_DecidesItsTiers: a stage is the Mate's
// by the same rule as a utility — its own variables name the address of a
// service of the Mate's own project no group environment runs, written
// out — and a volume stays in the group tiers while anything they carry
// mounts or names it: the setup a carried part builds, with every setup it
// extends, or a carried part's variable. What only the dev half or the
// Mate-wired stage runs is no such thing. A stage naming its own address,
// another project's or one through the subdomain variables, and a Mate whose
// subdomain host is unknown, reach every tier with their volume.
func TestBuildGroupRecipe_StageWiring_DecidesItsTiers(t *testing.T) {
	t.Parallel()
	agent := func(in *GroupRecipeInputs) *GroupStage { return &in.Runtimes[0].Stages[1] }
	// mountIn has the setup whose run starts with start mount the volume.
	mountIn := func(start string) func(*GroupRecipeInputs) {
		return func(in *GroupRecipeInputs) {
			line := "      start: " + start + "\n"
			if !strings.Contains(atlasZeropsYAML, line) {
				t.Fatalf("no setup starts with %q", start)
			}
			in.Runtimes[0].ZeropsYAMLBody = strings.Replace(atlasZeropsYAML, line, line+"      volume:\n        hostname: agenthome\n", 1)
		}
	}
	tests := []struct {
		name string
		edit func(*GroupRecipeInputs)
		// mateOwn is what only the AI Agent tier carries; everywhere what
		// every group tier does.
		mateOwn, everywhere []string
	}{
		{
			name:    "the agent stage wired to the Mate's dev, the volume only it mounts",
			edit:    func(*GroupRecipeInputs) {},
			mateOwn: []string{"agentrunner", "agenthome"}, everywhere: []string{"atlas", "db", "storage"},
		},
		{
			name:    "only the dev setup mounts the volume beside it",
			edit:    mountIn("npm run dev"),
			mateOwn: []string{"agentrunner", "agenthome"}, everywhere: []string{"atlas"},
		},
		{
			name:    "the app's setup mounts the volume too",
			edit:    mountIn("npm start"),
			mateOwn: []string{"agentrunner"}, everywhere: []string{"atlas", "agenthome"},
		},
		{
			name: "the app's setup extends one mounting the volume",
			edit: func(in *GroupRecipeInputs) {
				in.Runtimes[0].ZeropsYAMLBody = strings.Replace(atlasZeropsYAML, "  - setup: prod\n",
					"  - setup: base\n    run:\n      volume:\n        hostname: agenthome\n  - setup: prod\n    extends: base\n", 1)
			},
			mateOwn: []string{"agentrunner"}, everywhere: []string{"atlas", "agenthome"},
		},
		{
			name: "the app's stage names the volume",
			edit: func(in *GroupRecipeInputs) {
				in.Runtimes[0].Stages[0].ServiceEnvs = []ProjectEnvVar{{Key: "HOME_DIR", Value: "/mnt/agenthome"}}
			},
			mateOwn: []string{"agentrunner"}, everywhere: []string{"atlas", "agenthome"},
		},
		{
			name: "the agent stage names only its own address",
			edit: func(in *GroupRecipeInputs) {
				agent(in).ServiceEnvs[0].Value = "https://agentrunner-1df2-8080.prg1.zerops.app"
			},
			everywhere: []string{"atlas", "agentrunner", "agenthome"},
		},
		{
			name: "the agent stage names another project's address",
			edit: func(in *GroupRecipeInputs) {
				agent(in).ServiceEnvs[0].Value = "https://atlasdev-9f3c-3000.prg1.zerops.app"
			},
			everywhere: []string{"atlas", "agentrunner", "agenthome"},
		},
		{
			name: "the agent stage names an address through the subdomain variables",
			edit: func(in *GroupRecipeInputs) {
				agent(in).ServiceEnvs[0].Value = "https://atlasdev-${zeropsSubdomainHost}-3000.prg1.zerops.app"
			},
			everywhere: []string{"atlas", "agentrunner", "agenthome"},
		},
		{
			name:       "no subdomain host known",
			edit:       func(in *GroupRecipeInputs) { in.MateSubdomainHost = "" },
			everywhere: []string{"atlas", "agentrunner", "agenthome"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			inputs := atlasStudioInputs()
			tt.edit(&inputs)
			layout, _, err := BuildGroupRecipe(inputs)
			if err != nil {
				t.Fatalf("BuildGroupRecipe: %v", err)
			}
			if len(layout.Tiers) != len(groupTierDirs) {
				t.Fatalf("tiers = %d, want %d", len(layout.Tiers), len(groupTierDirs))
			}
			for _, tier := range layout.Tiers {
				types := tierServiceTypes(t, tier.ImportYAML)
				agentTier := tier.Title == "AI Agent"
				for _, host := range tt.mateOwn {
					if _, carried := types[host]; carried != agentTier {
						t.Errorf("tier %q carries %s = %v, want it on the AI Agent tier alone", tier.Title, host, carried)
					}
				}
				for _, host := range tt.everywhere {
					if host == "atlas" && agentTier {
						host = "atlasstage"
					}
					if _, carried := types[host]; !carried {
						t.Errorf("tier %q does not carry %s", tier.Title, host)
					}
				}
			}
		})
	}
}

// TestBuildGroupRecipe_TierClosure_ReadOfAMateWiredStage_Fails: a stage
// wired to the Mate is left out of Stage and Small Production, so a runtime
// those tiers carry whose setup reads it would start an app that cannot
// reach it. The recipe is refused, naming the stage, the runtime, its setup
// and the variable, for the group tiers alone: the AI Agent tier carries the
// stage.
func TestBuildGroupRecipe_TierClosure_ReadOfAMateWiredStage_Fails(t *testing.T) {
	t.Parallel()
	inputs := atlasStudioInputs()
	inputs.Runtimes[0].ZeropsYAMLBody = strings.Replace(atlasZeropsYAML,
		"        S3_ENDPOINT: ${storage_apiUrl}\n  - setup: agentrunner\n",
		"        S3_ENDPOINT: ${storage_apiUrl}\n        AGENT_URL: http://agentrunner:8080\n  - setup: agentrunner\n", 1)
	layout, warnings, err := BuildGroupRecipe(inputs)
	if err == nil {
		t.Fatalf("composed %d tiers, want the recipe refused (warnings %v)", len(layout.Tiers), warnings)
	}
	msg := err.Error()
	for _, want := range []string{"does not carry", `tier "Stage"`, `tier "Small Production"`, `runtime "atlas"`, `setup "prod"`, "run.envVariables.AGENT_URL", `names "agentrunner"`} {
		if !strings.Contains(msg, want) {
			t.Errorf("error does not say %s:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, `tier "AI Agent"`) {
		t.Errorf("error names the AI Agent tier, which carries the stage:\n%s", msg)
	}
}

// partsMateInputs is a monorepo Mate as Noola's runs: one repository, the
// api part's dev service and stage and the web part's dev pool and stage,
// beside the database, the Mate's mail catcher and the Mate's own zcp and
// core.
func partsMateInputs() GroupRecipeInputs {
	body := zeropsYAMLWithVars(setupVars{name: "apidev"}, setupVars{name: "apiprod"}, setupVars{name: "webdev"}, setupVars{name: "webprod"})
	repo := "https://hq.example/git/org/app/app.git"
	return GroupRecipeInputs{
		Name:              "app",
		MateProjectName:   "app-mate",
		MateSubdomainHost: "1df2.prg1.zerops.app",
		Runtimes: []GroupRuntime{
			{DevHostname: "apidev", Stages: []GroupStage{{Hostname: "apistage", SetupName: "apiprod", ServiceType: "go@1.22"}},
				ServiceType: "go@1.22", RepoURL: repo, SetupName: "apidev", ZeropsYAMLBody: body},
			{DevHostname: "webpool", DevPool: true, Stages: []GroupStage{{Hostname: "webstage", SetupName: "webprod", ServiceType: "go@1.22"}},
				ServiceType: "swarm@1", RepoURL: repo, SetupName: "webdev", ZeropsYAMLBody: body},
		},
		ManagedServices:  []ManagedServiceEntry{{Hostname: "db", Type: "postgresql:single@18"}},
		Utilities:        []GroupUtility{{Hostname: "mailpit", ServiceType: "alpine@3.21", BuildFromGit: "https://github.com/zerops-recipe-apps/mailpit-app"}},
		ProjectHostnames: []string{"apidev", "apistage", "webpool", "webstage", "db", "mailpit", "zcp", "core"},
	}
}

// TestBuildGroupRecipe_MateWiring_OnlyAnAddressNoGroupEnvironmentRuns: a
// runtime — a utility or a stage — is wired to the Mate only when its own
// variables name the address of a service no group environment runs: a
// pair's dev service or dev pool, the Mate's own infrastructure (zcp, core —
// a service the recipe carries on no tier), or a utility already wired to
// the Mate. One part naming another part's stage, or a utility naming a
// stage, is the app's own wiring, and so is a stage naming the Mate's mail
// catcher: both stay in Stage and Small Production — a utility built from
// another repository in Stage alone (GS-RELEASED) — and the pass says
// nothing of them.
func TestBuildGroupRecipe_MateWiring_OnlyAnAddressNoGroupEnvironmentRuns(t *testing.T) {
	t.Parallel()
	stageEnv := func(stage int, key, value string) func(*GroupRecipeInputs) {
		return func(in *GroupRecipeInputs) {
			in.Runtimes[stage].Stages[0].ServiceEnvs = append(in.Runtimes[stage].Stages[0].ServiceEnvs, ProjectEnvVar{Key: key, Value: value})
		}
	}
	runner := func(value string) func(*GroupRecipeInputs) {
		return func(in *GroupRecipeInputs) {
			in.Utilities = append(in.Utilities, GroupUtility{Hostname: "agentrunner", ServiceType: "ubuntu@24.04", BuildFromGit: "https://github.com/acme/agent-runner",
				ServiceEnvs: []ProjectEnvVar{{Key: "ATLAS_SERVER", Value: value}}})
			in.ProjectHostnames = append(in.ProjectHostnames, "agentrunner")
		}
	}
	const api, web = 0, 1
	tests := []struct {
		name  string
		edits []func(*GroupRecipeInputs)
		// kept and dropped are runtimes of the group tiers by the names they
		// run under there.
		kept, dropped []string
		// staged is a utility built from another repository: Stage carries
		// it, Small Production never does (GS-RELEASED).
		staged       []string
		said, unsaid []string
	}{
		{
			name:   "a part's stage naming another part's stage",
			edits:  []func(*GroupRecipeInputs){stageEnv(web, "API_URL", "https://apistage-1df2-3000.prg1.zerops.app")},
			kept:   []string{"api", "web"},
			unsaid: []string{`"webstage" stays on the AI Agent tier only`},
		},
		{
			name:   "a part's stage naming the Mate's mail catcher",
			edits:  []func(*GroupRecipeInputs){stageEnv(web, "MAIL_UI", "https://mailpit-1df2-8025.prg1.zerops.app")},
			kept:   []string{"api", "web"},
			unsaid: []string{`"webstage" stays on the AI Agent tier only`},
		},
		{
			name:   "a utility naming a part's stage",
			edits:  []func(*GroupRecipeInputs){runner("https://apistage-1df2-3000.prg1.zerops.app")},
			kept:   []string{"api", "web"},
			staged: []string{"agentrunner"},
			unsaid: []string{`"agentrunner" stays on the AI Agent tier only`},
		},
		{
			name:    "a part's stage naming a dev service",
			edits:   []func(*GroupRecipeInputs){stageEnv(web, "API_URL", "https://apidev-1df2-3000.prg1.zerops.app")},
			kept:    []string{"api"},
			dropped: []string{"web"},
			said:    []string{`"webstage" stays on the AI Agent tier only`},
		},
		{
			name:    "a part's stage naming a dev pool",
			edits:   []func(*GroupRecipeInputs){stageEnv(api, "PREVIEW_URL", "https://webpool-1df2-5173.prg1.zerops.app")},
			kept:    []string{"web"},
			dropped: []string{"api"},
			said:    []string{`"apistage" stays on the AI Agent tier only`},
		},
		{
			name:    "a part's stage naming the Mate's zcp",
			edits:   []func(*GroupRecipeInputs){stageEnv(web, "ZCP_URL", "https://zcp-1df2-8080.prg1.zerops.app")},
			kept:    []string{"api"},
			dropped: []string{"web"},
			said:    []string{`"webstage" stays on the AI Agent tier only`},
		},
		{
			name:    "a utility naming the Mate's core",
			edits:   []func(*GroupRecipeInputs){runner("https://core-1df2-8080.prg1.zerops.app")},
			kept:    []string{"api", "web"},
			dropped: []string{"agentrunner"},
			said:    []string{`"agentrunner" stays on the AI Agent tier only`},
		},
		{
			name: "a part's stage naming a utility wired to the Mate",
			edits: []func(*GroupRecipeInputs){
				runner("https://apidev-1df2-3000.prg1.zerops.app"),
				stageEnv(web, "AGENT_URL", "https://agentrunner-1df2-8080.prg1.zerops.app"),
			},
			kept:    []string{"api"},
			dropped: []string{"web", "agentrunner"},
			said:    []string{`"agentrunner" stays on the AI Agent tier only`, `"webstage" stays on the AI Agent tier only`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			inputs := partsMateInputs()
			for _, edit := range tt.edits {
				edit(&inputs)
			}
			layout, warnings, err := BuildGroupRecipe(inputs)
			if err != nil {
				t.Fatalf("BuildGroupRecipe: %v", err)
			}
			if len(layout.Tiers) != len(groupTierDirs) {
				t.Fatalf("tiers = %d, want %d", len(layout.Tiers), len(groupTierDirs))
			}
			for _, tier := range layout.Tiers {
				types := tierServiceTypes(t, tier.ImportYAML)
				if tier.Title == "AI Agent" {
					for _, host := range []string{"apidev", "apistage", "webpool", "webstage"} {
						if _, carried := types[host]; !carried {
							t.Errorf("tier %q does not carry %s", tier.Title, host)
						}
					}
					continue
				}
				for _, host := range tt.kept {
					if _, carried := types[host]; !carried {
						t.Errorf("tier %q does not carry %s", tier.Title, host)
					}
				}
				for _, host := range tt.staged {
					if _, carried := types[host]; carried != (tier.Title == "Stage") {
						t.Errorf("tier %q carries %s = %v, want it on Stage alone", tier.Title, host, carried)
					}
				}
				for _, host := range tt.dropped {
					if _, carried := types[host]; carried {
						t.Errorf("tier %q carries %s, which serves the Mate alone", tier.Title, host)
					}
				}
			}
			said := strings.Join(warnings, "\n")
			for _, want := range tt.said {
				if !strings.Contains(said, want) {
					t.Errorf("warnings do not say %q:\n%s", want, said)
				}
			}
			for _, not := range tt.unsaid {
				if strings.Contains(said, not) {
					t.Errorf("warnings say %q:\n%s", not, said)
				}
			}
		})
	}
}

// atlasAsItRuns is atlas.studio's project as it runs (#2's AI Agent tier,
// 2026-10-28): agentrunner's ATLAS_SERVER names atlasstage — the pair's own
// stage — so zcp's address rule does not read it as the Mate's.
func atlasAsItRuns() GroupRecipeInputs {
	inputs := atlasStudioInputs()
	inputs.MateSubdomainHost = "4ae2.prg1.zerops.app"
	agent := &inputs.Runtimes[0].Stages[1]
	agent.ServiceType = "ubuntu/nodejs@24"
	agent.ServiceEnvs = []ProjectEnvVar{
		{Key: "CLAUDE_CODE_OAUTH_TOKEN", Value: "sk-ant-oat01-Xq3vR8pLm2", Sensitive: true},
		{Key: "ATLAS_AGENT_LINK_CODE", Value: "Jd8s7Hq2Lp0", Sensitive: true},
		{Key: "ATLAS_SERVER", Value: "https://atlasstage-4ae2-5173.prg1.zerops.app"},
	}
	return inputs
}

// mateOnlyOverride is the line that tells the person the choice is theirs.
const mateOnlyOverride = "zcp's address rule alone decided"

// TestBuildGroupRecipe_PersonsMateOnlyChoice_WinsOverZcpsRules: what serves
// only this Mate is the person's to say. A utility or a stage they marked
// stays on the AI Agent tier with the volume only it uses, whatever zcp's
// rules read; one they cleared is carried in every tier, whatever the rules
// read — but Small Production, which carries no utility built from another
// repository (GS-RELEASED); one they said nothing of is left to the rules — and where the
// address rule alone decided, the pass says so once, naming the rule and
// the call that overrides it.
func TestBuildGroupRecipe_PersonsMateOnlyChoice_WinsOverZcpsRules(t *testing.T) {
	t.Parallel()
	tooling := GroupUtility{Hostname: "tooling", ServiceType: "ubuntu@24.04", BuildFromGit: "https://github.com/acme/tooling"}
	runner := GroupUtility{Hostname: "runner", ServiceType: "ubuntu@24.04", BuildFromGit: "https://github.com/acme/agent-runner",
		ServiceEnvs: []ProjectEnvVar{{Key: "ATLAS_SERVER", Value: "https://atlasdev-4ae2-3000.prg1.zerops.app"}}}
	mailpit := GroupUtility{Hostname: "mailpit", ServiceType: "alpine@3.21", BuildFromGit: "https://github.com/zerops-recipe-apps/mailpit-app"}
	tests := []struct {
		name   string
		inputs func() GroupRecipeInputs
		// mateOwn is what only the AI Agent tier carries; everywhere what
		// every group tier carries, by the names it runs under there.
		mateOwn, everywhere []string
		// staged is a utility built from another repository: every group
		// tier but Small Production carries it (GS-RELEASED).
		staged       []string
		said, unsaid []string
		// overrides is how often the pass says the address rule decided.
		overrides int
	}{
		{
			name: "atlas as it runs, marked as serving only this Mate",
			inputs: func() GroupRecipeInputs {
				in := atlasAsItRuns()
				in.MateOnly = map[string]bool{"agentrunner": true}
				return in
			},
			mateOwn: []string{"agentrunner", "agenthome"}, everywhere: []string{"atlas", "db", "storage"},
			said: []string{`"agentrunner" stays on the AI Agent tier only`, "the person", `"agenthome" stays on the AI Agent tier only`},
		},
		{
			name:       "atlas as it runs, unmarked",
			inputs:     atlasAsItRuns,
			everywhere: []string{"atlas", "agentrunner", "agenthome", "db", "storage"},
			unsaid:     []string{`"agentrunner" stays on the AI Agent tier only`},
		},
		{
			name: "a utility the rule would carry, marked",
			inputs: func() GroupRecipeInputs {
				in := atlasAsItRuns()
				in.Utilities = []GroupUtility{tooling}
				in.MateOnly = map[string]bool{"tooling": true}
				return in
			},
			mateOwn: []string{"tooling"}, everywhere: []string{"atlas", "agentrunner"},
			said: []string{`"tooling" stays on the AI Agent tier only`, "the person"},
		},
		{
			name: "a utility the rule would keep, cleared",
			inputs: func() GroupRecipeInputs {
				in := atlasAsItRuns()
				in.Utilities = []GroupUtility{runner}
				in.MateOnly = map[string]bool{"runner": false}
				return in
			},
			everywhere: []string{"atlas", "agentrunner", "agenthome"}, staged: []string{"runner"},
			unsaid: []string{`"runner" stays on the AI Agent tier only`, mateOnlyOverride},
		},
		{
			name: "the Mate's mail catcher, cleared",
			inputs: func() GroupRecipeInputs {
				in := atlasAsItRuns()
				in.Utilities = []GroupUtility{mailpit}
				in.MateOnly = map[string]bool{"mailpit": false}
				return in
			},
			everywhere: []string{"atlas"}, staged: []string{"mailpit"},
			unsaid: []string{`"mailpit" stays on the AI Agent tier only`},
		},
		{
			name: "a stage the rule would keep, cleared",
			inputs: func() GroupRecipeInputs {
				in := atlasStudioInputs()
				in.MateOnly = map[string]bool{"agentrunner": false}
				return in
			},
			everywhere: []string{"atlas", "agentrunner", "agenthome"},
			unsaid:     []string{`"agentrunner" stays on the AI Agent tier only`, mateOnlyOverride},
		},
		{
			name: "the address rule alone decides, and says so once",
			inputs: func() GroupRecipeInputs {
				in := atlasStudioInputs()
				in.Utilities = []GroupUtility{{Hostname: "runner", ServiceType: "ubuntu@24.04", BuildFromGit: "https://github.com/acme/agent-runner",
					ServiceEnvs: []ProjectEnvVar{{Key: "ATLAS_SERVER", Value: "https://atlasdev-1df2-3000.prg1.zerops.app"}}}}
				return in
			},
			mateOwn: []string{"agentrunner", "agenthome", "runner"}, everywhere: []string{"atlas"},
			said:      []string{mateOnlyOverride, `mateOnly={"agentrunner": false}`, `"runner"`},
			overrides: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			layout, warnings, err := BuildGroupRecipe(tt.inputs())
			if err != nil {
				t.Fatalf("BuildGroupRecipe: %v", err)
			}
			if len(layout.Tiers) != len(groupTierDirs) {
				t.Fatalf("tiers = %d, want %d", len(layout.Tiers), len(groupTierDirs))
			}
			for _, tier := range layout.Tiers {
				types := tierServiceTypes(t, tier.ImportYAML)
				agentTier := tier.Title == "AI Agent"
				for _, host := range tt.mateOwn {
					if _, carried := types[host]; carried != agentTier {
						t.Errorf("tier %q carries %s = %v, want it on the AI Agent tier alone", tier.Title, host, carried)
					}
				}
				for _, host := range tt.everywhere {
					if host == "atlas" && agentTier {
						host = "atlasstage"
					}
					if _, carried := types[host]; !carried {
						t.Errorf("tier %q does not carry %s", tier.Title, host)
					}
				}
				for _, host := range tt.staged {
					if _, carried := types[host]; carried == (tier.Title == "Small Production") {
						t.Errorf("tier %q carries %s = %v, want every tier but Small Production to", tier.Title, host, carried)
					}
				}
			}
			said := strings.Join(warnings, "\n")
			for _, want := range tt.said {
				if !strings.Contains(said, want) {
					t.Errorf("warnings do not say %q:\n%s", want, said)
				}
			}
			for _, not := range tt.unsaid {
				if strings.Contains(said, not) {
					t.Errorf("warnings say %q:\n%s", not, said)
				}
			}
			if got := strings.Count(said, mateOnlyOverride); got != tt.overrides {
				t.Errorf("the pass says %q %d times, want %d:\n%s", mateOnlyOverride, got, tt.overrides, said)
			}
		})
	}
}

// TestBuildGroupRecipe_TierClosure_ReadOfAMarkedService_Fails: a service the
// person marked as serving only this Mate is left out of Stage and Small
// Production, so a runtime those tiers carry whose setup reads it refuses
// the recipe, naming it — for the group tiers alone.
func TestBuildGroupRecipe_TierClosure_ReadOfAMarkedService_Fails(t *testing.T) {
	t.Parallel()
	inputs := atlasAsItRuns()
	inputs.MateOnly = map[string]bool{"agentrunner": true}
	inputs.Runtimes[0].ZeropsYAMLBody = strings.Replace(atlasZeropsYAML,
		"        S3_ENDPOINT: ${storage_apiUrl}\n  - setup: agentrunner\n",
		"        S3_ENDPOINT: ${storage_apiUrl}\n        AGENT_URL: http://agentrunner:8080\n  - setup: agentrunner\n", 1)
	layout, warnings, err := BuildGroupRecipe(inputs)
	if err == nil {
		t.Fatalf("composed %d tiers, want the recipe refused (warnings %v)", len(layout.Tiers), warnings)
	}
	msg := err.Error()
	for _, want := range []string{`tier "Stage"`, `tier "Small Production"`, `runtime "atlas"`, "run.envVariables.AGENT_URL", `names "agentrunner"`} {
		if !strings.Contains(msg, want) {
			t.Errorf("error does not say %s:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, `tier "AI Agent"`) {
		t.Errorf("error names the AI Agent tier, which carries the stage:\n%s", msg)
	}
}

// A stage zcp's address rule reads as the Mate's is left out of Stage and
// Small Production by zcp, not by anyone's word: each of those tiers names
// it and why, so the pass can hold it up; the AI Agent tier, which carries
// it, names nothing, and once the person said it serves only this Mate no
// tier does.
// witness: internal/ops/bundle/group_mate_own.go | 			if !wire.chosen { → 			if wire.chosen {
func TestBuildGroupRecipe_GSLeftOut_APartZcpsRuleLeavesOutIsNamed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		mateOnly map[string]bool
		want     bool
	}{
		{"zcp's address rule", nil, true},
		{"the person's word", map[string]bool{"agentrunner": true}, false},
	} {
		in := atlasStudioInputs()
		in.MateOnly = tc.mateOnly
		layout, _, err := BuildGroupRecipe(in)
		if err != nil {
			t.Fatalf("%s: BuildGroupRecipe: %v", tc.name, err)
		}
		for _, tier := range layout.Tiers {
			why, named := tier.LeftOut["agentrunner"]
			if want := tc.want && tier.Title != "AI Agent"; named != want || (named && !strings.Contains(why, "ATLAS_SERVER")) {
				t.Errorf("%s: tier %q names agentrunner left out = %v (%q), want %v, saying which variable", tc.name, tier.Title, named, why, want)
			}
			if _, app := tier.LeftOut["atlasstage"]; app {
				t.Errorf("%s: tier %q names atlasstage left out, though it carries it", tc.name, tier.Title)
			}
		}
	}
}

// witness: internal/ops/bundle/group.go | 	if u.AppBuild == nil { → 	if u.AppBuild == nil && false {
func TestBuildGroupRecipe_GSReleased_ProductionCarriesOnlyTheAppsOwnCode(t *testing.T) {
	t.Parallel()
	const ownRepo = "https://hq.example/git/org/atlas/tools.git"
	declares := "zerops:\n  - setup: jobs\n    run:\n      base: ubuntu@24.04\n"
	in := atlasAsItRuns()
	in.Utilities = []GroupUtility{
		{Hostname: "mailpit", ServiceType: "alpine@3.21", BuildFromGit: "https://github.com/zerops-recipe-apps/mailpit-app"},
		{Hostname: "jobs", ServiceType: "ubuntu@24.04", BuildFromGit: "https://github.com/acme/tools",
			AppBuild: &UtilityAppBuild{RepoURL: ownRepo, Setup: "jobs", MainZeropsYAML: declares}},
		{Hostname: "cron", ServiceType: "ubuntu@24.04", BuildFromGit: "https://github.com/acme/tools",
			AppBuild: &UtilityAppBuild{RepoURL: ownRepo, Setup: "cron", MainZeropsYAML: declares}},
		{Hostname: "search", ServiceType: "ubuntu@24.04", BuildFromGit: "https://github.com/acme/search"},
	}
	in.MateOnly = map[string]bool{"mailpit": false}
	in.ReleasedHosts = []string{"search"}
	layout, warnings, err := BuildGroupRecipe(in)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	// Built from another repository, it stays out for good: said once, as a
	// line, never a step the Mate is asked to take on every start.
	said := 0
	for _, w := range warnings {
		if strings.Contains(w, `Small Production leaves "mailpit" out`) && strings.Contains(w, "built from another repository") {
			said++
		}
	}
	if said != 1 {
		t.Errorf("Small Production leaving mailpit out is said %d times, want once:\n%s", said, strings.Join(warnings, "\n"))
	}
	for _, tier := range layout.Tiers {
		types := tierServiceTypes(t, tier.ImportYAML)
		production := tier.Title == "Small Production"
		if _, named := tier.LeftOut["mailpit"]; named {
			t.Errorf("tier %q names mailpit a required step, though nothing the Mate does brings it back", tier.Title)
		}
		for host, want := range map[string]bool{"mailpit": !production, "cron": !production, "jobs": true, "search": true} {
			if _, carried := types[host]; carried != want {
				t.Errorf("tier %q carries %s = %v, want %v", tier.Title, host, carried, want)
			}
		}
		for host, says := range map[string]string{"cron": `setup "cron"`} {
			if why, named := tier.LeftOut[host]; named != production || (named && !strings.Contains(why, says)) {
				t.Errorf("tier %q names %s left out = %v (%q), want %v saying %s", tier.Title, host, named, why, production, says)
			}
		}
		if production && (!strings.Contains(tier.ImportYAML, "buildFromGit: "+ownRepo) || !strings.Contains(tier.ImportYAML, "zeropsSetup: jobs")) {
			t.Errorf("Small Production does not build jobs from the app's repository in HQ with its setup:\n%s", tier.ImportYAML)
		}
	}

	creates := func(host, build, setup string) bool {
		return host == "search" || build == "" || (build == "https://hq.example/git/org/atlas/atlasdev.git" && setup != "")
	}
	for _, tc := range []struct {
		name, body, refused string
	}{
		{"managed, without code, the app's own and what production carries", "services:\n  - hostname: db\n    type: postgresql@16\n  - hostname: atlas\n    type: nodejs@22\n    buildFromGit: https://hq.example/git/org/atlas/atlasdev.git\n    zeropsSetup: prod\n  - hostname: search\n    type: ubuntu@24.04\n    buildFromGit: https://github.com/acme/search\n", ""},
		{"another repository", "services:\n  - hostname: mailpit\n    type: alpine@3.21\n    buildFromGit: https://github.com/zerops-recipe-apps/mailpit-app\n  - hostname: db\n    type: postgresql@16\n", "mailpit"},
		{"the app's own with no setup", "services:\n  - hostname: atlas\n    type: nodejs@22\n    buildFromGit: https://hq.example/git/org/atlas/atlasdev.git\n", "atlas"},
	} {
		err := releasedTierSources(tc.body, creates)
		if (err != nil) != (tc.refused != "") || (err != nil && !strings.Contains(err.Error(), tc.refused)) {
			t.Errorf("%s: releasedTierSources = %v, want refused %q", tc.name, err, tc.refused)
		}
	}
}

// witness: internal/ops/bundle/group_reads.go | 		if out[gap.read.host] { → 		if false {
func TestBuildGroupRecipe_GSHeldBack_AReadOfAHelperProductionLacksHoldsBackProductionAlone(t *testing.T) {
	t.Parallel()
	in := atlasAsItRuns()
	in.Utilities = []GroupUtility{{Hostname: "mailpit", ServiceType: "alpine@3.21", BuildFromGit: "https://github.com/zerops-recipe-apps/mailpit-app"}}
	in.MateOnly = map[string]bool{"mailpit": false}
	in.ProjectHostnames = append(in.ProjectHostnames, "mailpit")
	in.Runtimes[0].ZeropsYAMLBody = strings.Replace(atlasZeropsYAML,
		"        S3_ENDPOINT: ${storage_apiUrl}\n  - setup: agentrunner\n",
		"        S3_ENDPOINT: ${storage_apiUrl}\n        SMTP_URL: smtp://mailpit:1025\n  - setup: agentrunner\n", 1)
	layout, _, err := BuildGroupRecipe(in)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v, want Small Production held back and every other tier proposed", err)
	}
	titles := make([]string, 0, len(layout.Tiers))
	for _, tier := range layout.Tiers {
		titles = append(titles, tier.Title)
	}
	if want := []string{"AI Agent", "Stage"}; !slices.Equal(titles, want) {
		t.Errorf("tiers %v, want %v", titles, want)
	}
	if len(layout.HeldBack) != 1 || layout.HeldBack[0].Title != "Small Production" {
		t.Fatalf("held back %+v, want Small Production alone", layout.HeldBack)
	}
	for _, want := range []string{"SMTP_URL", `"mailpit"`, "built from another repository"} {
		if !strings.Contains(layout.HeldBack[0].Why, want) {
			t.Errorf("why Small Production is held back does not say %s:\n%s", want, layout.HeldBack[0].Why)
		}
	}
}
