package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// defaultPipelineTagRegex is the production-recommended tag regex per
// Zerops docs (references/github-integration.mdx:41-47). Surfaces in the
// recommendation payload when the user has not overridden via
// WorkflowInput.PipelineTagRegex.
const defaultPipelineTagRegex = `^v\d+\.\d+\.\d+$`

// defaultPipelineEventType is the production-recommended trigger event
// for ongoing CD. TAG events are explicit, semver-disciplined releases
// (vs branch-push which risks deploying broken commits). Matches
// platform enum value of GithubIntegrationEventTypeEnumTag.
const defaultPipelineEventType = "TAG"

// pipelineDashboardBase is the Zerops dashboard URL host. Per-service
// deep-links are composed via fmt.Sprintf — kept as a constant for the
// avoid-magic-string lint.
const pipelineDashboardBase = "https://app.zerops.io"

// pipelineSkipReasonOptedOut is the canonical SkipReason value set on
// pipelineConfigEntry when SkipPipelineSetup=true. Used by
// pipelineSkipRecorded to distinguish explicit user-opt-out from
// transient lookup failures. Surfaced verbatim in atom guidance.
const pipelineSkipReasonOptedOut = "user-opted-out"

// deriveRepositoryFullName extracts `owner/repo` from a git remote URL.
// Recognized inputs:
//   - https://github.com/owner/repo
//   - https://github.com/owner/repo.git
//   - https://gitlab.com/owner/repo
//   - git@github.com:owner/repo.git
//
// Falls back to the raw input when no recognized pattern matches — the
// agent can still see the URL in the recommendation payload and reason
// about it. The recommendation is non-authoritative; user types into
// dashboard.
func deriveRepositoryFullName(repoURL string) string {
	if repoURL == "" {
		return ""
	}
	// SSH form: git@github.com:owner/repo.git → owner/repo
	if strings.HasPrefix(repoURL, "git@") {
		_, after, found := strings.Cut(repoURL, ":")
		if found {
			after = strings.TrimSuffix(after, ".git")
			return after
		}
	}
	// HTTPS form: parse + drop leading slash + drop .git suffix
	if u, err := url.Parse(repoURL); err == nil && u.Path != "" {
		path := strings.TrimPrefix(u.Path, "/")
		path = strings.TrimSuffix(path, ".git")
		if path != "" {
			return path
		}
	}
	return repoURL
}

// deriveDashboardDeepLink composes the Zerops dashboard URL pointing at
// the build-integration config page for a specific service-stack.
// Matches the live URL shape verified by `webhookConfirmResponse`
// (`/service-stack/<id>/deploy`, 2026-05-19) — the legacy
// `/dashboard/project/<proj>/service-stack/<id>/service-stack-source-code`
// slug 404s. ProjectID is not part of this URL — the service-stack ID
// alone resolves the page on the Zerops dashboard.
func deriveDashboardDeepLink(serviceStackID string) string {
	if serviceStackID == "" {
		return ""
	}
	return fmt.Sprintf("%s/service-stack/%s/deploy",
		pipelineDashboardBase, serviceStackID)
}

// pipelineRecommendation composes the suggested integration config the
// agent echoes to the user when guiding dashboard setup. Returns nil
// when the runtime's source repo URL is empty (defensive — should not
// happen in practice because launch requires a gate-validated RemoteURL
// per runtime) OR when zeropsYamlSetup is empty (plan §P5 — no "prod"
// default; caller must resolve the setup name via cascade before calling).
func pipelineRecommendation(repoURL, tagRegexOverride, zeropsYamlSetup string) *pipelineConfigRecommendation {
	if repoURL == "" || zeropsYamlSetup == "" {
		return nil
	}
	regex := tagRegexOverride
	if regex == "" {
		regex = defaultPipelineTagRegex
	}
	return &pipelineConfigRecommendation{
		RepositoryFullName: deriveRepositoryFullName(repoURL),
		EventType:          defaultPipelineEventType,
		TagRegex:           regex,
		ZeropsYamlSetup:    zeropsYamlSetup,
	}
}

// pipelineCheckInputs feeds executeLaunchPipelineCheck. Pulled into a
// struct so the function signature stays under maintainability-index
// thresholds (caller composes once, function reads).
type pipelineCheckInputs struct {
	// SkipPipelineSetup short-circuits the check entirely; all configured
	// service entries get a SkipReason set.
	SkipPipelineSetup bool
	// TagRegexOverride is the user-supplied regex for the recommendation
	// (empty → defaultPipelineTagRegex).
	TagRegexOverride string
	// Runtimes is the set of PRODUCTION-side runtimes to probe — one per
	// promoted runtime, keyed by the prod hostname the platform assigned
	// (matches ImportedServices[].Name). Carries per-runtime RepoURL +
	// SetupName for the recommendation. The check iterates THIS list (not
	// the source hostname): a dev/stage promotion imports `app` while the
	// source is `appdev`, so matching on the source hostname silently
	// probed nothing and reported "configured" (LAUNCH-1).
	Runtimes []launchRuntimeProd
	// StateDir holds the pairs, whose repository may have moved since.
	StateDir string
}

// executeLaunchPipelineCheck reads pipeline-integration status for each
// promoted runtime in inputs.Runtimes, matching it to its imported
// service by PROD hostname, and updates state.PipelineConfigurations in
// place (keyed by prod hostname). ZCP never PUTs (Path B); read-only. P-LP-7.
//
// Behavior when inputs.SkipPipelineSetup is true: every runtime's entry
// gets SkipReason=pipelineSkipReasonOptedOut and the check is otherwise a
// no-op (no GetStatus calls).
//
// A promoted runtime whose prod hostname is NOT in ImportedServices is
// recorded as an UNCONFIGURED (pending) entry — never silently treated as
// configured (that silent path was LAUNCH-1).
//
// Per-runtime errors do NOT abort the loop — each entry independently
// records whether it was reachable. The launched response surfaces
// per-runtime blockers; the launch itself remains succeeded.
// pipelineIntegrationReader is the minimal read-only capability
// executeLaunchPipelineCheck needs. Both platform.ProjectAdminClient
// (new-project / launchKey path) and platform.Client (existing-project
// token path) satisfy it, so both mutation paths share the check.
type pipelineIntegrationReader interface {
	GetServiceStackIntegrationStatus(ctx context.Context, serviceID string) (platform.IntegrationStatus, error)
}

func executeLaunchPipelineCheck(
	ctx context.Context,
	admin pipelineIntegrationReader,
	state *launchState,
	inputs pipelineCheckInputs,
) {
	if state.PipelineConfigurations == nil {
		state.PipelineConfigurations = make(map[string]pipelineConfigEntry)
	}
	// Index imported services by prod hostname (== ImportedServices[].Name).
	importedByName := make(map[string]importedServiceEntry, len(state.ImportedServices))
	for _, svc := range state.ImportedServices {
		importedByName[svc.Name] = svc
	}

	for _, rt := range inputs.Runtimes {
		entry := pipelineConfigEntry{}
		if inputs.SkipPipelineSetup {
			entry.SkipReason = pipelineSkipReasonOptedOut
			state.PipelineConfigurations[rt.ProdHostname] = entry
			continue
		}
		svc, found := importedByName[rt.ProdHostname]
		if !found {
			// The promoted runtime is missing from the import result. Record
			// as an unconfigured (pending) entry so it surfaces a blocker —
			// NEVER swallow it into a silent "configured".
			entry.Recommendation = pipelineRecommendation(rt.RepoURL, inputs.TagRegexOverride, rt.SetupName)
			state.PipelineConfigurations[rt.ProdHostname] = entry
			continue
		}
		entry.DeepLink = deriveDashboardDeepLink(svc.ID)
		entry.Recommendation = pipelineRecommendation(rt.RepoURL, inputs.TagRegexOverride, rt.SetupName)

		status, err := admin.GetServiceStackIntegrationStatus(ctx, svc.ID)
		if err != nil {
			entry.SkipReason = "lookup-failed: " + err.Error()
			state.PipelineConfigurations[rt.ProdHostname] = entry
			continue
		}
		if status.State == platform.IntegrationConfigured {
			entry.CurrentConfig = &pipelineConfigCurrent{
				Provider:           string(status.Provider),
				RepositoryFullName: status.RepositoryFullName,
				EventType:          string(status.EventType),
				BranchName:         status.BranchName,
				TagRegex:           status.TagRegex,
				ZeropsYamlSetup:    status.ZeropsYamlSetup,
				IsActive:           status.IsActive,
			}
		}
		state.PipelineConfigurations[rt.ProdHostname] = entry
	}
	settlePipelines(inputs.StateDir, state)
	state.PipelineCheckedAt = time.Now().UTC()
}

// settlePipelines decides which integrations deliver: those a release tag of
// the service's repository starts. It judges a record it reads as it does a
// fresh answer, because an older zcp took any integration for a delivery.
func settlePipelines(stateDir string, state *launchState) {
	for host, entry := range state.PipelineConfigurations {
		current := entry.CurrentConfig
		if current == nil {
			continue
		}
		runtime := launchRuntimeProd{ProdHostname: host}
		if i := slices.IndexFunc(state.RuntimeProds, func(rt launchRuntimeProd) bool { return rt.ProdHostname == host }); i >= 0 {
			runtime = state.RuntimeProds[i]
		}
		entry.Configured = current.IsActive && strings.EqualFold(current.EventType, defaultPipelineEventType) &&
			(sameRepositoryName(current, runtime.RepoURL) || pushesThere(stateDir, state, host, current))
		if entry.Configured {
			entry.Recommendation = nil
		} else if entry.Recommendation == nil {
			entry.Recommendation = pipelineRecommendation(runtime.RepoURL, "", runtime.SetupName)
		}
		state.PipelineConfigurations[host] = entry
	}
}

// sameRepositoryName reports whether the integration reads the repository at
// remote. One that is not known is not held against it.
func sameRepositoryName(current *pipelineConfigCurrent, remote string) bool {
	return current.RepositoryFullName == "" || remote == "" || strings.EqualFold(current.RepositoryFullName, deriveRepositoryFullName(remote))
}

// pushesThere reports whether the pair of host pushes to the repository the
// integration reads, as one does that moved with its integration.
func pushesThere(stateDir string, state *launchState, host string, current *pipelineConfigCurrent) bool {
	return slices.ContainsFunc(launchParts(stateDir, state), func(p launchPart) bool {
		return p.meta != nil && p.meta.RemoteURL != "" && slices.Contains(p.hosts(), host) && sameRepositoryName(current, p.meta.RemoteURL)
	})
}

// notReady says why no release tag starts the integration the runtime has.
func (e pipelineConfigEntry) notReady() string {
	var why []string
	if !e.CurrentConfig.IsActive {
		why = append(why, "it is inactive")
	}
	if !strings.EqualFold(e.CurrentConfig.EventType, defaultPipelineEventType) {
		why = append(why, strings.TrimSpace("it builds on "+strings.ToLower(e.CurrentConfig.EventType)+" "+e.CurrentConfig.BranchName))
	}
	if e.Recommendation != nil && !strings.EqualFold(e.CurrentConfig.RepositoryFullName, e.Recommendation.RepositoryFullName) {
		why = append(why, "it reads "+e.CurrentConfig.RepositoryFullName+", and the service's code is in "+e.Recommendation.RepositoryFullName)
	}
	return cmp.Or(strings.Join(why, "; "), "it reads "+e.CurrentConfig.RepositoryFullName+", which is not the service's repository")
}

// runtimeProdsFromBundleInputs derives the persisted prod-runtime list
// from the composed bundle inputs — one entry per promoted runtime,
// carrying the prod hostname the platform will assign + per-runtime
// RepoURL + SetupName for the pipeline recommendation.
func runtimeProdsFromBundleInputs(inputs ops.LaunchBundleInputs) []launchRuntimeProd {
	out := make([]launchRuntimeProd, 0, len(inputs.Runtimes))
	for _, r := range inputs.Runtimes {
		out = append(out, launchRuntimeProd{
			ProdHostname: r.ProdHostname,
			RepoURL:      r.RepoURL,
			SetupName:    r.SetupName,
		})
	}
	return out
}

// pipelineRuntimesForState returns the prod-runtime set to probe on a
// resume call. New states carry the authoritative RuntimeProds; for
// pre-RuntimeProds state files it falls back to the single runtime
// derived from the source hostname (derivePromotedProdHostname) so an
// old in-flight launch still re-checks the right prod service instead of
// silently reporting "configured".
func pipelineRuntimesForState(stateDir string, input WorkflowInput, state *launchState) []launchRuntimeProd {
	if len(state.RuntimeProds) > 0 {
		return state.RuntimeProds
	}
	prod := derivePromotedProdHostname(state.TargetServiceHostname)
	if prod == "" {
		return nil
	}
	return []launchRuntimeProd{{
		ProdHostname: prod,
		RepoURL:      state.SourceRepoURL,
		SetupName:    firstResolvedRuntime(resolveLaunchRuntimes(stateDir, WorkflowInput{TargetService: state.TargetServiceHostname, ProdSetupNameOverride: input.ProdSetupNameOverride})).SetupName,
	}}
}

// pending reports a runtime whose integration nobody configured or declined.
// A failed lookup says neither, so the runtime stays pending and is read again.
func (e pipelineConfigEntry) pending() bool {
	return !e.Configured && e.SkipReason != pipelineSkipReasonOptedOut
}

// pendingPipelineConfigurations returns true when at least one runtime
// in state.PipelineConfigurations is pending — i.e. the launched response
// should surface a blocker for it.
//
// Used to decide whether a resume call with a launchKey should re-run
// executeLaunchPipelineCheck (to refresh state after the user has
// configured via dashboard).
func pendingPipelineConfigurations(state *launchState) bool {
	for _, entry := range state.PipelineConfigurations {
		if entry.pending() {
			return true
		}
	}
	return false
}

// pipelineBlockers turns state.PipelineConfigurations into the slice of
// Blockers attached to the launched response. Configured entries
// produce no blocker; not-configured entries produce a single blocker
// per runtime carrying the deep-link + recommendation payload.
//
// Actions family suppresses the list wholesale: the platform
// integration-status is EXPECTED not-configured there (GitHub Actions
// registers no Zerops webhook integration), and a "configure in
// dashboard" blocker would mislead the agent away from the prodCD
// actions track that owns the delivery.
func pipelineBlockers(state *launchState, family topology.BuildIntegration) []topology.Blocker {
	if family == topology.BuildIntegrationActions {
		return nil
	}
	if len(state.PipelineConfigurations) == 0 {
		return nil
	}
	var out []topology.Blocker
	for hostname, entry := range state.PipelineConfigurations {
		if !entry.pending() {
			continue
		}
		id := "pipeline-not-configured-" + hostname
		msg := fmt.Sprintf("Runtime %q has no CD pipeline integration. Configure in Zerops dashboard.", hostname)
		if entry.CurrentConfig != nil {
			id = "pipeline-not-ready-" + hostname
			msg = fmt.Sprintf("Runtime %q has a CD pipeline integration that no release tag starts: %s. Change it in the Zerops dashboard.", hostname, entry.notReady())
		}
		if entry.SkipReason != "" {
			id = "pipeline-unread-" + hostname
			msg = fmt.Sprintf("Whether runtime %q has a CD pipeline integration could not be read (%s). Call the launch again to read it again, or look in the Zerops dashboard, before you configure one.", hostname, entry.SkipReason)
		}
		if state.WindowClosedAt.IsZero() {
			msg += " The launch call reads it with this launch's token: when nothing changes after a call, zcp cannot read the staged one, so give it as launchKey."
		} else {
			msg += " The launch is closed and has no staged token, so a launch call reads it only when given launchKey."
		}
		if entry.DeepLink != "" {
			msg += " Deep-link: " + entry.DeepLink
		}
		if entry.Recommendation != nil {
			msg += fmt.Sprintf(" Recommended: repositoryFullName=%s eventType=%s tagRegex=%s zeropsYamlSetup=%s",
				entry.Recommendation.RepositoryFullName,
				entry.Recommendation.EventType,
				entry.Recommendation.TagRegex,
				entry.Recommendation.ZeropsYamlSetup,
			)
		}
		out = append(out, topology.Blocker{
			ID:       id,
			Severity: topology.BlockerSeverityWarn,
			Category: topology.BlockerCategoryOther,
			Message:  msg,
		})
	}
	return out
}

// restageLaunchToken puts the token a call brings for a launched production
// under the launch's own name, so the delivery can take it, once Zerops says it
// reaches that production. Any other token is refused and changes nothing.
func restageLaunchToken(ctx context.Context, client platform.Client, stateDir string, state *launchState, token, apiHost string) *mcp.CallToolResult {
	host := state.tokenHost()
	if host == "" {
		return nil
	}
	service, err := tokenService(ctx, client, state.SourceProjectID, host)
	staged := ""
	if err == nil && service != "" {
		staged, err = readStagedToken(ctx, client, state.SourceProjectID, host, ops.LaunchTokenKey(state.LaunchID))
	}
	if err != nil {
		return convertError(platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("the token staged for %q could not be read: %v; nothing changed", state.TargetProjectName, err),
			"Re-call once the source service can be read.",
		), WithRecoveryStatus())
	}
	if service == "" || staged == token {
		return nil
	}
	if err := reachesProduction(ctx, client, state, token, apiHost); err != nil {
		return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("the token given for %q was not staged, because it could not be shown to reach production project %s: %v", state.TargetProjectName, state.TargetProjectID, err),
			"Pass launchKey=<the token of this production project>. Ask the user for it, never invent one.",
		), WithRecoveryStatus())
	}
	release, busy := takeStagedToken(stateDir, state.SourceProjectID, host)
	if busy != nil {
		return busy
	}
	defer release()
	if err := stageLaunchToken(ctx, client, state.SourceProjectID, host, state.LaunchID, token); err != nil {
		return convertError(platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("the token given for %q was not staged: %v", state.TargetProjectName, err),
			"Fix the cause (service reachable? env write permitted?) and re-call with the same launchKey.",
		), WithRecoveryStatus())
	}
	return nil
}

// reachesProduction is why token does not reach state's production, nil when
// it does.
func reachesProduction(ctx context.Context, client platform.Client, state *launchState, token, apiHost string) error {
	if state.TargetClientID != "" {
		target, err := existingProdTokenClientFactory(token, apiHost)
		if err != nil {
			return err
		}
		_, err = validateExistingProdTokenScope(ctx, target, state.TargetProjectID)
		return err
	}
	admin, err := newLaunchAdmin(ctx, client, state, token, apiHost)
	if err != nil {
		return err
	}
	defer admin.Close()
	services, err := admin.ListServices(ctx, state.TargetProjectID)
	if err != nil {
		return fmt.Errorf("list its services: %w", err)
	}
	if len(state.ImportedServices) > 0 && !slices.ContainsFunc(services, func(s platform.ServiceStack) bool {
		return slices.ContainsFunc(state.ImportedServices, func(i importedServiceEntry) bool { return i.ID == s.ID })
	}) {
		return errors.New("it lists none of the services this launch imported")
	}
	return nil
}
