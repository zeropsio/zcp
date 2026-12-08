// Tests for: cmd/zcp/main.go chiefAccess — `zcp serve` reads the Chief it answers to
// from the Mate's state at start (docs/spec-mate.md §2.11).
package main

import (
	"bytes"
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
		wantChief  bool
		wantStderr string
	}{
		{name: "a Chief naming this project is the Chief", mate: `{"rev":1,"projectId":"p-me","appId":null,"repos":[],"changes":[],"chief":{"projectId":"p-me"}}`, wantChief: true},
		{name: "a Chief naming another project is no Chief", mate: `{"rev":1,"projectId":"p-me","appId":null,"repos":[],"changes":[],"chief":{"projectId":"p-other"}}`},
		{name: "no Chief named is no Chief", mate: `{"rev":1,"projectId":"p-me","appId":null,"repos":[],"changes":[],"chief":null}`},
		{name: "a state HQ did not answer is no Chief, and says so", mate: "", wantStderr: "serving the single-project surface"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			id := hq.Identity{Origin: "https://hq.example.test", Key: "project-key", ProjectID: "p-me"}
			id.State = hq.NewHQMateStateSource(hqtest.StateHQ(tt.mate, nil), id, filepath.Join(t.TempDir(), "state.json"))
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
