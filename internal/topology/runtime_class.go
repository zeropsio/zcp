package topology

import "strings"

// RuntimeMinRAMGB is the starting memory minimum for application runtimes.
const RuntimeMinRAMGB = 0.5

// RuntimeClassFor maps a service type to its RuntimeClass. Pure string-in,
// enum-out classification — no platform calls, no per-instance state.
//
// Classification rules:
//   - Swarm pools (swarm, swarm-vm) → RuntimePool; Zerops Box (zbox) →
//     RuntimeSandbox — neither is an app container, so neither is ever
//     RuntimeDynamic (spec-workflows.md §8 PS-1)
//   - managed services (postgresql, mariadb, valkey, ...) → RuntimeManaged
//   - php-apache / php-nginx → RuntimeImplicitWeb (webserver auto-starts)
//   - static / nginx → RuntimeStatic (auto-serves deployFiles)
//   - everything else (nodejs, go, python, rust, bun, ...) → RuntimeDynamic
//   - empty input → RuntimeUnknown
//
// Accepts both legacy bare (`nodejs@22`, `php-nginx@8.4`) and post-Sunday-
// release composite (`alpine/nodejs@22`, `ubuntu/php-nginx@8.4`) forms.
// `stripKnownOSPrefix` runs before the runtime-prefix check so a composite
// input classifies the same as its bare equivalent. `IsManagedService` does
// its own HasPrefix walk against bare managed names; mode-encoded composites
// (`postgresql:single@18`) match the bare `postgresql` prefix directly.
// Reference: plans/backlog/zerops-yaml-os-prefix-shape-drift.md.
//
// Lives in topology because the classification is foundational vocabulary
// shared by workflow/ (envelope rendering), ops/ (deploy classification),
// and tools/ (subdomain auto-enable probe gating). Previously duplicated as
// `workflow.classifyEnvelopeRuntime`; promoted to topology per the
// "shared types live in topology, never workflow" rule.
func RuntimeClassFor(typeVersion string) RuntimeClass {
	if typeVersion == "" {
		return RuntimeUnknown
	}
	if IsPoolType(typeVersion) {
		return RuntimePool
	}
	if IsSandboxType(typeVersion) {
		return RuntimeSandbox
	}
	if IsManagedService(typeVersion) {
		return RuntimeManaged
	}
	lower := stripKnownOSPrefix(strings.ToLower(typeVersion))
	if strings.HasPrefix(lower, "php-apache") || strings.HasPrefix(lower, "php-nginx") {
		return RuntimeImplicitWeb
	}
	if strings.HasPrefix(lower, "static") || strings.HasPrefix(lower, "nginx") {
		return RuntimeStatic
	}
	return RuntimeDynamic
}

// IsDeferredStart returns true when a runtime is configured to wait for
// an out-of-band dev process instead of running a real application
// command on container boot. Dev-mode dynamic runtimes set
// `run.start: zsc noop --silent` — a no-op keepalive that idles the
// runtime, so no app process exists until `zerops_dev_server action=start`
// runs. HTTP probes against such a runtime's subdomain return 502 by
// design until that invocation.
//
// True for: dev-mode dynamic runtimes — (ModeDev || ModeStandard) +
// RuntimeDynamic. These follow the SSHFS-mount + `zsc noop --silent`
// keepalive + zerops_dev_server lifecycle, where deploy lands code but
// no app process exists yet.
//
// False for:
//   - ModeStage / ModeSimple / ModeLocalStage — run.start runs the real
//     app immediately on container boot.
//   - RuntimeImplicitWeb (php-nginx, php-apache) — webserver auto-starts.
//   - RuntimeStatic — auto-serves whatever's in deployFiles.
//   - RuntimeManaged — no L7 anyway.
//   - RuntimePool / RuntimeSandbox — containers leased from an orchestrator
//     or hosted in a Box; there is no `zsc noop` dev-server lifecycle.
//
// Used by subdomain auto-enable + explicit-enable handlers to skip the
// HTTP-readiness probe when 502 is the expected steady state. Probing in
// this case generates a warning that agents misread as a deploy failure
// (eval: 4-of-9 scenarios in suite 20260503-211240 flagged the noise).
func IsDeferredStart(mode Mode, class RuntimeClass) bool {
	if class != RuntimeDynamic {
		return false
	}
	return mode == ModeDev || mode == ModeStandard
}
