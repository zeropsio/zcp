// Tests for: group recipe — a value naming the public address of a service of
// the Mate's own project is written, in every tier, as that service's address
// in the environment the tier makes.
package bundle

import (
	"slices"
	"strings"
	"testing"
)

// kioskServerZeropsYAML is kiosk's zerops.yaml as its repository holds it: the
// dev loop and the app each serve HTTP on 5173, the cloud agent on no port.
const kioskServerZeropsYAML = `zerops:
  - setup: dev
    build:
      base: ubuntu/nodejs@24
    run:
      base: ubuntu/nodejs@24
      ports:
        - port: 5173
          httpSupport: true
      start: zcp-devsup run
  - setup: prod
    build:
      base: ubuntu/nodejs@24
    run:
      base: ubuntu/nodejs@24
      ports:
        - port: 5173
          httpSupport: true
      envVariables:
        DATABASE_URL: ${db_connectionString}/${db_dbName}
        BETTER_AUTH_URL: ${KIOSK_PUBLIC_URL}
      start: node hosted/server/src/main.ts
  - setup: agentrunner
    build:
      base: ubuntu/nodejs@24
    run:
      base: ubuntu/nodejs@24
      volume:
        hostname: agenthome
        mountPath: /mnt/agenthome
      start: node hosted/agent-runner/run.mjs
`

// kioskBothHTTPPorts are the app's run.ports as kiosk's prod setup declares
// them since it gained its second HTTP port (2026-10-29): 5173 and 5174.
const kioskBothHTTPPorts = "      ports:\n        - port: 5173\n          httpSupport: true\n        - port: 5174\n          httpSupport: true\n"

// kioskAppPortsYAML is kiosk's zerops.yaml with ports — run.ports as YAML
// lines, "" for none — in place of the app's one HTTP port.
func kioskAppPortsYAML(t *testing.T, ports string) string {
	t.Helper()
	const declared = "      ports:\n        - port: 5173\n          httpSupport: true\n      envVariables:\n        DATABASE_URL"
	if !strings.Contains(kioskServerZeropsYAML, declared) {
		t.Fatal("the app's setup declares no port to replace")
	}
	return strings.Replace(kioskServerZeropsYAML, declared, ports+"      envVariables:\n        DATABASE_URL", 1)
}

// kioskChangeTwoInputs is the kiosk Mate as its group change #2 was
// composed from (2026-10-28): the kioskdev pair with two stages — kioskstage,
// the app, whose KIOSK_PUBLIC_URL a person had set to its own
// ${zeropsSubdomain}, and agentrunner, the owner's cloud agent, whose
// KIOSK_SERVER is the stage's public address written out — beside the agent's
// home, the database and the object storage. The Mate's project's subdomain
// label is 4ae2.
func kioskChangeTwoInputs() GroupRecipeInputs {
	return GroupRecipeInputs{
		Name:              "kiosk-site",
		MateProjectName:   "kiosk.example - Pip",
		MateSubdomainHost: "4ae2.prg1.zerops.app",
		Runtimes: []GroupRuntime{{
			DevHostname:      "kioskdev",
			ServiceType:      "ubuntu/nodejs@24",
			RepoURL:          "https://hq.example/git/org/app/kioskdev",
			SetupName:        "dev",
			ZeropsYAMLBody:   kioskServerZeropsYAML,
			SubdomainEnabled: true,
			ServiceEnvs:      []ProjectEnvVar{{Key: "KIOSK_PUBLIC_URL", Value: "https://kioskdev-4ae2-5173.prg1.zerops.app"}},
			Stages: []GroupStage{
				{Hostname: "kioskstage", SetupName: "prod", ServiceType: "ubuntu/nodejs@24", SubdomainEnabled: true,
					ServiceEnvs: []ProjectEnvVar{{Key: "KIOSK_PUBLIC_URL", Value: "${zeropsSubdomain}"}}},
				{Hostname: "agentrunner", SetupName: "agentrunner", ServiceType: "ubuntu/nodejs@24",
					ServiceEnvs: []ProjectEnvVar{
						{Key: "KIOSK_SERVER", Value: "https://kioskstage-4ae2-5173.prg1.zerops.app"},
						{Key: "KIOSK_AGENT_LINK_CODE", Value: "Zp4mQ8rT2vX9", Sensitive: true},
					}},
			},
		}},
		ManagedServices: []ManagedServiceEntry{
			{Hostname: "agenthome", Type: "local-storage"},
			{Hostname: "db", Type: "postgresql:single@17"},
			{Hostname: "storage", Type: "object-storage", QuotaGBytes: 20},
		},
		ProjectHostnames: []string{"agenthome", "agentrunner", "db", "kioskdev", "kioskstage", "storage", "zcp"},
	}
}

// tierVaultValue is the value of key in the vault of host in a tier's
// import.yaml — the project's vault when host is "" — and whether it is
// there.
func tierVaultValue(t *testing.T, body, host, key string) (string, bool) {
	t.Helper()
	owner := mappingValue(tierMapping(t, body), "project")
	if host != "" {
		owner = serviceNode(t, body, host)
	}
	value, ok := scalarMap(mappingValue(owner, "vault"))[key]
	return value, ok
}

// TestBuildGroupRecipe_GSOwnLabel_NamesTheEnvironmentsOwnStage is the kiosk's
// group change #2 and what came after it: agentrunner's KIOSK_SERVER, the
// Mate's stage's public address written out, came out in Stage and Small
// Production renamed to https://kiosk-4ae2-5173.prg1.zerops.app — a host that
// exists nowhere, and even with the right name it would point back into the
// Mate's project. A person set it by hand to ${kiosk_zeropsSubdomain}; then
// kiosk's prod setup gained a second HTTP port, 5174, the reference resolved
// to two lines, one address per port, and the app refused to start
// (2026-10-29). Every tier now writes the address with the project's own
// subdomain label, which exists from the project's creation — on the group
// environments under kiosk, on the AI Agent tier, whose new project has a
// label of its own, under kioskstage — for any number of HTTP ports the setup
// declares, as long as the address's is one of them. The dev service's own
// address is written the same way. The stage's KIOSK_PUBLIC_URL, which a
// person set to its own ${zeropsSubdomain}, stays as written, and the pass
// says it holds an address for each of the two ports. No tier names the
// Mate's own project.
// witness: internal/ops/bundle/group_subdomain.go | const subdomainHostReference = "${zeropsSubdomainHost}" → const subdomainHostReference = "${zeropsSubdomain}"
func TestBuildGroupRecipe_GSOwnLabel_NamesTheEnvironmentsOwnStage(t *testing.T) {
	t.Parallel()
	inputs := kioskChangeTwoInputs()
	inputs.Runtimes[0].ZeropsYAMLBody = kioskAppPortsYAML(t, kioskBothHTTPPorts)
	layout, warnings, err := BuildGroupRecipe(inputs)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	tests := []struct {
		tier, app, server string
	}{
		{tier: "AI Agent", app: "kioskstage", server: "https://kioskstage-${zeropsSubdomainHost}-5173.prg1.zerops.app"},
		{tier: "Stage", app: "kiosk", server: "https://kiosk-${zeropsSubdomainHost}-5173.prg1.zerops.app"},
		{tier: "Small Production", app: "kiosk", server: "https://kiosk-${zeropsSubdomainHost}-5173.prg1.zerops.app"},
	}
	for _, tt := range tests {
		body := tierBody(t, layout.Tiers, tt.tier)
		if got, _ := tierVaultValue(t, body, "agentrunner", "KIOSK_SERVER"); got != tt.server {
			t.Errorf("tier %q: agentrunner KIOSK_SERVER = %q, want %q", tt.tier, got, tt.server)
		}
		if got, _ := tierVaultValue(t, body, tt.app, "KIOSK_PUBLIC_URL"); got != "${zeropsSubdomain}" {
			t.Errorf("tier %q: %s KIOSK_PUBLIC_URL = %q, want ${zeropsSubdomain} as written", tt.tier, tt.app, got)
		}
		if tt.tier == "AI Agent" {
			const own = "https://kioskdev-${zeropsSubdomainHost}-5173.prg1.zerops.app"
			if got, _ := tierVaultValue(t, body, "kioskdev", "KIOSK_PUBLIC_URL"); got != own {
				t.Errorf("tier %q: kioskdev KIOSK_PUBLIC_URL = %q, want %q", tt.tier, got, own)
			}
		}
		if strings.Contains(body, "-4ae2") {
			t.Errorf("tier %q names an address of the Mate's own project:\n%s", tt.tier, body)
		}
	}
	for _, w := range warnings {
		if strings.Contains(w, "KIOSK_SERVER") {
			t.Errorf("an address written in every tier is warned of: %s", w)
		}
	}
	said := []string{"KIOSK_PUBLIC_URL", "${zeropsSubdomain}", "5173 and 5174", "one per line", "https://kiosk-${zeropsSubdomainHost}-<port>.prg1.zerops.app", "Stage and Small Production"}
	if !slices.ContainsFunc(warnings, func(w string) bool {
		return !slices.ContainsFunc(said, func(want string) bool { return !strings.Contains(w, want) })
	}) {
		t.Errorf("no warning says all of %q:\n%s", said, strings.Join(warnings, "\n"))
	}
}

// TestBuildGroupRecipe_MateAddress_WrittenAsTheEnvironmentsReference: the
// address alone becomes the address the service it names has in the
// environment the tier makes — `https://<host>-${zeropsSubdomainHost}-<port>.`
// and the domain as written, <host> the tier's name for the service, no
// `-<port>` where the address names none (port 80) — and what the value says
// after it, a path or a query, is kept. The project's subdomain label exists
// from the project's creation (live, 2026-10-29), so the address needs
// no service before another and orders nothing, in a service's own variable
// or a project variable alike. It stands for the address only where the
// service the tier carries under that name builds a setup whose HTTP ports —
// any number of them — include the one the address names, and the value
// writes it as https:// with no port after it. Anything else — a port the
// setup does not declare, no port declared, a service whose ports the recipe
// does not read, a bare host — is kept as written and said, never guessed.
// zeropsSubdomain holds one address per HTTP port, one per line, so a
// reference a person wrote to a service whose setup declares several is kept
// as written and said too. An address of a service the tier does not carry
// is kept as it is and said nothing of, a URL off Zerops is no address, and
// neither is renamed.
func TestBuildGroupRecipe_MateAddress_WrittenAsTheEnvironmentsReference(t *testing.T) {
	t.Parallel()
	const stageAddress = "https://kioskstage-4ae2-5173.prg1.zerops.app"
	server := func(value string) func(*GroupRecipeInputs) {
		return func(in *GroupRecipeInputs) { in.Runtimes[0].Stages[1].ServiceEnvs[0].Value = value }
	}
	appPorts := func(ports string) func(*GroupRecipeInputs) {
		return func(in *GroupRecipeInputs) { in.Runtimes[0].ZeropsYAMLBody = kioskAppPortsYAML(t, ports) }
	}
	both := func(edits ...func(*GroupRecipeInputs)) func(*GroupRecipeInputs) {
		return func(in *GroupRecipeInputs) {
			for _, edit := range edits {
				edit(in)
			}
		}
	}
	tests := []struct {
		name string
		edit func(*GroupRecipeInputs)
		// agentHost and groupHost hold the value on the AI Agent tier and in
		// the group environments — "" for the project's vault — under key.
		agentHost, groupHost, key string
		agentWant, groupWant      string
		// said are what one warning says, and its tiers; unsaid what no
		// warning about key says.
		said   []string
		unsaid []string
	}{
		{
			name:      "the path and the query after the address kept",
			edit:      server(stageAddress + "/api/v1?region=eu"),
			agentHost: "agentrunner", groupHost: "agentrunner", key: "KIOSK_SERVER",
			agentWant: "https://kioskstage-${zeropsSubdomainHost}-5173.prg1.zerops.app/api/v1?region=eu",
			groupWant: "https://kiosk-${zeropsSubdomainHost}-5173.prg1.zerops.app/api/v1?region=eu",
			unsaid:    []string{"KIOSK_SERVER"},
		},
		{
			// A label is the platform's name for the project, as public as
			// the address, and as often has a letter in it as not: it never
			// makes the value a secret the tier generates.
			name: "the usual label, a letter among its digits",
			edit: func(in *GroupRecipeInputs) {
				in.MateSubdomainHost = "1df2.prg1.zerops.app"
				in.Runtimes[0].Stages[1].ServiceEnvs[0].Value = "https://kioskstage-1df2-5173.prg1.zerops.app"
			},
			agentHost: "agentrunner", groupHost: "agentrunner", key: "KIOSK_SERVER",
			agentWant: "https://kioskstage-${zeropsSubdomainHost}-5173.prg1.zerops.app",
			groupWant: "https://kiosk-${zeropsSubdomainHost}-5173.prg1.zerops.app",
			unsaid:    []string{"KIOSK_SERVER"},
		},
		{
			name: "the service's own address, with its trailing slash",
			edit: func(in *GroupRecipeInputs) {
				in.Runtimes[0].Stages[0].ServiceEnvs[0].Value = stageAddress + "/"
			},
			agentHost: "kioskstage", groupHost: "kiosk", key: "KIOSK_PUBLIC_URL",
			agentWant: "https://kioskstage-${zeropsSubdomainHost}-5173.prg1.zerops.app/",
			groupWant: "https://kiosk-${zeropsSubdomainHost}-5173.prg1.zerops.app/",
			unsaid:    []string{"KIOSK_PUBLIC_URL"},
		},
		{
			name:      "an address naming no port: the setup's HTTP port 80",
			edit:      both(appPorts("      ports:\n        - port: 80\n          httpSupport: true\n"), server("https://kioskstage-4ae2.prg1.zerops.app/health")),
			agentHost: "agentrunner", groupHost: "agentrunner", key: "KIOSK_SERVER",
			agentWant: "https://kioskstage-${zeropsSubdomainHost}.prg1.zerops.app/health",
			groupWant: "https://kiosk-${zeropsSubdomainHost}.prg1.zerops.app/health",
			unsaid:    []string{"KIOSK_SERVER"},
		},
		{
			name:      "several HTTP ports, the address's among them",
			edit:      appPorts(kioskBothHTTPPorts),
			agentHost: "agentrunner", groupHost: "agentrunner", key: "KIOSK_SERVER",
			agentWant: "https://kioskstage-${zeropsSubdomainHost}-5173.prg1.zerops.app",
			groupWant: "https://kiosk-${zeropsSubdomainHost}-5173.prg1.zerops.app",
			unsaid:    []string{"KIOSK_SERVER"},
		},
		{
			name:      "several HTTP ports, none the address names",
			edit:      appPorts("      ports:\n        - port: 3000\n          httpSupport: true\n        - port: 5174\n          httpSupport: true\n"),
			agentHost: "agentrunner", groupHost: "agentrunner", key: "KIOSK_SERVER",
			agentWant: stageAddress, groupWant: stageAddress,
			said: []string{"KIOSK_SERVER", "kioskstage-4ae2-5173.prg1.zerops.app", "3000 and 5174", "not 5173", "Stage and Small Production"},
		},
		{
			name:      "one HTTP port, not the one the address names",
			edit:      appPorts("      ports:\n        - port: 3000\n          httpSupport: true\n        - port: 5173\n"),
			agentHost: "agentrunner", groupHost: "agentrunner", key: "KIOSK_SERVER",
			agentWant: stageAddress, groupWant: stageAddress,
			said: []string{"KIOSK_SERVER", "kioskstage-4ae2-5173.prg1.zerops.app", "3000"},
		},
		{
			name:      "no port declared",
			edit:      appPorts(""),
			agentHost: "agentrunner", groupHost: "agentrunner", key: "KIOSK_SERVER",
			agentWant: stageAddress, groupWant: stageAddress,
			said: []string{"KIOSK_SERVER", "kioskstage-4ae2-5173.prg1.zerops.app"},
		},
		{
			name:      "a bare host, which the rewrite does not write",
			edit:      server("kioskstage-4ae2-5173.prg1.zerops.app"),
			agentHost: "agentrunner", groupHost: "agentrunner", key: "KIOSK_SERVER",
			agentWant: "kioskstage-4ae2-5173.prg1.zerops.app", groupWant: "kioskstage-4ae2-5173.prg1.zerops.app",
			said: []string{"KIOSK_SERVER", "kioskstage-4ae2-5173.prg1.zerops.app"},
		},
		{
			name: "a project variable, which needs no service before another",
			edit: func(in *GroupRecipeInputs) {
				in.ProjectEnvs = []ProjectEnvVar{{Key: "APP_URL", Value: stageAddress}}
			},
			key:       "APP_URL",
			agentWant: "https://kioskstage-${zeropsSubdomainHost}-5173.prg1.zerops.app",
			groupWant: "https://kiosk-${zeropsSubdomainHost}-5173.prg1.zerops.app",
			unsaid:    []string{"APP_URL"},
		},
		{
			name:      "a person's reference to a service whose setup declares several HTTP ports",
			edit:      both(appPorts(kioskBothHTTPPorts), server("${kioskstage_zeropsSubdomain}")),
			agentHost: "agentrunner", groupHost: "agentrunner", key: "KIOSK_SERVER",
			agentWant: "${kioskstage_zeropsSubdomain}", groupWant: "${kiosk_zeropsSubdomain}",
			said: []string{"KIOSK_SERVER", "${kiosk_zeropsSubdomain}", "5173 and 5174", "one per line", "https://kiosk-${zeropsSubdomainHost}-<port>.prg1.zerops.app", "Stage and Small Production"},
		},
		{
			name: "a service the group environments do not carry: the Mate's mail catcher",
			edit: func(in *GroupRecipeInputs) {
				in.Utilities = []GroupUtility{{Hostname: "mailpit", ServiceType: "alpine@3.21", BuildFromGit: "https://github.com/zerops-recipe-apps/mailpit-app"}}
				in.ProjectHostnames = append(in.ProjectHostnames, "mailpit")
				in.Runtimes[0].Stages[0].ServiceEnvs = append(in.Runtimes[0].Stages[0].ServiceEnvs,
					ProjectEnvVar{Key: "MAIL_UI", Value: "https://mailpit-4ae2-8025.prg1.zerops.app"})
			},
			agentHost: "kioskstage", groupHost: "kiosk", key: "MAIL_UI",
			agentWant: "https://mailpit-4ae2-8025.prg1.zerops.app", groupWant: "https://mailpit-4ae2-8025.prg1.zerops.app",
			// The AI Agent tier carries the mail catcher, whose ports the
			// recipe does not read.
			said:   []string{"MAIL_UI", "mailpit-4ae2-8025.prg1.zerops.app", "AI Agent"},
			unsaid: []string{"Stage"},
		},
		{
			name:      "a URL off Zerops",
			edit:      server("https://s.kiosk.example/api"),
			agentHost: "agentrunner", groupHost: "agentrunner", key: "KIOSK_SERVER",
			agentWant: "https://s.kiosk.example/api", groupWant: "https://s.kiosk.example/api",
			unsaid: []string{"KIOSK_SERVER"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			inputs := kioskChangeTwoInputs()
			tt.edit(&inputs)
			layout, warnings, err := BuildGroupRecipe(inputs)
			if err != nil {
				t.Fatalf("BuildGroupRecipe: %v", err)
			}
			for _, tier := range layout.Tiers {
				host, want := tt.groupHost, tt.groupWant
				if tier.Title == "AI Agent" {
					host, want = tt.agentHost, tt.agentWant
				}
				if got, ok := tierVaultValue(t, tier.ImportYAML, host, tt.key); !ok || got != want {
					t.Errorf("tier %q: %s %s = %q (written %v), want %q", tier.Title, host, tt.key, got, ok, want)
				}
			}
			var about []string
			for _, w := range warnings {
				if strings.Contains(w, tt.key) {
					about = append(about, w)
				}
			}
			if len(tt.said) > 0 && !slices.ContainsFunc(about, func(w string) bool {
				return !slices.ContainsFunc(tt.said, func(want string) bool { return !strings.Contains(w, want) })
			}) {
				t.Errorf("no warning says all of %q:\n%s", tt.said, strings.Join(warnings, "\n"))
			}
			for _, w := range about {
				for _, not := range tt.unsaid {
					if strings.Contains(w, not) {
						t.Errorf("a warning about %s says %q: %s", tt.key, not, w)
					}
				}
			}
		})
	}
}

// TestBuildGroupRecipe_MateAddress_SensitiveNeverRewrittenOrSaid: a value the
// platform flags sensitive was set by hand and no tier carries its value
// (TestBuildGroupRecipe_GSToSet_HandSetValueNamedAndNeverCarried); its address is
// neither rewritten nor printed, in a tier or in a warning.
func TestBuildGroupRecipe_MateAddress_SensitiveNeverRewrittenOrSaid(t *testing.T) {
	t.Parallel()
	inputs := kioskChangeTwoInputs()
	inputs.Runtimes[0].Stages[1].ServiceEnvs[0].Sensitive = true
	inputs.ProjectEnvs = []ProjectEnvVar{{Key: "APP_URL", Value: "https://kioskstage-4ae2-5173.prg1.zerops.app", Sensitive: true}}
	layout, warnings, err := BuildGroupRecipe(inputs)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	for _, tier := range layout.Tiers {
		if got, ok := tierVaultValue(t, tier.ImportYAML, "agentrunner", "KIOSK_SERVER"); ok {
			t.Errorf("tier %q: KIOSK_SERVER = %q, want it left out", tier.Title, got)
		}
		if strings.Contains(tier.ImportYAML, "kioskstage-4ae2") || strings.Contains(tier.ImportYAML, "_zeropsSubdomain}") ||
			strings.Contains(tier.ImportYAML, "kioskstage-${zeropsSubdomainHost}") || strings.Contains(tier.ImportYAML, "kiosk-${zeropsSubdomainHost}") {
			t.Errorf("tier %q prints or rewrites a sensitive value:\n%s", tier.Title, tier.ImportYAML)
		}
	}
	for _, w := range warnings {
		if strings.Contains(w, "kioskstage-4ae2") {
			t.Errorf("a warning prints a sensitive value: %s", w)
		}
	}
}

// TestBuildGroupRecipe_MateAddress_RewriteAndReadsAgree: a public address
// written out reads nothing (spec-workflows.md §8 PS-3), so it never brings
// a service into a tier, and an address the rewrite writes names only what
// the tier already carries — it adds no read, no Box and no closure gap. A
// runner's own variable naming the Box's address leaves the Box out of a
// tier nothing else reads it in, and the value is kept as it is; where the
// runner's setup reads the Box, every tier carries it and keeps the address
// as written, since the recipe reads no setup of a Box to tell its HTTP
// ports.
func TestBuildGroupRecipe_MateAddress_RewriteAndReadsAgree(t *testing.T) {
	t.Parallel()
	const boxUI = "https://box-1df2-8081.prg1.zerops.app"
	plain := map[string]string{"NATS_PORT": "${broker_port}"}
	tests := []struct {
		name      string
		runner    map[string]string
		wantTiers []string
		said      bool
	}{
		{name: "nothing else reads the Box", runner: plain},
		{name: "the runner's setup reads the Box", runner: boxReads, wantTiers: groupTierDirs, said: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			inputs := boxRunnerInputs(zeropsYAMLWithVars(setupVars{name: "runnerdev", vars: tt.runner}, setupVars{name: "runnerprod", vars: tt.runner}), false)
			inputs.MateSubdomainHost = "1df2.prg1.zerops.app"
			inputs.ProjectHostnames = []string{"broker", "box", "runnerdev", "runnerstage", "zcp"}
			inputs.Runtimes[0].Stages[0].ServiceEnvs = []ProjectEnvVar{{Key: "SANDBOX_UI", Value: boxUI}}
			layout, warnings, err := BuildGroupRecipe(inputs)
			if err != nil {
				t.Fatalf("BuildGroupRecipe: %v", err)
			}
			files := groupFiles(t, layout)
			var carried []string
			for _, dir := range groupTierDirs {
				if _, ok := serviceEntries(t, tierDoc(t, files, dir))["box"]; ok {
					carried = append(carried, dir)
				}
			}
			if !slices.Equal(carried, tt.wantTiers) {
				t.Errorf("tiers carrying the Box = %v, want %v", carried, tt.wantTiers)
			}
			for _, tier := range layout.Tiers {
				host := "runner"
				if tier.Title == "AI Agent" {
					host = "runnerstage"
				}
				if got, _ := tierVaultValue(t, tier.ImportYAML, host, "SANDBOX_UI"); got != boxUI {
					t.Errorf("tier %q: SANDBOX_UI = %q, want it as written", tier.Title, got)
				}
			}
			said := slices.ContainsFunc(warnings, func(w string) bool {
				return strings.Contains(w, "SANDBOX_UI") && strings.Contains(w, "box-1df2-8081.prg1.zerops.app")
			})
			if said != tt.said {
				t.Errorf("a warning names the Box's address = %v, want %v:\n%s", said, tt.said, strings.Join(warnings, "\n"))
			}
		})
	}
}
