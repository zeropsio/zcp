package tools

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/ops/inventory"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// discoverWithoutPreviews is the recipe pass's read of the Mate's project:
// ops.Discover's, with a change's previews passed by, so none is a part or a
// tier's service (docs/spec-mate.md §2.8e). A mark that cannot be read is the
// error.
func discoverWithoutPreviews(ctx context.Context, client platform.Client, projectID string) (*ops.DiscoverResult, error) {
	discovered, err := ops.Discover(ctx, client, projectID, "", false, false, false)
	if err != nil {
		return nil, fmt.Errorf("discover: %w", err)
	}
	stacks := make([]platform.ServiceStack, 0, len(discovered.Services))
	for _, svc := range discovered.Services {
		stacks = append(stacks, platform.ServiceStack{ID: svc.ServiceID, Name: svc.Hostname})
	}
	previews, err := ops.ReadPreviewServices(ctx, client, stacks)
	if err != nil {
		return nil, fmt.Errorf("pass previews by: %w", err)
	}
	marked := ops.PreviewHostnames(previews)
	discovered.Services = slices.DeleteFunc(discovered.Services, func(svc ops.ServiceInfo) bool { return marked[svc.Hostname] })
	return discovered, nil
}

// composeGroupRecipeInputs reads the Mate's own project and folds it, with
// what ZCP already knows about each pair, into the composer's inputs.
//
// The platform is the authority on what exists, how it scales and what it
// holds; the metas are the authority on which repository and which setup
// block a pair builds from — neither is derivable from the other, which is
// why both are read. group names the recipe, and the stage and production
// projects are named after it (recipeName). Every pair builds from its
// repository in the application appID of the HQ at address: its
// buildFromGit is that repository's address there.
//
// A read that decides what a tier carries — the project's variables, a
// pair's own, an object storage's size, a runtime's origin — fails the pass
// instead of composing without it: a tier on the group repo stays there
// (D30), so a tier composed from a failed read would carry the gap for good,
// the way the medusa group's first production came up with no project
// variables at all. The next pass reads again. A read that only refines — a
// scale, a profile, a storage's policy — is a warning. A pair a later pass
// wires fails the pass too (groupRecipeWaits), its warnings naming it.
//
// A pair's zerops.yaml is read from its dev checkout on the mount, else from
// its repository's main in HQ (readMain, nil reads none): a pool holds no
// checkout of its own, and a dev checkout is still empty when a classic
// bootstrap closes, before develop puts the code in (a Mate,
// 2026-10-27, whose recipe never composed for want of it).
//
// A dev-service pair whose repository's main holds the pool setup of every
// part is written as a dev pool per stage (groupRecipeMainPools): how a part
// is developed is a fact of its repository, never of this Mate's project.
// zcpHostname is this zcp service, the one a pool so written admits over SSH,
// and stateDir holds which values zcp drew itself (ops.GeneratedEnv).
// readDraft reads the setup files of the Draft a hand-over is of, nil for a
// pass: a new part that Draft adds is composed as main's are.
// production is HQ's observation of the application, which says what
// production runs of a part taken out of the app.
func composeGroupRecipeInputs(
	ctx context.Context,
	client platform.Client,
	projectID, group, mountRoot, address, orgID, appID, zcpHostname, stateDir string,
	metas, wired []*workflow.ServiceMeta,
	readMain, readDraft recipeRepoSetup,
	production ops.AppSource,
) (bundle.GroupRecipeInputs, []string, error) {
	// Reads none of which waits for another's answer run side by side.
	var project *platform.Project
	var projectEnvs []inventory.ProjectEnvVar
	var projectErr, projectEnvsErr error
	var projectReads sync.WaitGroup
	projectReads.Go(func() { project, projectErr = client.GetProject(ctx, projectID) })
	projectReads.Go(func() { projectEnvs, projectEnvsErr = inventory.FetchProjectEnvs(ctx, client, projectID) })
	discovered, err := discoverWithoutPreviews(ctx, client, projectID)
	projectReads.Wait()
	if err = cmp.Or(err, projectErr); err != nil {
		return bundle.GroupRecipeInputs{}, nil, fmt.Errorf("could not read this Mate's project: %w", err)
	}
	if err = projectEnvsErr; err != nil {
		return bundle.GroupRecipeInputs{}, nil, fmt.Errorf("could not read the project's variables: %w", err)
	}
	waits, names, leftOut := groupRecipeWaits(discovered.Services, metas, wired, address, appID)
	if len(waits) > 0 {
		return bundle.GroupRecipeInputs{}, waits, fmt.Errorf("pairs not wired yet: %s", strings.Join(names, ", "))
	}
	ownEnvs, err := groupRecipeProjectEnvs(projectEnvs, stateDir)
	if err != nil {
		return bundle.GroupRecipeInputs{}, nil, err
	}
	live := make(map[string]ops.ServiceInfo, len(discovered.Services))
	// Every service the project runs is what a tier's runtimes may read: the
	// composer refuses a tier whose runtime reads one the tier lacks.
	projectHostnames := make([]string, 0, len(discovered.Services))
	for _, svc := range discovered.Services {
		live[svc.Hostname] = svc
		projectHostnames = append(projectHostnames, svc.Hostname)
	}

	// The project's subdomain host tells an address of the Mate's own
	// project in a value: what serves this Mate stays on the AI Agent tier.
	inputs := bundle.GroupRecipeInputs{
		Name:              group,
		Title:             group,
		MateProjectName:   discovered.Project.Name,
		MateProjectID:     projectID,
		MateSubdomainHost: project.SubdomainHost,
		CorePackage:       project.Mode,
		ProjectEnvs:       ownEnvs,
		// The composer tells a service from a project variable by it.
		ProjectHostnames: projectHostnames,
	}
	warnings := leftOut
	pass := recipeMainsOfPass{read: readMain, draft: readDraft, setups: map[string]recipeMainRead{}}
	productionOfPass := &recipeProductionOfPass{app: production}
	for _, m := range wired {
		dev, ok := groupRecipeDevHalf(m, live)
		if !ok {
			// The meta outlived its dev half (deleted outside ZCP). It has
			// nothing to contribute and must not stall the others.
			continue
		}
		// What the project says of the pair is read beside what main says.
		var shape ops.ServiceShape
		var devEnvs []bundle.ProjectEnvVar
		var stages []bundle.GroupStage
		var devEnvsErr, stagesErr error
		var pairReads sync.WaitGroup
		// An unread scale is the composer's to warn about.
		pairReads.Go(func() { shape, _ = ops.FetchServiceShape(ctx, client, dev.svc.ServiceID) })
		pairReads.Go(func() { devEnvs, devEnvsErr = groupRecipeServiceEnvs(ctx, client, dev.svc, stateDir) })
		pairReads.Go(func() { stages, stagesErr = groupRecipeStages(ctx, client, m, live, stateDir) })
		mains, draft, offMain, err := groupRecipePartOffMain(ctx, pass, productionOfPass, m, dev, live)
		pairReads.Wait()
		if err != nil {
			return bundle.GroupRecipeInputs{}, nil, err
		}
		if draft {
			inputs.DraftParts = append(inputs.DraftParts, bundle.DraftPart{DevHostname: m.Hostname, Stages: m.StageHostnames()})
		}
		if offMain != "" {
			warnings = append(warnings, offMain)
			continue
		}
		yamlBody, err := groupRecipePairYAML(ctx, mains, mountRoot, m, dev.mounted)
		if err = cmp.Or(devEnvsErr, stagesErr, err); err != nil {
			return bundle.GroupRecipeInputs{}, nil, err
		}
		drafted, err := pass.draftOfUnborn(ctx, m, live)
		if err != nil {
			return bundle.GroupRecipeInputs{}, nil, err
		}
		giveStageCalls(stages, m, metas, live, []string{drafted, yamlBody}, dev.setup, project.SubdomainHost)
		for i, stage := range m.Stages {
			if stages[i].SubdomainEnabled, stages[i].SubdomainClosed, err = groupStageOpen(ctx, client, projectID, stateDir, m, stage, dev, live, yamlBody); err != nil {
				return bundle.GroupRecipeInputs{}, nil, err
			}
		}
		repoURL, err := hq.RepoURLAt(address, orgID, appID, m.HQ.Repo)
		if err != nil {
			return bundle.GroupRecipeInputs{}, nil, err
		}
		runtime := bundle.GroupRuntime{
			DevHostname:      dev.hostname,
			DevPool:          dev.pool,
			Stages:           stages,
			ServiceType:      dev.svc.Type,
			RepoURL:          repoURL,
			SetupName:        dev.setup,
			ZeropsYAMLBody:   yamlBody,
			SubdomainEnabled: dev.svc.SubdomainEnabled,
			SubdomainClosed:  groupDevClosed(m, dev, yamlBody),
			Scaling:          shape.Scaling,
			ServiceEnvs:      devEnvs,
		}
		pair, warning, err := groupRecipePairRuntimes(m, live, runtime, zcpHostname, func() (recipeMainSetup, error) { return mains.of(ctx, m.HQ.Repo) })
		if err != nil {
			return bundle.GroupRecipeInputs{}, nil, err
		}
		inputs.Runtimes = append(inputs.Runtimes, pair...)
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}
	if len(inputs.Runtimes) == 0 {
		// What was left out says why nothing is carried.
		return bundle.GroupRecipeInputs{}, warnings, fmt.Errorf("no wired pair is still running in this project")
	}
	others, err := groupRecipeOtherServices(ctx, client, discovered.Services, metas, wired, stateDir, &inputs)
	if err != nil {
		return bundle.GroupRecipeInputs{}, nil, err
	}
	return inputs, append(warnings, others...), nil
}

// groupRecipeOtherServices gives inputs what of services is no wired pair:
// every managed dependency the project runs, as it runs, since a recipe whose
// app has no database is not the app. Every other runtime is standalone by now
// (groupRecipeWaits): a utility built from a public repository, written as it
// runs, or left out and said.
func groupRecipeOtherServices(ctx context.Context, client platform.Client, services []ops.ServiceInfo, metas, wired []*workflow.ServiceMeta, stateDir string, inputs *bundle.GroupRecipeInputs) ([]string, error) {
	var warnings []string
	haCatalog := schema.Embedded()
	paired := workflow.ManagedRuntimeIndex(wired)
	known := workflow.ManagedRuntimeIndex(metas)
	for _, svc := range services {
		switch {
		case paired[svc.Hostname] != nil && topology.IsPoolType(svc.Type):
			// A dev pool keying a wired pair: carried as that pair's dev half.
			continue
		case topology.IsPoolType(svc.Type):
			// A Swarm pool reports the runtime category, so only the type
			// tells it apart: it is no runtime, utility or managed dependency
			// of the recipe. Left out and said, as launch does. Spec:
			// spec-workflows.md §8 PS-3.
			warnings = append(warnings, fmt.Sprintf(
				"Swarm pool %q (%s) is not carried in the recipe: it is no application runtime or managed dependency, so the recipe never declares it",
				svc.Hostname, svc.Type))
		case topology.IsSandboxType(svc.Type):
			// A Zerops Box reports the database category, so only the type
			// tells it apart — never the hostname: `box` is an ordinary
			// runtime in some Mates. It is infrastructure an app uses, so the
			// composer carries it in every tier where a runtime the tier
			// carries reads it, and says so of one nothing reads
			// (bundle.GroupBox). Spec: spec-workflows.md §8 PS-3.
			inputs.Boxes = append(inputs.Boxes, bundle.GroupBox{Hostname: svc.Hostname, ServiceType: svc.Type, SubdomainEnabled: svc.SubdomainEnabled})
		case svc.IsInfrastructure && topology.IsManagedService(svc.Type):
			entry, entryWarnings, err := groupRecipeManaged(ctx, client, svc)
			if err != nil {
				return nil, err
			}
			warnings = append(warnings, entryWarnings...)
			inputs.ManagedServices = append(inputs.ManagedServices, entry)
			if bundle.RulesForType(svc.Type).AcceptsMode && !haCatalog.SupportsHAVariant(svc.Type) {
				inputs.HAIncapable = append(inputs.HAIncapable, svc.Hostname)
			}
		case svc.IsInfrastructure || paired[svc.Hostname] != nil || known[svc.Hostname] != nil || strings.HasPrefix(svc.Type, "zcp@"):
			// A pair zcp knows and has not wired is left out and said
			// (groupRecipeWaits): a pair is never a utility.
			continue
		default:
			utilityWarnings, err := groupRecipeUtility(ctx, client, svc, stateDir, inputs)
			if err != nil {
				return nil, err
			}
			warnings = append(warnings, utilityWarnings...)
		}
	}
	return warnings, nil
}

// groupRecipeMainPools is the parts of the wired pair m, one per stage in
// the record's order, that the AI Agent tier writes as dev pools because
// main of m's repository holds their pool setups (docs/spec-mate.md
// §2.8a.5); nil writes the pair as it runs. All of these hold, else nil: m
// is a dev-service pair without a code volume; it has a stage, every stage's
// hostname ends in `stage`, records its setup (a stage's setup is never
// guessed here) and runs in the project (a pool's part takes its type
// and scale from its stage alone, where a classic part's dev service
// stands in for a stage that does not run: bundle's groupPartFacts and
// partSource); the project runs no service named like a part's pool (a
// pool-migrate in flight, written as it runs until the retire re-keys the
// pair); and the one setup check names nothing main lacks for the parts.
// main is asked only once the record and the live project pass. mainYAML is
// main's zerops.yaml the pools are built from. A main that could not be read
// is an error, never a main without pool setups: only a main HQ answered
// proves that.
func groupRecipeMainPools(m *workflow.ServiceMeta, live map[string]ops.ServiceInfo, main func() (recipeMainSetup, error)) (parts []ops.PoolPart, mainYAML string, err error) {
	if m.DevIsPool() || m.CodeVolume != nil || len(m.Stages) == 0 {
		return nil, "", nil
	}
	parts = make([]ops.PoolPart, 0, len(m.Stages))
	for _, stage := range m.Stages {
		if !workflow.IsStageHostname(stage.Hostname) || stage.SetupName == "" {
			return nil, "", nil
		}
		if _, running := live[stage.Hostname]; !running {
			return nil, "", nil
		}
		pool := poolMigratePartPool(stage.Hostname)
		if _, running := live[pool]; running {
			return nil, "", nil
		}
		parts = append(parts, ops.PoolPart{Part: stage.SetupName, Pool: pool, Stage: stage.Hostname})
	}
	setup, err := main()
	if err != nil {
		return nil, "", fmt.Errorf("whether main holds the pool setups of %s cannot be told: %w", m.Hostname, err)
	}
	if len(ops.CheckPoolSetups(setup.ZeropsYAML, setup.Declaration, parts).All()) > 0 {
		return nil, "", nil
	}
	return parts, setup.ZeropsYAML, nil
}

// groupRecipeStages are the wired pair m's stages as the recipe composes
// them. Every stage is a part of the app: the composer runs each as a
// runtime of its own in the group environments, typed and scaled as the stage
// runs, and typed by its setup when it does not run. groupStageOpen opens it.
func groupRecipeStages(ctx context.Context, client platform.Client, m *workflow.ServiceMeta, live map[string]ops.ServiceInfo, stateDir string) ([]bundle.GroupStage, error) {
	stages := make([]bundle.GroupStage, 0, len(m.Stages))
	for _, stage := range m.Stages {
		part := bundle.GroupStage{Hostname: stage.Hostname, SetupName: stage.SetupName}
		if svc, ok := live[stage.Hostname]; ok && stage.Hostname != "" {
			envs, err := groupRecipeServiceEnvs(ctx, client, svc, stateDir)
			if err != nil {
				return nil, err
			}
			stageShape, _ := ops.FetchServiceShape(ctx, client, svc.ServiceID)
			part.ServiceEnvs, part.ServiceType, part.Scaling = envs, svc.Type, stageShape.Scaling
		}
		stages = append(stages, part)
	}
	return stages, nil
}

// groupStageOpen reports whether a tier opens the part of stage, one of the
// wired pair m's, to the internet, and whether it keeps it closed on purpose.
// A setup zeropsYAML builds without an HTTP port is neither. Else the part's recorded public access decides; a running
// stage that is not as recorded has it reconciled first, as a deploy does,
// and nothing is recorded here. A setup that names no run.base runs on its
// stage's type, or its dev service's (dev) while the stage does not run, as
// the composer types it; a pool's is no part's.
func groupStageOpen(ctx context.Context, client platform.Client, projectID, stateDir string, m *workflow.ServiceMeta, stage topology.StageRef, dev groupDevHalf, live map[string]ops.ServiceInfo, zeropsYAML string) (open, closed bool, err error) {
	svc, running := live[stage.Hostname]
	runsOn := svc.Type
	if !running && !dev.pool {
		runsOn = dev.svc.Type
	}
	takesAddress, declared := ops.SetupTakesAddress(zeropsYAML, stage.SetupName, runsOn)
	if declared && !takesAddress {
		return false, false, nil
	}
	rec := m.PublicAccessFor(stage.Hostname)
	open = rec.Intent != topology.PublicAccessNone
	if !running || svc.SubdomainEnabled == open {
		return open, !open, nil
	}
	stack, err := client.GetService(ctx, svc.ServiceID)
	if err != nil {
		return false, false, fmt.Errorf("read the public access of %s: %w", stage.Hostname, err)
	}
	portless := !slices.ContainsFunc(stack.Ports, ops.IsHTTPPort)
	if portless && !declared {
		return false, false, nil
	}
	_, rec, err = readPublicAccess(ctx, client, projectID, stateDir, stack, rec)
	open = rec.Intent != topology.PublicAccessNone
	return open, !open, err
}

// groupDevClosed reports whether the dev half of the wired pair m is kept
// closed on purpose: recorded with no public access, and off. A dev service
// whose setup serves no HTTP is not: no environment gives it an address.
func groupDevClosed(m *workflow.ServiceMeta, dev groupDevHalf, zeropsYAML string) bool {
	if dev.svc.SubdomainEnabled || m.PublicAccessFor(m.Hostname).Intent != topology.PublicAccessNone {
		return false
	}
	takesAddress, declared := ops.SetupTakesAddress(zeropsYAML, dev.setup, dev.svc.Type)
	return dev.pool || takesAddress || !declared
}

// recipeMainsOfPass asks each repository's main once per pass, its answer or
// its failure kept for the pass; a nil read reads none. draft reads the Draft
// a hand-over is of, nil for a pass.
type recipeMainsOfPass struct {
	read, draft recipeRepoSetup
	setups      map[string]recipeMainRead
}

// recipeMainRead is one read of a repository's main.
type recipeMainRead struct {
	setup recipeMainSetup
	err   error
}

func (p recipeMainsOfPass) of(ctx context.Context, repo string) (recipeMainSetup, error) {
	if p.read == nil {
		return recipeMainSetup{}, nil
	}
	got, read := p.setups[repo]
	if !read {
		got.setup, got.err = p.read(ctx, repo)
		p.setups[repo] = got
	}
	return got.setup, got.err
}

// forPart is what the wired pair m's part is composed from: main, or for a new
// part of the Draft being handed over the setup files that Draft brings main.
func (p recipeMainsOfPass) forPart(ctx context.Context, m *workflow.ServiceMeta, dev groupDevHalf, live map[string]ops.ServiceInfo) (recipeMainsOfPass, error) {
	if p.draft == nil {
		return p, nil
	}
	off, err := partOffMainOf(ctx, p, m, dev, live)
	if err != nil || !off.draft {
		return p, err
	}
	setup, err := p.draft(ctx, m.HQ.Repo)
	if err != nil {
		return p, fmt.Errorf("whether the Draft declares the setup of %s cannot be told: %w", m.Hostname, err)
	}
	return recipeMainsOfPass{read: p.read, setups: map[string]recipeMainRead{m.HQ.Repo: {setup: setup}}}, nil
}

// draftOfUnborn is the zerops.yaml the Draft being handed over brings the wired
// pair m's repository, whose calls a stage the project does not run yet is
// created with; "" for a pass, and for a pair whose stages all run.
func (p recipeMainsOfPass) draftOfUnborn(ctx context.Context, m *workflow.ServiceMeta, live map[string]ops.ServiceInfo) (string, error) {
	if p.draft == nil || !slices.ContainsFunc(m.Stages, func(at topology.StageRef) bool { _, running := live[at.Hostname]; return !running }) {
		return "", nil
	}
	setup, err := p.draft(ctx, m.HQ.Repo)
	if err != nil {
		return "", fmt.Errorf("what the Draft gives the stage of %s cannot be told: %w", m.Hostname, err)
	}
	return setup.ZeropsYAML, nil
}

// groupRecipePartOffMain says why the dev pool keying the wired pair m is
// a part main of its repository does not know, "" when main knows it. A
// pool with no stage running whose setup main does not declare is a Draft's
// new part (docs/spec-mate.md §2.8b B-10): its stage comes with the Draft's
// merge, and its tier entries ride on that Draft, never on a recipe change
// of their own. A pool whose stage runs — built from main, as a pool's
// stage comes only with a merge — while main, holding a zerops file, no
// longer declares a setup of any of its stages is a part taken out of the
// app: the change that dropped its setups carried its tier entries' removal,
// so it is no part to propose back, and the Mate's own pool and stages are
// what is left of it, said with what production runs of it as HQ read it
// (takenOutProductionLine). A pair keyed by a dev service, or a pass reading
// no main, is known. draft: a Draft adds the part, and said says so.
//
// mains is what the pair is composed from (recipeMainsOfPass.forPart).
func groupRecipePartOffMain(ctx context.Context, pass recipeMainsOfPass, production *recipeProductionOfPass, m *workflow.ServiceMeta, dev groupDevHalf, live map[string]ops.ServiceInfo) (mains recipeMainsOfPass, draft bool, said string, err error) {
	mains, err = pass.forPart(ctx, m, dev, live)
	if err != nil {
		return mains, false, "", err
	}
	off, err := partOffMainOf(ctx, mains, m, dev, live)
	switch {
	case err != nil:
		return mains, false, "", err
	case off.draft:
		return mains, true, fmt.Sprintf("%s is left out: main of %q has no setup %q yet, so the part rides on the Draft that adds it, which carries its tier entries.", m.Hostname, m.HQ.Repo, dev.setup), nil
	case off.takenOut == nil:
		return mains, false, "", nil
	}
	return mains, false, fmt.Sprintf("%s is left out: main of %q no longer declares its stages' setups (%s), so its part was taken out of the app, and the change that took it out carried its tier entries' removal. Its dev pool %s and its stages %s are this Mate's own leftovers: ask the person, and with their consent delete each with zerops_delete, once no lease holds the pool — unless a Draft of yours adds the part back. %s",
		m.Hostname, m.HQ.Repo, strings.Join(off.takenOut, ", "), m.Hostname, strings.Join(m.StageHostnames(), ", "), takenOutProductionLine(ctx, production, m.Stages)), nil
}

// partOffMain is what main of its repository makes of a pool-keyed pair's
// part (groupRecipePartOffMain): a Draft's new part, or one taken out of the
// app, takenOut then naming the setups of its stages main no longer
// declares; neither when main knows the part.
type partOffMain struct {
	draft    bool
	takenOut []string
}

func partOffMainOf(ctx context.Context, mains recipeMainsOfPass, m *workflow.ServiceMeta, dev groupDevHalf, live map[string]ops.ServiceInfo) (partOffMain, error) {
	if !dev.pool || mains.read == nil {
		return partOffMain{}, nil
	}
	staged := slices.ContainsFunc(m.Stages, func(s topology.StageRef) bool { _, running := live[s.Hostname]; return running })
	setup, err := mains.of(ctx, m.HQ.Repo)
	if err != nil {
		return partOffMain{}, fmt.Errorf("whether main declares the setup of %s cannot be told: %w", m.Hostname, err)
	}
	doc, err := ops.ParseZeropsYmlContent([]byte(setup.ZeropsYAML), "zerops.yaml")
	switch {
	case !staged && (err != nil || doc.FindEntry(dev.setup) == nil):
		return partOffMain{draft: true}, nil
	case !staged || setup.ZeropsYAML == "" || err != nil:
		return partOffMain{}, nil
	}
	var setups []string
	for _, s := range m.Stages {
		if s.SetupName == "" || doc.FindEntry(s.SetupName) != nil {
			return partOffMain{}, nil
		}
		setups = append(setups, s.SetupName)
	}
	return partOffMain{takenOut: setups}, nil
}

// groupRecipePairYAML is the zerops.yaml of the wired pair m: its dev
// checkout's on the mount, else main's. A pair that has never deployed has
// no setup recorded — the classic bootstrap route's ordinary state — and
// refusing there made the whole group recipe unproposable for a Mate that
// had not shipped yet. The conventional name is the pair's own hostname, the
// same fallback the git-push deploy already uses, and reading the pair's
// zerops.yaml lets the composer VERIFY the block rather than warn that it
// could not. Only a main HQ answered proves the pair holds none: an unread
// one is an error, since it would change the tier this pass composes.
func groupRecipePairYAML(ctx context.Context, mains recipeMainsOfPass, mountRoot string, m *workflow.ServiceMeta, mounted bool) (string, error) {
	if mounted {
		if body, _ := readLocalZeropsYAML(filepath.Join(mountRoot, m.Hostname)); body != "" {
			return body, nil
		}
	}
	setup, err := mains.of(ctx, m.HQ.Repo)
	if err != nil {
		return "", fmt.Errorf("the zerops.yaml main of %s holds cannot be told: %w", m.Hostname, err)
	}
	return setup.ZeropsYAML, nil
}

// groupRecipePairRuntimes is what the AI Agent tier carries for the wired
// pair m, whose runtime as it runs is runtime: a dev pool per part where
// main holds their pool setups (groupRecipeMainPools), with the warning
// that says so, else runtime itself. An error is a main that could not be
// read where it decides.
func groupRecipePairRuntimes(m *workflow.ServiceMeta, live map[string]ops.ServiceInfo, runtime bundle.GroupRuntime, zcpHostname string, main func() (recipeMainSetup, error)) ([]bundle.GroupRuntime, string, error) {
	parts, mainYAML, err := groupRecipeMainPools(m, live, main)
	if err != nil {
		return nil, "", err
	}
	if parts == nil {
		return []bundle.GroupRuntime{runtime}, "", nil
	}
	pools, warning := groupRecipePoolRuntimes(m, parts, runtime, mainYAML, zcpHostname)
	return pools, warning, nil
}

// groupRecipePoolRuntimes writes the dev-service pair m, whose runtime as it
// runs is dev, as one dev pool per part (parts in the record's stage order),
// the shape a pool-keyed pair composes: each pool beside its stage as dev
// carries it, typed bundle.PoolType, its setup named after it, built from
// main's zerops.yaml mainYAML, and from the dev service what pool-migrate's
// provision and env steps give a pool made from it — its repository address
// and subdomain, its vertical scale with both container bounds zeroed on a
// copy (so the pool's maximum is the template's default, never the dev
// service's count), its variables with the sshIsolation admitting the zcp
// service zcpHostname. The warning names the pair, its pools and the
// repository whose main holds them.
func groupRecipePoolRuntimes(m *workflow.ServiceMeta, parts []ops.PoolPart, dev bundle.GroupRuntime, mainYAML, zcpHostname string) ([]bundle.GroupRuntime, string) {
	var scaling *bundle.Scaling
	if dev.Scaling != nil {
		vertical := *dev.Scaling
		vertical.MinContainers, vertical.MaxContainers = 0, 0
		scaling = &vertical
	}
	envs := make([]bundle.ProjectEnvVar, 0, len(dev.ServiceEnvs)+1)
	for _, env := range dev.ServiceEnvs {
		if env.Key != bundle.PoolSSHIsolationKey {
			envs = append(envs, env)
		}
	}
	envs = append(envs, bundle.ProjectEnvVar{Key: bundle.PoolSSHIsolationKey, Value: bundle.PoolSSHIsolation(zcpHostname)})

	runtimes := make([]bundle.GroupRuntime, 0, len(parts))
	pools := make([]string, 0, len(parts))
	for i, part := range parts {
		pools = append(pools, part.Pool)
		runtimes = append(runtimes, bundle.GroupRuntime{
			DevHostname:      part.Pool,
			DevPool:          true,
			Stages:           []bundle.GroupStage{dev.Stages[i]},
			ServiceType:      bundle.PoolType,
			RepoURL:          dev.RepoURL,
			SetupName:        part.Pool,
			ZeropsYAMLBody:   mainYAML,
			SubdomainEnabled: dev.SubdomainEnabled,
			SubdomainClosed:  dev.SubdomainClosed,
			Scaling:          scaling,
			ServiceEnvs:      envs,
		})
	}
	return runtimes, fmt.Sprintf(
		"%s is written on the AI Agent tier as the dev pools %s beside its stages: main of the repository %s holds their pool setups, so a Mate made from the tier develops through pools; this Mate keeps %s as it runs",
		m.Hostname, strings.Join(pools, ", "), m.HQ.Repo, m.Hostname)
}

// groupDevHalf is the dev half the recipe carries for a wired pair: the
// hostname the AI Agent tier gives it, the setup it builds, whether it is a
// dev pool, and the live service its type, scale, public access and
// variables are read from.
type groupDevHalf struct {
	hostname, setup string
	svc             ops.ServiceInfo
	pool            bool
	// mounted: the pair's checkout is on the mount under the pair's hostname,
	// where its zerops.yaml is read — never a pool's, whose hostname reaches
	// a random container.
	mounted bool
}

// groupRecipeDevHalf is the dev half the recipe carries for the wired pair
// m, as it runs: its dev service, or — for a pair keyed by its dev pool —
// the pool itself, which a Mate made from the recipe gets again (owner's
// decision, 2026-10-27: every part its own dev pool and stage). A pool's
// setup is its image's, the pair's PrimarySetupName, else named after the
// pool. ok is false when the dev half no longer runs (the meta outlived it).
func groupRecipeDevHalf(m *workflow.ServiceMeta, live map[string]ops.ServiceInfo) (dev groupDevHalf, ok bool) {
	svc, found := live[m.Hostname]
	if m.DevIsPool() {
		return groupDevHalf{
			hostname: m.Hostname,
			setup:    firstNonEmptySetup(m.PrimarySetupName, m.Hostname),
			svc:      svc,
			pool:     true,
		}, found
	}
	return groupDevHalf{
		hostname: m.Hostname,
		setup:    firstNonEmptySetup(m.PrimarySetupName, m.FirstStage().SetupName, m.Hostname),
		svc:      svc,
		mounted:  true,
	}, found
}

// groupRecipeWaits sorts the live runtimes no wired pair holds. The recipe
// waits for what a later pass brings — a finished pair the repository pass
// will still wire (hqPairNeedsRepository) — but never one named after the
// recipe repository, which no pass wires (reservedRepository) — one wired in
// another application
// than the recipe's, which a pass wires in this one, or a dev/stage pair zcp
// has not adopted, both `<stem>dev` and `<stem>stage` running with no pair
// recorded — since a tier proposed without it would stay without it (D30),
// and written as utilities its halves landed in Small Production with no
// setup. What no pass will wire is left out and said, so it never holds the
// group's first recipe back for good: a pair pushing to a repository of its
// own, or one whose bootstrap never finished. Every other runtime is
// standalone, a utility or left out by groupRecipeUtility. It returns the
// warnings of what it waits for, their pairs' names, and the warnings of
// what it leaves out.
func groupRecipeWaits(services []ops.ServiceInfo, metas, wired []*workflow.ServiceMeta, address, appID string) (waits, names, leftOut []string) {
	paired := workflow.ManagedRuntimeIndex(wired)
	known := workflow.ManagedRuntimeIndex(metas)
	live := map[string]bool{}
	var runtimes []string
	for _, svc := range services {
		if svc.IsInfrastructure || strings.HasPrefix(svc.Type, "zcp@") || topology.IsPoolOrSandboxType(svc.Type) {
			continue
		}
		live[svc.Hostname] = true
		runtimes = append(runtimes, svc.Hostname)
	}
	sort.Strings(runtimes)
	said := map[string]bool{}
	for _, host := range runtimes {
		meta := known[host]
		switch {
		case paired[host] != nil:
		case meta != nil && said[meta.Hostname]:
		case meta != nil && strings.EqualFold(meta.Hostname, hq.RecipeRepo):
			said[meta.Hostname] = true
			_, remedy := reservedRepository(meta.Hostname, meta.Hostname)
			leftOut = append(leftOut, fmt.Sprintf("pair %q is not in the recipe: it gets no repository in HQ. %s", meta.Hostname, remedy))
		case meta != nil && hqPairWired(meta) && meta.HQ.AppID != appID:
			said[meta.Hostname] = true
			names = append(names, meta.Hostname)
			waits = append(waits, fmt.Sprintf(
				"the recipe waits for the pair %q: its repository is in another application of HQ than the recipe's, and the next pass wires it in this one",
				meta.Hostname))
		case meta != nil && hqPairNeedsRepository(meta, address):
			said[meta.Hostname] = true
			names = append(names, meta.Hostname)
			waits = append(waits, fmt.Sprintf(
				"the recipe waits for the pair %q: the repository pass has not given it its repository in HQ yet, and a tier proposed without it would stay without it on the group repository",
				meta.Hostname))
		case meta != nil && !meta.IsComplete():
			said[meta.Hostname] = true
			leftOut = append(leftOut, fmt.Sprintf(
				"pair %q is not in the recipe: its bootstrap has not finished, and the repository pass wires only a finished pair", meta.Hostname))
		case meta != nil:
			said[meta.Hostname] = true
			leftOut = append(leftOut, fmt.Sprintf(
				"pair %q is not in the recipe: it pushes to a repository of its own, not this Mate's HQ, which the recipe does not name", meta.Hostname))
		default:
			dev, stage, ok := unadoptedPair(host, live, known)
			if !ok || said[dev] {
				continue
			}
			said[dev] = true
			names = append(names, dev)
			waits = append(waits, fmt.Sprintf(
				"the recipe waits for %s: they run as a dev/stage pair zcp has not adopted — adopt them so the repository pass can give the pair its repository; a tier proposed without them would stay without them on the group repository",
				quotedList([]string{dev, stage})))
		}
	}
	return waits, names, leftOut
}

// unadoptedPair reports a runtime that is a half of a dev/stage pair zcp has
// not adopted: `<stem>dev` and `<stem>stage` (or `<stem>-dev` and
// `<stem>-stage`) both run, and no pair records either.
func unadoptedPair(host string, live map[string]bool, known map[string]*workflow.ServiceMeta) (dev, stage string, ok bool) {
	for _, suffixes := range [][2]string{{"-dev", "-stage"}, {"dev", "stage"}} {
		var stem string
		if trimmed, isDev := strings.CutSuffix(host, suffixes[0]); isDev {
			stem = trimmed
		} else if trimmed, isStage := strings.CutSuffix(host, suffixes[1]); isStage {
			stem = trimmed
		}
		if stem == "" {
			continue
		}
		dev, stage = stem+suffixes[0], stem+suffixes[1]
		if live[dev] && live[stage] && known[dev] == nil && known[stage] == nil {
			return dev, stage, true
		}
	}
	return "", "", false
}

// quotedList reads hostnames as `"a" and "b"`, or `"a", "b" and "c"`.
func quotedList(hosts []string) string {
	quoted := make([]string, len(hosts))
	for i, host := range hosts {
		quoted[i] = fmt.Sprintf("%q", host)
	}
	if len(quoted) < 2 {
		return strings.Join(quoted, "")
	}
	return strings.Join(quoted[:len(quoted)-1], ", ") + " and " + quoted[len(quoted)-1]
}

// isControlPlaneEnv reports a variable that is the Mate's wiring, never the
// app's: zcp's own key and agents, a git or launch token — GIT_TOKEN on a
// dev half is the Mate's HQ credential — and the Gitea bot's token. A
// group's environment gets its own, so none of them is copied — not even as
// a generated secret.
func isControlPlaneEnv(key string) bool {
	return key == ops.GiteaTokenEnvKey || topology.IsClassifyInfrastructure(key)
}

// groupRecipeProjectEnvs is the project's variables the recipe carries: the
// user-set ones, the control plane's left out. The platform's own (SYSTEM:
// envIsolation, the subdomain host, CDN addresses) are made anew by every
// project the tier creates.
func groupRecipeProjectEnvs(envs []platform.ProjectEnvVar, stateDir string) ([]bundle.ProjectEnvVar, error) {
	out := make([]bundle.ProjectEnvVar, 0, len(envs))
	for _, env := range envs {
		if env.Type == platform.ProjectEnvSystem || isControlPlaneEnv(env.Key) {
			continue
		}
		generated, err := ops.GeneratedEnv(stateDir, "", env.Key, env.ID, env.LastUpdate)
		if err != nil {
			return nil, err
		}
		out = append(out, bundle.ProjectEnvVar{Key: env.Key, Value: env.Content, Sensitive: env.Sensitive, Generated: generated})
	}
	return out, nil
}

// askedValues are the project's variables a person was asked for and has not
// saved, which held lacks: each a value the recipe leaves for a person to set,
// so a Draft handed over before the save still brings it to the environments.
// Asks that cannot be read bring none, and the next hand-over reads them again.
func askedValues(stateDir string, held []bundle.ProjectEnvVar) []bundle.ProjectEnvVar {
	var asked []bundle.ProjectEnvVar
	for _, ask := range unsavedAsks(stateDir, held) {
		if ask.DeclinedAt.IsZero() {
			asked = append(asked, bundle.ProjectEnvVar{Key: ask.Key, Sensitive: true})
		}
	}
	return asked
}

// declinedValues are the keys of the project's variables a person declined to
// give, which held lacks: no hand-over brings one, no step asks for it again.
func declinedValues(stateDir string, held []bundle.ProjectEnvVar) []string {
	var declined []string
	for _, ask := range unsavedAsks(stateDir, held) {
		if !ask.DeclinedAt.IsZero() {
			declined = append(declined, ask.Key)
		}
	}
	return declined
}

// holdsValue is whether envs hold a value under key, in any case: an empty
// plain variable is a key nobody gave one.
func holdsValue(envs []bundle.ProjectEnvVar, key string) bool {
	return slices.ContainsFunc(envs, func(env bundle.ProjectEnvVar) bool {
		return strings.EqualFold(env.Key, key) && (env.Sensitive || env.Value != "")
	})
}

// withAsked is held with the values a person was asked for, each in place of
// the empty variable that stands under its key.
func withAsked(stateDir string, held []bundle.ProjectEnvVar) []bundle.ProjectEnvVar {
	asked := askedValues(stateDir, held)
	kept := slices.DeleteFunc(slices.Clone(held), func(env bundle.ProjectEnvVar) bool {
		return slices.ContainsFunc(asked, func(ask bundle.ProjectEnvVar) bool { return strings.EqualFold(ask.Key, env.Key) })
	})
	return append(kept, asked...)
}

// unsavedAsks are the recorded asks for the project's variables held has no
// value of.
func unsavedAsks(stateDir string, held []bundle.ProjectEnvVar) []ops.VaultAsk {
	asks, _ := ops.SharedAsks(stateDir)
	return slices.DeleteFunc(asks, func(ask ops.VaultAsk) bool {
		return isControlPlaneEnv(ask.Key) || holdsValue(held, ask.Key)
	})
}

// groupRecipeServiceEnvs reads a runtime's own user-set variables — the
// layer its zerops.yaml does not rebuild — the control plane's left out, and
// a pool's orchestrator tokens (ops.IsPoolOrBoxCredential), which the
// platform makes anew for every pool.
func groupRecipeServiceEnvs(ctx context.Context, client platform.Client, svc ops.ServiceInfo, stateDir string) ([]bundle.ProjectEnvVar, error) {
	envs, err := ops.FetchServiceUserEnvs(ctx, client, svc.ServiceID)
	if err != nil {
		return nil, fmt.Errorf("could not read %s's variables: %w", svc.Hostname, err)
	}
	out := make([]bundle.ProjectEnvVar, 0, len(envs))
	for _, env := range envs {
		if isControlPlaneEnv(env.Key) || ops.IsPoolOrBoxCredential(env.Key, svc.Type) {
			continue
		}
		value := env.Content
		if env.Masked {
			// The bundle reads the platform's mask as "a secret to set again".
			value = platform.MaskedEnvValue
		}
		generated, err := ops.GeneratedEnv(stateDir, svc.Hostname, env.Key, env.ID, env.LastUpdate)
		if err != nil {
			return nil, err
		}
		out = append(out, bundle.ProjectEnvVar{Key: env.Key, Value: value, Sensitive: env.Sensitive, Generated: generated})
	}
	return out, nil
}

// groupRecipeManaged reads a managed service as it runs: its profile and
// scale, and an object storage's size and access policy.
func groupRecipeManaged(ctx context.Context, client platform.Client, svc ops.ServiceInfo) (bundle.ManagedServiceEntry, []string, error) {
	entry := bundle.ManagedServiceEntry{Hostname: svc.Hostname, Type: svc.Type, Mode: svc.Mode}
	if shape, err := ops.FetchServiceShape(ctx, client, svc.ServiceID); err == nil {
		entry.Profile, entry.ProfileOverrides, entry.Scaling = shape.Profile, shape.ProfileOverrides, shape.Scaling
	}
	if !bundle.RulesForType(svc.Type).RequiresObjectStorageSize {
		return entry, nil, nil
	}
	storage, err := ops.FetchObjectStorageShape(ctx, client, svc.ServiceID, svc.Hostname)
	if err != nil {
		return bundle.ManagedServiceEntry{}, nil, fmt.Errorf("could not read %s's size: %w", svc.Hostname, err)
	}
	entry.QuotaGBytes = storage.SizeGB
	entry.ObjectStoragePolicy = storage.Policy
	var warnings []string
	if storage.PolicyUnread != "" {
		warnings = append(warnings, fmt.Sprintf(
			"object storage %q: its access policy is not in the recipe (%s), so the tiers leave the platform's default, private — set objectStoragePolicy on them if the bucket is public",
			svc.Hostname, storage.PolicyUnread))
	}
	return entry, warnings, nil
}

// groupRecipeUtility gives inputs a standalone runtime: a utility when its
// active version was built from a public repository, left out and said
// otherwise. A setup nothing tells is said, and the entry names none.
func groupRecipeUtility(ctx context.Context, client platform.Client, svc ops.ServiceInfo, stateDir string, inputs *bundle.GroupRecipeInputs) ([]string, error) {
	shape, err := ops.FetchServiceShape(ctx, client, svc.ServiceID)
	if err != nil {
		return nil, fmt.Errorf("could not read where %s is built from: %w", svc.Hostname, err)
	}
	if !topology.IsPublicGitHost(shape.PublicGitURL) {
		return []string{fmt.Sprintf(
			"runtime %q is not in the recipe: it has no repository in HQ yet and was not built from a public one", svc.Hostname)}, nil
	}
	envs, err := groupRecipeServiceEnvs(ctx, client, svc, stateDir)
	if err != nil {
		return nil, err
	}
	setup, err := ops.ReadPublicBuildSetup(ctx, shape, svc.Hostname, svc.Type)
	if err != nil {
		return nil, fmt.Errorf("could not read which setup %s is built with: %w", svc.Hostname, err)
	}
	var warnings []string
	switch {
	case len(setup.Unknown) > 0:
		warnings = append(warnings, fmt.Sprintf(
			"utility %q: its repository %s declares the setups %s, none named %q, and nothing tells which one built it, so the tiers name none and its build fails in another environment — import it under the name of its setup",
			svc.Hostname, topology.RepoIdentity(shape.PublicGitURL), strings.Join(setup.Unknown, ", "), svc.Hostname))
	case setup.Unread:
		warnings = append(warnings, fmt.Sprintf(
			"utility %q: no zerops.yaml was found in its public repository, so the tiers name no setup and the platform builds the one named %q",
			svc.Hostname, svc.Hostname))
	}
	inputs.Utilities = append(inputs.Utilities, bundle.GroupUtility{
		Hostname:         svc.Hostname,
		ServiceType:      svc.Type,
		BuildFromGit:     shape.PublicGitURL,
		SetupName:        setup.Name,
		SubdomainEnabled: svc.SubdomainEnabled,
		Scaling:          shape.Scaling,
		ServiceEnvs:      envs,
	})
	return warnings, nil
}

// firstNonEmptySetup picks the first setup-block name that is there. The
// caller passes the recorded names first and the conventional one — the dev
// hostname — last, so a recorded block always wins and a pair that has never
// deployed still names something the recipe can build.
func firstNonEmptySetup(names ...string) string {
	for _, name := range names {
		if strings.TrimSpace(name) != "" {
			return name
		}
	}
	return ""
}
