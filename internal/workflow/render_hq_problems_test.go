package workflow

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// witness: internal/workflow/render.go | if next.MatesTurn() { → if next.Actor == "author" {
// witness: internal/workflow/render.go | case "person": → case "people":
func TestRenderHQProblems_HPTurn_EachActorsTurnIsSaid(t *testing.T) {
	t.Parallel()
	stage := hq.ProblemWhere{AppID: "app-1", Environment: "Stage", Service: "api"}
	for _, tc := range []struct {
		actor string
		where hq.ProblemWhere
		want  string
	}{
		{"author", stage, "- On Stage, api: It broke. You: Repair it."},
		{"application-mate", stage, "- On Stage, api: It broke. You: Repair it."},
		{"person", stage, "- On Stage, api: It broke. A person does this, not you; tell them once: Repair it."},
		{"administrator", stage, "- On Stage, api: It broke. An administrator of the organisation does this, not you; tell the person once: Repair it."},
		{"owner", stage, "- On Stage, api: It broke. The owner of the organisation does this, not you; tell the person once: Repair it."},
		{"hq-operator", stage, "- On Stage, api: It broke. Mate's operator does this; it waits for them."},
		{"none", stage, "- On Stage, api: It broke."},
		{"reviewer", stage, "- On Stage, api: It broke. reviewer: Repair it."},
		{"", stage, "- On Stage, api: It broke. Repair it."},
		{"none", hq.ProblemWhere{AppID: "app-1", Environment: "Stage"}, "- On Stage: It broke."},
		{"none", hq.ProblemWhere{AppID: "app-1", Service: "api"}, "- On api: It broke."},
		{"none", hq.ProblemWhere{AppID: "app-1"}, "- In the application: It broke."},
	} {
		got := RenderHQProblems([]hq.Problem{{Code: "broken", What: "It\nbroke", Where: tc.where, Next: hq.ProblemNext{Actor: tc.actor, Action: "Repair it."}}})
		if !strings.Contains(got, tc.want+" (code broken; application app-1") {
			t.Errorf("ASSERTION: actor %q reads %q, got:\n%s", tc.actor, tc.want, got)
		}
		if strings.Contains(got, "{") {
			t.Errorf("ASSERTION: a finding is told without JSON, got:\n%s", got)
		}
	}
}
