package workflow

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/content"
)

// witness: internal/workflow/build_plan.go | map[string]string{"action": "status"}, → map[string]string{"action": "iterate", "workflow": "bootstrap"},
func TestBootstrapGuide_BGCONTINUE_ActivePlanNamesAnActionTheDispatcherTakes(t *testing.T) {
	t.Parallel()
	plan := BuildPlan(planEnvelope(PhaseBootstrapActive))
	action := plan.Primary.Args["action"]
	if action != "status" || !slices.Contains(content.AcceptedWorkflowActions, action) {
		t.Errorf("bootstrap-active primary action = %q, want status, one the dispatcher takes", action)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "sessions", "old.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"version":"1","sessionId":"old","workflow":"bootstrap","iteration":3,"intent":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if st, err := LoadSessionByID(dir, "old"); err != nil || st.Workflow != "bootstrap" {
		t.Errorf("an older session with an iteration counter: %+v, %v", st, err)
	}
}
