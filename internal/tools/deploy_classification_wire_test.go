// Tests for: tools/errwire.go FailureClassification field.
package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// TestErrorWire_FailureClassification pins the JSON wire shape of the
// new ErrorWire field. Agents discover the shape via response parsing,
// so the contract is "absent when nil; full struct when populated".
func TestErrorWire_FailureClassification(t *testing.T) {
	t.Parallel()

	t.Run("absent_when_nil", func(t *testing.T) {
		t.Parallel()
		pe := platform.NewPlatformError(platform.ErrSSHDeployFailed, "boom", "fix it")
		out := convertError(pe, WithFailureClassification(nil))
		body := getTextContent(t, out)
		if jsonContains(t, body, "failureClassification") {
			t.Errorf("nil classification should be omitted, got: %s", body)
		}
	})

	t.Run("populated_with_full_block", func(t *testing.T) {
		t.Parallel()
		c := &topology.DeployFailureClassification{
			Category:        topology.FailureClassCredential,
			LikelyCause:     "GIT_TOKEN missing",
			SuggestedAction: "set GIT_TOKEN via zerops_env",
			Signals:         []string{"transport:git-token-missing"},
		}
		pe := platform.NewPlatformError(platform.ErrGitTokenMissing, "GIT_TOKEN missing", "")
		out := convertError(pe, WithFailureClassification(c))
		body := getTextContent(t, out)

		var wire ErrorWire
		if err := json.Unmarshal([]byte(body), &wire); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if wire.FailureClassification == nil {
			t.Fatalf("FailureClassification missing from wire")
		}
		if wire.FailureClassification.Category != topology.FailureClassCredential {
			t.Errorf("Category = %q, want credential", wire.FailureClassification.Category)
		}
		if wire.FailureClassification.LikelyCause == "" {
			t.Error("LikelyCause empty")
		}
	})
}

func jsonContains(t *testing.T, body, key string) bool {
	t.Helper()
	var raw map[string]any
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	_, ok := raw[key]
	return ok
}

// TestClassifyTransportError_PromotesPreflightCodes pins that the tool-
// level shim recognizes preflight-style PlatformError codes and switches
// the FailureInput to PhasePreflight so preflight signals (DM-2,
// invalid-zerops-yaml, prerequisite-missing) match instead of falling
// through to the generic transport baseline.
func TestClassifyTransportError_PromotesPreflightCodes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		code string
	}{
		{"invalid-yaml", platform.ErrInvalidZeropsYml},
		{"prereq-missing", platform.ErrPrerequisiteMissing},
		{"preflight-failed", platform.ErrPreflightFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pe := platform.NewPlatformError(tc.code, "boom", "fix")
			got := classifyTransportError(pe, "", "")
			if got == nil {
				t.Fatal("expected classification, got nil")
			}
			if got.Category != topology.FailureClassConfig {
				t.Errorf("Category = %q, want config (preflight code)", got.Category)
			}
		})
	}
}

// silence unused-import warnings if context drops out of test builds.
var _ = context.Background
