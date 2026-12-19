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

// HC-ZEROPSCHECK: a hand-over runs the deploy's zerops.yaml checks for each
// main's preview whose setup its pair records; a setup Zerops rejects refuses
// the hand-over in Zerops's words, a Zerops that does not answer hands over and
// says so.
// witness: internal/tools/hq_change_description.go | if err != nil && !refused { → if err != nil && refused == refused {
func TestHandover_HCZeropsCheck_WhatZeropsRefusesIsRefusedBeforeHQHearsIt(t *testing.T) {
	t.Parallel()
	yaml := "zerops:\n  - setup: web\n    build:\n      base: nodejs@22\n      deployFiles: ./\n    run:\n      base: nodejs@22\n      ports:\n        - port: 3000\n          httpSupport: true\n      start: node server.js\n"
	stage := platform.ServiceStack{ID: "svc-webstage", Name: "webstage",
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeID: "type-node", ServiceStackTypeVersionName: "nodejs@22"}}
	refused := &platform.PlatformError{Code: platform.ErrInvalidZeropsYml, Message: "Invalid zerops.yaml.", APICode: "zeropsYamlInvalidParameter",
		APIMeta: []platform.APIMetaItem{{Code: "zeropsYamlInvalidParameter", Error: "unknown base nodejs@99", Metadata: map[string][]string{"build.base": {"unknown base nodejs@99"}}}}}
	tests := []struct {
		name       string
		zerops     error
		setup      string
		wantRefuse string
		wantSaid   string
		wantAsked  int
	}{
		{name: "Zerops accepts", setup: "web", wantAsked: 1},
		{name: "Zerops refuses", setup: "web", zerops: refused, wantRefuse: "unknown base nodejs@99", wantAsked: 1},
		{name: "Zerops does not answer", setup: "web", zerops: platform.NewPlatformError(platform.ErrNetworkError, "dial tcp: i/o timeout", ""),
			wantSaid: "handed over without Zerops's check", wantAsked: 1},
		{name: "an unrecorded setup is not guessed", setup: "", wantAsked: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
				Hostname: "webpool", Mode: topology.PlanModeStandard, BootstrappedAt: "2026-12-01T00:00:00Z",
				Stages: []topology.StageRef{{Hostname: "webstage", SetupName: tt.setup}},
				HQ:     &workflow.HQRepoRef{AppID: "app-1", Repo: "web"},
			}); err != nil {
				t.Fatal(err)
			}
			client := platform.NewMock().WithServices([]platform.ServiceStack{stage})
			if tt.zerops != nil {
				client.WithError("ValidateZeropsYaml", tt.zerops)
			}
			said, err := handoverDeployChecks(context.Background(), ops.LeaseDeps{Client: client, ProjectID: "proj-1", StateDir: stateDir}, "app-1", "web", "zerops.yaml", yaml)
			if asked := len(client.CapturedValidateZeropsYaml); asked != tt.wantAsked {
				t.Fatalf("Zerops was asked %d times, want %d", asked, tt.wantAsked)
			}
			if tt.wantAsked > 0 && client.CapturedValidateZeropsYaml[0].ServiceStackName != "web" {
				t.Errorf("Zerops checked setup %q, want the recorded web", client.CapturedValidateZeropsYaml[0].ServiceStackName)
			}
			if tt.wantRefuse == "" {
				if err != nil {
					t.Fatalf("want a hand-over, got %v", err)
				}
				if !strings.Contains(said, tt.wantSaid) {
					t.Errorf("answer says %q, want %q", said, tt.wantSaid)
				}
				return
			}
			var pe *platform.PlatformError
			if !errors.As(err, &pe) || pe.Code != platform.ErrInvalidZeropsYml {
				t.Fatalf("want an INVALID_ZEROPS_YML refusal, got %v (said %q)", err, said)
			}
			if !strings.Contains(pe.Message, tt.wantRefuse) || !strings.Contains(pe.Message, "webstage (setup web)") || !strings.Contains(pe.Suggestion, "hand over again") {
				t.Errorf("refusal lacks Zerops's words or the part: %s / %s", pe.Message, pe.Suggestion)
			}
		})
	}
}
