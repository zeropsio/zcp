package tools

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/workflow"
)

const actionableProblem = `{"code":"recipe_invalid","what":"The declared minimum CPU is invalid","where":{"appId":"app-1","projectId":"project-1","environment":"Production","service":"api","tier":"production","file":"production/import.yaml","repo":"group","change":7,"head":"bad-head","releaseTag":"v1.2.3","operationId":"operation-1"},"rule":{"source":"zerops-schema","code":"minimum","schemaUrl":"https://schema.example/import.json","schemaDigest":"sha256:abc","schemaPath":"/properties/minCpu/minimum","instancePath":"/services/0/minCpu"},"next":{"actor":"Mate","action":"Correct the minimum CPU and propose the corrected tier","target":"production/import.yaml"},"evidence":{"processId":"process-1","appVersionId":"version-1","logUrl":"https://logs.example/process-1"}}`

// problemState sets the state HQ answers the tool.
func problemState(t *testing.T, lab *hqLab, fields string) {
	t.Helper()
	lab.snapshotMate(t.Context())
	mate := lab.hq.answeredMate(t)
	var extra map[string]json.RawMessage
	if err := json.Unmarshal([]byte(fields), &extra); err != nil {
		t.Fatal(err)
	}
	maps.Copy(mate, extra)
	raw, err := json.Marshal(mate)
	if err != nil {
		t.Fatal(err)
	}
	lab.hq.answerMate(raw)
}

func problemToolResult(t *testing.T, lab *hqLab, fields string, develop bool) string {
	t.Helper()
	problemState(t, lab, fields)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, lab.mock, lab.hq.client(), labMate, nil,
		workflow.NewEngine(lab.stateDir, workflow.EnvContainer, nil), nil, lab.stateDir, "", nil, lab.ssh, lab.rt, "")
	input := map[string]any{"action": "status"}
	if develop {
		input = map[string]any{"action": "start", "workflow": "develop", "intent": "fix the login", "scope": []string{"appdev"}}
	}
	result := callTool(t, srv, "zerops_workflow", input)
	var text strings.Builder
	for _, content := range result.Content {
		if block, ok := content.(*mcp.TextContent); ok {
			text.WriteString(block.Text + "\n")
		}
	}
	resultText := text.String()
	if result.IsError && strings.Contains(resultText, "zcp-envelope") {
		t.Error("ASSERTION: an error with HQ findings must not fabricate a lifecycle envelope")
	}
	if blocks := strings.Split(resultText, "```json zcp-envelope"); len(blocks) > 1 && strings.Contains(strings.Split(blocks[len(blocks)-1], "```")[0], "The declared minimum CPU is invalid") {
		t.Error("ASSERTION: HQ findings belong to the tool text, off the lifecycle wire")
	}
	return resultText
}

func assertActionableProblem(t *testing.T, text string) {
	t.Helper()
	for _, want := range []string{"The declared minimum CPU is invalid", "app-1", "Production", "api", "production/import.yaml", "zerops-schema", "/properties/minCpu/minimum", "/services/0/minCpu", "Mate", "Correct the minimum CPU and propose the corrected tier", "operation-1", "https://logs.example/process-1"} {
		if !strings.Contains(text, want) {
			t.Errorf("ASSERTION: HQ finding must retain %q in tool output", want)
		}
	}
}

func TestHQProblems_NoOpenChange_StatusAndDevelopReportHQFinding(t *testing.T) {
	// non-parallel: lab setup uses process-wide test credentials.
	for _, develop := range []bool{false, true} {
		name := "status"
		if develop {
			name = "develop"
		}
		t.Run(name, func(t *testing.T) {
			lab := newHQLab(t)
			text := problemToolResult(t, lab, `{"changes":[],"problems":[`+actionableProblem+`]}`, develop)
			assertActionableProblem(t, text)
		})
	}
}

func TestHQProblems_PresentProblems_EachStatusReadsNewFindings(t *testing.T) {
	// non-parallel: lab setup uses process-wide test credentials.
	lab := newHQLab(t)
	first := problemToolResult(t, lab, `{"changes":[],"problems":[]}`, false)
	if strings.Contains(first, "The declared minimum CPU is invalid") {
		t.Error("ASSERTION: the first status must not report a finding HQ has not added")
	}
	second := problemToolResult(t, lab, `{"changes":[],"problems":[`+actionableProblem+`]}`, false)
	assertActionableProblem(t, second)
}

func TestHQProblems_NoRepositories_DevelopStillReportsHQFinding(t *testing.T) {
	// non-parallel: lab setup uses process-wide test credentials.
	lab := newHQLab(t)
	lab.stateDir = t.TempDir()
	text := problemToolResult(t, lab, `{"changes":[],"problems":[`+actionableProblem+`]}`, true)
	assertActionableProblem(t, text)
}

func TestHQProblems_RepositoriesWithoutProblems_EachStatusReadsNewFindings(t *testing.T) {
	// non-parallel: lab setup uses process-wide test credentials.
	lab := newHQLab(t)
	first := problemToolResult(t, lab, `{"changes":[]}`, false)
	if strings.Contains(first, "The declared minimum CPU is invalid") {
		t.Error("ASSERTION: status must not invent a finding when HQ omits problems")
	}
	second := problemToolResult(t, lab, `{"changes":[],"problems":[`+actionableProblem+`]}`, false)
	assertActionableProblem(t, second)
}

func TestHQProblems_InvalidGroupHead_StatusReportsValidationFinding(t *testing.T) {
	// non-parallel: lab setup uses process-wide test credentials.
	lab := newHQLab(t)
	text := problemToolResult(t, lab, `{"changes":[{"number":7,"repos":[{"repo":"group","head":"bad-head"}],"state":"open","recipeValidation":{"head":"bad-head","state":"invalid","problems":[`+actionableProblem+`]}}]}`, false)
	assertActionableProblem(t, text)
}

func TestHQProblems_OmittedProblems_StatusOutputUnchanged(t *testing.T) {
	// non-parallel: lab setup uses process-wide test credentials.
	lab := newHQLab(t)
	old := problemToolResult(t, lab, `{}`, false)
	empty := problemToolResult(t, lab, `{"problems":[]}`, false)
	// The envelope's generated timestamp varies; compare the entire prose.
	old = strings.Split(old, "```json zcp-envelope")[0]
	empty = strings.Split(empty, "```json zcp-envelope")[0]
	if old != empty {
		t.Errorf("ASSERTION: omitted findings read as none\nomitted:\n%s\nempty:\n%s", old, empty)
	}
	if strings.Contains(old, "HQ problems") {
		t.Error("ASSERTION: omitted findings add no problems section")
	}
}

func TestHQProblems_RepeatedAndDistinctFindings_StatusPreservesHQFindings(t *testing.T) {
	// non-parallel: lab setup uses process-wide test credentials.
	lab := newHQLab(t)
	distinct := strings.ReplaceAll(actionableProblem, "The declared minimum CPU is invalid", "The production tier could not be read")
	text := problemToolResult(t, lab, `{"problems":[`+actionableProblem+`],"changes":[{"number":7,"repos":[{"repo":"group","head":"bad-head"}],"problems":[`+actionableProblem+`],"recipeValidation":{"head":"bad-head","state":"unavailable","problems":[`+distinct+`]}}]}`, false)
	if n := strings.Count(text, "The declared minimum CPU is invalid"); n != 1 {
		t.Errorf("ASSERTION: repeated HQ findings appear once, got %d", n)
	}
	if !strings.Contains(text, "The production tier could not be read") {
		t.Error("ASSERTION: distinct validation findings must survive beside change findings")
	}
}

// witness: internal/tools/hq_change_status.go | return append(mine, others...), err → return append(others, mine...), err
func TestHQProblems_HFMineFirst_TheMatesTurnIsToldFirst(t *testing.T) {
	// non-parallel: lab setup uses process-wide test credentials.
	lab := newHQLab(t)
	finding := func(what, actor string) string {
		return `{"code":"c","what":"` + what + `","where":{"appId":"app-1"},"rule":{"source":"hq"},"next":{"actor":"` + actor + `","action":"Do it."}}`
	}
	text := problemToolResult(t, lab, `{"changes":[],"problems":[`+strings.Join([]string{
		finding("Person one", "person"), finding("Mate one", "application-mate"), finding("Person two", "person"), finding("Mate two", "author"),
	}, ",")+`]}`, false)
	last := -1
	for _, what := range []string{"Mate one", "Mate two", "Person one", "Person two"} {
		at := strings.Index(text, what)
		if at <= last {
			t.Errorf("ASSERTION: %q is told out of turn in:\n%s", what, text)
		}
		last = at
	}
}

func authorFinding(what, change string) string {
	return `{"code":"c","what":"` + what + `","where":{"appId":"app-1"` + change + `},"rule":{"source":"hq"},"next":{"actor":"author","action":"Push it."}}`
}

// witness: internal/tools/hq_change_status.go | deploy && c.State == hq.ChangeMerged → c.State == hq.ChangeMerged
// witness: internal/tools/hq_change_status.go | c.Number == finding.Where.Change && → true &&
func TestHQProblems_HFOwnChange_AnotherChangesAuthorIsNotTheMate(t *testing.T) {
	// non-parallel: lab setup uses process-wide test credentials.
	lab := newHQLab(t)
	text := problemToolResult(t, lab, `{"changes":[{"number":8,"repos":[{"repo":"group","head":"head-8"}],"state":"open"},{"number":9,"repos":[{"repo":"group","head":"head-9"}],"state":"merged"}],"problems":[`+strings.Join([]string{
		authorFinding("Another Mate's", `,"change":7`), authorFinding("Merged", `,"change":9`), authorFinding("Own open", `,"change":8`), authorFinding("On main", ""),
	}, ",")+`]}`, false)
	for _, want := range []string{"Own open. You: Push it.", "On main. You: Push it.", "Another Mate's. For the author of change #7: Push it.", "Merged. For the author of change #9: Push it."} {
		if !strings.Contains(text, want) {
			t.Errorf("ASSERTION: status says %q, got:\n%s", want, text)
		}
	}
}

func deploymentTurn(t *testing.T, changes, change string) string {
	t.Helper()
	finding := authorFinding("Deployment", `,"operationId":"deploy:42"`+change)
	mate := `{"projectId":"project","rev":1,"chief":null,"appId":"app-1","changes":` + changes + `,"problems":[` + finding + `]}`
	id := hq.Identity{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}
	id.State = hq.NewHQMateStateSource(hqtest.StateHQ(mate, nil), id, filepath.Join(t.TempDir(), "state.json"))
	problems, err := hqStateProblems(id.ReadMate(hq.MatePartChanges, hq.MatePartProblems))
	if err != nil {
		t.Fatal(err)
	}
	return workflow.RenderHQProblems(problems)
}

// witness: internal/tools/hq_change_status.go | deploy && c.State == hq.ChangeMerged → false
func TestHQProblems_HFDeploy_AuthorAfterMerge(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ changes, want string }{
		{`[{"number":9,"state":"merged","repos":[{"repo":"group","head":"head-9"}]}]`, "Deployment. You: Push it."},
		{`[{"number":9,"state":"open","repos":[{"repo":"group","head":"head-9"}]}]`, "Deployment. You: Push it."},
		{`[{"number":10,"state":"merged","repos":[{"repo":"group","head":"head-10"}]},{"number":9,"state":"merged","repos":[{"repo":"group","head":"head-9"}]}]`, "Deployment. You: Push it."},
		{`[{"number":8,"state":"merged","repos":[{"repo":"group","head":"head-8"}]}]`, "Deployment. For the author of change #9: Push it."},
		{`[{"number":9,"state":"closed","repos":[{"repo":"group","head":"head-9"}]}]`, "Deployment. For the author of change #9: Push it."},
		{`[]`, "Deployment. For the author of change #9: Push it."},
	} {
		if got := deploymentTurn(t, tt.changes, `,"change":9`); !strings.Contains(got, tt.want) {
			t.Errorf("changes %s: want %q, got %s", tt.changes, tt.want, got)
		}
	}
}

// witness: internal/tools/hq_change_status.go | return !deploy && finding.Where.Change == 0 → return finding.Where.Change == 0
func TestHQProblems_HFDeployMissing_NoGuessedAuthor(t *testing.T) {
	t.Parallel()
	for _, changes := range []string{`[{"number":9,"state":"merged","repos":"unreadable"}]`, `"unreadable"`} {
		if got := deploymentTurn(t, changes, `,"change":9`); !strings.Contains(got, "Deployment. For the author of change #9: Push it.") {
			t.Errorf("unread change: %s", got)
		}
	}
	if got := deploymentTurn(t, `[]`, ""); !strings.Contains(got, "Deployment. For the author of its change: Push it.") {
		t.Errorf("deployment without a change number: %s", got)
	}
}

// witness: internal/tools/hq_change_status.go | changes, _ = state.ChangesRead() → changes, _ = state.Changes("")
func TestHQProblems_HFUnread_AnUnreadChangeHidesNoOther(t *testing.T) {
	// non-parallel: lab setup uses process-wide test credentials.
	lab := newHQLab(t)
	finding := func(what string) string {
		return `{"code":"c","what":"` + what + `","where":{"appId":"app-1","change":8},"rule":{"source":"hq"},"next":{"actor":"author","action":"Push it."}}`
	}
	text := problemToolResult(t, lab, `{"changes":[{"number":8,"repos":[{"repo":"group","head":"head-8"}],"state":"open","problems":[`+finding("On the change")+`],"recipeValidation":{"head":"head-8","state":"invalid","problems":[`+finding("In its recipe")+`]}},{"number":9,"repos":"unreadable","state":"open"}],"problems":[`+finding("In the application")+`]}`, false)
	for _, want := range []string{"In the application. You: Push it.", "On the change. You: Push it.", "In its recipe. You: Push it."} {
		if !strings.Contains(text, want) {
			t.Errorf("ASSERTION: status says %q beside a change it cannot read, got:\n%s", want, text)
		}
	}
}
