package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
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

// serversOf are the declared dev servers of pool that listen.
func (c handoverCopy) serversOf(pool string) []devsup.Server {
	declaration, err := devsup.ParseDeclaration([]byte(c.declaration))
	if err != nil || strings.TrimSpace(pool) == "" {
		return nil
	}
	return slices.DeleteFunc(declaration.Servers, func(s devsup.Server) bool { return s.Service != pool || s.Port == 0 })
}
