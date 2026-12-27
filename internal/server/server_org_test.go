// Tests for: server.NewOrg — org mode's tool surface (docs/spec-mate.md §2.11).
package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/tools"
)

// emptyOrg is an organization with nothing in it.
type emptyOrg struct{}

func (emptyOrg) ListProjects(context.Context) ([]platform.Project, error) { return nil, nil }
func (emptyOrg) ListServices(context.Context, string) ([]platform.ServiceStack, error) {
	return nil, nil
}

// orgTools is org mode's own surface.
var orgTools = []string{
	"zerops_org_overview", "zerops_org_services",
	"zerops_org_propose_service", "zerops_org_propose_env", "zerops_org_propose_message",
	"zerops_org_propose_domain", "zerops_org_propose_access",
}

func listOrgServerTools(t *testing.T, rt runtime.Info) []string {
	t.Helper()
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("knowledge store: %v", err)
	}
	srv := NewOrg(context.Background(), emptyOrg{}, store, rt, nil)
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.MCPServer().Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	result, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	names := make([]string, 0, len(result.Tools))
	for _, tool := range result.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

// TestNewOrg_RegistersTheOrgSurfaceOnly: in org mode the Chief gets the
// org tools and platform knowledge. The single-project surface — workflows,
// deploys, discover, env, manage, import, delete… — acts on its own empty
// project and is not registered.
func TestNewOrg_RegistersTheOrgSurfaceOnly(t *testing.T) {
	// Non-parallel: t.Chdir rebases the state dir NewOrg derives.
	t.Chdir(t.TempDir())
	tests := []struct {
		name string
		rt   runtime.Info
		want []string
	}{
		{
			name: "local",
			rt:   runtime.Info{Chief: true},
			want: append(slices.Clone(orgTools), "zerops_knowledge"),
		},
		{
			name: "a Mate's container draws pages",
			rt:   runtime.Info{Chief: true, InContainer: true, ServiceID: "s1", MateEnabled: true},
			want: append(slices.Clone(orgTools), "zerops_knowledge", "zerops_publish_page"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := listOrgServerTools(t, tt.rt)
			slices.Sort(tt.want)
			if !slices.Equal(got, tt.want) {
				t.Errorf("tools = %v\nwant    %v", got, tt.want)
			}
			for _, name := range defaultExpectedTools {
				if name != "zerops_knowledge" && slices.Contains(got, name) {
					t.Errorf("single-project tool %s registered in org mode", name)
				}
			}
		})
	}
}

// TestNewOrg_RefreshesTheChiefSection: org mode keeps AGENTS.md's
// managed section on the Chief's guidance.
func TestNewOrg_RefreshesTheChiefSection(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	agents := filepath.Join(dir, "AGENTS.md")
	if err := os.WriteFile(agents, []byte("<!-- ZCP:BEGIN -->\nold\n<!-- ZCP:END -->\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	listOrgServerTools(t, runtime.Info{Chief: true})
	body, err := os.ReadFile(agents)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "zerops_org_overview") || strings.Contains(string(body), "\nold\n") {
		t.Errorf("AGENTS.md not refreshed to the Chief section:\n%s", body)
	}
}

// witness: internal/tools/knowledge.go | return WithRecovery(nil) → return WithRecoveryStatus()
func TestKnowledge_KRStatus_OnlyOffersRegisteredStatus(t *testing.T) {
	t.Chdir(t.TempDir())
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatal(err)
	}
	chief := NewOrg(t.Context(), emptyOrg{}, store, runtime.Info{Chief: true}, nil)
	project := New(t.Context(), platform.NewMock(), &auth.Info{ProjectID: "p1", APIHost: "localhost"},
		store, platform.NewMockLogFetcher(), nil, nil, runtime.Info{}, nil)
	t.Cleanup(project.Stop)
	for _, srv := range []*Server{chief, project} {
		session, _ := connect(t, srv.MCPServer())
		list, err := session.ListTools(t.Context(), &mcp.ListToolsParams{})
		if err != nil {
			t.Fatal(err)
		}
		status := slices.ContainsFunc(list.Tools, func(tool *mcp.Tool) bool { return tool.Name == "zerops_workflow" })
		for _, tool := range list.Tools {
			if tool.Name == "zerops_knowledge" && strings.Contains(tool.Description, "zerops_workflow") != status {
				t.Errorf("workflow registered = %t, zerops_knowledge says: %s", status, tool.Description)
			}
		}
		for _, args := range []map[string]any{
			{"scope": "unknown"},
			{"runtime": "php@8", "scope": "infrastructure"},
			{"uri": "zerops://themes/nonexistent"},
			{"uri": "zerops://atoms/develop-does-not-exist"},
		} {
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "zerops_knowledge", Arguments: args})
			if err != nil {
				t.Fatal(err)
			}
			var wire tools.ErrorWire
			body := result.Content[0].(*mcp.TextContent).Text
			if err := json.Unmarshal([]byte(body), &wire); err != nil || !result.IsError || wire.Suggestion == "" {
				t.Fatalf("%v: expected a correction, got %s", args, body)
			}
			hint := wire.Recovery
			if (hint != nil) != status || hint != nil && (hint.Tool != "zerops_workflow" || hint.Action != "status") {
				t.Errorf("%v: workflow registered = %t, recovery = %+v", args, status, hint)
			}
		}
	}
}
