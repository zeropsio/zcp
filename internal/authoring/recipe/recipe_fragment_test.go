package recipe

import (
	"path/filepath"
	"strings"
	"testing"
)

// witness: internal/authoring/recipe/plan.go | 		if len(bodies) > 0 { → 		if false {
func TestReadPlan_RFCLAUDEMD_LegacySubslotsFoldAndStitch(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	legacy := &Plan{
		Slug:      "synth",
		Framework: "nest",
		Codebases: []Codebase{
			{Hostname: "api", Role: RoleAPI, BaseRuntime: "nodejs@22"},
			{Hostname: "app", Role: RoleFrontend, BaseRuntime: "nodejs@22"},
		},
		Fragments: map[string]string{
			"codebase/api/claude-md/service-facts": "## Build & run\n\n- npm test",
			"codebase/api/claude-md/notes":         "## Dev loop\n\n- npm run start:dev",
			// app's single slot is authored; its sub-slot was never stitched.
			"codebase/app/claude-md":       "## Build & run\n\n- npm run build",
			"codebase/app/claude-md/notes": "## Stale\n\n- never published",
		},
	}
	if err := WritePlan(root, legacy); err != nil {
		t.Fatal(err)
	}
	plan, err := ReadPlan(root)
	if err != nil {
		t.Fatal(err)
	}
	for id := range plan.Fragments {
		if strings.HasPrefix(id, "codebase/api/claude-md/") {
			t.Errorf("folded sub-slot %s still in the plan after ReadPlan", id)
		}
	}
	body, missing, err := AssembleCodebaseClaudeMD(plan, "api")
	if err != nil || len(missing) != 0 {
		t.Fatalf("stitch api CLAUDE.md: missing=%v err=%v", missing, err)
	}
	for _, want := range []string{"npm test", "npm run start:dev"} {
		if !strings.Contains(body, want) {
			t.Errorf("api CLAUDE.md lacks the folded body %q", want)
		}
	}
	if plan.Fragments["codebase/app/claude-md"] != "## Build & run\n\n- npm run build" {
		t.Errorf("app's authored single slot changed: %q", plan.Fragments["codebase/app/claude-md"])
	}
	// app's unstitched sub-slot body survives the next plan write.
	if err := WritePlan(root, plan); err != nil {
		t.Fatal(err)
	}
	again, err := ReadPlan(root)
	if err != nil {
		t.Fatal(err)
	}
	if again.Fragments["codebase/app/claude-md/notes"] != "## Stale\n\n- never published" {
		t.Errorf("app's sub-slot body lost beside its authored single slot: %q", again.Fragments["codebase/app/claude-md/notes"])
	}

	dir := t.TempDir()
	store := NewStore(dir)
	if _, err := store.OpenOrCreate("synth-showcase", filepath.Join(dir, "run")); err != nil {
		t.Fatal(err)
	}
	sess, _ := store.Get("synth-showcase")
	sess.Plan = syntheticShowcasePlan()
	for _, id := range []string{"codebase/api/claude-md/service-facts", "codebase/api/claude-md/notes"} {
		res := dispatch(t.Context(), store, RecipeInput{
			Action: "record-fragment", Slug: "synth-showcase",
			FragmentID: id, Fragment: "## Notes\n\n- body",
		})
		if res.OK {
			t.Errorf("record-fragment accepted the old id %s", id)
		}
	}
}
