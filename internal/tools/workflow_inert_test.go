package tools

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/runtime"
)

// witness: internal/workflow/validate.go | Type          string        `json:"type"` → Type string `json:"type"`; Os string `json:"os,omitempty"`
func TestWorkflowInput_WAINERT_VariantAndOsRefused(t *testing.T) {
	t.Parallel()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, nil, nil, "proj1", nil, nil, nil, t.TempDir(), "", nil, nil, runtime.Info{}, "")

	cases := map[string]map[string]any{
		"variant": {"workflow": "export", "targetService": "appdev", "variant": "dev"},
		"os": {
			"workflow": "bootstrap", "action": "complete", "step": "discover",
			"plan": []any{map[string]any{
				"runtime": map[string]any{
					"devHostname": "appdev", "type": "nodejs@22", "os": "ubuntu", "bootstrapMode": "dev",
				},
			}},
		},
	}
	for key, args := range cases {
		err := callToolMayError(t, srv, "zerops_workflow", args)
		if err == nil || !strings.Contains(err.Error(), `additional properties ["`+key+`"]`) {
			t.Errorf("%s: want the schema's refusal of the key, got %v", key, err)
		}
	}
}
