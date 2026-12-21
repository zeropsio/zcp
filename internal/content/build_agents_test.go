package content

import (
	"fmt"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/runtime"
)

func TestBuildAgentsMD_Container_InjectsHostname(t *testing.T) {
	t.Parallel()
	out, err := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp"}, false)
	if err != nil {
		t.Fatalf("BuildAgentsMD: %v", err)
	}
	if !strings.Contains(out, "ZCP control-plane container `zcp`") {
		t.Errorf("hostname not injected:\n%s", out)
	}
	if strings.Contains(out, "{{.SelfHostname}}") {
		t.Errorf("template var should be resolved, got raw {{.SelfHostname}}:\n%s", out)
	}
}

func TestBuildAgentsMD_Container_HasContainerFacts(t *testing.T) {
	t.Parallel()
	out, _ := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp"}, false)
	for _, want := range []string{
		"# Zerops",
		"/var/www/{hostname}/",
		"SSHFS",
		"Read", "Edit", "Write",
		"Route every user turn",
		"Don't guess",
		"`intent` = one-line proposal",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("container AGENTS.md missing %q", want)
		}
	}
}

// witness: internal/content/templates/agents_container.md | zcp git {hostname} grep --untracked <pattern> → zcp git {hostname} grep <pattern>
func TestBuildAgentsMD_ASSearch_SearchesTheServiceCheckout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rt   runtime.Info
	}{
		{"container", runtime.Info{InContainer: true, ServiceName: "zcp"}},
		{"Mate", runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			for _, want := range []string{"`zcp git {hostname} grep --untracked <pattern>`", "never `grep -r` or `find` across the mount"} {
				if !strings.Contains(out, want) {
					t.Errorf("container AGENTS.md lacks search guidance %q", want)
				}
			}
		})
	}
}

// TestBuildAgentsMD_Container_RunOnServiceRule pins the always-on
// edit-vs-run topology rule in the container shim: build/test/framework
// commands run INSIDE the service with `zcp run` at the container-internal
// `/var/www`, distinct from EDITING via the host-view mount
// `/var/www/{hostname}/`. Before this, the rule lived only in
// first-deploy-gated develop atoms (develop-first-deploy-write-app,
// develop-platform-rules-container) and vanished from the steady-state
// deployed edit loop — exactly where agents iterate `npm run build` —
// so they ran it in the control-plane shell or against the mount path,
// where the runtime + deps don't exist. Single owner: this boot shim
// (env-shaped paths belong in the shim, not atoms — see CLAUDE.md).
func TestBuildAgentsMD_Container_RunOnServiceRule(t *testing.T) {
	t.Parallel()
	out, _ := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp"}, false)
	for _, want := range []string{
		"zcp run {hostname}", // the run handle (literal placeholder, not substituted)
		"npm run build",      // the canonical forgotten command
		"npm install",        // a dependency install is a run too: a KRLS walk installed on the mount (2026-12-12)
		"zerops_dev_server",  // long-running dev servers are the one exception
	} {
		if !strings.Contains(out, want) {
			t.Errorf("container AGENTS.md missing run-on-service rule fragment %q", want)
		}
	}
	// Must state WHY commands run on the service, not in the agent's shell.
	if !strings.Contains(out, "not on this host") {
		t.Error("container AGENTS.md must explain WHY: the runtime + deps live in the service container, not on this host")
	}
}

// TestBuildAgentsMD_Container_RunsCommandsInTheServiceOnlyThroughZcpRun: the
// container AGENTS.md runs commands in a service with `zcp run`, tool
// installs included, and never offers plain ssh as another way in — a plain
// ssh session runs under the container's limit on SSH sessions' processes,
// outside the process scope `zcp run` gives a command. A Mate on the free
// agent took the offered ssh path (2026-11-20).
// witness: internal/content/templates/agents_container.md | (`zcp run {hostname} sudo apk add <pkg>` on Alpine → (`ssh {hostname} "sudo apk add <pkg>"` on Alpine
func TestBuildAgentsMD_Container_RunsCommandsInTheServiceOnlyThroughZcpRun(t *testing.T) {
	t.Parallel()
	out, err := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp"}, false)
	if err != nil {
		t.Fatalf("BuildAgentsMD: %v", err)
	}
	for _, want := range []string{
		"`zcp run {hostname} <cmd> [args]`",
		"`zcp run {hostname} sudo apk add <pkg>`",
		"Never run a command there with plain `ssh {hostname}`",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("container AGENTS.md lacks %q", want)
		}
	}
	for _, retired := range []string{"reaches it too", `ssh {hostname} "sudo apk add`} {
		if strings.Contains(out, retired) {
			t.Errorf("container AGENTS.md still offers plain ssh: %q", retired)
		}
	}
}

// TestBuildAgentsMD_Container_EphemeralToolInstall pins the always-on
// "you can install tools on the service container" affordance. The agent
// runs as `zerops` with passwordless sudo on the live container (Alpine
// `apk` / Debian `apt-get`), so a missing CLI is an ad-hoc install away,
// not a blocker or a forced redeploy. The install is ephemeral (gone on
// the next deploy = fresh container); durable tooling belongs in
// `prepareCommands`. Without this the agent stalls or works around a
// "command not found" instead of just installing the tool. Affordance
// owner: this shim (always-on); durable-install depth stays in the
// develop-platform-rules-common atom.
func TestBuildAgentsMD_Container_EphemeralToolInstall(t *testing.T) {
	t.Parallel()
	out, _ := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp"}, false)
	for _, want := range []string{
		"sudo apk add",    // ephemeral install command shape (Alpine)
		"prepareCommands", // durable pointer — survive-redeploy installs go in zerops.yaml
		"ephemeral",       // the lost-on-redeploy caveat
	} {
		if !strings.Contains(out, want) {
			t.Errorf("container AGENTS.md missing ephemeral-tool-install affordance fragment %q", want)
		}
	}
}

// TestBuildAgentsMD_Container_PlatformToolingCarveOut pins the carve-out on
// the ad-hoc install affordance: it covers the app's OWN tooling only.
// Anything under /opt/zerops/** is platform-owned — a broken/missing binary
// there (e.g. a corrupted zcli mount) is report-not-repair, never patched
// with a compat shim (gcompat) or reinstalled. Without this carve-out the
// ad-hoc-install sentence reads as blanket license to "fix" a broken
// platform mount, which is exactly the harmful detour a live incident
// surfaced (owner-reported, root-caused): the agent installed gcompat
// trying to repair a broken platform-provided zcli binary instead of
// reporting it.
func TestBuildAgentsMD_Container_PlatformToolingCarveOut(t *testing.T) {
	t.Parallel()
	out, _ := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp"}, false)
	for _, want := range []string{
		"/opt/zerops/",   // the platform-owned mount boundary
		"platform-owned", // names the ownership distinction from the app's own tooling
		"report-not-repair",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("container AGENTS.md missing platform-tooling carve-out fragment %q", want)
		}
	}
}

func TestBuildAgentsMD_Container_NoLocalLeak(t *testing.T) {
	t.Parallel()
	out, _ := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp"}, false)
	for _, forbidden := range []string{
		"Developer machine",
		"zcli vpn up",
		"Working dir = source of truth",
		"generate-dotenv", // local-only .env mechanism — env is injected in-container
	} {
		if strings.Contains(out, forbidden) {
			t.Errorf("container AGENTS.md leaked local content %q", forbidden)
		}
	}
}

// TestBuildAgentsMD_HasCommandSafety pins the env-AGNOSTIC command-safety
// invariant in the always-on shared body (single owner: agents_shared.md):
// reference connection vars / secrets by NAME, never paste the value. The
// invariant fires in BOTH envs because it is true regardless of delivery —
// the value-vs-name distinction is a property of shell expansion, not of
// where the agent runs. Root cause it closes: ZCP told the env story from
// "configure the app" + "credential menu" angles but never the OPERATOR
// angle, so agents pulled a managed-service credential VALUE and pasted the
// literal into a command instead of referencing $VAR.
func TestBuildAgentsMD_HasCommandSafety(t *testing.T) {
	t.Parallel()
	for _, rt := range []runtime.Info{
		{InContainer: true, ServiceName: "zcp"},
		{InContainer: false},
	} {
		out, _ := BuildAgentsMD(rt, false)
		for _, want := range []string{
			"Reference by name, never paste the value",
			"`$VAR`",
			"never enters your context",
			"is the leak",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("InContainer=%v command-safety invariant missing %q", rt.InContainer, want)
			}
		}
	}
}

// TestBuildAgentsMD_Container_HasEnvMechanics pins the container-delivery env
// mechanics (single owner: agents_container.md): the project's vars — incl.
// each managed service's connection vars — are in the zcp shell once the
// service is provisioned, so ad-hoc ops run in place BY NAME; mask values
// when inspecting; inside a runtime over ssh reference the name THAT runtime
// wired (live after its first deploy), not a sibling's bare ${db_*}. Absorbs
// the deleted develop-env-var-shell-usage atom's HOW. The pre-first-deploy
// phrasing matters: this preamble fires before first deploy, so it must say
// the runtime-ssh wired var is live AFTER deploy while the zcp shell carries
// provisioned managed vars regardless.
func TestBuildAgentsMD_Container_HasEnvMechanics(t *testing.T) {
	t.Parallel()
	out, _ := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp"}, false)
	for _, want := range []string{
		"$db_connectionString",        // a managed connection var referenced by name
		"$DATABASE_URL",               // the name the runtime itself wired
		"live after its first deploy", // pre-first-deploy-safe phrasing
		"single-quoted body",          // the SSH exec-time expansion HOW
		"sed 's/=.*/=<set>/'",         // mask-when-inspecting HOW
	} {
		if !strings.Contains(out, want) {
			t.Errorf("container AGENTS.md missing env-mechanics fragment %q", want)
		}
	}
}

// TestBuildAgentsMD_Container_ZeropsKeyStaysInThisContainer pins the
// container rule for zcp's own Zerops key (single owner: agents_container.md),
// in a Mate and outside one: it never leaves this container — never piped or
// copied into a service over ssh — and zcli is never logged in with it, which
// writes it to disk; deploys go through zerops_deploy, and what a tool cannot
// do is said to the person instead of worked around with zcli. Root cause it
// closes: an upload zerops_deploy could not finish walked an agent into piping
// $ZCP_API_KEY into the dev service and running `zcli login` there, which left
// the key on that container's disk.
func TestBuildAgentsMD_Container_ZeropsKeyStaysInThisContainer(t *testing.T) {
	t.Parallel()
	for _, rt := range []runtime.Info{
		{InContainer: true, ServiceName: "zcp"},
		{InContainer: true, ServiceName: "zcp", MateEnabled: true},
	} {
		out, _ := BuildAgentsMD(rt, false)
		for _, want := range []string{
			"`$ZCP_API_KEY`",
			"never pipe, copy or pass it to another service",
			"never `zcli login` with it",
			"`zerops_deploy`",
			"say so to the person",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("MateEnabled=%v container AGENTS.md missing key rule fragment %q", rt.MateEnabled, want)
			}
		}
	}
	local, _ := BuildAgentsMD(runtime.Info{InContainer: false}, false)
	if strings.Contains(local, "never `zcli login` with it") {
		t.Error("local AGENTS.md carries the container's key rule")
	}
}

// TestBuildAgentsMD_Local_HasEnvReframe pins the local-delivery env reframe
// (single owner: agents_local.md): the Mac shell does NOT carry the project's
// injected env, so a local .env comes from generate-dotenv (server-side
// resolve) and services are reached over the VPN — never by fetching a
// credential value to paste.
func TestBuildAgentsMD_Local_HasEnvReframe(t *testing.T) {
	t.Parallel()
	out, _ := BuildAgentsMD(runtime.Info{InContainer: false}, false)
	for _, want := range []string{
		"does NOT carry the project's injected env",
		"generate-dotenv",
		"Never fetch a credential value to paste",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("local AGENTS.md missing env-reframe fragment %q", want)
		}
	}
}

func TestBuildAgentsMD_Local_HasLocalFacts(t *testing.T) {
	t.Parallel()
	out, _ := BuildAgentsMD(runtime.Info{InContainer: false}, false)
	for _, want := range []string{
		"# Zerops",
		"Developer machine",
		"zerops_deploy",
		"zerops.yaml",
		"zcli vpn up",
		"Route every user turn",
		"Don't guess",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("local AGENTS.md missing %q", want)
		}
	}
}

func TestBuildAgentsMD_Local_NoContainerLeak(t *testing.T) {
	t.Parallel()
	out, _ := BuildAgentsMD(runtime.Info{InContainer: false}, false)
	for _, forbidden := range []string{
		"/var/www/",
		"SSHFS",
		"ZCP control-plane container",
		"{{.SelfHostname}}",
		"$db_connectionString", // in-shell managed var — false on a Mac (no injected env)
	} {
		if strings.Contains(out, forbidden) {
			t.Errorf("local AGENTS.md leaked container content %q", forbidden)
		}
	}
}

func TestBuildAgentsMD_Deterministic(t *testing.T) {
	t.Parallel()
	rt := runtime.Info{InContainer: true, ServiceName: "zcp"}
	a, _ := BuildAgentsMD(rt, false)
	b, _ := BuildAgentsMD(rt, false)
	if a != b {
		t.Error("BuildAgentsMD not deterministic for same Info")
	}
}

func TestBuildAgentsMD_DevelopFirst(t *testing.T) {
	t.Parallel()
	out, _ := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp"}, false)
	devIdx := strings.Index(out, "- `develop`")
	bootIdx := strings.Index(out, "- `bootstrap`")
	if devIdx < 0 || bootIdx < 0 {
		t.Fatalf("missing a workflow-detail bullet: develop=%d bootstrap=%d\n%s", devIdx, bootIdx, out)
	}
	if devIdx >= bootIdx {
		t.Errorf("workflow detail bullets out of order: develop=%d, bootstrap=%d", devIdx, bootIdx)
	}
	// The v2 `workflow="recipe"` bullet is dead (the dispatcher hard-blocks
	// it) — it must NOT appear as a workflow in any mode.
	if strings.Contains(out, "- `recipe` — self-contained pipeline") {
		t.Errorf("dead `workflow=recipe` bullet present in workflow detail:\n%s", out)
	}
}

// TestBuildAgentsMD_AuthoringGate — the recipe-authoring guidance is
// present iff rt.Authoring, mirroring the MCP tool-registration gate
// (single owner: runtime.Info.Authoring). docs/spec-authoring-boundary.md.
func TestBuildAgentsMD_AuthoringGate(t *testing.T) {
	t.Parallel()
	for _, env := range []runtime.Info{
		{InContainer: true, ServiceName: "zcp"},
		{InContainer: false},
	} {
		on, _ := BuildAgentsMD(runtime.Info{InContainer: env.InContainer, ServiceName: env.ServiceName, Authoring: true}, false)
		off, _ := BuildAgentsMD(env, false)

		for _, want := range []string{"Recipe authoring (maintainer mode)", "zerops_recipe", "zerops_port"} {
			if !strings.Contains(on, want) {
				t.Errorf("InContainer=%v authoring ON: missing %q", env.InContainer, want)
			}
			if strings.Contains(off, want) {
				t.Errorf("InContainer=%v authoring OFF: leaked authoring content %q — end users must not see it", env.InContainer, want)
			}
		}
		// Bootstrap route=recipe CONSUMPTION is universal — present in
		// BOTH modes (it is NOT authoring; gating it would break end-user
		// recipe deploys).
		if !strings.Contains(off, `route="recipe"`) {
			t.Errorf("InContainer=%v authoring OFF: bootstrap route=recipe consumption guidance missing — that's a universal capability", env.InContainer)
		}
	}
}

func TestBuildAgentsMD_OnboardingGate_UserOnly(t *testing.T) {
	t.Parallel()
	const onboardingMarker = "## Zerops onboarding"
	tests := []struct {
		name   string
		rt     runtime.Info
		guided bool
		want   bool
	}{
		{name: "local_user_guided_off", rt: runtime.Info{InContainer: false}, guided: false, want: true},
		{name: "local_user_guided_on", rt: runtime.Info{InContainer: false}, guided: true, want: true},
		{name: "local_authoring_guided_off", rt: runtime.Info{InContainer: false, Authoring: true}, guided: false, want: false},
		{name: "local_authoring_guided_on", rt: runtime.Info{InContainer: false, Authoring: true}, guided: true, want: false},
		{name: "container_user_guided_off", rt: runtime.Info{InContainer: true, ServiceName: "zcp"}, guided: false, want: true},
		{name: "container_user_guided_on", rt: runtime.Info{InContainer: true, ServiceName: "zcp"}, guided: true, want: true},
		{name: "container_authoring_guided_off", rt: runtime.Info{InContainer: true, ServiceName: "zcp", Authoring: true}, guided: false, want: false},
		{name: "container_authoring_guided_on", rt: runtime.Info{InContainer: true, ServiceName: "zcp", Authoring: true}, guided: true, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			out, err := BuildAgentsMD(tt.rt, tt.guided)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			if got := strings.Contains(out, onboardingMarker); got != tt.want {
				t.Errorf("onboarding marker presence = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildAgentsMD_OnboardingFirst_BeforeRouting(t *testing.T) {
	t.Parallel()
	out, err := BuildAgentsMD(runtime.Info{InContainer: false}, false)
	if err != nil {
		t.Fatalf("BuildAgentsMD: %v", err)
	}

	onboardingIdx := strings.Index(out, "## Zerops onboarding")
	routingIdx := strings.Index(out, "## Route every user turn")
	if onboardingIdx <= 0 || routingIdx < 0 {
		t.Fatalf("missing ordered section: onboarding=%d routing=%d", onboardingIdx, routingIdx)
	}
	if onboardingIdx >= routingIdx {
		t.Errorf("onboarding must render before routing: onboarding=%d routing=%d", onboardingIdx, routingIdx)
	}
}

func TestBuildAgentsMD_OnboardingTriggerCopy(t *testing.T) {
	t.Parallel()
	out, err := BuildAgentsMD(runtime.Info{InContainer: false}, false)
	if err != nil {
		t.Fatalf("BuildAgentsMD: %v", err)
	}

	tests := []struct {
		name string
		want string
	}{
		{name: "exact_phrase", want: `"onboard me to Zerops"`},
		{name: "variant_example", want: `"get me started`},
		{name: "specific_request_negative_rule", want: "is normal routing, not onboarding"},
		{name: "playbook_fetch", want: `zerops_knowledge uri="zerops://playbooks/onboarding"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if !strings.Contains(out, tt.want) {
				t.Errorf("onboarding trigger copy missing %q", tt.want)
			}
		})
	}
}

// TestBuildAgentsMD_GuidedGate — the guided block is present iff
// guided && !rt.Authoring. Guided is the caller-passed flag (the .zcp marker),
// NOT a runtime.Info field. It is a USER-ONLY feature.
// docs/spec-guided-mode.md §3 (G3).
func TestBuildAgentsMD_GuidedGate(t *testing.T) {
	t.Parallel()
	const guidedMarker = "## Guided mode (user-only)"
	for _, env := range []runtime.Info{
		{InContainer: true, ServiceName: "zcp"},
		{InContainer: false},
	} {
		on, _ := BuildAgentsMD(env, true)
		off, _ := BuildAgentsMD(env, false)

		if !strings.Contains(on, guidedMarker) {
			t.Errorf("InContainer=%v guided ON: missing %q", env.InContainer, guidedMarker)
		}
		if strings.Contains(off, guidedMarker) {
			t.Errorf("InContainer=%v guided OFF: leaked guided content %q", env.InContainer, guidedMarker)
		}
	}
}

// TestBuildAgentsMD_AuthoringExcludesGuided — the mutual-exclusion pin
// (maintainer, hard): when Authoring is on, the guided block must be ABSENT
// even if guided is also requested; the authoring block stays present.
// docs/spec-guided-mode.md §4 (G2).
func TestBuildAgentsMD_AuthoringExcludesGuided(t *testing.T) {
	t.Parallel()
	const guidedMarker = "## Guided mode (user-only)"
	body, err := BuildAgentsMD(runtime.Info{InContainer: false, Authoring: true}, true)
	if err != nil {
		t.Fatalf("BuildAgentsMD: %v", err)
	}
	if strings.Contains(body, guidedMarker) {
		t.Errorf("authoring+guided: guided block %q leaked into authoring AGENTS.md — mutual exclusion violated", guidedMarker)
	}
	if !strings.Contains(body, "Recipe authoring (maintainer mode)") {
		t.Error("authoring+guided: authoring block missing — authoring must still render")
	}
}

// TestAgentsShared_NoAuthoringLeak — the shared body must carry NO
// recipe-authoring surface; that content lives only in the gated
// agents_authoring.md block. Pins the de-mention so authoring tool
// names can't creep back into the always-rendered body.
func TestAgentsShared_NoAuthoringLeak(t *testing.T) {
	t.Parallel()
	body, err := GetTemplate("agents_shared.md")
	if err != nil {
		t.Fatalf("GetTemplate: %v", err)
	}
	for _, f := range []string{"zerops_recipe", "zerops_port", "- `recipe`"} {
		if strings.Contains(body, f) {
			t.Errorf("agents_shared.md must not contain authoring surface %q (belongs in gated agents_authoring.md)", f)
		}
	}
}

// TestAgentsAuthoring_EnvAgnostic — the authoring block is appended to
// BOTH the container and local AGENTS.md, so it must carry no
// env-specific content (else container paths would leak into a local
// maintainer's file, and vice versa).
func TestAgentsAuthoring_EnvAgnostic(t *testing.T) {
	t.Parallel()
	body, err := GetTemplate("agents_authoring.md")
	if err != nil {
		t.Fatalf("GetTemplate: %v", err)
	}
	for _, f := range []string{"/var/www/", "SSHFS", "Developer machine", "zcli vpn up", "{{.SelfHostname}}"} {
		if strings.Contains(body, f) {
			t.Errorf("agents_authoring.md must be env-agnostic; found %q", f)
		}
	}
}

// TestAgentsShared_NoEnvLeak — architecture invariant: the shared body
// must not contain env-specific content. Drift here would re-introduce
// the "or local" branching this refactor eliminates.
func TestAgentsShared_NoEnvLeak(t *testing.T) {
	t.Parallel()
	body, err := GetTemplate("agents_shared.md")
	if err != nil {
		t.Fatalf("GetTemplate: %v", err)
	}
	forbidden := []string{
		"/var/www/",
		"SSHFS",
		"Developer machine",
		"Working dir = source of truth",
		"zcli vpn up",
		"{{.SelfHostname}}",
		"$db_connectionString", // container env mechanic — belongs in agents_container.md
		"generate-dotenv",      // local env mechanic — belongs in agents_local.md
	}
	for _, f := range forbidden {
		if strings.Contains(body, f) {
			t.Errorf("agents_shared.md must not contain env-specific %q", f)
		}
	}
}

func TestAgentsContainer_HasHostnameTemplate(t *testing.T) {
	t.Parallel()
	body, err := GetTemplate("agents_container.md")
	if err != nil {
		t.Fatalf("GetTemplate: %v", err)
	}
	if !strings.Contains(body, "{{.SelfHostname}}") {
		t.Error("agents_container.md must reference {{.SelfHostname}} template var")
	}
}

// TestAgentsContainer_MountClaimConditional asserts the mount-claim text
// is conditional on bootstrap/adopt provision completing, not asserted as
// ambient state. Phase 2.3 of plans/eval-review-20260518-subset/fix-plan.md:
// the previous unconditional claim ("Service code SSHFS-mounted at ...")
// burned several eval sessions where agents read AGENTS.md, did `ls
// /var/www/`, saw only AGENTS.md, and concluded the environment was
// broken. The actual mount materializes only after the bootstrap/adopt
// workflow's provision step closes (workflow_bootstrap.go::autoMountTargets).
func TestAgentsContainer_MountClaimConditional(t *testing.T) {
	t.Parallel()
	body, err := GetTemplate("agents_container.md")
	if err != nil {
		t.Fatalf("GetTemplate: %v", err)
	}
	if !strings.Contains(body, "After bootstrap or adopt") {
		t.Error("agents_container.md must frame mount claim as conditional on bootstrap/adopt completion")
	}
	if !strings.Contains(body, "hasn't been bootstrapped") {
		t.Error("agents_container.md must tell the agent what to do when mount is empty (run adopt route)")
	}
}

func TestAgentsLocal_NoContainerPaths(t *testing.T) {
	t.Parallel()
	body, err := GetTemplate("agents_local.md")
	if err != nil {
		t.Fatalf("GetTemplate: %v", err)
	}
	forbidden := []string{"/var/www/", "SSHFS", "{{.SelfHostname}}"}
	for _, f := range forbidden {
		if strings.Contains(body, f) {
			t.Errorf("agents_local.md must not contain container-specific %q", f)
		}
	}
}

// TestBuildAgentsMD_Container_GroupAndGitHost pins the two blocks that
// tell a Mate what it holds. Both exist because an agent with the facts
// only in its environment goes looking: measured 2026-09-06, one dumped
// `env | sort`, searched twice for a tool that does not exist, and
// hand-rolled three curls against its git host's API before it could say
// where its own work ships to.
//
// Reach differs by what the container is. Outside a Mate the block says how
// to LOOK — reach is a property of the container's own token, and a flag
// mirroring it here would be a second copy free to drift. A Mate's token
// reaches no other project: its application's stage and production are
// observed through HQ (zerops_observe); how, and the proposals, the Chief and
// the person's other Mates, are the mate-application playbook's. The git-host
// block is a Mate's: only a Mate delivers its code to HQ.
func TestBuildAgentsMD_Container_GroupAndGitHost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		rt        runtime.Info
		want      []string
		wantNever []string
	}{
		{
			name:      "not a Mate",
			rt:        runtime.Info{InContainer: true, ServiceName: "zcp"},
			want:      []string{"zcli project list", "what it may do there is the token's"},
			wantNever: []string{"zerops_observe", "zcp hq git-credential", "zcp git <host>", "HQ", "Your group", "403", "Chief", "addresses sheet", "zerops_propose_mcp", "zerops_board_propose"},
		},
		{
			name: "a Mate",
			rt:   runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true},
			want: []string{
				"`zerops_observe`", "other Mates", "zcp git <host>",
				"`zerops_propose_mcp`", "never ask the person to paste a key in chat", "`zerops_board_propose`",
			},
			wantNever: []string{"zcli project list", "READ them", "403", "grants", "HTTP Routing → Add Domain", "zcp hq git-credential",
				// Mate's UI paths live in Mate's own instructions, not here.
				"··· → Addresses", "menu's globe", "the Chief can propose a domain", "read only, by the IDs"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("container AGENTS.md missing %q", want)
				}
			}
			for _, never := range tc.wantNever {
				if strings.Contains(out, never) {
					t.Errorf("container AGENTS.md must not say %q", never)
				}
			}
		})
	}
}

// The pipeline rule covers OTHER projects only. Measured on a live Mate: told
// "code reaches another environment through the pipeline" and "what ships the
// code is the repository's workflow", the agent read its own in-project stage
// half as that other environment — it declared appstage unreachable without
// CI, proposed wiring a webhook, and demoted appstage to "the sandbox half"
// until the user asked for the dev→stage cross-deploy the develop workflow
// had prescribed all along. Both variants must scope the pipeline to other
// projects. Outside a Mate the in-project promotion stays the ZCP workflow's
// cross-deploy; a Mate's Stage and production are other projects in HQ, which
// Merge and a release reach.
func TestBuildAgentsMD_Container_PipelineScopedToOtherProjects(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rt   runtime.Info
		want []string
	}{
		{
			name: "not a Mate",
			rt:   runtime.Info{InContainer: true, ServiceName: "zcp"},
			want: []string{"Code reaches another project through the repository's pipeline", "it is not a separate stage project", "`zerops_deploy sourceService="},
		},
		{
			name: "a Mate",
			rt:   runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true},
			want: []string{"the where names this project when it is that Stage", "Production changes through a release"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			for _, unscoped := range []string{
				"Code reaches another environment",
				"What ships the code is",
				"typically its stage and production",
			} {
				if strings.Contains(out, unscoped) {
					t.Errorf("container AGENTS.md keeps unscoped pipeline wording %q", unscoped)
				}
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("container AGENTS.md missing in-project scoping %q", want)
				}
			}
		})
	}
}

// The git host is this Mate's HQ, and ZCP knows it as one (SPEC §3.2a). Told
// only "an access token minted for you alone", a Mate reads its host as a
// generic forge: it goes looking for a settings page to mint a token on. The
// paragraph names the host and says work goes by plain git on a branch of its
// own — never a push of `main`, never a force. Every git command runs in the
// dev service, `zcp git <host> …`; never on the mounted repository, whose view
// lags what git changed in the service. How git signs in to HQ is the hq-git
// playbook's.
func TestBuildAgentsMD_Container_GitHostIsHQ(t *testing.T) {
	t.Parallel()
	out, err := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, false)
	if err != nil {
		t.Fatalf("BuildAgentsMD: %v", err)
	}
	for _, want := range []string{
		"HQ",
		"`zcp git <host> <git args>`",
		"Never run git on the mounted repository `/var/www/<host>`",
		"re-read a file before editing it",
		"a branch of your own",
		"Never push `main` and never force-push",
		"`zcp git <host> push origin <branch>`",
		`action="open-change" branch="<branch>"`,
		`action="describe-change"`,
		// Current change status must come from a fresh owning read, including
		// setup/recipe changes; an unavailable read stays explicitly unknown.
		"Before telling the person a change's status",
		"including a setup or recipe change",
		"read it fresh with `zerops_workflow action=\"status\"`",
		"immediately before reporting it",
		"Match the repository and change number",
		"never report an earlier turn's answer as current",
		"If the fresh read fails or says \"as last read\"",
		"say the current status is unknown and when it was last seen",
		"never repeat the old state as current",
		// HQ alone pushes to GitHub, for a repository kept there too.
		"HQ alone pushes to GitHub",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("git-host paragraph missing %q", want)
		}
	}
	for _, retired := range []string{"zcp mate git-token", "mate/<project id>", "allow-unrelated-histories", "set-url origin", "zcp hq git-credential", "your own shell", "never over ssh", "(`git ", "&& git "} {
		if strings.Contains(out, retired) {
			t.Errorf("git-host paragraph still names %q", retired)
		}
	}
}

// A Mate's git-host paragraph says one branch per piece of work and one change
// per branch: the acquire selects the starting head in a dev pool, while a
// classic pair cuts from main. A follow-up uses its existing draft.
func TestBuildAgentsMD_Container_GitHostOneChangePerBranch(t *testing.T) {
	t.Parallel()
	out, err := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, false)
	if err != nil {
		t.Fatalf("BuildAgentsMD: %v", err)
	}
	for _, want := range []string{
		"one change per branch",
		"In a dev pool, acquire that branch with `zerops_lease action=\"acquire\"`",
		"In a classic dev service, cut it from up-to-date `main`",
		"pass `base`",
		"a `likely` choice and reason",
		"one sentence",
		"end your turn",
		"never rebase",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("git-host paragraph missing %q", want)
		}
	}
	for _, retired := range []string{"only when it needs that change's code", "carry the work on that change's branch instead", "changeBranch=", "`change=`"} {
		if strings.Contains(out, retired) {
			t.Errorf("git-host paragraph still says %q", retired)
		}
	}
}

// TestBuildAgentsMD_Container_OpeningAChangeIsTheDefault: a Mate's AGENTS.md
// makes opening a change the default — work no open change of the Mate's
// takes goes on a new branch and opens its change, work the agent tells the
// person is done is in a change by then, and work that needs a change of its
// own never stops, defers or drops the rest of what was asked. After the
// grouping rule shipped, a Mate told a new branch was only for work that
// "needs a change of its own" asked instead of opening one, and left the
// server half of a batch undone because it "would be its own change"
// (docs/spec-mate.md §10.10, 2026-11-20 evening).
// witness: internal/content/templates/agents_git_host.md | work no open change of yours takes → work that needs a change of its own
func TestBuildAgentsMD_Container_OpeningAChangeIsTheDefault(t *testing.T) {
	t.Parallel()
	out, err := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, false)
	if err != nil {
		t.Fatalf("BuildAgentsMD: %v", err)
	}
	for _, want := range []string{
		"work no open change of yours takes (**What one change holds**, below) goes on a new branch",
		"Work you hand over is in an open Draft by then",
		"never something to ask about, offer or put off",
		"never by itself a reason to stop, ask or leave work out",
		"open both and say in one sentence why there are two",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("AGENTS.md lacks %q", want)
		}
	}
	if strings.Contains(out, "work that needs a change of its own") {
		t.Error("AGENTS.md still sends only work that needs a change of its own to a new branch")
	}
}

// A local install is not in a group and has no git host of its own, and
// must not be told it does.
func TestBuildAgentsMD_Local_HasNoMateContext(t *testing.T) {
	t.Parallel()
	out, _ := BuildAgentsMD(runtime.Info{MateEnabled: true}, false)
	for _, unwanted := range []string{"zcli project list", "zerops_observe", "zcp hq git-credential", "zcp git <host>"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("local AGENTS.md leaked %q", unwanted)
		}
	}
}

// TestBuildAgentsMD_Container_StandUpRoutesToTheTool pins how a new Mate's
// first turn is routed. Its person's client sends "Stand up development of
// the project." once, and without the route the model improvised an adopt
// and one deploy after another (a customer trial, 2026-09-29, sixteen
// minutes). In a Mate the agent context routes that message, before the
// rules a first message would otherwise take, to the standup playbook, which
// calls zerops_standup; what to say first and the fallback are the playbook's.
// A container without the Mate flag has no such tool and is never told of one.
func TestBuildAgentsMD_Container_StandUpRoutesToTheTool(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rt   runtime.Info
		want bool
	}{
		{name: "a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, want: true},
		{name: "a container without the flag", rt: runtime.Info{InContainer: true, ServiceName: "zcp"}},
		{name: "local, flag set", rt: runtime.Info{MateEnabled: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			const route = `zerops_knowledge uri="zerops://playbooks/standup"`
			if got := strings.Contains(out, route); got != tc.want {
				t.Fatalf("stand-up route present = %v, want %v", got, tc.want)
			}
			if !tc.want {
				return
			}
			for _, want := range []string{
				`"Stand up development of the project."`,
			} {
				if !strings.Contains(out, want) {
					t.Errorf("stand-up route missing %q", want)
				}
			}
			if strings.Index(out, route) > strings.Index(out, "## Zerops onboarding") {
				t.Error("the stand-up route must come before the routing a first message would otherwise take")
			}
		})
	}
}

// TestBuildAgentsMD_Container_GitHostSaysWhereTheCodeLives pins where a Mate's
// code lives. Measured on a live Mate in an empty project: asked to build a
// small app, make "the deploy workflow's Test step" run the tests and open a
// pull request, it looked for GitHub credentials for two minutes and asked
// the person for a GitHub repository and an access token instead of
// bootstrapping — nothing it read named the project's repository or said
// bootstrap makes it. The rebuild puts that repository in HQ. AGENTS.md is in context from the first turn whatever the project
// holds, so an empty project reads this block too. A container without a
// Mate flag, and a local install, are told none of it.
func TestBuildAgentsMD_Container_GitHostSaysWhereTheCodeLives(t *testing.T) {
	t.Parallel()
	wants := []string{
		"live in its repository in the application's HQ",
		"On an empty project, bootstrap",
		"ZCP wires the pair's repository",
		"never ask the person for a GitHub",
	}
	for _, tc := range []struct {
		name string
		rt   runtime.Info
		want bool
	}{
		{name: "a Mate, even before it has a repository", rt: runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, want: true},
		{name: "a plain container", rt: runtime.Info{InContainer: true, ServiceName: "zcp"}},
		{name: "local", rt: runtime.Info{}},
		{name: "local with the Mate flag", rt: runtime.Info{MateEnabled: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			for _, want := range wants {
				if got := strings.Contains(out, want); got != tc.want {
					t.Errorf("%q present = %v, want %v", want, got, tc.want)
				}
			}
			if !tc.want {
				for _, unwanted := range []string{"Gitea", "$GITEA_URL", ".gitea/workflows"} {
					if strings.Contains(out, unwanted) {
						t.Errorf("AGENTS.md without a git host names %q", unwanted)
					}
				}
			}
		})
	}
}

// A Mate's conversation draws a page its agent publishes above its reply, so
// a Mate's instructions say when to publish one; a container that is no Mate
// has no such tool, and its instructions never name it.
func TestBuildAgentsMD_Container_PagesAreAMates(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rt   runtime.Info
		want bool
	}{
		{name: "a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, want: true},
		{name: "not a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			for _, want := range []string{"`zerops_publish_page`", "above your final reply", "chart"} {
				if strings.Contains(out, want) != tc.want {
					t.Errorf("AGENTS.md says %q = %v, want %v", want, !tc.want, tc.want)
				}
			}
		})
	}
}

// TestBuildAgentsMD_Container_LiveFactsReadAgain pins that a Mate's agent
// reads live facts again instead of repeating them from earlier turns. Its
// conversation outlives restarts and updates: on 0.15.34 a Mate wrote "Version
// 0.15.30. Version 0.15.31 is available" into a page, the answer of a
// `zcp mate status` it ran four hours and four updates earlier (2026-10-10).
func TestBuildAgentsMD_Container_LiveFactsReadAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rt   runtime.Info
		want bool
	}{
		{name: "a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, want: true},
		{name: "not a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			for _, want := range []string{"earlier turns", "update or a restart", "read it again"} {
				if strings.Contains(out, want) != tc.want {
					t.Errorf("AGENTS.md says %q = %v, want %v", want, !tc.want, tc.want)
				}
			}
		})
	}
}

// TestBuildAgentsMD_Container_MacIsReachedThroughMac pins that a Mate's agent
// reaches the person's paired Mac through `mac`, starting from its status. On
// 2026-10-12 the owner paired a MacBook with a Mate and asked "can you create a
// macos app real quick? mac is connected"; the agent searched for computer-use
// tools, loaded a computer-use skill and answered that it could not reach the
// Mac, without running `mac`. Its next try launched the app through `mac run`:
// the window took the owner's screen and the Mac tab showed nothing; `mac open`
// launches it behind their windows and into the tab.
func TestBuildAgentsMD_Container_MacIsReachedThroughMac(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rt   runtime.Info
		want bool
	}{
		{name: "a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, want: true},
		{name: "not a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			for _, want := range []string{"`mac status --json`", "not computer use", `zerops_workflow action="mac-pair"`, "`mac help`", "`mac open <the .app>`", "never through `mac run`"} {
				if strings.Contains(out, want) != tc.want {
					t.Errorf("AGENTS.md says %q = %v, want %v", want, !tc.want, tc.want)
				}
			}
		})
	}
}

// TestBuildAgentsMD_Container_AnAIFeatureRunsOnTheOrganizationsKey pins that a
// Mate's agent builds an AI feature on the organization's key, which it puts
// in the Shared vault without seeing it, and reads it under other names.
func TestBuildAgentsMD_Container_AnAIFeatureRunsOnTheOrganizationsKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rt   runtime.Info
		want bool
	}{
		{name: "a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, want: true},
		{name: "not a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp"}},
		{name: "the Chief", rt: runtime.Info{Chief: true, InContainer: true, ServiceName: "zcp", MateEnabled: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			for _, want := range []string{
				`zerops_env action="ai-key"`, "`OPENAI_API_KEY: ${NEBIUS_API_KEY}`", "`OPENAI_BASE_URL: ${NEBIUS_BASE_URL}`",
				"OpenAI-compatible", "/models", "Never print, log or commit the key", "the organization's Model key",
			} {
				if strings.Contains(out, want) != tc.want {
					t.Errorf("AGENTS.md says %q = %v, want %v", want, !tc.want, tc.want)
				}
			}
		})
	}
}

// TestBuildAgentsMD_Container_ASignInIsCheckedWithAnAccountFromTheMatesOwnVault:
// a Mate's agent checks work behind a sign-in signed in with an account made
// for testing, never the person's own, and AGENTS.md sends it to the
// sign-in-check playbook for how to ask for one into its own vault and use it
// unseen; outside a Mate, where neither mate=true nor the ask exists,
// AGENTS.md does not send the agent there.
// witness: internal/content/build_agents.go | {rt.MateEnabled, "agents_own_vault.md"}, → {true, "agents_own_vault.md"},
func TestBuildAgentsMD_Container_ASignInIsCheckedWithAnAccountFromTheMatesOwnVault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rt   runtime.Info
		want bool
	}{
		{name: "a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, want: true},
		{name: "not a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp"}},
		{name: "the Chief", rt: runtime.Info{Chief: true, InContainer: true, ServiceName: "zcp", MateEnabled: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			for _, want := range []string{
				"an account made for testing", "Never ask for the person's own sign-in",
				`zerops_knowledge uri="zerops://playbooks/sign-in-check"`,
			} {
				if strings.Contains(out, want) != tc.want {
					t.Errorf("AGENTS.md says %q = %v, want %v", want, !tc.want, tc.want)
				}
			}
		})
	}
}

// TestBuildAgentsMD_Container_PreviewPaneFramesDevAndStage pins that a Mate's
// agent lets Mate's preview pane frame the dev and stage services and keeps
// production strict. The pane draws a service's page in a frame on Mate's
// origins; on 2026-10-25 zeropsio/apps' hq and box stages, static services,
// sent `x-frame-options: DENY` and a strict CSP, and the pane read "refused to
// connect". How the stage carries the allowance (a variant of production's
// setup it deploys) is the preview-pane playbook's, which AGENTS.md points to.
func TestBuildAgentsMD_Container_PreviewPaneFramesDevAndStage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rt   runtime.Info
		want bool
	}{
		{name: "a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, want: true},
		{name: "not a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp"}},
		{name: "local with the Mate flag", rt: runtime.Info{MateEnabled: true}},
		{name: "the Chief", rt: runtime.Info{Chief: true, InContainer: true, ServiceName: "zcp", MateEnabled: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			for _, want := range []string{
				"preview pane", "`https://mate.zerops.io`", "refused to connect", "`frame-ancestors`",
				"`'self' https://mate.zerops.io`", "Production keeps the app's strict framing",
				`zerops_knowledge uri="zerops://playbooks/preview-pane"`,
			} {
				if strings.Contains(out, want) != tc.want {
					t.Errorf("AGENTS.md says %q = %v, want %v", want, !tc.want, tc.want)
				}
			}
		})
	}
}

// TestBuildAgentsMD_Container_PreviewPaneNamesMatesExactOrigins pins that a
// Mate widens a page's framing by Mate's own origins only — the hosted client
// and this container's own subdomain — never a zerops.app wildcard, which lets
// every app on the shared domain frame the page (clickjacking). On 2026-10-27
// an agent widened Zerops' own account apps, whose zerops.yml said they are
// never framed, by `https://*.zerops.app` and told the person they were framed
// by Mate's pane only. A page that forbids framing on purpose is the person's
// to open up, never the agent's: the preview-pane playbook says so, and
// AGENTS.md sends the agent there before it changes an app's framing.
func TestBuildAgentsMD_Container_PreviewPaneNamesMatesExactOrigins(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		origin  string
		sources string
	}{
		{name: "the container's own subdomain", origin: "https://zcp-a001-8080.prg1.zerops.app", sources: "https://mate.zerops.io https://zcp-a001-8080.prg1.zerops.app"},
		{name: "no subdomain of its own", sources: "https://mate.zerops.io"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true, SubdomainOrigin: tc.origin}
			out, err := BuildAgentsMD(rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			for _, want := range []string{
				"`'self' " + tc.sources + "`", "never a wildcard",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("AGENTS.md does not say %q", want)
				}
			}
			for _, absent := range []string{
				"https://mate.zerops.io https://*.zerops.app", "{{.",
			} {
				if strings.Contains(out, absent) {
					t.Errorf("AGENTS.md still says %q", absent)
				}
			}
		})
	}
}

// TestBuildAgentsMD_Chief pins org mode's managed section: the
// Chief's guidance in place of the single-project develop and bootstrap
// doctrine, which acts on its own empty project and only confuses it.
func TestBuildAgentsMD_Chief(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		rt        runtime.Info
		guided    bool
		wantPages bool
		// wantMessages: a Mate's container messages the person's own Mates
		// directly; elsewhere the hand-over is the card.
		wantMessages bool
	}{
		{name: "local", rt: runtime.Info{Chief: true}},
		{name: "guided is a single-project preference", rt: runtime.Info{Chief: true}, guided: true},
		{name: "a Mate's container", rt: runtime.Info{Chief: true, InContainer: true, ServiceName: "zcp", MateEnabled: true}, wantPages: true, wantMessages: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, tc.guided)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			for _, want := range []string{
				"You are the **Chief**", "for the projects this person can reach", "every project they reach", "HQ",
				"through HQ, what your owner reaches", "is not listed and you cannot ask for it", "asks an Admin themselves",
				"`zerops_org_overview`", "`zerops_org_services`",
				"`zerops_org_propose_service`", "`zerops_org_propose_env`",
				"`zerops_org_propose_domain`", "DNS records",
				"`zerops_org_propose_access`", "who has access",
				"the person decides", "that project's Mate", "Answer short",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("Chief section lacks %q", want)
				}
			}
			for _, leak := range []string{"zerops_workflow", "workflow=\"develop\"", "workflow=\"bootstrap\"", "zerops_deploy", "zerops_standup", "zerops_discover", "zcli", "zerops_org_logs", "zerops_org_env", "zerops_org_costs", "zerops_org_usage", "zerops_org_failures", "zerops_org_processes"} {
				if strings.Contains(out, leak) {
					t.Errorf("Chief section carries single-project doctrine %q", leak)
				}
			}
			if got := strings.Contains(out, "`zerops_publish_page`"); got != tc.wantPages {
				t.Errorf("pages block = %v, want %v", got, tc.wantPages)
			}
			for _, direct := range []string{"`zerops_message_mate`", "no card for the person to press", "in this same turn", "Never wait, sleep or poll", "one summary", "never propose a message back", "Propose its work as a task on its application's Board with `zerops_board_propose`"} {
				if got := strings.Contains(out, direct); got != tc.wantMessages {
					t.Errorf("direct messages %q = %v, want %v", direct, got, tc.wantMessages)
				}
			}
			// The message card is only where no direct message is: HQ refuses
			// it to another person's Mate.
			if got := strings.Contains(out, "`zerops_org_propose_message`"); got == tc.wantMessages {
				t.Errorf("message card = %v beside direct messages %v", got, tc.wantMessages)
			}
		})
	}
}

// TestBuildAgentsMD_MateReleasesInMate: in a Mate, "go live" and "release"
// are the person's in Mate, so the routing sends them to the release
// handoff, never to launch-production, which a Mate refuses; elsewhere
// launch-production stays the route. No line marker reaches the file.
func TestBuildAgentsMD_MateReleasesInMate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rt   runtime.Info
		mate bool
	}{
		{name: "a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, mate: true},
		{name: "not a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp"}},
		{name: "local", rt: runtime.Info{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			if got := strings.Contains(out, `workflow="launch-production"`); got == tc.mate {
				t.Errorf("routes to launch-production = %v, want %v", got, !tc.mate)
			}
			if got := strings.Contains(out, "| Release, "); got != tc.mate {
				t.Errorf("routes a release to the handoff = %v, want %v", got, tc.mate)
			}
			if strings.Contains(out, "@in-mate") || strings.Contains(out, "@outside-mate") {
				t.Error("a line marker reached AGENTS.md")
			}
		})
	}
}

// TestBuildAgentsMD_MateNamesItself: a Mate's AGENTS.md names the Mate and
// its application, from the project's "<application> - <Mate>" name, so the
// agent answers to its own name; with no name read yet it says neither.
func TestBuildAgentsMD_MateNamesItself(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rt   runtime.Info
		want string
	}{
		{name: "a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true, ProjectName: "Shop - Rhea"}, want: "You are **Rhea**, a Mate of **Shop**."},
		{name: "a Mate whose name is not read yet", rt: runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}},
		{name: "not a Mate", rt: runtime.Info{InContainer: true, ServiceName: "zcp", ProjectName: "Shop - Rhea"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(tc.rt, false)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			if tc.want == "" {
				if strings.Contains(out, "You are **") {
					t.Errorf("AGENTS.md names a Mate it does not know:\n%s", out)
				}
				return
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("AGENTS.md lacks %q", tc.want)
			}
		})
	}
}

// agentsBudget is the most bytes a rendered AGENTS.md may carry, the guided
// or authoring block aside: every request of every Mate carries the file.
const agentsBudget = 22528

// TestAgentsBudget_AB1_EveryRenderFitsTheBudget renders AGENTS.md for every
// flag BuildAgentsMD branches on, with names of typical length (real ones
// vary), and holds each render to agentsBudget
// (internal/content/agents_budget_SENTENCES.md AB-1).
//
// witness: internal/content/build_agents.go | preamble += "\n\n" + strings.TrimSpace(tmpl) → preamble += "\n\n" + strings.TrimSpace(tmpl) + "\n\n" + strings.TrimSpace(tmpl)
func TestAgentsBudget_AB1_EveryRenderFitsTheBudget(t *testing.T) {
	t.Parallel()
	names := []string{"agents_guided.md", "agents_authoring.md"}
	appended := make([]string, 0, len(names))
	for _, name := range names {
		tmpl, err := GetTemplate(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		appended = append(appended, "\n"+strings.TrimSpace(tmpl)+"\n")
	}
	for bits := range 32 {
		chief, inContainer, mate, authoring, guided := bits&1 != 0, bits&2 != 0, bits&4 != 0, bits&8 != 0, bits&16 != 0
		name := fmt.Sprintf("chief=%v container=%v mate=%v authoring=%v guided=%v", chief, inContainer, mate, authoring, guided)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, err := BuildAgentsMD(runtime.Info{
				Chief: chief, InContainer: inContainer, MateEnabled: mate, Authoring: authoring,
				ServiceName: "zcp", ProjectName: "Application - Mate",
				SubdomainOrigin: "https://zcp-1a2b-3000.prg1.zerops.app",
			}, guided)
			if err != nil {
				t.Fatalf("BuildAgentsMD: %v", err)
			}
			size := len(out)
			for _, block := range appended {
				if strings.HasSuffix(out, block) {
					size -= len(block)
				}
			}
			t.Logf("%d B", size)
			if size > agentsBudget {
				t.Errorf("AGENTS.md is %d B, over the %d B budget", size, agentsBudget)
			}
		})
	}
}
