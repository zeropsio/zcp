package tools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"time"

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
	// http: the part serves HTTP, so its readiness is wired to an HTTP port
	// of stage's. A run reads it, dynamic and stage's ports from the part's
	// own setup (own).
	http bool
	// containers is how many the setup's containers note gives the preview, 0
	// until its setup was read (own).
	containers int
	// main is the main of the part's repository the run builds against: the
	// one the take named for a part the change touches, its repository's at
	// the take for a caller.
	main string
}

// previewPrepared is a build's part set as the run reads it, and what it
// was read from (previewValues), kept for the take to read it again only where
// a main moved.
type previewPrepared struct {
	bindings []previewBinding
	values   *previewValues
	// all is every part of the application the set was chosen from, asked
	// what says which of them the change changes, and mains each uncovered
	// repository's main as the read named it.
	all   []hq.PreviewPart
	asked ops.Affecting
	mains map[string]string
	// unwired says, a line each, which parts the build goes on without
	// reading, and why (previewAppParts, previewValues.affected).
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
// recorded it, else the change's affected parts (docs/spec-mate.md §2.8e What
// a change affects) out of every part of the application, each with its setup,
// its role and the parts it calls, read where each part's copy runs at the
// mains the state names now.
func preparePreviewBindings(ctx context.Context, d devGitDeps, hqc hq.Client, work previewWork, metas []*workflow.ServiceMeta) (previewPrepared, error) {
	build, read := work.build, work.read()
	prepared := previewPrepared{values: newPreviewValues(d, work.app, metas), asked: ops.Affecting{Stated: build.Selection}, mains: map[string]string{}}
	var parts []hq.PreviewPart
	mains := map[string]string{}
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return previewPrepared{}, fmt.Errorf("read services: %w", err)
	}
	var added map[string]*platform.ServiceStack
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
		// Every part the take recorded stays: each has one result, and a
		// part whose main's preview is gone fails the read.
		if added, _, err = previewStandIns(ctx, d, work.app, parts, metas, services, build.Repos); err != nil {
			return previewPrepared{}, fmt.Errorf("read the parts this change adds: %w", err)
		}
	} else {
		all, unwired, err := previewAppParts(ctx, hqc, work.app, build, read, metas, prepared.mains)
		prepared.unwired = unwired
		if err != nil {
			return previewPrepared{}, fmt.Errorf("confirm the complete Preview part set: %w", err)
		}
		heads := previewQueuedRepos(read, build)
		var unbuilt map[string]bool
		if added, unbuilt, err = previewStandIns(ctx, d, work.app, all, metas, services, heads); err != nil {
			return previewPrepared{}, fmt.Errorf("read the parts this change adds: %w", err)
		}
		in := ops.Affecting{Stated: build.Selection}
		for _, r := range heads {
			in.Touched = append(in.Touched, r.Repo)
		}
		for _, part := range all {
			if added[part.Part] != nil {
				in.Added = append(in.Added, hq.PartRef{Repo: part.Repo, Part: part.Part})
			}
		}
		prepared.asked, prepared.all = in, nil
		for _, part := range all {
			ref := hq.PartRef{Repo: part.Repo, Part: part.Part}
			elsewhere, out := unbuilt[part.Part]
			switch {
			case elsewhere:
				prepared.unwired = append(prepared.unwired, fmt.Sprintf("part %s of repository %s points at nothing in this build: another Draft adds it, and it runs no preview yet", part.Part, part.Repo))
				continue
			case out && !in.Changed(ref):
				prepared.unwired = append(prepared.unwired, fmt.Sprintf("part %s of repository %s points at nothing in this build: its pool runs and no stage of it does", part.Part, part.Repo))
				continue
			}
			prepared.all = append(prepared.all, part)
		}
		all = prepared.all
		var unread []string
		parts, unread, err = prepared.values.affected(ctx, all, heads, in, func(repo string) string { return prepared.mains[repo] })
		prepared.unwired = append(prepared.unwired, unread...)
		if err != nil {
			return previewPrepared{}, fmt.Errorf("read which parts the change affects: %w", err)
		}
	}
	bindings, err := previewBindings(parts, metas, work.app, mains, read, services, added)
	if err != nil {
		return previewPrepared{}, fmt.Errorf("read the parts' main previews: %w", err)
	}
	slices.SortFunc(bindings, func(a, b previewBinding) int {
		return cmp.Or(cmp.Compare(a.part.Repo, b.part.Repo), cmp.Compare(a.part.Part, b.part.Part))
	})
	prepared.bindings = bindings
	return prepared, nil
}

// recall is the prepared part set read again at the mains repos names: each
// part's role and calls as the values there give them. A part the set no
// longer holds stays a caller, so the take keeps the set it prepared.
func (p previewPrepared) recall(ctx context.Context, parts []hq.PreviewPart, repos []hq.BuildRepo) ([]hq.PreviewPart, error) {
	// The lines of parts left unread were said when the set was prepared.
	affected, _, err := p.values.affected(ctx, p.all, repos, p.asked, func(repo string) string { return p.mains[repo] })
	if err != nil {
		return nil, err
	}
	out := slices.Clone(parts)
	for i := range out {
		out[i].Role, out[i].Calls = topology.PreviewCaller, nil
		if j := slices.IndexFunc(affected, func(a hq.PreviewPart) bool { return a.Repo == out[i].Repo && a.Part == out[i].Part }); j >= 0 {
			out[i].Role, out[i].Calls = affected[j].Role, affected[j].Calls
		}
	}
	return out, nil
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

// previewAppParts is every part of each repository of the application, with
// its setup: those the build covers, and those of every other repository HQ
// holds a main of, whose main mains takes. A repository HQ holds no main of
// has no main to read or deploy a part from, and one whose parts' stage
// records cannot be read points at nothing: the build goes on without it, and
// unwired says so in a line naming its parts. Only a state that could not be
// read, or a covered repository's records, hold the build.
func previewAppParts(ctx context.Context, hqc hq.Client, app string, build hq.PreviewBuild, read hq.MateRead, metas []*workflow.ServiceMeta, mains map[string]string) (all []hq.PreviewPart, unwired []string, err error) {
	repos := map[string]bool{}
	for _, meta := range metas {
		if meta != nil && meta.HQ != nil && meta.HQ.AppID == app && hasPreviewBuilds(meta.HQ.Repo) {
			repos[meta.HQ.Repo] = true
		}
	}
	for _, r := range build.Repos {
		repos[r.Repo] = true
	}
	var tier *workflow.MateTier
	for _, repo := range slices.Sorted(maps.Keys(repos)) {
		if _, covered := build.In(repo); !covered {
			row, err := read.Repo(repo)
			if err != nil {
				return nil, nil, fmt.Errorf("read the main of %s: %w", repo, err)
			}
			if row == nil || row.MainHead == nil {
				unwired = append(unwired, previewUnwiredLine(repo, reviewStages(metas, app, repo), row == nil))
				continue
			}
			mains[repo] = *row.MainHead
		}
		parts, err := previewRepoParts(ctx, hqc, app, repo, metas, hq.PreviewPart{Repo: repo}, &tier)
		if _, covered := build.In(repo); err != nil && !covered {
			// Another repository's parts, between its merge and its
			// stand-up, point at nothing: they never hold this build.
			unwired = append(unwired, fmt.Sprintf("parts %s of repository %s are not wired as callers: %v",
				cmp.Or(strings.Join(stageNames(reviewStages(metas, app, repo)), ", "), "(none recorded)"), repo, err))
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		all = append(all, parts...)
	}
	return all, unwired, nil
}

// stageNames is each stage's hostname.
func stageNames(stages []topology.StageRef) []string {
	names := make([]string, 0, len(stages))
	for _, stage := range stages {
		names = append(names, stage.Hostname)
	}
	return names
}

// previewUnwiredLine is the one line a build that goes on without reading
// repo's parts says: which parts, and that HQ holds no main of repo
// (absent: HQ does not know repo at all).
func previewUnwiredLine(repo string, stages []topology.StageRef, absent bool) string {
	names := stageNames(stages)
	why := "HQ holds no main of it yet"
	if absent {
		why = "HQ does not know that repository"
	}
	return fmt.Sprintf("parts %s of repository %s are not wired as callers: %s, so no main of theirs could call this change's parts", cmp.Or(strings.Join(names, ", "), "(none recorded)"), repo, why)
}

// previewStandIns reads each part of parts whose stage the project does not
// run while its pool does (docs/spec-mate.md §2.8b B-10). One the change
// adds — a setup of its pair on its repository's head in heads and not on main
// (its stage setup, or its pool's beside a stage setup main holds) — gets
// its main's preview's stand-in in added (previewAddedStage); unbuilt names
// every other, true for one another Draft adds. The build's part set decides
// what each means: a prepare leaves such a part out unless the change
// changes it, and a taken build keeps every part it recorded.
func previewStandIns(ctx context.Context, d devGitDeps, app string, parts []hq.PreviewPart, metas []*workflow.ServiceMeta, services []platform.ServiceStack, heads []hq.BuildRepo) (added map[string]*platform.ServiceStack, unbuilt map[string]bool, err error) {
	added, unbuilt = map[string]*platform.ServiceStack{}, map[string]bool{}
	for _, part := range parts {
		if _, stageErr := ops.FindService(services, part.Part); stageErr == nil {
			continue
		}
		poolName := reviewPoolForStage(metas, app, part.Repo, part.Part)
		dev, poolErr := ops.FindService(services, poolName)
		if poolErr != nil {
			continue
		}
		at, _ := repoOf(heads, part.Repo)
		stage, elsewhere, err := previewAddedStage(ctx, d, app, at, part, dev, poolSetupOf(metas, poolName))
		switch {
		case err != nil:
			return nil, nil, err
		case stage != nil:
			added[part.Part] = stage
		default:
			unbuilt[part.Part] = elsewhere
		}
	}
	return added, unbuilt, nil
}

// previewBindings reads each part's main's preview among the project's
// services. A caller is built against its repository's main as the state
// names it now; a part the change touches against the main of its
// repository the take names (mains, empty before the take). A part the
// change adds has no main's preview yet: added stands in for it
// (previewStandIns).
func previewBindings(parts []hq.PreviewPart, metas []*workflow.ServiceMeta, app string, mains map[string]string, read hq.MateRead, services []platform.ServiceStack, added map[string]*platform.ServiceStack) ([]previewBinding, error) {
	bindings := make([]previewBinding, 0, len(parts))
	for _, part := range parts {
		stage, err := ops.FindService(services, part.Part)
		if standIn := added[part.Part]; err != nil && standIn != nil {
			stage, err = standIn, nil
		}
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

// own is b with its kind, its ports and its containers read from its setup in body, the
// zerops.yaml its copy runs, never from its main's preview, which can be of
// another kind: a change turns a static site into a worker. A setup that names
// no run.base runs its main's preview's; a body without the setup leaves b as
// it is, and the part fails at its submit.
func (b previewBinding) own(body string) previewBinding {
	doc, err := ops.ParseZeropsYmlContent([]byte(body), "")
	if err != nil || doc == nil {
		return b
	}
	found := doc.FindEntry(b.part.Setup)
	if found == nil {
		return b
	}
	stage := *b.stage
	runsOn := cmp.Or(strings.TrimSpace(found.Run.Base), stage.ServiceStackTypeInfo.ServiceStackTypeVersionName)
	stage.Ports, b.stage = ops.SetupPorts(*found, runsOn), &stage
	b.dynamic = !ops.IsImplicitWebServerType(runsOn)
	b.containers = ops.PreviewContainers(body, b.part.Setup)
	b.http = slices.ContainsFunc(stage.Ports, ops.IsHTTPPort)
	return b
}

// previewAddedStage is the main's preview of part, a part of pool whose stage
// the project does not run, as the change adds it (docs/spec-mate.md §2.8b
// B-10): a setup of its pair is on the change's head in its repository (at)
// and not on main. It stands in by what the plan recorded for the part, never the
// recipe repository's tiers, which may carry none of it: typed by the
// setup's run.base, serving on its run.ports — a static, nginx or PHP
// runtime on the platform's port 80 first, whatever it declares — opened to
// the internet as its pool is. A stage setup main holds already — the
// person's own, in a repository whose code came in from elsewhere — is the
// part the change adds as well when main lacks the pool's setup (poolSetup)
// and the head holds it: the Draft adds the pair, and the stage is born with
// its merge; a head lacking the pool's setup then adds nothing and stands in
// for nothing. elsewhere: neither main nor the head holds the setup — another
// Draft adds the part, and this build has none of it. nil for a pair main
// holds, or a head or main the build does not name: a main's preview the
// project lacks.
func previewAddedStage(ctx context.Context, d devGitDeps, app string, at hq.BuildRepo, part hq.PreviewPart, pool *platform.ServiceStack, poolSetup string) (stage *platform.ServiceStack, elsewhere bool, err error) {
	if at.Head == "" || at.Main == "" {
		return nil, false, nil
	}
	hqc, err := hq.Open(d.httpClient, hqIdentity(d.rt))
	if err != nil {
		return nil, false, err
	}
	scratch, err := hqc.OpenScratch(ctx, app, at.Repo)
	if err != nil {
		return nil, false, err
	}
	defer scratch.Close()
	if err := scratch.FetchCommits(ctx, at.Main, at.Head); err != nil {
		return nil, false, fmt.Errorf("read %s at %s and %s: %w", at.Repo, shortCommit(at.Main), shortCommit(at.Head), err)
	}
	// docAt is the zerops file at commit; unparsed when it holds one that
	// does not parse.
	docAt := func(commit string) (doc *ops.ZeropsYmlDoc, unparsed, err error) {
		files, err := readSetupFiles(ctx, scratch, commit)
		if err != nil || files.zeropsYaml == "" {
			return nil, nil, err
		}
		doc, perr := ops.ParseZeropsYmlContent([]byte(files.zeropsYaml), "")
		if perr != nil {
			return nil, fmt.Errorf("read %s at %s: %w", at.Repo, shortCommit(commit), perr), nil
		}
		return doc, nil, nil
	}
	entryOf := func(doc *ops.ZeropsYmlDoc, name string) *ops.ZeropsYmlEntry {
		if doc == nil || name == "" {
			return nil
		}
		return doc.FindEntry(name)
	}
	// A main whose zerops file does not parse holds no setup: the change
	// that repairs it (B-10, the agent's fix on the Draft) adds the pair.
	mainDoc, _, err := docAt(at.Main)
	if err != nil {
		return nil, false, err
	}
	headDoc, unparsed, err := docAt(at.Head)
	if err != nil {
		return nil, false, err
	}
	onMain := entryOf(mainDoc, part.Setup) != nil
	if onMain && poolSetup == "" {
		return nil, false, nil
	}
	if onMain {
		// A head without the pool's setup adds no pair: the read fails on
		// the missing main's preview, never a build that leaves the part out.
		poolOnHead := entryOf(headDoc, poolSetup)
		if unparsed != nil || poolOnHead == nil {
			return nil, false, unparsed
		}
		// A pool setup main holds as the head does is main's pair; one the
		// head rewrites (a pool main cannot run, which the Draft repairs) is
		// the change's, whose stage is born with its merge.
		if poolOnMain := entryOf(mainDoc, poolSetup); poolOnMain != nil && reflect.DeepEqual(*poolOnMain, *poolOnHead) {
			return nil, false, nil
		}
	}
	setupAt := func(_, name string) (setup ops.ZeropsYmlEntry, held bool, err error) {
		if unparsed != nil {
			return setup, false, unparsed
		}
		if entry := entryOf(headDoc, name); entry != nil {
			return *entry, true, nil
		}
		return setup, false, nil
	}
	setup, onHead, err := setupAt(at.Head, part.Setup)
	if err != nil || !onHead {
		return nil, err == nil, err
	}
	if strings.TrimSpace(setup.Run.Base) == "" {
		return nil, false, fmt.Errorf("the setup %q the change adds for %s names no run.base, so nothing types its preview", part.Setup, part.Part)
	}
	stage = &platform.ServiceStack{Name: part.Part, SubdomainAccess: pool.SubdomainAccess,
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: setup.Run.Base}, Ports: ops.SetupPorts(setup, setup.Run.Base)}
	return stage, false, nil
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
			if previewTakeRefusal(err) != takeBuildTaken { // an earlier run's Take: the next wake resumes it
				work.tookOnce()
			}
			return hq.PreviewBuildReceipt{}, fmt.Errorf("take Preview build: %w", err)
		default:
			// HQ may have recorded the Take, so later builds can take their turn.
			work.tookOnce()
			return previewTakeAgain(ctx, hqc, work, *take, err)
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
	return previewTakeRefusal(err) == takeMainMoved
}

// HQ's reasons for refusing a Take (zeropsio/mate-hq:spec/changes.md).
const (
	takeBuildTaken    = "build_taken"
	takeMainMoved     = "main_moved"
	takeRevisionMoved = "revision_moved"
	takeMateGone      = "mate_gone"
)

// previewTakeRefusal is the reason of HQ's 409 to a Take, "" for any other answer.
func previewTakeRefusal(err error) string {
	var refused *hq.RefusedError
	if errors.As(err, &refused) && refused.Status == http.StatusConflict {
		return refused.Reason
	}
	return ""
}

// errTakeUnrecorded ends an attempt whose Take HQ did not record after all.
var errTakeUnrecorded = errors.New("HQ did not record this Preview take")

// previewTakeAgain follows a sent Take that HQ did not answer. It sends the
// same Take again until HQ's state shows the build taken: HQ keeps one Take
// of a build, so its refusal of the second tells what became of the first.
// Once its tries are spent, each wake on which HQ still lists the build queued
// sends the Take once more.
func previewTakeAgain(ctx context.Context, hqc hq.Client, work *previewWork, take hq.PreviewBuildTake, lost error) (hq.PreviewBuildReceipt, error) {
	var none hq.PreviewBuildReceipt
	again, err := work.takeAlarm(ctx, lost)
	owed, woken := true, false
	for err == nil {
		queued := false
		if builds, unread := work.read().PreviewBuilds(); unread == nil {
			current := previewBuildOn(builds, work.build.ID)
			if current != nil && current.State == hq.PreviewBuildBuilding && current.TakeID != "" {
				if !slices.Equal(current.Repos, take.Repos) || len(take.Parts) == 0 {
					return none, errTakeUnrecorded
				}
				return hq.PreviewBuildReceipt{BuildID: work.build.ID, TakeID: current.TakeID, State: current.State}, nil
			}
			queued = current != nil && current.SameHeads(work.build) && previewAdmission(*current) == previewTake
		}
		if resend := owed && again == nil && woken && queued; !resend {
			select {
			case <-ctx.Done():
				return none, fmt.Errorf("follow the unanswered Preview take: %w", ctx.Err())
			case _, open := <-work.changed:
				if !open {
					return none, errors.New("follow the unanswered Preview take: the Preview state watch ended")
				}
				woken = true
				continue
			case <-again:
			}
		}
		woken = false
		receipt, sent := hqc.TakePreviewBuild(ctx, work.build.ID, take)
		if sent == nil && previewTakeMatches(work.build.ID, take, receipt) {
			return receipt, nil
		}
		switch reason := previewTakeRefusal(sent); {
		case reason == takeBuildTaken: // HQ recorded the first one: its state brings the take's ID
			again, owed = nil, false
		case reason == previewBuildEndedReason:
			return none, nil
		case reason == takeMainMoved:
			return none, fmt.Errorf("%w: %w", errTakeUnrecorded, sent)
		case reason == takeRevisionMoved, reason == takeMateGone:
			return none, fmt.Errorf("take Preview build: %w", sent)
		case platform.ClassOf(sent) == platform.ClassRefused:
			work.logLines([]string{fmt.Sprintf("HQ refused the Take sent again, so the build waits until HQ's state shows it taken or ended: %v", sent)})
			again, owed = nil, false
		default:
			again, err = work.takeAlarm(ctx, sent)
		}
	}
	return none, fmt.Errorf("follow the unanswered Preview take: %w", err)
}

// takeAlarm rings when an unanswered Take is to be sent again. Once its tries
// are spent it says so and answers no alarm.
func (w *previewWork) takeAlarm(ctx context.Context, lost error) (alarm <-chan struct{}, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	delay := reviewRetryDelay(w.waits.take)
	w.waits.take++
	if delay == 0 || w.waits.retryAt == nil {
		w.logLines([]string{fmt.Sprintf("HQ answered none of %d Takes, so zcp sends the next one when HQ answers again: %v", w.waits.take, lost)})
		return alarm, nil
	}
	return w.waits.retryAt(ctx, time.Now().Add(delay))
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
	// retryAt rings at the time; nil on a run with no retry clock.
	retryAt         func(context.Context, time.Time) (<-chan struct{}, error)
	stage, hq, take int
}

// until sleeps to at.
func (w *previewWaits) until(ctx context.Context, at time.Time) error {
	ready, err := w.retryAt(ctx, at)
	if err != nil {
		return err
	}
	return previewChanged(ctx, ready)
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
