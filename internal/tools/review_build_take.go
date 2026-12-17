package tools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/inventory"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// previewBinding is one part of a build's part set and what the run reads of
// it: the part's main's preview (its type and ports), its pool, and the main
// of its repository the part's preview is built against.
type previewBinding struct {
	part    hq.PreviewPart
	stage   *platform.ServiceStack
	pool    string
	dynamic bool
	// http: the part's main's preview serves HTTP, so its candidate must
	// too (its readiness is wired to an HTTP port); a candidate whose own
	// setup declares one serves HTTP whatever main's preview serves.
	http bool
	// main is the main of the part's repository the run builds against: the
	// one the take named for a part the change touches, its repository's at
	// the take for a caller.
	main string
}

// previewPrepared is a build's part set as the run reads it, and the
// declarations its calls were read from (previewDeclarations), kept for the
// take to read them again only where a main moved.
type previewPrepared struct {
	bindings     []previewBinding
	declarations *previewDeclarations
	// unwired says, a line each, which repository's parts the build goes
	// on without wiring as callers, and why (previewCallers).
	unwired []string
}

func preparePreviewBuild(ctx context.Context, d devGitDeps, hqc hq.Client, work previewWork) (previewPrepared, error) {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return previewPrepared{}, fmt.Errorf("read the stage records: %w", err)
	}
	return preparePreviewBindings(ctx, d, hqc, work, metas)
}

// preparePreviewBindings is a build's part set: a taken build's as HQ
// recorded it, else every part of each of its repositories and every caller
// of one (docs/spec-mate.md §2.8e What a change touches), each with its setup
// and the parts it calls, read from the declarations it is deployed from at
// the mains the state names now.
func preparePreviewBindings(ctx context.Context, d devGitDeps, hqc hq.Client, work previewWork, metas []*workflow.ServiceMeta) (previewPrepared, error) {
	build, read := work.build, work.read()
	prepared := previewPrepared{declarations: newPreviewDeclarations(d, work.app, metas)}
	var parts []hq.PreviewPart
	mains := map[string]string{}
	if build.State == hq.PreviewBuildBuilding {
		if len(build.Parts) == 0 {
			return previewPrepared{}, fmt.Errorf("confirm the complete Preview part set: the taken part set is missing")
		}
		for _, part := range build.Parts {
			parts = append(parts, part.PreviewPart)
		}
		for _, r := range build.Repos {
			mains[r.Repo] = r.Main
		}
	} else {
		var tier *workflow.MateTier
		for _, r := range build.Repos {
			changed, err := previewRepoParts(ctx, hqc, work.app, r.Repo, metas, hq.PreviewPart{Repo: r.Repo, Role: topology.PreviewChanged}, &tier)
			if err != nil {
				return previewPrepared{}, fmt.Errorf("confirm the complete Preview part set: %w", err)
			}
			parts = append(parts, changed...)
		}
		callers, unwired, err := previewCallers(ctx, prepared.declarations, hqc, work.app, build, read, metas, parts, &tier)
		prepared.unwired = unwired
		if err != nil {
			return previewPrepared{}, fmt.Errorf("read the parts that call this change's: %w", err)
		}
		parts = append(parts, callers...)
		source := previewPartSource(previewQueuedRepos(read, build), func(repo string) string { return previewMain(read, repo) })
		if parts, err = prepared.declarations.calls(ctx, parts, source); err != nil {
			return previewPrepared{}, fmt.Errorf("read which parts each part calls: %w", err)
		}
	}
	bindings, err := previewBindings(ctx, d, parts, metas, work.app, mains, read)
	if err != nil {
		return previewPrepared{}, fmt.Errorf("read the parts' main previews: %w", err)
	}
	slices.SortFunc(bindings, func(a, b previewBinding) int {
		return cmp.Or(cmp.Compare(a.part.Repo, b.part.Repo), cmp.Compare(a.part.Part, b.part.Part))
	})
	prepared.bindings = bindings
	return prepared, nil
}

// previewQueuedRepos is each repository of build with its queued head and
// the main read names for it now, "" where it names none.
func previewQueuedRepos(read hq.MateRead, build hq.PreviewBuild) []hq.BuildRepo {
	repos := make([]hq.BuildRepo, len(build.Repos))
	for i, r := range build.Repos {
		repos[i] = hq.BuildRepo{Repo: r.Repo, Head: r.Head, Main: previewMain(read, r.Repo)}
	}
	return repos
}

// previewRepoParts is every part of repo the Mate's pairs record, with its
// setup: its recorded one, else the one the Mate tier names (read once into
// tier). like gives each part's repository and role.
func previewRepoParts(ctx context.Context, hqc hq.Client, app, repo string, metas []*workflow.ServiceMeta, like hq.PreviewPart, tier **workflow.MateTier) ([]hq.PreviewPart, error) {
	stages := reviewStages(metas, app, repo)
	if *tier == nil {
		read, err := readStageTier(ctx, hqc, app, metas)
		if err != nil {
			return nil, err
		}
		*tier = &read
	}
	for _, pair := range (*tier).Pairs {
		if pair.RepoName != repo {
			continue
		}
		for _, stage := range pair.Stages {
			if !slices.ContainsFunc(stages, func(recorded topology.StageRef) bool { return recorded.Hostname == stage.Hostname }) {
				return nil, fmt.Errorf("the stage record for %s has not been written", stage.Hostname)
			}
		}
	}
	if err := reviewStageSetups(stages, **tier, repo); err != nil {
		return nil, err
	}
	parts := make([]hq.PreviewPart, 0, len(stages))
	for _, stage := range stages {
		part := like
		part.Part, part.Setup = stage.Hostname, stage.SetupName
		parts = append(parts, part)
	}
	return parts, nil
}

// previewCallers is every part of a repository of the application build
// does not cover whose declaration on its repository's main names, in
// siblingEnv or siblingPreviewEnv, the pool of a part in changed: a direct
// caller only. A repository HQ holds no main of has no main to deploy a
// caller from, so it calls nothing the build could wire: the build goes on
// without it, and unwired says so in a line naming its parts. Only a state
// that could not be read holds the build.
func previewCallers(ctx context.Context, declarations *previewDeclarations, hqc hq.Client, app string, build hq.PreviewBuild, read hq.MateRead, metas []*workflow.ServiceMeta, changed []hq.PreviewPart, tier **workflow.MateTier) (callers []hq.PreviewPart, unwired []string, err error) {
	touched := make(map[string]bool)
	for _, part := range changed {
		if pool := reviewPoolForStage(metas, app, part.Repo, part.Part); pool != "" {
			touched[pool] = true
		}
	}
	if len(touched) == 0 {
		return nil, nil, nil
	}
	repos := map[string]bool{}
	for _, meta := range metas {
		if meta == nil || meta.HQ == nil || meta.HQ.AppID != app || !hasPreviewBuilds(meta.HQ.Repo) {
			continue
		}
		if _, covered := build.In(meta.HQ.Repo); !covered {
			repos[meta.HQ.Repo] = true
		}
	}
	for _, repo := range slices.Sorted(maps.Keys(repos)) {
		row, err := read.Repo(repo)
		if err != nil {
			return nil, nil, fmt.Errorf("read the main of %s: %w", repo, err)
		}
		if row == nil || row.MainHead == nil {
			unwired = append(unwired, previewUnwiredLine(repo, reviewStages(metas, app, repo), row == nil))
			continue
		}
		declaration, err := declarations.read(ctx, hq.BuildRepo{Repo: repo, Main: *row.MainHead})
		if err != nil {
			return nil, nil, fmt.Errorf("read the declaration of %s's main: %w", repo, err)
		}
		if !previewCalls(declaration, touched) {
			continue
		}
		parts, err := previewRepoParts(ctx, hqc, app, repo, metas, hq.PreviewPart{Repo: repo, Role: topology.PreviewCaller}, tier)
		if err != nil {
			return nil, nil, err
		}
		callers = append(callers, parts...)
	}
	return callers, unwired, nil
}

// previewUnwiredLine is the one line a build that goes on without wiring
// repo's parts says: which parts, and that HQ holds no main of repo
// (absent: HQ does not know repo at all).
func previewUnwiredLine(repo string, stages []topology.StageRef, absent bool) string {
	names := make([]string, 0, len(stages))
	for _, stage := range stages {
		names = append(names, stage.Hostname)
	}
	why := "HQ holds no main of it yet"
	if absent {
		why = "HQ does not know that repository"
	}
	return fmt.Sprintf("parts %s of repository %s are not wired as callers: %s, so no main of theirs could call this change's parts", cmp.Or(strings.Join(names, ", "), "(none recorded)"), repo, why)
}

// previewCalls reports whether a repository's declaration names one of
// pools in siblingEnv or siblingPreviewEnv. A declaration that does not parse
// names none.
func previewCalls(declaration string, pools map[string]bool) bool {
	for _, pool := range declaredPools(declaration) {
		if pools[pool] {
			return true
		}
	}
	return false
}

// declaredPools are the pools a repository's declaration names in siblingEnv
// or siblingPreviewEnv, sorted; none for one that does not parse.
func declaredPools(declaration string) []string {
	parsed, err := devsup.ParseDeclaration([]byte(declaration))
	if err != nil {
		return nil
	}
	var pools []string
	for _, wiring := range []map[string]string{parsed.SiblingEnv, parsed.SiblingPreviewEnv} {
		for _, pool := range wiring {
			if !slices.Contains(pools, pool) {
				pools = append(pools, pool)
			}
		}
	}
	slices.Sort(pools)
	return pools
}

// previewDeclarations reads the declaration each part of a build is deployed
// from — a part the change touches from its repository's head merged onto
// that repository's main, a caller from its repository's main — once per
// repository and commits, for what each part calls (docs/spec-mate.md
// §2.8a.6, the part set's calls).
type previewDeclarations struct {
	d     devGitDeps
	app   string
	cache map[hq.BuildRepo]string
	// pools names each pool's part, every repository's of the application,
	// as the run's wiring names them.
	pools map[string]string
}

func newPreviewDeclarations(d devGitDeps, app string, metas []*workflow.ServiceMeta) *previewDeclarations {
	return &previewDeclarations{d: d, app: app, cache: map[hq.BuildRepo]string{}, pools: previewPools(metas, app)}
}

// previewPools names each dev pool of app's pairs by its part: the hostname
// of its first stage, the part's main's preview.
func previewPools(metas []*workflow.ServiceMeta, app string) map[string]string {
	pools := map[string]string{}
	for _, meta := range metas {
		if meta.DevIsPool() && meta.HQ != nil && meta.HQ.AppID == app && len(meta.Stages) > 0 {
			pools[meta.Hostname] = meta.Stages[0].Hostname
		}
	}
	return pools
}

// read is the declaration of r's repository at r.Main, with r.Head merged
// onto it when r names a head. A head that does not merge, or a tree with no
// Zerops configuration, names no pool: the run fails its parts with that
// reason, so the take goes on.
func (p *previewDeclarations) read(ctx context.Context, r hq.BuildRepo) (string, error) {
	if declaration, ok := p.cache[r]; ok {
		return declaration, nil
	}
	source := ops.NewHQDeploySource(p.d.httpClient, hqIdentity(p.d.rt))
	if r.Head != "" {
		source = ops.NewHQPreviewDeploySource(p.d.httpClient, hqIdentity(p.d.rt), r.Main, r.Head)
	}
	opened, err := source.Open(ctx, p.app+"/"+r.Repo, r.Main)
	var conflict *ops.MergeConflictError
	var unconfigured *ops.MissingDeployConfigError
	if errors.As(err, &conflict) || errors.As(err, &unconfigured) {
		p.cache[r] = ""
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("open %s: %w", r.Repo, err)
	}
	_ = opened.Archive.Close()
	p.cache[r] = opened.DevServersJSON
	return opened.DevServersJSON, nil
}

// calls is parts, each with the other parts of the set it calls: those whose
// pool the declaration it is deployed from names (source: its repository,
// head and main), in siblingEnv or siblingPreviewEnv. A declaration names
// pools, so only a part of a pool can be called: where no other part of the
// set has one, nothing is read.
func (p *previewDeclarations) calls(ctx context.Context, parts []hq.PreviewPart, source func(hq.PreviewPart) hq.BuildRepo) ([]hq.PreviewPart, error) {
	out := slices.Clone(parts)
	inSet, pooled := map[string]bool{}, map[string]bool{}
	for _, part := range parts {
		inSet[part.Part] = true
	}
	for _, part := range p.pools {
		pooled[part] = inSet[part]
	}
	for i := range out {
		out[i].Calls = nil
		callable := false
		for part, inIt := range pooled {
			callable = callable || (inIt && part != out[i].Part)
		}
		if !callable {
			continue
		}
		from := source(out[i])
		if from.Main == "" {
			return nil, fmt.Errorf("the main of %s is unknown", out[i].Repo)
		}
		declaration, err := p.read(ctx, from)
		if err != nil {
			return nil, err
		}
		for _, pool := range declaredPools(declaration) {
			if called := p.pools[pool]; called != "" && called != out[i].Part && inSet[called] && !slices.Contains(out[i].Calls, called) {
				out[i].Calls = append(out[i].Calls, called)
			}
		}
		slices.Sort(out[i].Calls)
	}
	return out, nil
}

// previewPartSource is where a part of build is deployed from: a part the
// change touches from its repository's entry in repos (its head and main),
// a caller from its repository's main as callerMain names it.
func previewPartSource(repos []hq.BuildRepo, callerMain func(repo string) string) func(hq.PreviewPart) hq.BuildRepo {
	return func(part hq.PreviewPart) hq.BuildRepo {
		if part.Role == topology.PreviewChanged {
			if i := slices.IndexFunc(repos, func(r hq.BuildRepo) bool { return r.Repo == part.Repo }); i >= 0 {
				return repos[i]
			}
		}
		return hq.BuildRepo{Repo: part.Repo, Main: callerMain(part.Repo)}
	}
}

// previewBindings reads each part's main's preview. A caller is built
// against its repository's main as the state names it now; a part the change
// touches against the main of its repository the take names (mains, empty
// before the take).
func previewBindings(ctx context.Context, d devGitDeps, parts []hq.PreviewPart, metas []*workflow.ServiceMeta, app string, mains map[string]string, read hq.MateRead) ([]previewBinding, error) {
	bindings := make([]previewBinding, 0, len(parts))
	if len(parts) == 0 {
		return bindings, nil
	}
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("read services: %w", err)
	}
	for _, part := range parts {
		stage, err := ops.FindService(services, part.Part)
		if err != nil {
			return nil, fmt.Errorf("find the main's preview %s: %w", part.Part, err)
		}
		binding := previewBinding{part: part, stage: stage, main: mains[part.Repo],
			pool:    reviewPoolForStage(metas, app, part.Repo, part.Part),
			dynamic: topology.RuntimeClassFor(stage.ServiceStackTypeInfo.ServiceStackTypeVersionName) == topology.RuntimeDynamic,
			http:    stage.SubdomainAccess || slices.ContainsFunc(stage.Ports, ops.IsHTTPPort)}
		if part.Role == topology.PreviewCaller {
			binding.main = previewMain(read, part.Repo)
			if binding.main == "" {
				return nil, fmt.Errorf("the main of %s is unknown", part.Repo)
			}
		}
		bindings = append(bindings, binding)
	}
	return bindings, nil
}

type previewVaultRevision struct {
	scope, id string
	at        time.Time
}

func previewSnapshot(services []hq.PreviewBuildService, vault []previewVaultRevision) *hq.PreviewBuildSnapshot {
	slices.SortFunc(services, func(a, b hq.PreviewBuildService) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(vault, func(a, b previewVaultRevision) int {
		if a.scope != b.scope {
			return strings.Compare(a.scope, b.scope)
		}
		return strings.Compare(a.id, b.id)
	})
	digest := sha256.New()
	for _, row := range vault {
		_, _ = fmt.Fprintf(digest, "%q %q %s\n", row.scope, row.id, row.at.UTC().Format(time.RFC3339Nano))
	}
	return &hq.PreviewBuildSnapshot{Services: services, VaultDigest: fmt.Sprintf("%x", digest.Sum(nil))}
}

func readPreviewSnapshot(ctx context.Context, d devGitDeps) (*hq.PreviewBuildSnapshot, error) {
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("read snapshot services: %w", err)
	}
	previews, err := ops.ReadPreviewServices(ctx, d.client, services)
	if err != nil {
		return nil, fmt.Errorf("read which services are previews: %w", err)
	}
	marked := ops.PreviewHostnames(previews)
	project, err := inventory.FetchProjectEnvs(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("read Shared vault revisions: %w", err)
	}
	var revisions []previewVaultRevision
	for _, row := range project {
		if !row.IsSystem() {
			revisions = append(revisions, previewVaultRevision{scope: d.rt.ProjectID, id: row.ID, at: row.LastUpdate})
		}
	}
	serviceFacts := make([]hq.PreviewBuildService, 0, len(services))
	for _, svc := range services {
		if svc.IsSystem() || marked[svc.Name] {
			continue
		}
		typ, version, _ := strings.Cut(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName, "@")
		serviceFacts = append(serviceFacts, hq.PreviewBuildService{Name: svc.Name, Type: typ, Version: version})
		// The Mate's own vault is private to it and the application cannot
		// use its values.
		if svc.ID == d.rt.ServiceID {
			continue
		}
		rows, err := ops.FetchServiceUserEnvs(ctx, d.client, svc.ID)
		if err != nil {
			return nil, fmt.Errorf("read service vault revisions: %w", err)
		}
		for _, row := range rows {
			revisions = append(revisions, previewVaultRevision{scope: svc.ID, id: row.ID, at: row.LastUpdate})
		}
	}
	return previewSnapshot(serviceFacts, revisions), nil
}

func previewMain(read hq.MateRead, repo string) string {
	if row, err := read.Repo(repo); err == nil && row != nil && row.MainHead != nil {
		return *row.MainHead
	}
	return ""
}

// previewStage is the commit HQ names for the repository's main's preview
// (hq.MateRepo.Stage), "" where it names none or the read lacks the repository.
func previewStage(read hq.MateRead, repo string) string {
	if row, err := read.Repo(repo); err == nil && row != nil {
		return row.Stage()
	}
	return ""
}

// Include build ID so a new build can build the same source again. A name is
// at most 40 characters, so it fits the platform's commit-deploy name length,
// and its marker keeps it from being mistaken for a Git commit in the stage
// envelope.
func previewCandidateName(buildID, main, head string) string {
	sum := sha256.Sum256([]byte(buildID + "\x00" + main + "\x00" + head))
	return fmt.Sprintf("preview %x", sum[:16])
}

// The observer rereads the queue and each repository's main on each
// permitted attempt; recall reads the part set's calls again for the mains
// the take names (nil: an empty part set, which calls nothing).
func previewTakeReceipt(ctx context.Context, hqc hq.Client, work *previewWork, take *hq.PreviewBuildTake, recall func(context.Context, []hq.BuildRepo) ([]hq.PreviewPart, error)) (hq.PreviewBuildReceipt, error) {
	for {
		if err := ctx.Err(); err != nil {
			return hq.PreviewBuildReceipt{}, fmt.Errorf("take Preview build: %w", err)
		}
		repos, err := previewQueuedMains(work)
		if err != nil {
			return hq.PreviewBuildReceipt{}, fmt.Errorf("confirm the Preview take: %w", err)
		}
		if repos == nil {
			return hq.PreviewBuildReceipt{}, nil
		}
		if recall != nil && !slices.Equal(repos, take.Repos) {
			parts, err := recall(ctx, repos)
			if err != nil {
				return hq.PreviewBuildReceipt{}, fmt.Errorf("read which parts each part calls: %w", err)
			}
			take.Parts = parts
		}
		take.Repos = repos
		receipt, err := hqc.TakePreviewBuild(ctx, work.build.ID, *take)
		switch {
		case err == nil && previewTakeMatches(work.build.ID, *take, receipt):
			work.tookOnce()
			return receipt, nil
		case previewTakeCanRetry(err):
			if err := work.waits.hqWait(ctx, err); err != nil {
				return hq.PreviewBuildReceipt{}, fmt.Errorf("retry Preview take: %w", err)
			}
		case platform.ClassOf(err) == platform.ClassRefused:
			work.tookOnce()
			return hq.PreviewBuildReceipt{}, fmt.Errorf("take Preview build: %w", err)
		default:
			// The request was sent. Later builds can take their turn while
			// this build waits for its own receipt in HQ's answer to the
			// Mate's state.
			work.tookOnce()
			return reconcilePreviewTake(ctx, work, *take)
		}
	}
}

// previewQueuedMains is each repository of the build with its queued head
// and its main as the state names it now; nil once the build is no longer
// queued at those heads.
func previewQueuedMains(work *previewWork) ([]hq.BuildRepo, error) {
	read := work.read()
	if read.Err() != nil {
		return nil, fmt.Errorf("the Preview queue is unavailable before Take. %s", read.Standing())
	}
	builds, err := read.PreviewBuilds()
	if err != nil {
		return nil, fmt.Errorf("read the Preview queue before Take: %w", err)
	}
	current := previewBuildOn(builds, work.build.ID)
	if current == nil || !current.SameHeads(work.build) || previewAdmission(*current) != previewTake {
		return nil, nil
	}
	repos := previewQueuedRepos(read, work.build)
	for _, r := range repos {
		if r.Main == "" {
			return nil, fmt.Errorf("the main of %s is unavailable before Take", r.Repo)
		}
	}
	return repos, nil
}

func previewTakeMatches(id string, take hq.PreviewBuildTake, receipt hq.PreviewBuildReceipt) bool {
	want := hq.PreviewBuildBuilding
	if len(take.Parts) == 0 {
		want = hq.PreviewBuildPassed
	}
	return receipt.BuildID == id && receipt.TakeID != "" && receipt.State == want
}

// A 503 from HQ and main_moved are issued before the write. A refused
// connection never delivered the request. Other lost replies are ambiguous.
func previewTakeCanRetry(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var unavailable *hq.UnavailableError
	if errors.As(err, &unavailable) {
		return unavailable.Err == nil
	}
	var refused *hq.RefusedError
	return errors.As(err, &refused) && refused.Status == http.StatusConflict && refused.Reason == "main_moved"
}

func reconcilePreviewTake(ctx context.Context, work *previewWork, take hq.PreviewBuildTake) (hq.PreviewBuildReceipt, error) {
	for {
		read := work.read()
		if builds, err := read.PreviewBuilds(); err == nil {
			current := previewBuildOn(builds, work.build.ID)
			if current != nil && slices.Equal(current.Repos, take.Repos) && current.State == hq.PreviewBuildBuilding && current.TakeID != "" && len(take.Parts) > 0 {
				return hq.PreviewBuildReceipt{BuildID: work.build.ID, TakeID: current.TakeID, State: current.State}, nil
			}
		}
		if err := previewChanged(ctx, work.changed); err != nil {
			return hq.PreviewBuildReceipt{}, fmt.Errorf("reconcile unanswered Preview take: %w", err)
		}
	}
}

func previewBuildOn(builds []hq.PreviewBuild, id string) *hq.PreviewBuild {
	for i := range builds {
		if builds[i].ID == id {
			return &builds[i]
		}
	}
	return nil
}

func previewChanged(ctx context.Context, changed <-chan struct{}) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("watch the Preview build: %w", ctx.Err())
	case _, open := <-changed:
		if !open {
			return fmt.Errorf("the Preview state watch ended")
		}
		return nil
	}
}

var errPreviewRetriesSpent = errors.New("preview build unavailable after its retries")

// previewWaits are a build's waits for what does not answer. Each has its own
// tries, so one outage never pays for the other.
type previewWaits struct {
	retryAt   func(context.Context, time.Time) error // nil on a run with no retry clock
	stage, hq int
}

// until sleeps to at.
func (w *previewWaits) until(ctx context.Context, at time.Time) error {
	return w.retryAt(ctx, at)
}

// hqWait waits out one try of an HQ that does not answer.
func (w *previewWaits) hqWait(ctx context.Context, cause error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("wait to retry Preview build: %w", err)
	}
	delay := reviewRetryDelay(w.hq)
	if delay == 0 || w.retryAt == nil {
		return fmt.Errorf("%w: %w", errPreviewRetriesSpent, cause)
	}
	w.hq++
	if err := w.until(ctx, time.Now().Add(delay)); err != nil {
		return fmt.Errorf("wait to retry Preview build: %w", err)
	}
	return nil
}

// Each Progress and Finish retry replays the same request on the observer's
// clock. HQ deduplicates it by take and sequence or terminal result.
func previewWrite(ctx context.Context, waits *previewWaits, send func() error) error {
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("write Preview build: %w", err)
		}
		err := send()
		if err == nil {
			return nil
		}
		if platform.ClassOf(err) != platform.ClassUnreachable {
			return fmt.Errorf("write Preview build: %w", err)
		}
		if err := waits.hqWait(ctx, err); err != nil {
			return fmt.Errorf("retry Preview write: %w", err)
		}
	}
}

// readStageTier reads the Mate tier whose rows reviewStageSetups fills an
// unrecorded stage setup from; an absent tier has no rows.
func readStageTier(ctx context.Context, hqc hq.Client, app string, metas []*workflow.ServiceMeta) (workflow.MateTier, error) {
	read, err := hqc.Once().RecipeTier(ctx, hq.RecipeTierMate)
	if err != nil {
		return workflow.MateTier{}, fmt.Errorf("read tier: %w", err)
	}
	switch read.State {
	case hq.RecipeAbsent:
		return workflow.MateTier{}, nil
	case hq.RecipePresent:
		tier, err := workflow.ParseMateTier(read.ImportYAML, hqc.Address(), app, metas...)
		if err != nil && !errors.Is(err, workflow.ErrMateTierNoPairs) {
			return workflow.MateTier{}, fmt.Errorf("read tier: %w", err)
		}
		return tier, nil
	default:
		return workflow.MateTier{}, fmt.Errorf("the Mate tier's standing is unknown")
	}
}
