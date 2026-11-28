package tools

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
)

// witness: internal/tools/work_build.go | case facts.setupFiles: → case facts.setupFiles && !facts.bootstrappedOrImportedSinceCut:
func TestWorkBuildTrigger_HCWorkTrigger_PicksFirstRequiredBuild(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		facts workBuildFacts
		want  hq.PreviewBuildTrigger
	}{
		{"first version", workBuildFacts{firstVersion: true}, "first_version"},
		{"setup files", workBuildFacts{setupFiles: true}, "setup_files"},
		{"bootstrap or import since cut", workBuildFacts{bootstrappedOrImportedSinceCut: true}, "parts_changed"},
		{"stage set changed", workBuildFacts{stageSetChanged: true}, "parts_changed"},
		{"part has no stage", workBuildFacts{pairMissing: true}, "pair_missing"},
		{"ordinary diff", workBuildFacts{}, ""},
		{"first version before other triggers", workBuildFacts{firstVersion: true, setupFiles: true, stageSetChanged: true, pairMissing: true}, "first_version"},
		{"setup files before changed parts", workBuildFacts{setupFiles: true, bootstrappedOrImportedSinceCut: true, pairMissing: true}, "setup_files"},
		{"changed parts before missing stage", workBuildFacts{stageSetChanged: true, pairMissing: true}, "parts_changed"},
		{"setup repository", workBuildFacts{setupRepository: true, firstVersion: true, setupFiles: true, bootstrappedOrImportedSinceCut: true, stageSetChanged: true, pairMissing: true}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := workBuildTrigger(tt.facts); got != tt.want {
				t.Errorf("trigger = %q, want %q", got, tt.want)
			}
		})
	}
}

// witness: internal/tools/work_build.go | build.Head == head && build.Main == main → build.Head == head && build.Main != ""
func TestDescribeAdmits_HCWorkAdmit_RequiresAPassForHeadAndMain(t *testing.T) {
	t.Parallel()
	const head, main = "draft-head", "current-main"
	for _, tt := range []struct {
		name    string
		trigger hq.PreviewBuildTrigger
		build   *hq.PreviewBuild
		want    hq.PreviewBuildTrigger
	}{
		{"ordinary draft", "", nil, ""},
		{"requested build", "asked", nil, ""},
		{"no work build", "first_version", nil, "first_version"},
		{"passed", "setup_files", &hq.PreviewBuild{Origin: "work", State: "passed", Head: head, Main: main}, ""},
		{"other head", "setup_files", &hq.PreviewBuild{Origin: "work", State: "passed", Head: "earlier-head", Main: main}, "setup_files"},
		{"older main", "parts_changed", &hq.PreviewBuild{Origin: "work", State: "passed", Head: head, Main: "earlier-main"}, "parts_changed"},
		{"accept passed", "first_version", &hq.PreviewBuild{Origin: "accept", State: "passed", Head: head, Main: main}, "first_version"},
		{"queued", "first_version", &hq.PreviewBuild{Origin: "work", State: "queued", Head: head}, "first_version"},
		{"failed", "pair_missing", &hq.PreviewBuild{Origin: "work", State: "failed", Head: head, Main: main}, "pair_missing"},
		{"stopped", "setup_files", &hq.PreviewBuild{Origin: "work", State: "stopped", Head: head, Main: main}, "setup_files"},
		{"void", "setup_files", &hq.PreviewBuild{Origin: "work", State: "void", Head: head, Main: main}, "setup_files"},
		{"unavailable", "setup_files", &hq.PreviewBuild{Origin: "work", State: "unavailable", Head: head, Main: main}, "setup_files"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := describeAdmits(tt.trigger, tt.build, head, main); got != tt.want {
				t.Errorf("refusal = %q, want %q", got, tt.want)
			}
		})
	}
}

// witness: internal/hq/self.go | json:"firstVersion,omitempty" → json:"firstRelease,omitempty"
func TestWorkBuildState_HCWorkState_KeepsHQsVerdictAndWorkBuild(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, firstVersion string
		want               bool
	}{
		{"first", "true", true},
		{"merged", "false", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const head, main = hqtest.PreviewHead, hqtest.PreviewMain
			path := filepath.Join(t.TempDir(), "state.json")
			body := `{"link":"linked","mate":{"rev":1,"projectId":"project","chief":null,"appId":"app",` +
				`"repos":[{"name":"code","mainHead":"` + main + `","firstVersion":` + tt.firstVersion + `}],` +
				`"previewBuilds":[],"changes":[{"repo":"code","number":7,"state":"open","head":"` + head + `","acceptedHead":null,` +
				`"previewBuild":{"id":"build-1","repo":"code","number":7,"head":"` + head + `","main":"` + main + `",` +
				`"origin":"work","trigger":"first_version","state":"passed",` +
				`"parts":[{"part":"apistage","setup":"api","stage":"apistage","outcome":"ok"}]}}]}}`
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			doc, err := hq.NewFileMateStateSource(path, "project").Read()
			if err != nil {
				t.Fatal(err)
			}
			state, err := doc.Heard()
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Repos) != 1 || len(state.Changes) != 1 {
				t.Fatalf("decoded %d repositories and %d changes, want one of each", len(state.Repos), len(state.Changes))
			}
			if first := state.Repos[0].FirstVersion; first == nil || *first != tt.want {
				t.Errorf("firstVersion = %v, want %t", first, tt.want)
			}
			build := state.Changes[0].PreviewBuild
			if build == nil || build.ID != "build-1" || build.Trigger != "first_version" ||
				describeAdmits("first_version", build, head, main) != "" || len(build.Parts) != 1 || build.Parts[0].Outcome != "ok" {
				t.Errorf("terminal work build = %+v", build)
			}
		})
	}
}
