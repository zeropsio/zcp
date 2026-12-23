package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/ops/wiring"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// handoverCopy is what a hand-over reads of its copy beside the zerops.yaml,
// to ask what the Accept's build will ask.
type handoverCopy struct {
	pool        string
	declaration string // .zcp/dev-servers.json, "" when it was not read
	// broughtIn: the change is the Draft the person's code was brought in on.
	broughtIn bool
	// repo is the copy's repository, and asked what says which parts the change
	// changes, as its build reads it.
	repo  string
	asked ops.Affecting
	// before reads the copy's zerops.yaml as main held it where the branch left
	// main.
	before func(ctx context.Context, file string) (string, error)
	// status is the HTTP status a dev server of the copy answers, 0 for none.
	status func(ctx context.Context, port int, path string) int
}

func readHandoverCopy(ctx context.Context, deps ops.LeaseDeps, repo string, number int, held descriptionCopy, asked ops.Affecting) handoverCopy {
	return handoverCopy{
		pool:        held.pool,
		declaration: ops.ReadDevServerDeclaration(ctx, deps.SSH, held.name, held.root),
		broughtIn:   workflow.BornOnDraft(deps.StateDir, number) != nil,
		repo:        repo,
		asked:       asked,
		before: func(ctx context.Context, file string) (string, error) {
			return ops.ReadConfigFileBeforeBranch(ctx, deps, held.name, held.root, file)
		},
		status: func(ctx context.Context, port int, path string) int {
			return ops.LocalHTTPStatus(ctx, deps.SSH, held.name, port, path)
		},
	}
}

// previewRefusal says why the Preview of the part whose main's preview is at,
// its setup declared in body and its dev half pool, would fail or show no app;
// "" when nothing says it would, or the change does not change
// the part. main is the part's main's preview, nil for a part the change adds.
func (c handoverCopy) previewRefusal(ctx context.Context, body string, at topology.StageRef, pool string, main *platform.ServiceStack) string {
	ref, asked := hq.PartRef{Repo: c.repo, Part: at.Hostname}, c.asked
	if main == nil {
		asked.Added = append(slices.Clone(asked.Added), ref)
	}
	changed := asked.Changed(ref)
	setup := at.SetupName
	servers := c.serversOf(pool)
	runsApp := slices.ContainsFunc(servers, func(s devsup.Server) bool { return !ops.IsStaticPreviewServer(s) })
	if (c.broughtIn || changed && runsApp) && slices.Contains(ops.PlaceholderSetups(body), setup) {
		return fmt.Sprintf("setup %s in zerops.yaml still builds Mate's \"Not built yet\" page. Write its own build, files, port and start there, as the app runs in this Draft, and keep `cache: true` in its build.", setup)
	}
	if !changed {
		return ""
	}
	if main == nil {
		main = &platform.ServiceStack{}
	}
	own := previewBinding{part: hq.PreviewPart{Repo: c.repo, Part: at.Hostname, Setup: setup}, stage: main, pool: pool}.own(body)
	if !own.dynamic {
		return "" // it serves on a port of the platform's, and its dev server is another program
	}
	stage, err := own.reviewStage(body, c.declaration)
	if err != nil {
		return err.Error() + "."
	}
	server, ok := devsup.PreviewServer(servers)
	if i := slices.IndexFunc(servers, func(s devsup.Server) bool { return s.Port == stage.HTTPPort }); i >= 0 {
		server, ok = servers[i], true
	}
	if stage.HTTPPort == 0 || !ok || pool == "" || pool != c.pool {
		return ""
	}
	if c.status(ctx, server.Port, stage.Path) != 404 {
		return ""
	}
	return fmt.Sprintf("its readiness check asks setup %s for %s, and dev server %s in this copy answers 404 there. Serve that path, or name one the app answers in deploy.readinessCheck.httpGet.path.",
		setup, stage.Path, server.Name)
}

// stageNamesRefusal refuses a changed part whose setup, in body kept as file,
// reaches a part of the application (names) by its name in this Mate's
// project: every Stage and Production runs the part under another name, so its
// caller would not reach it there, while the Draft and its Preview show nothing
// wrong. What the setup held before the branch is no work of this change's, and
// a read of it that failed refuses nothing.
func (c handoverCopy) stageNamesRefusal(ctx context.Context, file, body string, at topology.StageRef, names wiring.Names) error {
	if !c.asked.Changed(hq.PartRef{Repo: c.repo, Part: at.Hostname}) {
		return nil
	}
	setup, named := bundle.StageNamesInSetup(body, at.SetupName, names)
	if len(named) == 0 || c.before == nil {
		return nil
	}
	before, err := c.before(ctx, file)
	if err != nil {
		return nil //nolint:nilerr // the recipe pass says it once the change is merged
	}
	_, held := bundle.StageNamesInSetup(before, at.SetupName, names)
	named = slices.DeleteFunc(named, func(line string) bool { return slices.Contains(held, line) })
	if len(named) == 0 {
		return nil
	}
	return platform.NewPlatformError(platform.ErrInvalidZeropsYml,
		fmt.Sprintf("Not handed over: setup %s in %s on this branch calls a part by the name it has only in this Mate's project: %s. A Stage and a Production made from this application run every part under another name, so the call would fail there, and trying this Draft does not show it.",
			setup, file, strings.Join(named, "; ")),
		fmt.Sprintf("Give %s a variable holding the value the setup has now, under a name the setup does not use: zerops_env action=\"set\" serviceHostname=%q variables=[\"<NAME>=<that value>\"]. zcp carries it into the application's recipe: once that merges every other Mate gets it, and a Stage or Production made from it, with its own name for the part; one that runs already needs it set there. In setup %s read it instead: ${<NAME>} in run.envVariables, ${RUNTIME_<NAME>} in build.envVariables. The dev pool's setup keeps its line. Then commit, push and hand over again.",
			at.Hostname, at.Hostname, setup))
}

// serversOf are the declared dev servers of pool that listen.
func (c handoverCopy) serversOf(pool string) []devsup.Server {
	declaration, err := devsup.ParseDeclaration([]byte(c.declaration))
	if err != nil || strings.TrimSpace(pool) == "" {
		return nil
	}
	return slices.DeleteFunc(declaration.Servers, func(s devsup.Server) bool { return s.Service != pool || s.Port == 0 })
}
