package hq

import (
	"encoding/json"
	"reflect"
	"testing"
)

// witness: internal/hq/self.go | json:"settings,omitempty" → json:"-"
func TestMateState_MSSettings_FindingsKeepTheSettingsAReleaseCouldNotApply(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, to string }{
		{"set", `"noeviction"`},
		{"remove", `null`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			evidence := `{"settings":[{"service":"cache","field":"profileOverrides.maxmemory-policy","to":` + tt.to + `}]}`
			body := `{"mate":{"rev":1,"projectId":"p1","problems":[{"code":"service_settings_unverified","evidence":` + evidence + `}]}}`
			read, err := decodeMateAnswer([]byte(body), "p1", MatePartProblems)
			if err != nil {
				t.Fatal(err)
			}
			problems, err := read.Problems()
			if err != nil || len(problems) != 1 {
				t.Fatalf("problems = %+v, error %v", problems, err)
			}
			got, err := json.Marshal(problems[0].Evidence)
			if err != nil || string(got) != evidence {
				t.Errorf("evidence = %s, error %v, want %s", got, err, evidence)
			}
		})
	}
}

func TestClient_Self_Problems_DecodesHQFindingsAndOlderHQ(t *testing.T) {
	t.Parallel()
	const finding = `{"code":"invalid_tier","what":"The tier has an invalid minimum CPU","where":{"appId":"app-1","projectId":"project-1","environment":"Production","service":"api","tier":"production","file":"production/import.yaml","repo":"group","change":7,"head":"head-7","releaseTag":"v1","operationId":"operation-1"},"rule":{"source":"zerops-schema","code":"minimum","schemaUrl":"https://schema.example/import.json","schemaDigest":"sha256:abc","schemaPath":"/minimum","instancePath":"/services/0/minCpu"},"next":{"actor":"Mate","action":"Correct the tier and propose it","target":"production/import.yaml"},"evidence":{"processId":"process-1","appVersionId":"version-1","logUrl":"https://logs.example/process-1"}}`
	want := Problem{
		Code: "invalid_tier", What: "The tier has an invalid minimum CPU",
		Where:    ProblemWhere{AppID: "app-1", ProjectID: "project-1", Environment: "Production", Service: "api", Tier: "production", File: "production/import.yaml", Repo: "group", Change: 7, Head: "head-7", ReleaseTag: "v1", OperationID: "operation-1"},
		Rule:     ProblemRule{Source: "zerops-schema", Code: "minimum", SchemaURL: "https://schema.example/import.json", SchemaDigest: "sha256:abc", SchemaPath: "/minimum", InstancePath: "/services/0/minCpu"},
		Next:     ProblemNext{Actor: "Mate", Action: "Correct the tier and propose it", Target: "production/import.yaml"},
		Evidence: &ProblemEvidence{ProcessID: "process-1", AppVersionID: "version-1", LogURL: "https://logs.example/process-1"},
	}
	for _, tt := range []struct {
		name, fields   string
		wantProblems   []Problem
		wantValidation *RecipeValidation
	}{
		{name: "app findings survive without an open change", fields: `"problems":[` + finding + `],"changes":[]`, wantProblems: []Problem{want}},
		{name: "group findings retain HQ's invalid head result", fields: `"changes":[{"repo":"group","number":7,"head":"head-7","problems":[` + finding + `],"recipeValidation":{"head":"head-7","state":"invalid","schemaUrl":"https://schema.example/import.json","schemaDigest":"sha256:abc","problems":[` + finding + `]}}]`, wantValidation: &RecipeValidation{Head: "head-7", State: "invalid", SchemaURL: "https://schema.example/import.json", SchemaDigest: "sha256:abc", Problems: []Problem{want}}},
		{name: "no findings", fields: `"changes":[]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			doc, err := decodeMateAnswer([]byte(`{"mate":{"rev":1,"projectId":"project-1","appId":null,"repos":[],"chief":null,`+tt.fields+`}}`), "project-1", MatePartProblems, MatePartChanges)
			if err != nil {
				t.Fatal(err)
			}
			state, err := doc.State()
			if err != nil {
				t.Fatal(err)
			}
			problems, err := state.Problems()
			if err != nil || !reflect.DeepEqual(problems, tt.wantProblems) {
				t.Errorf("app problems = %+v (%v), want %+v", problems, err, tt.wantProblems)
			}
			if tt.wantValidation != nil {
				changes, err := state.Changes("")
				if err != nil || len(changes) != 1 {
					t.Fatalf("changes = %+v (%v), want the group change", changes, err)
				}
				change := changes[0]
				if !reflect.DeepEqual(change.RecipeValidation, tt.wantValidation) {
					t.Errorf("recipeValidation = %+v, want %+v", change.RecipeValidation, tt.wantValidation)
				}
				if !reflect.DeepEqual(change.Problems, []Problem{want}) {
					t.Errorf("change problems = %+v, want %+v", change.Problems, []Problem{want})
				}
			}
		})
	}
}
