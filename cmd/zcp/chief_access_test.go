// Tests for: cmd/zcp/main.go chiefAccess — `zcp serve` reads the Chief it answers to
// from the Mate's state at start (docs/spec-mate.md §2.11).
package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
)

func TestChiefAccess_TheChiefHQNamesDecidesWhetherThisProjectServesOrgMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		mate       string
		file       string
		wantChief  bool
		wantStderr string
	}{
		{name: "a Chief naming this project is the Chief", mate: `{"rev":1,"projectId":"p-me","appId":null,"repos":[],"changes":[],"chief":{"projectId":"p-me"}}`, wantChief: true},
		{name: "a Chief naming another project is no Chief", mate: `{"rev":1,"projectId":"p-me","appId":null,"repos":[],"changes":[],"chief":{"projectId":"p-other"}}`},
		{name: "no Chief named is no Chief", mate: `{"rev":1,"projectId":"p-me","appId":null,"repos":[],"changes":[],"chief":null}`},
		{name: "a state HQ did not answer is no Chief, and says so", mate: "", wantStderr: "serving the single-project surface"},
		{name: "a state file naming this project is the Chief, and HQ is not asked", mate: "", file: `{"link":"linked","chief":{"projectId":"p-me"}}`, wantChief: true},
		{name: "a state file naming no Chief is no Chief, and HQ is not asked", mate: `{"rev":1,"projectId":"p-me","appId":null,"repos":[],"changes":[],"chief":{"projectId":"p-me"}}`, file: `{"link":"not-linked","chief":null}`},
		{name: "a state file without chief leaves the Chief to HQ", mate: `{"rev":1,"projectId":"p-me","appId":null,"repos":[],"changes":[],"chief":{"projectId":"p-me"}}`, file: `{"link":"linked","wake":[]}`, wantChief: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			id := hq.Identity{Origin: "https://hq.example.test", Key: "project-key", ProjectID: "p-me"}
			path := filepath.Join(t.TempDir(), "state.json")
			if tt.file != "" {
				if err := os.WriteFile(path, []byte(tt.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			id.State = hq.NewHQMateStateSource(hqtest.StateHQ(tt.mate, nil), id, path)
			var stderr bytes.Buffer

			chief := chiefAccess(id, &stderr)

			if chief != tt.wantChief {
				t.Fatalf("chief = %v, want %v (stderr %q)", chief, tt.wantChief, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.wantStderr) || (tt.wantStderr == "" && stderr.Len() != 0) {
				t.Errorf("stderr = %q, want it to hold %q", stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestChiefAccess_ANoIdentityContainerIsNoChiefAndSaysNothing(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	if chief := chiefAccess(hq.Identity{}, &stderr); chief || stderr.Len() != 0 {
		t.Errorf("chief = %v, stderr = %q; want neither", chief, stderr.String())
	}
}
