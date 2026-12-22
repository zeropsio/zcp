package tools

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// HC-PREVIEWCHECK — a hand-over the Accept's build would refuse, or whose
// Preview would show the template's page, is refused before HQ hears it.
// witness: internal/tools/hq_change_description.go | target); refused != "" { → target); refused == "refused" {
// witness: internal/tools/handover_preview.go | if (c.broughtIn || runsApp) && → if runsApp && false &&
// witness: internal/tools/handover_preview.go | c.status(ctx, server.Port, stage.Path) != 404 → c.status(ctx, server.Port, stage.Path) != 0
func TestHandover_HCPreviewCheck_WhatTheAcceptBuildRefusesIsRefusedNow(t *testing.T) {
	t.Parallel()
	const (
		run         = "    build:\n      base: nodejs@22\n      deployFiles: ./\n    run:\n      base: nodejs@22\n      start: node server.js\n"
		port        = "      ports:\n        - port: 3000\n          httpSupport: true\n"
		health      = "    deploy:\n      readinessCheck:\n        httpGet:\n          port: 3000\n          path: /health\n"
		placeholder = "    build:\n      base: nodejs@22\n      deployFiles: .zcp/stage-placeholder/~\n    run:\n      base: nodejs@22\n      start: zsc noop --silent\n"
		vite        = `{"version":1,"servers":[{"name":"web","port":5173,"command":"npm run dev","service":"webpool"}]}`
		worker      = `{"version":1,"servers":[{"name":"jobs","command":"npm run jobs","service":"webpool"}]}`
		template    = `{"version":1,"servers":[{"name":"webpool","port":3999,"command":"npx --yes node-http-server@9.0.2 --port 3999","service":"webpool","preview":true}]}`
	)
	setup := "zerops:\n  - setup: web\n"
	for _, tt := range []struct {
		name, body, declaration string
		broughtIn, notRunning   bool
		status                  int
		want                    string // "" hands over
	}{
		{name: "an app with its port", body: run + port, declaration: vite, status: 200},
		{name: "a placeholder setup under a running app", body: placeholder, declaration: vite, want: "Not built yet"},
		{name: "a placeholder setup of a part with no app yet", body: placeholder, declaration: template},
		{name: "a placeholder setup on the Draft the code came in on", body: placeholder, declaration: template, broughtIn: true, want: "Not built yet"},
		{name: "a dev server that listens and a setup without a port", body: run, declaration: vite, want: "declares no HTTP port in run.ports"},
		{name: "the same in a part the change adds", body: run, declaration: vite, notRunning: true, want: "declares no HTTP port in run.ports"},
		{name: "a worker without a port", body: run, declaration: worker},
		{name: "a readiness path the copy answers 404", body: run + port + health, declaration: vite, status: 404, want: "/health"},
		{name: "a copy that does not answer", body: run + port + health, declaration: vite},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
				Hostname: "webpool", DevPool: &workflow.DevPoolRef{}, Mode: topology.PlanModeStandard, BootstrappedAt: "2026-12-01T00:00:00Z",
				Stages: []topology.StageRef{{Hostname: "webstage", SetupName: "web"}},
				HQ:     &workflow.HQRepoRef{AppID: "app-1", Repo: "web"},
			}); err != nil {
				t.Fatal(err)
			}
			typ := "nodejs@22"
			if tt.declaration == template {
				typ = "static@1.0" // the only type the template declares a server for
			}
			services := []platform.ServiceStack{{ID: "svc-webstage", Name: "webstage", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: typ}}}
			if tt.notRunning {
				services = nil
			}
			copied := handoverCopy{pool: "webpool", declaration: tt.declaration, broughtIn: tt.broughtIn,
				status: func(context.Context, int, string) int { return tt.status }}
			deps := ops.LeaseDeps{Client: platform.NewMock().WithServices(services), ProjectID: "proj-1", StateDir: stateDir}
			_, err := handoverDeployChecks(t.Context(), deps, "app-1", "web", "zerops.yaml", setup+tt.body, copied)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("want a hand-over, got %v", err)
				}
				return
			}
			var pe *platform.PlatformError
			if !errors.As(err, &pe) || !strings.Contains(pe.Message, tt.want) || !strings.Contains(pe.Message, "webstage") {
				t.Fatalf("got %v, want a refusal naming webstage and %q", err, tt.want)
			}
		})
	}
}
