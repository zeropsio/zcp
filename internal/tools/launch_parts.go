package tools

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// launchPart is what one repository delivers of a launch: a tag of it checks out
// its own code only, so it deploys no other repository's services.
type launchPart struct {
	launch *launchState
	// state is the launch with this repository's services only. It is a view for
	// the answers and is never written.
	state *launchState
	// meta is the pair that pushes to the repository, nil when none is known.
	meta *workflow.ServiceMeta
	// foreign are the ids of the services other repositories deliver.
	foreign []string
	// several reports that the launch has more parts than this one.
	several bool
}

// repositoryKey tells one repository from another, in whichever form its
// address is written.
func repositoryKey(remote string) string {
	return strings.ToLower(cmp.Or(ownerRepoOf(remote), topology.CanonicalRepoURL(remote)))
}

// launchParts are the repositories that deliver state's production, the one of
// its target service first. A launch of one repository has one part.
func launchParts(stateDir string, state *launchState) []launchPart {
	var target *workflow.ServiceMeta
	if stateDir != "" && state.TargetServiceHostname != "" {
		target, _ = workflow.FindServiceMeta(stateDir, state.TargetServiceHostname)
	}
	own := repositoryKey(state.SourceRepoURL)
	if own == "" && target != nil {
		own = repositoryKey(target.RemoteURL)
	}
	var keys []string
	runtimes := map[string][]launchRuntimeProd{}
	for _, rt := range state.RuntimeProds {
		key := cmp.Or(repositoryKey(rt.RepoURL), own)
		if _, seen := runtimes[key]; !seen {
			keys = append(keys, key)
		}
		runtimes[key] = append(runtimes[key], rt)
	}
	if len(keys) < 2 {
		return []launchPart{{launch: state, state: state, meta: target}}
	}
	if i := slices.Index(keys, own); i > 0 {
		keys = append([]string{own}, slices.Delete(keys, i, i+1)...)
	}
	parts := make([]launchPart, 0, len(keys))
	for i, key := range keys {
		view := *state
		view.RuntimeProds = runtimes[key]
		view.PipelineConfigurations = map[string]pipelineConfigEntry{}
		for _, rt := range view.RuntimeProds {
			if entry, ok := state.PipelineConfigurations[rt.ProdHostname]; ok {
				view.PipelineConfigurations[rt.ProdHostname] = entry
			}
		}
		part := launchPart{launch: state, state: &view, meta: target, several: true}
		if i > 0 {
			view.SourceRepoURL, view.TargetServiceHostname = view.RuntimeProds[0].RepoURL, ""
			if part.meta = partPair(stateDir, &view); part.meta != nil {
				view.TargetServiceHostname = part.meta.Hostname
				if part.meta.DevIsPool() {
					view.TargetServiceHostname = part.meta.FirstStage().Hostname
				}
			}
		}
		parts = append(parts, part)
	}
	for i := range parts {
		for j, other := range parts {
			if i == j {
				continue
			}
			for _, job := range prodJobs(other.state) {
				parts[i].foreign = append(parts[i].foreign, job.ServiceID)
			}
		}
	}
	return parts
}

// partPair is the pair view's services were launched from, else one that pushes
// to their repository.
func partPair(stateDir string, view *launchState) *workflow.ServiceMeta {
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return nil
	}
	var pair *workflow.ServiceMeta
	best, bestAt := 0, ""
	for _, meta := range metas {
		score, at := 0, ""
		if repositoryKey(meta.RemoteURL) == repositoryKey(view.SourceRepoURL) {
			score = 1
		}
		for _, ref := range meta.ProdLaunches {
			if ref.ProdProjectID == view.TargetProjectID && slices.ContainsFunc(view.RuntimeProds, func(rt launchRuntimeProd) bool { return rt.ProdHostname == ref.ProdHostname }) {
				score, at = score|2, max(at, ref.LaunchedAt)
			}
		}
		if score > best || (score == best && at > bestAt) {
			pair, best, bestAt = meta, score, at
		}
	}
	return pair
}

// family is how the part's pair says its production is delivered.
func (p launchPart) family() topology.BuildIntegration {
	if p.meta == nil || p.meta.BuildIntegration == "" {
		return topology.BuildIntegrationNone
	}
	return p.meta.BuildIntegration
}

// delivery is how GitHub Actions delivers the part. The pair must be known.
func (p launchPart) delivery() prodDelivery {
	d := deliveryOf(p.meta, p.state)
	d.foreign = p.foreign
	return d
}

// name says in an answer which repository and services the part is.
func (p launchPart) name() string {
	return fmt.Sprintf("%s (%s)", cmp.Or(ownerRepoOf(p.state.SourceRepoURL), p.state.SourceRepoURL, "the target service's repository"), strings.Join(p.hosts(), ", "))
}

func (p launchPart) hosts() []string {
	hosts := make([]string, 0, len(p.state.RuntimeProds))
	for _, rt := range p.state.RuntimeProds {
		hosts = append(hosts, rt.ProdHostname)
	}
	return hosts
}

// dashboardView is the part of the launch whose delivery the Zerops dashboard
// shows, and its family. GitHub Actions registers no integration there, so its
// services are left out; a launch it delivers whole has the actions family.
func dashboardView(stateDir string, state *launchState) (*launchState, topology.BuildIntegration) {
	parts := launchParts(stateDir, state)
	i := slices.IndexFunc(parts, func(p launchPart) bool { return p.family() != topology.BuildIntegrationActions })
	if i < 0 {
		return state, topology.BuildIntegrationActions
	}
	view := *state
	view.PipelineConfigurations = maps.Clone(state.PipelineConfigurations)
	for _, part := range parts {
		if part.family() != topology.BuildIntegrationActions {
			continue
		}
		for _, host := range part.hosts() {
			delete(view.PipelineConfigurations, host)
		}
	}
	return &view, parts[i].family()
}

// pipelineHosts sorts a launch's services by what is known of their dashboard
// integration.
type pipelineHosts struct{ missing, unread, declined, ready []string }

func pipelineHostsOf(state *launchState) pipelineHosts {
	var h pipelineHosts
	for _, host := range slices.Sorted(maps.Keys(state.PipelineConfigurations)) {
		switch entry := state.PipelineConfigurations[host]; {
		case entry.Configured:
			h.ready = append(h.ready, host)
		case entry.SkipReason == pipelineSkipReasonOptedOut:
			h.declined = append(h.declined, host)
		case entry.SkipReason != "":
			h.unread = append(h.unread, host)
		default:
			h.missing = append(h.missing, host)
		}
	}
	return h
}

// ownTags says how to release the runtimes of the part whose dashboard
// integration starts on other tags than the vX.Y.Z action="release" makes, once
// for each tag pattern.
func (p launchPart) ownTags() []string {
	if p.family() == topology.BuildIntegrationActions {
		return nil
	}
	byPattern := map[string][]string{}
	for _, host := range pipelineHostsOf(p.state).ready {
		if current := p.state.PipelineConfigurations[host].CurrentConfig; current != nil && !takesReleaseTag(current.TagRegex) {
			byPattern[current.TagRegex] = append(byPattern[current.TagRegex], host)
		}
	}
	own := make([]string, 0, len(byPattern))
	for _, pattern := range slices.Sorted(maps.Keys(byPattern)) {
		hosts := byPattern[pattern]
		starts := " starts"
		if len(hosts) > 1 {
			starts = " start"
		}
		own = append(own, strings.Join(hosts, " and ")+starts+" on tags matching "+pattern+", which the vX.Y.Z tags of action=\"release\" do not match, so that call would deploy nothing there. Confirm a matching tag with the user, then create and push it yourself in the source repository: git tag -a <tag> -m <tag> && git push origin <tag>.")
	}
	return own
}

// onlyOwnTags reports whether no runtime of the part is released by the tags
// action="release" makes: each one a tag delivers starts on tags of its own.
func (p launchPart) onlyOwnTags() bool {
	if p.family() == topology.BuildIntegrationActions {
		return false
	}
	h := pipelineHostsOf(p.state)
	return len(h.ready) > 0 && len(h.missing)+len(h.unread) == 0 && !slices.ContainsFunc(h.ready, func(host string) bool {
		current := p.state.PipelineConfigurations[host].CurrentConfig
		return current == nil || takesReleaseTag(current.TagRegex)
	})
}

// takesReleaseTag reports whether an integration with this tag pattern starts
// on the tags action="release" makes. A pattern that is empty or that Go cannot
// read is not held against it.
func takesReleaseTag(pattern string) bool {
	re, err := regexp.Compile(pattern)
	return err != nil || re.MatchString(releaseFirstVersion)
}

// firstReleaseSteps are what brings the first build to the part's services.
func (p launchPart) firstReleaseSteps() []string {
	own := p.ownTags()
	var releases []string
	if !p.onlyOwnTags() {
		releases = append(releases, "Release: zerops_workflow action=\"release\" service=\""+p.state.TargetServiceHostname+"\" — tags + pushes; the pipeline builds production.")
	}
	for _, one := range own {
		releases = append(releases, "Release: "+one)
	}
	if p.meta == nil && p.several {
		return []string{"No source pair here pushes to this repository, so nothing delivers these services yet. Run git-push-setup for the pair built from it, then call the launch again."}
	}
	if p.family() == topology.BuildIntegrationActions {
		if moved := p.delivery().moved(p.state); moved != "" {
			return []string{moved + " Release nothing before that."}
		}
		block := "prodCd.steps"
		if p.several {
			block = "the steps of this repository's block (prodCd, or one of prodCd.otherRepositories)"
		}
		return append([]string{
			"Wire the actions track NOW — follow " + block + " in their order: secret.command conveys the staged " + ops.LaunchTokenKey(p.launch.LaunchID) + " secret to the GitHub repo secret (no value is pasted), and the workflow file is committed and pushed.",
		}, releases...)
	}
	h := pipelineHostsOf(p.state)
	var steps []string
	if known := len(h.ready) + len(h.unread) + len(h.declined); len(h.missing) > 0 || known == 0 {
		on := "each production runtime"
		if known > 0 {
			on = strings.Join(h.missing, ", ")
		}
		if p.family() == topology.BuildIntegrationWebhook {
			steps = append(steps, "Configure the dashboard TAG integration on "+on+" (see blockers: deep-link + recommended repositoryFullName/eventType/tagRegex).")
		} else {
			steps = append(steps, "No delivery family is declared (the build-integration recommendation was skipped) — ASK THE USER which production delivery to wire on "+on+": GitHub Actions (agent-drivable: repo secret + tag-triggered workflow file) or the dashboard TAG integration (GUI, no repo secret). Then wire it and release.")
		}
	}
	if len(h.unread) > 0 {
		steps = append(steps, "Whether "+strings.Join(h.unread, ", ")+" has a dashboard TAG integration could not be read: read it first, as its blocker says, and configure one only if it has none.")
	}
	if len(h.declined) > 0 {
		steps = append(steps, "The pipeline of "+strings.Join(h.declined, ", ")+" was declined (skipPipelineSetup), so no tag deploys it until the user has one configured.")
		if len(h.missing)+len(h.unread)+len(h.ready) == 0 {
			return steps
		}
	}
	return append(steps, releases...)
}

// orderOfOperations leads the answer of a launch whose delivery is not wired
// yet, "" when nothing is left to wire.
func orderOfOperations(stateDir string, state *launchState) string {
	view, family := dashboardView(stateDir, state)
	var wire []string
	if family == topology.BuildIntegrationActions || slices.ContainsFunc(launchParts(stateDir, state), func(p launchPart) bool { return p.family() == topology.BuildIntegrationActions }) {
		wire = append(wire, "wire the actions track (prodCd block: staged-secret conveyance + workflow file)")
	}
	if family != topology.BuildIntegrationActions {
		h := pipelineHostsOf(view)
		if len(h.missing) > 0 {
			wire = append(wire, "configure the pipeline (or explicitly skip it)")
		}
		if len(h.unread) > 0 {
			wire = append(wire, "find out whether the pipeline that could not be read is configured (see blockers)")
		}
	}
	if len(wire) == 0 {
		return ""
	}
	return "ORDER OF OPERATIONS: production is EMPTY until the first release — " + strings.Join(wire, ", ") + ", push the first release tag, and watch it reach the production runtimes (prod-ops) BEFORE closing the launch window. The confirm-production step below applies AFTER production is verified working.\n\n"
}

// closedGuidance is the answer of a launch whose window is closed: its first
// release and its staged token are behind it.
func closedGuidance(stateDir string, state *launchState) string {
	parts := launchParts(stateDir, state)
	releases, byHand := make([]string, 0, len(parts)), make([]string, 0, len(parts))
	for _, part := range parts {
		byHand = append(byHand, part.ownTags()...)
		if host := part.state.TargetServiceHostname; host != "" && !part.onlyOwnTags() {
			releases = append(releases, fmt.Sprintf("zerops_workflow action=\"release\" service=%q", host))
		}
	}
	guidance := "The launch window is closed: " + fmt.Sprintf("%q", state.TargetProjectName) + " was confirmed and its staged token is deleted. A person manages production in the Zerops app."
	if len(releases) > 0 {
		guidance += " Later releases go out by tag: " + strings.Join(releases, " and ") + ". A tag deploys a service only once its delivery is wired: blockers name what is missing."
	}
	if len(byHand) > 0 {
		guidance += " A later release: " + strings.Join(byHand, " A later release: ")
	}
	return guidance
}
