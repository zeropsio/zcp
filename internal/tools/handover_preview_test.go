package tools

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// HC-PREVIEWCHECK — a hand-over the Accept's build would refuse, or whose
// Preview would show the template's page, is refused before HQ hears it.
// witness: internal/tools/hq_change_description.go | target); refused != "" { → target); refused == "refused" {
// witness: internal/tools/handover_preview.go | if (c.broughtIn || changed && runsApp) && → if !runsApp && false &&
// witness: internal/tools/handover_preview.go | return s.Port == stage.HTTPPort → return s.Port == 0
// witness: internal/tools/handover_preview.go | asked.Added = append(slices.Clone(asked.Added), ref) → asked.Added = slices.Clone(asked.Added)
// witness: internal/tools/handover_preview.go | if !changed { → if false {
// witness: internal/tools/handover_preview.go | (c.broughtIn || changed && runsApp) → (changed && (c.broughtIn || runsApp))
// witness: internal/tools/handover_preview.go | c.status(ctx, server.Port, stage.Path) != 404 → c.status(ctx, server.Port, stage.Path) != 0
// witness: internal/tools/handover_preview.go | ops.StartsAboveItsPart(body, setup, s.Command, s.Cwd) → false
// witness: internal/ops/deploy_validate.go | strings.Contains(s, dir+"/~") → false
// witness: internal/ops/deploy_validate.go | return file == "." || file == "~" → return true || file == "~"
func TestHandover_HCPreviewCheck_WhatTheAcceptBuildRefusesIsRefusedNow(t *testing.T) {
	t.Parallel()
	const (
		run         = "    build:\n      base: nodejs@22\n      deployFiles: ./\n    run:\n      base: nodejs@22\n      start: node server.js\n"
		port        = "      ports:\n        - port: 3000\n          httpSupport: true\n"
		health      = "    deploy:\n      readinessCheck:\n        httpGet:\n          port: 3000\n          path: /health\n"
		placeholder = "    build:\n      base: nodejs@22\n      deployFiles: .zcp/stage-placeholder/~\n    run:\n      base: nodejs@22\n      start: zsc noop --silent\n"
		vite        = `{"version":1,"servers":[{"name":"web","port":5173,"command":"npm run dev","service":"webpool"}]}`
		pair        = `{"version":1,"servers":[{"name":"api","port":3000,"command":"npm run api","service":"webpool"},{"name":"web","port":5173,"command":"npm run dev","service":"webpool","preview":true}]}`
		worker      = `{"version":1,"servers":[{"name":"jobs","command":"npm run jobs","service":"webpool"}]}`
		inFolder    = `{"version":1,"servers":[{"name":"web","port":3000,"command":"node server.js","cwd":"web","service":"webpool"}]}`
		template    = `{"version":1,"servers":[{"name":"webpool","port":3999,"command":"npx --yes node-http-server@9.0.2 --port 3999","service":"webpool","preview":true}]}`
	)
	setup := "zerops:\n  - setup: web\n"
	for _, tt := range []struct {
		name, body, declaration string
		broughtIn, notRunning   bool
		status, elsewhere       int    // elsewhere: a port that answers 404 whatever status is
		stated                  string // the one part the hand-over says it changes, "" for none stated
		want                    string // "" hands over
	}{
		{name: "an app with its port", body: run + port, declaration: vite, status: 200},
		{name: "a placeholder setup under a running app", body: placeholder, declaration: vite, want: "keep `cache: true` in its build"},
		{name: "a placeholder setup of a part with no app yet", body: placeholder, declaration: template},
		{name: "a placeholder setup on the Draft the code came in on", body: placeholder, declaration: template, broughtIn: true, want: "Not built yet"},
		{name: "a dev server that listens and a setup without a port", body: run, declaration: vite, want: "declares no HTTP port in run.ports"},
		{name: "the same in a part the change adds", body: run, declaration: vite, notRunning: true, want: "declares no HTTP port in run.ports"},
		{name: "a start the copy runs in the part's folder", body: run + port, declaration: inFolder, notRunning: true, want: "deployFiles: web/~"},
		{name: "the folder's contents shipped", body: strings.Replace(run, "./", "web/~", 1) + port, declaration: inFolder},
		{name: "a build that ships another folder", body: strings.Replace(run, "./", "release/~", 1) + port, declaration: inFolder},
		{name: "a build that moves the folder's files", body: strings.Replace(run, "      deployFiles", "      buildCommands:\n        - cp -r web/. .\n      deployFiles", 1) + port, declaration: inFolder},
		{name: "a worker without a port", body: run, declaration: worker},
		{name: "a readiness path the copy answers 404", body: run + port + health, declaration: vite, status: 404, want: "/health"},
		{name: "a readiness path the setup's own server answers", body: run + port + health, declaration: pair, status: 200, elsewhere: 5173},
		{name: "a placeholder setup of a part the hand-over leaves out", body: placeholder, declaration: vite, stated: "apistage"},
		{name: "a setup without a port of a part it leaves out", body: run, declaration: vite, stated: "apistage"},
		{name: "the same of a part the change adds", body: run, declaration: vite, notRunning: true, stated: "apistage", want: "declares no HTTP port in run.ports"},
		{name: "a placeholder setup of an added part it leaves out", body: placeholder, declaration: vite, notRunning: true, stated: "apistage", want: "Not built yet"},
		{name: "a placeholder setup it leaves out on the Draft the code came in on", body: placeholder, declaration: template, broughtIn: true, stated: "apistage", want: "Not built yet"},
		{name: "a placeholder setup of a part it names", body: placeholder, declaration: vite, stated: "webstage", want: "Not built yet"},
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
			asked := ops.Affecting{Touched: []string{"web"}}
			if tt.stated != "" {
				asked.Stated = []hq.PartRef{{Repo: "web", Part: tt.stated}}
			}
			copied := handoverCopy{pool: "webpool", declaration: tt.declaration, broughtIn: tt.broughtIn, repo: "web", asked: asked,
				status: func(_ context.Context, port int, _ string) int {
					if port == tt.elsewhere {
						return 404
					}
					return tt.status
				}}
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
