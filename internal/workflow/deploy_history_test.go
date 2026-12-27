package workflow

import (
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/content/atoms/develop-failed-build-recover.md | serviceStatus: [READY_TO_DEPLOY, FAILED, ACTION_FAILED, CONTAINER_FAILED, REPAIR_FAILED] → serviceStatus: [READY_TO_DEPLOY, FAILED]
func TestDeployHistory_DHRecover_GuidanceForEachFailedWord(t *testing.T) {
	t.Parallel()
	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"FAILED", "ACTION_FAILED", "CONTAINER_FAILED", "REPAIR_FAILED"} {
		matches, err := Synthesize(StateEnvelope{Phase: PhaseDevelopActive, Environment: EnvContainer, Services: []ServiceSnapshot{{
			Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeDev,
			CloseDeployMode: topology.CloseModeAuto, Bootstrapped: true, Deployed: true, Status: platform.ReadServiceStatus(word), DeployHistory: "failed",
		}}}, corpus)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(matches, func(m MatchedRender) bool { return m.AtomID == "develop-failed-build-recover" }) {
			t.Errorf("a %s service with a failed deploy gets no recovery guidance", word)
		}
	}
}

// witness: internal/workflow/bootstrap_guide_assembly.go | status.Stands() != platform.RunFailed → !status.Is(platform.ServiceStatusFailed)
func TestDeployHistory_DHWords_EachFailedWordCarriesItsHistory(t *testing.T) {
	t.Parallel()
	for word, want := range map[string]string{
		"READY_TO_DEPLOY": "failed", "FAILED": "failed", "ACTION_FAILED": "failed", "CONTAINER_FAILED": "failed", "REPAIR_FAILED": "failed",
		"ACTIVE": "ok", "SCALING": "ok", "STOPPED": "ok", "": "ok",
	} {
		if got := deployHistoryFor(platform.ReadServiceStatus(word), "failed"); got != want {
			t.Errorf("deploy history of a %q service = %q, want %q", word, got, want)
		}
	}
	if got := deployHistoryFor(platform.ReadServiceStatus("CONTAINER_FAILED"), ""); got != "ok" {
		t.Errorf("deploy history not yet read = %q, want ok", got)
	}
}
