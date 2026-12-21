package tools

import (
	"context"
	"strings"
	"testing"
)

// witness: internal/tools/workflow_launch_production.go | 	wantSetup := r.SetupName → 	wantSetup := setupNameProd
func TestLaunchSource_LSOverride_GateChecksTheSetupEachRuntimePromotes(t *testing.T) {
	t.Parallel()
	ssh := &stubSSHDeployer{responses: map[string][]byte{
		"git rev-parse HEAD":   []byte("sha\n"),
		"git remote get-url":   []byte("https://github.com/example/myapp\n"),
		"/var/www/zerops.yaml": []byte("zerops:\n  - setup: worker\n    build:\n      base: nodejs@22\n    run:\n      base: nodejs@22\n      start: node worker.js\n"),
	}}
	tests := []struct {
		name        string
		promotables []LaunchPromotableInput
		wantBlocked string
	}{
		{"the override names a setup the yaml carries", []LaunchPromotableInput{{Hostname: "app", ProdSetupNameOverride: "worker"}}, ""},
		{"without the override the default prod setup is missing", []LaunchPromotableInput{{Hostname: "app"}}, "setup: prod"},
		{"a second runtime's missing setup refuses", []LaunchPromotableInput{{Hostname: "app", ProdSetupNameOverride: "worker"}, {Hostname: "app", ProdSetupNameOverride: "api"}}, "setup: api"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			input := WorkflowInput{Workflow: workflowLaunchProduction, TargetService: "app", Promotables: tt.promotables, ProductionProjectName: "myapp-prod"}
			_, _, blocker := readAndValidateSourceState(context.Background(), pLP3MockClient(), ssh, pLP3ContainerRuntime(), nil, input, "src", t.TempDir(), "lid", false)
			if tt.wantBlocked == "" {
				if blocker != nil {
					t.Fatalf("gate refused a launch whose setup exists under its override:\n%s", extractText(blocker))
				}
				return
			}
			if blocker == nil {
				t.Fatalf("gate passed; want a refusal naming %q", tt.wantBlocked)
			}
			if text := extractText(blocker); !strings.Contains(text, tt.wantBlocked) {
				t.Errorf("refusal does not name %q:\n%s", tt.wantBlocked, text)
			}
		})
	}
}
