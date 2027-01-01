package workflow

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// witness: internal/workflow/render.go | if problem.MatesTurn { → if !problem.MatesTurn {
// witness: internal/workflow/render.go | case "person": → case "people":
func TestRenderHQProblems_HPTurn_EachActorsTurnIsSaid(t *testing.T) {
	t.Parallel()
	stage := hq.ProblemWhere{AppID: "app-1", Environment: "Stage", Service: "api"}
	for _, tc := range []struct {
		actor string
		mine  bool
		where hq.ProblemWhere
		want  string
	}{
		{"author", true, stage, "- On Stage, api: It broke. You: Repair it."},
		{"application-mate", true, stage, "- On Stage, api: It broke. You: Repair it."},
		{"author", false, hq.ProblemWhere{AppID: "app-1", Tier: "stage", Change: 7}, "- On stage: It broke. For the author of change #7: Repair it."},
		{"person", false, stage, "- On Stage, api: It broke. A person does this; tell them once: Repair it."},
		{"administrator", false, stage, "- On Stage, api: It broke. An administrator of the organization does this, not you; tell the person once: Repair it."},
		{"owner", false, stage, "- On Stage, api: It broke. The owner of the organization does this, not you; tell the person once: Repair it."},
		{"hq-operator", false, stage, "- On Stage, api: It broke. Mate's operator does this, not you: Repair it."},
		{"none", false, stage, "- On Stage, api: It broke."},
		{"reviewer", false, stage, "- On Stage, api: It broke. reviewer: Repair it."},
		{"", false, stage, "- On Stage, api: It broke. Repair it."},
		{"none", false, hq.ProblemWhere{AppID: "app-1", Environment: "Stage"}, "- On Stage: It broke."},
		{"none", false, hq.ProblemWhere{AppID: "app-1", Service: "api"}, "- On api: It broke."},
		{"none", false, hq.ProblemWhere{AppID: "app-1"}, "- In the application: It broke."},
		{"none", false, hq.ProblemWhere{AppID: "app-1", Service: "api\nweb"}, "- On api web: It broke."},
	} {
		got := RenderHQProblems([]HQProblem{{MatesTurn: tc.mine, Problem: hq.Problem{Code: "broken", What: "It\nbroke", Where: tc.where, Rule: hq.ProblemRule{InstancePath: "/services/a\nb"}, Next: hq.ProblemNext{Actor: tc.actor, Action: "Repair it."}}}})
		if !strings.Contains(got, tc.want+" (code broken; application app-1") {
			t.Errorf("ASSERTION: actor %q reads %q, got:\n%s", tc.actor, tc.want, got)
		}
		if strings.Count(got, "\n") != 4 {
			t.Errorf("ASSERTION: a finding is one line, got:\n%s", got)
		}
		if strings.Contains(got, "{") {
			t.Errorf("ASSERTION: a finding is told without JSON, got:\n%s", got)
		}
	}
}

// witness: internal/workflow/render.go | {"settings", problemSettings(evidence.Settings)}, → {"settings", ""},
func TestRenderHQProblems_HPSettings_TheSettingsOfAFindingAreSaid(t *testing.T) {
	t.Parallel()
	got := RenderHQProblems([]HQProblem{{Problem: hq.Problem{Code: "ha_needs_copies", What: "It broke", Evidence: &hq.ProblemEvidence{Settings: []hq.ProblemSetting{
		{Service: "api", Field: "minContainers", To: json.RawMessage("2")},
		{Service: "db", Field: "mode", To: json.RawMessage("\"HA\"")},
		{Service: "cache", Field: "profileOverrides.maxmemory-policy", To: json.RawMessage("null")},
	}}}}})
	if want := "settings api minContainers to 2, db mode to HA, cache profileOverrides.maxmemory-policy to the default"; !strings.Contains(got, want) {
		t.Errorf("ASSERTION: a finding names the settings HQ would change, %q, got:\n%s", want, got)
	}
}
