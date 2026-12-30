package ops

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// DeployFailurePhase is the lifecycle phase where the failure occurred.
// A version's own phases are platform.VersionPhase; transport and preflight
// never produce a platform-side AppVersion event.
type DeployFailurePhase string

const (
	// PhaseTransport — SSH / zcli could not reach the platform; no build was
	// triggered. Maps to the "result, err := ops.Deploy*" error path.
	PhaseTransport DeployFailurePhase = "transport"
	// PhasePreflight — pre-deploy validation rejected the request before any
	// build started (zerops.yaml validation, deploy-mode contract, missing
	// prerequisites).
	PhasePreflight DeployFailurePhase = "preflight"
	// PhaseBuild — Zerops build pipeline failed (buildCommands, dependency
	// install). Status=BUILD_FAILED.
	PhaseBuild DeployFailurePhase = DeployFailurePhase(platform.VersionPhaseBuild)
	// PhasePrepare — runtime prepare failed (prepareCommands ran before
	// deploy files arrived). Status=PREPARING_RUNTIME_FAILED.
	PhasePrepare DeployFailurePhase = DeployFailurePhase(platform.VersionPhasePrepare)
	// PhaseInit — runtime container started but init crashed
	// (run.initCommands, missing modules at runtime, port binding).
	// Status=DEPLOY_FAILED.
	PhaseInit DeployFailurePhase = DeployFailurePhase(platform.VersionPhaseInit)
)

// FailureInput is the full set of facts ClassifyDeployFailure consumes.
// Callers populate whichever fields they have; the classifier ignores
// missing inputs rather than guessing.
type FailureInput struct {
	// Phase is the lifecycle stage where the failure occurred. Required —
	// the classifier scopes pattern matching by phase.
	Phase DeployFailurePhase
	// NothingBuilt is AppVersionEvent.FailedBeforeBuild.
	NothingBuilt bool
	// Strategy identifies the deploy mechanism (push-dev / push-git /
	// manual). Used by credential-class signal matching — push-git auth
	// failures look different from push-dev SSH failures.
	Strategy string
	// BuildLogs is the recent tail of build-container output (from
	// FetchBuildLogs / FetchBuildWarnings).
	BuildLogs []string
	// RuntimeLogs is the recent tail of runtime-container output (from
	// FetchRuntimeLogs).
	RuntimeLogs []string
	// TransportErr is the SSH/zcli/git error returned when no build was
	// ever triggered. Populated for PhaseTransport; nil for post-trigger
	// phases.
	TransportErr error
	// APIErr is the typed PlatformError when the failure originated from a
	// platform API rejection (PhasePreflight, transport-layer SSH errors
	// classified by classifySSHError). Carries APICode / APIMeta / raw
	// SSH output in Diagnostic.
	APIErr *platform.PlatformError
	// ConfigFile is the repo's config file name as the repo keeps it
	// ("zerops.yaml" or "zerops.yml"); the classification's own text names
	// it. "" keeps the text as written.
	ConfigFile string
	// ZeropsProcess is the process Zerops itself failed (ZeropsFailedVersion),
	// "" for a failure of the code or its configuration.
	ZeropsProcess string
	// Unready is the process whose version did not pass its readiness check
	// (UnreadyVersion), nil for any other failure.
	Unready *platform.Process
}

// ClassifyDeployFailure inspects a FailureInput and returns the best matching
// DeployFailureClassification, or nil when no classification can be made.
//
// Best-effort by design: when no signal matches, the caller should fall back
// to raw log inspection. The classifier never invents a diagnosis — when in
// doubt it returns nil and lets the agent read logs directly.
//
// Pattern library is in deploy_failure_signals.go. New failure modes get a
// new signal entry there; classification logic stays in this function.
func ClassifyDeployFailure(in FailureInput) *topology.DeployFailureClassification {
	if in.ZeropsProcess != "" {
		category := topology.FailureClassBuild
		if in.Phase == PhasePrepare || in.Phase == PhaseInit {
			category = topology.FailureClassStart
		}
		return &topology.DeployFailureClassification{
			Category:        category,
			LikelyCause:     "Zerops itself failed the build, not the code (Zerops process " + in.ZeropsProcess + " ended with an internal error).",
			SuggestedAction: "Deploy the same code again, with nothing changed. If it fails the same way again, tell the user that Zerops fails it and name the process " + in.ZeropsProcess + ".",
			Signals:         []string{"zerops:internal-error"},
		}
	}
	if in.Phase == "" && in.Unready == nil {
		return nil
	}
	for _, sig := range failureSignals() {
		if !sig.appliesToPhase(in.Phase) {
			continue
		}
		if !sig.appliesToStrategy(in.Strategy) {
			continue
		}
		if !sig.matchesAPICode(in.APIErr) {
			continue
		}
		matched := sig.matchLogs(in)
		if matched == "" && sig.requiresLogMatch() {
			continue
		}
		out := sig.build(matched)
		if out == nil {
			continue
		}
		return nameClassificationConfigFile(out, in.ConfigFile, matched)
	}

	// The logs name why the app did not pass its check (above), or the check is all there is to name.
	if in.Unready != nil {
		return nameClassificationConfigFile(&topology.DeployFailureClassification{
			Category:    topology.FailureClassStart,
			LikelyCause: UnreadyCause(Unready(*in.Unready)) + " " + unreadyReason(*in.Unready),
			SuggestedAction: "Compare deploy.readinessCheck in zerops.yaml with what the app answers, and read the new container's runtime log " +
				"(deploy response `runtimeLogs`, else zerops_logs for the deploy target). Correct the app or the check, then deploy. The same code fails the same way again.",
			Signals: []string{"deploy:readiness"},
		}, in.ConfigFile, "")
	}

	// No specific signal — fall back to a phase-level baseline so the agent
	// at least sees the category instead of nothing.
	return nameClassificationConfigFile(baselineForPhase(in), in.ConfigFile, "")
}

// nameClassificationConfigFile names the repo's config file in the text the
// classifier wrote (LikelyCause, SuggestedAction). The log or error text a
// signal quotes (matched, bare or %q-quoted) stays as its writer wrote it.
func nameClassificationConfigFile(cls *topology.DeployFailureClassification, file, matched string) *topology.DeployFailureClassification {
	if cls == nil || file == "" {
		return cls
	}
	name := func(text string) string {
		if matched == "" {
			return NameRepoConfigFile(text, file)
		}
		for _, quoted := range []string{strconv.Quote(matched), matched} {
			if strings.Contains(text, quoted) {
				parts := strings.Split(text, quoted)
				for i := range parts {
					parts[i] = NameRepoConfigFile(parts[i], file)
				}
				return strings.Join(parts, quoted)
			}
		}
		return NameRepoConfigFile(text, file)
	}
	cls.LikelyCause = name(cls.LikelyCause)
	cls.SuggestedAction = name(cls.SuggestedAction)
	return cls
}

// baselineForPhase emits a classification when no specific signal matched
// but the phase itself is informative (BUILD_FAILED with no recognized log
// pattern → category=build, point at buildLogs).
func baselineForPhase(in FailureInput) *topology.DeployFailureClassification {
	switch in.Phase {
	case PhaseBuild:
		cls := &topology.DeployFailureClassification{
			Category:    topology.FailureClassBuild,
			LikelyCause: "Build pipeline failed; no recognized log pattern matched.",
			Signals:     []string{"phase:build"},
		}
		// H3a: when the build container exits before any logs were
		// captured (sub-10s failures), pointing the agent at buildLogs
		// they don't have is a self-contradiction with the deploy
		// response's hasLogs-aware suggestion field.
		//
		// Empirically (plans/audit-env-vars-20260515/VERIFY-reserved-names.md
		// — probes P2/P9/P13/P25/P26 against eval-zcp 2026-05-16), the
		// dominant zero-logs <10s case is a reserved env-var key in
		// run.envVariables — HOSTNAME, Path, or path — that crashes
		// runtime-init before any build output. ZCP preflight catches
		// this now (CheckReservedEnvNames in deploy_validate.go), so a
		// platform-side hit at this layer typically means raw zcli push
		// or another tool bypassed our gate. Name the trap explicitly
		// instead of pointing the agent at buildCommands bisection.
		switch {
		case len(in.BuildLogs) > 0:
			cls.SuggestedAction = "Read the build log tail (deploy response `buildLogs`, event `buildLogTail`): if it ends on the failing command's output, fix buildCommands or dependencies in zerops.yaml. " +
				"If it ends without an error line, the platform gave no reason ZCP could read; a build container's caps are 8 GB RAM and 1 hour, the same for every runtime."
		case in.NothingBuilt:
			cls.LikelyCause = "The build failed before it started, so no build container ran and there is no build log."
			cls.SuggestedAction = "Check that zerops.yaml is valid YAML and declares the setup this service builds, then deploy again."
		default:
			cls.SuggestedAction = "Build container exited before producing logs (typically <10s). The most common cause is a reserved key in run.envVariables — HOSTNAME, Path, or path — which crashes runtime-init before any build output. Remove that key from zerops.yaml run.envVariables. If those aren't present, re-check buildCommands syntax + manifests. See the develop-reserved-env-names atom for the full reserved-key set."
		}
		return cls
	case PhasePrepare:
		cls := &topology.DeployFailureClassification{
			Category:    topology.FailureClassStart,
			LikelyCause: "run.prepareCommands exited non-zero before deploy files arrived (NOT buildCommands, NOT initCommands).",
			Signals:     []string{"phase:prepare"},
		}
		// The prepare phase logs under the build's tag on its own service
		// stack, so its output is the end of the build log (FetchBuildLogs).
		const prepareCauses = "Common causes: a package install without sudo (containers run as the zerops user); " +
			"a package name that does not exist on the run.os image; " +
			"reinstalling a tool the base image already provides (e.g. npm EEXIST); " +
			"a /var/www path, which is empty during prepare (use addToRunPrepare + /home/zerops/ instead); " +
			"a VM that starts a thread per core hitting the container's thread limit (\"Failed to create … thread\", \"error = 11\": cap its threads, e.g. ELIXIR_ERL_OPTIONS=\"+S 4:4 +SDcpu 2:2 +A 4\" for Elixir)."
		if len(in.BuildLogs) > 0 {
			cls.SuggestedAction = "Fix run.prepareCommands (it exited non-zero before deploy files arrived — NOT buildCommands, NOT initCommands). Its output is at the end of the build log (deploy response `buildLogs`, event `buildLogTail`). " + prepareCauses
		} else {
			cls.SuggestedAction = "Fix run.prepareCommands (it exited non-zero — NOT buildCommands, NOT initCommands). Its output was not captured here; zerops_events shows this deploy's `buildLogTail`, which ends with the prepare output. " + prepareCauses
		}
		return cls
	case PhaseInit:
		return &topology.DeployFailureClassification{
			Category: topology.FailureClassStart,
			LikelyCause: "The new container failed after the build (a run.initCommand, the start command or the container itself), " +
				"which aborts the deploy — the new appVersion is DEPLOY_FAILED and was not activated; the previous version keeps serving.",
			SuggestedAction: "Diagnose via appVersion.status (DEPLOY_FAILED) + activationDate (null), NOT service.status " +
				"(it stays ACTIVE on the old version). Read the new container's runtime log (deploy response `runtimeLogs`, " +
				"else zerops_logs for the deploy target with since=10m), NOT buildLogs. " +
				"Common causes: a build-time cache that baked /build/source paths (move e.g. `php artisan config:cache` from buildCommands to run.initCommands), " +
				"DB connectivity during migration, missing env vars at container start, or too little memory to start.",
			Signals: []string{"phase:init"},
		}
	case PhaseTransport:
		// Fires only when no signal matched: the error itself is the diagnosis.
		return &topology.DeployFailureClassification{
			Category:        topology.FailureClassNetwork,
			LikelyCause:     "Transport-layer error reaching the platform.",
			SuggestedAction: "The error's own words name the cause: fix that, then run the same call again.",
			Signals:         []string{"phase:transport"},
		}
	case PhasePreflight:
		return &topology.DeployFailureClassification{
			Category:        topology.FailureClassConfig,
			LikelyCause:     "Pre-deploy validation rejected the request.",
			SuggestedAction: "Fix what the error's own words name, then run the same call again.",
			Signals:         []string{"phase:preflight"},
		}
	}
	return nil
}

// failureSignal pairs a matcher against a classification builder. The
// matcher inspects FailureInput; the builder produces the final
// DeployFailureClassification when the signal fires.
type failureSignal struct {
	id            string
	phases        []DeployFailurePhase
	strategies    []string // empty == any
	apiCode       string   // empty == any
	logRegex      *regexp.Regexp
	logSubstrings []string
	requireLog    bool // when true, signal only fires if a log pattern matched
	build         func(match string) *topology.DeployFailureClassification
}

func (s failureSignal) appliesToPhase(p DeployFailurePhase) bool {
	return slices.Contains(s.phases, p)
}

func (s failureSignal) appliesToStrategy(strategy string) bool {
	if len(s.strategies) == 0 {
		return true
	}
	return slices.Contains(s.strategies, strategy)
}

func (s failureSignal) matchesAPICode(pe *platform.PlatformError) bool {
	if s.apiCode == "" {
		return true
	}
	if pe == nil {
		return false
	}
	return pe.Code == s.apiCode || pe.APICode == s.apiCode
}

func (s failureSignal) requiresLogMatch() bool { return s.requireLog }

// matchLogs returns the matched substring (regex group 0 if regex,
// substring otherwise) so the builder can inject it into LikelyCause.
// Empty when nothing matched.
func (s failureSignal) matchLogs(in FailureInput) string {
	hay := joinSearchSpace(in)
	if hay == "" {
		return ""
	}
	if s.logRegex != nil {
		if m := s.logRegex.FindString(hay); m != "" {
			return m
		}
	}
	for _, sub := range s.logSubstrings {
		if sub == "" {
			continue
		}
		if strings.Contains(hay, sub) {
			return sub
		}
	}
	return ""
}

// joinSearchSpace builds the haystack the classifier scans. Includes
// build/runtime logs and any TransportErr / APIErr diagnostic content.
func joinSearchSpace(in FailureInput) string {
	var parts []string
	if len(in.BuildLogs) > 0 {
		parts = append(parts, strings.Join(in.BuildLogs, "\n"))
	}
	if len(in.RuntimeLogs) > 0 {
		parts = append(parts, strings.Join(in.RuntimeLogs, "\n"))
	}
	if in.TransportErr != nil {
		parts = append(parts, in.TransportErr.Error())
		var sshErr *platform.SSHExecError
		if errors.As(in.TransportErr, &sshErr) && sshErr.Output != "" {
			parts = append(parts, sshErr.Output)
		}
	}
	if in.APIErr != nil {
		if in.APIErr.Diagnostic != "" {
			parts = append(parts, in.APIErr.Diagnostic)
		}
		if in.APIErr.Message != "" {
			parts = append(parts, in.APIErr.Message)
		}
	}
	return strings.Join(parts, "\n")
}
