package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/devsup"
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
	// parts are the main's previews of the parts the hand-over says it changes,
	// comma-separated; "" for every part.
	parts string
	// status is the HTTP status a dev server of the copy answers, 0 for none.
	status func(ctx context.Context, port int, path string) int
}

func readHandoverCopy(ctx context.Context, deps ops.LeaseDeps, number int, held descriptionCopy, parts string) handoverCopy {
	return handoverCopy{
		pool:        held.pool,
		declaration: ops.ReadDevServerDeclaration(ctx, deps.SSH, held.name, held.root),
		broughtIn:   workflow.BornOnDraft(deps.StateDir, number) != nil,
		parts:       parts,
		status: func(ctx context.Context, port int, path string) int {
			return ops.LocalHTTPStatus(ctx, deps.SSH, held.name, port, path)
		},
	}
}

// previewRefusal says why the Preview of the part whose main's preview is at,
// its setup declared in body and its dev half pool, would fail or show no app;
// "" when nothing says it would, or the hand-over leaves the part out. main is the part's main's preview, nil for a part the change adds.
func (c handoverCopy) previewRefusal(ctx context.Context, body string, at topology.StageRef, pool string, main *platform.ServiceStack) string {
	if !c.changes(at.Hostname) {
		return ""
	}
	setup := at.SetupName
	servers := c.serversOf(pool)
	runsApp := slices.ContainsFunc(servers, func(s devsup.Server) bool { return !ops.TemplateServer(s) })
	if (c.broughtIn || runsApp) && slices.Contains(ops.PlaceholderSetups(body), setup) {
		return fmt.Sprintf("setup %s in zerops.yaml still builds Mate's \"Not built yet\" page. Write its own build, files, port and start there, as the app runs in this Draft.", setup)
	}
	typ, port, public := ops.SetupRunBase(body, setup), 0, false
	if main != nil {
		typ = main.ServiceStackTypeInfo.ServiceStackTypeVersionName
		served, _ := ops.PreferredHTTPPort(main.Ports)
		port, public = served.Port, main.SubdomainAccess || slices.ContainsFunc(main.Ports, ops.IsHTTPPort)
	}
	dynamic := topology.RuntimeClassFor(typ) == topology.RuntimeDynamic
	if !dynamic {
		return "" // it serves on a port of the platform's, and its dev server is another program
	}
	stage, err := reviewStageOf(body, c.declaration, setup, pool, port, public, dynamic)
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

// changes: the hand-over names no part, or the one at host.
func (c handoverCopy) changes(host string) bool {
	return strings.TrimSpace(c.parts) == "" ||
		slices.ContainsFunc(strings.Split(c.parts, ","), func(part string) bool { return strings.TrimSpace(part) == host })
}

// serversOf are the declared dev servers of pool that listen.
func (c handoverCopy) serversOf(pool string) []devsup.Server {
	declaration, err := devsup.ParseDeclaration([]byte(c.declaration))
	if err != nil || strings.TrimSpace(pool) == "" {
		return nil
	}
	return slices.DeleteFunc(declaration.Servers, func(s devsup.Server) bool { return s.Service != pool || s.Port == 0 })
}
