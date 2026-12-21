package recipe

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// witness: internal/authoring/recipe/handlers.go | if !strings.Contains(in.DispatchedPrompt, indexPath) { → if false {
func TestVerifyDispatch_RBVERIFY_MultiFileKindsCheckEmittedIndex(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	store := NewStore(dir)
	if _, err := store.OpenOrCreate("synth-showcase", filepath.Join(dir, "run")); err != nil {
		t.Fatalf("OpenOrCreate: %v", err)
	}
	sess, _ := store.Get("synth-showcase")
	sess.Plan = syntheticShowcasePlan()

	cases := []struct {
		briefKind string
		codebase  string
		phase     Phase
	}{
		{briefKind: "codebase-content", codebase: "api", phase: PhaseCodebaseContent},
		{briefKind: "env-content", phase: PhaseEnvContent},
		{briefKind: "refinement", phase: PhaseRefinement},
	}
	for _, tc := range cases {
		sess.Current = tc.phase
		built := dispatch(t.Context(), store, RecipeInput{
			Action: "build-subagent-prompt", Slug: "synth-showcase",
			BriefKind: tc.briefKind, Codebase: tc.codebase,
		})
		if !built.OK || built.BriefPath == "" {
			t.Fatalf("%s: build-subagent-prompt: ok=%v briefPath=%q err=%q", tc.briefKind, built.OK, built.BriefPath, built.Error)
		}
		faithful := dispatch(t.Context(), store, RecipeInput{
			Action: "verify-subagent-dispatch", Slug: "synth-showcase",
			BriefKind: tc.briefKind, Codebase: tc.codebase,
			DispatchedPrompt: "Read " + built.BriefPath + " and each part it lists.\n",
		})
		if !faithful.OK {
			t.Errorf("%s: faithful dispatch refused: %q", tc.briefKind, faithful.Error)
		}
		paraphrased := dispatch(t.Context(), store, RecipeInput{
			Action: "verify-subagent-dispatch", Slug: "synth-showcase",
			BriefKind: tc.briefKind, Codebase: tc.codebase,
			DispatchedPrompt: "Write the content for this recipe.\n",
		})
		if paraphrased.OK {
			t.Errorf("%s: dispatch naming no index passed verify", tc.briefKind)
		}
		// A part the index lists that is gone fails the check.
		index, err := os.ReadFile(built.BriefPath)
		if err != nil {
			t.Fatal(err)
		}
		parts := readOrderPaths(string(index))
		if len(parts) == 0 {
			t.Fatalf("%s: index lists no parts", tc.briefKind)
		}
		if err := os.Remove(parts[len(parts)-1]); err != nil {
			t.Fatal(err)
		}
		missing := dispatch(t.Context(), store, RecipeInput{
			Action: "verify-subagent-dispatch", Slug: "synth-showcase",
			BriefKind: tc.briefKind, Codebase: tc.codebase,
			DispatchedPrompt: "Read " + built.BriefPath + "\n",
		})
		if missing.OK || !strings.Contains(missing.Error, "brief part") {
			t.Errorf("%s: missing part not caught: ok=%v err=%q", tc.briefKind, missing.OK, missing.Error)
		}
	}
}

// witness: internal/authoring/recipe/briefs_subagent_prompt.go | case BriefScaffold, BriefCodebaseContent, BriefClaudeMDAuthor: → case BriefScaffold:
func TestBuildBrief_RBCODEBASE_CodebaseContentBindsPlanCodebase(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	store := NewStore(dir)
	if _, err := store.OpenOrCreate("synth-showcase", filepath.Join(dir, "run")); err != nil {
		t.Fatalf("OpenOrCreate: %v", err)
	}
	sess, _ := store.Get("synth-showcase")
	sess.Plan = syntheticShowcasePlan()

	res := dispatch(t.Context(), store, RecipeInput{
		Action: "build-brief", Slug: "synth-showcase",
		BriefKind: "codebase-content", Codebase: "api",
	})
	if !res.OK || res.Brief == nil || res.Brief.Body == "" {
		t.Fatalf("build-brief codebase-content: ok=%v err=%q", res.OK, res.Error)
	}
}

// witness: internal/authoring/recipe/handlers.go | dir := multiFileBriefDir(sess.OutputRoot, kind, cb.Hostname) → dir := multiFileBriefDir(sess.OutputRoot, kind, in.Codebase+cb.Hostname)
func TestVerifyDispatch_RBPHASEDIR_PlanWideKindIgnoresCarriedCodebase(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	store := NewStore(dir)
	if _, err := store.OpenOrCreate("synth-showcase", filepath.Join(dir, "run")); err != nil {
		t.Fatalf("OpenOrCreate: %v", err)
	}
	sess, _ := store.Get("synth-showcase")
	sess.Plan = syntheticShowcasePlan()
	sess.Current = PhaseEnvContent

	in := RecipeInput{Action: "build-subagent-prompt", Slug: "synth-showcase", BriefKind: "env-content", Codebase: "api"}
	built := dispatch(t.Context(), store, in)
	if !built.OK || built.BriefPath == "" {
		t.Fatalf("build-subagent-prompt: ok=%v briefPath=%q err=%q", built.OK, built.BriefPath, built.Error)
	}
	in.Action = "verify-subagent-dispatch"
	in.DispatchedPrompt = "Read " + built.BriefPath + " and each part it lists.\n"
	if res := dispatch(t.Context(), store, in); !res.OK {
		t.Errorf("verify refused the index build returned for the same arguments: %q", res.Error)
	}
}
