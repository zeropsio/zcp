// Tests for: knowledge.go — zerops_knowledge MCP tool handler.

package tools

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

func testKnowledgeStore(t *testing.T) *knowledge.Store {
	t.Helper()
	docs := map[string]*knowledge.Document{
		"zerops://themes/core": {
			URI:     "zerops://themes/core",
			Title:   "Zerops YAML rules of zcp",
			Content: "# Zerops YAML rules of zcp\n\nUniversal rules here.\n\n## Shared values\n\nList each Shared value.",
		},
		"zerops://docs/agents/configuration": {
			URI:     "zerops://docs/agents/configuration",
			Title:   "Agents > Configuration",
			Content: "# Agents > Configuration\n\nBoth YAML files.",
		},
		"zerops://docs/agents/overview": {
			URI:     "zerops://docs/agents/overview",
			Title:   "Agents > Overview",
			Content: "# Agents > Overview\n\n## Mistakes that agents make often\n\nListening on localhost.",
		},
		"zerops://recipes/php-hello-world": {
			URI:     "zerops://recipes/php-hello-world",
			Title:   "PHP Hello World on Zerops",
			Content: "# PHP Hello World on Zerops\n\nPHP-specific rules.\n\n### Details\nPHP-specific rules.",
		},
		"zerops://recipes/nodejs-hello-world": {
			URI:     "zerops://recipes/nodejs-hello-world",
			Title:   "Node.js Hello World on Zerops",
			Content: "# Node.js Hello World on Zerops\n\nNode.js-specific rules.\n\n### Details\nNode.js-specific rules.",
		},
		"zerops://docs/agents/managed-services": {
			URI:     "zerops://docs/agents/managed-services",
			Title:   "Agents > Managed Services",
			Content: "# Agents > Managed Services\n\n## How to connect\n\nUse ${hostname_var}.\n\n## PostgreSQL\n\nPort 5432.\n\n## Valkey\n\nPort 6379.",
		},
		"zerops://recipes/ghost": {
			URI:     "zerops://recipes/ghost",
			Title:   "Ghost Recipe",
			Content: "maxContainers: 1",
		},
	}
	store, err := knowledge.NewStore(docs)
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}
	return store
}

func TestKnowledgeTool_Basic(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{"query": "postgresql"})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}
	text := getTextContent(t, result)

	var parsed []searchHit
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("failed to parse results: %v", err)
	}
	if len(parsed) == 0 {
		t.Error("expected at least one search result")
	}
	// B-replace: the agent-facing wire carries no bare `uri` field.
	if strings.Contains(text, "\"uri\"") {
		t.Errorf("query output must NOT carry a bare \"uri\" field (resource-reader bait); got: %s", text)
	}
}

func TestKnowledgeTool_WithLimit(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{"query": "zerops", "limit": 1})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed []searchHit
	text := getTextContent(t, result)
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("failed to parse results: %v", err)
	}
	if len(parsed) > 1 {
		t.Errorf("expected at most 1 result, got %d", len(parsed))
	}
}

// TestKnowledgeTool_Query_EmitsFetchHint pins that every query= hit carries an
// explicit `fetch` directive in the canonical tool-call form
// `zerops_knowledge uri="zerops://..."` — never a bare `zerops://` the agent
// might feed to a generic MCP resource reader. See
// plans/converge-knowledge-retrieval-format-2026-06-04.md.
func TestKnowledgeTool_Query_EmitsFetchHint(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{"query": "postgresql"})
	text := getTextContent(t, result)

	var parsed []searchHit
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("failed to parse results: %v", err)
	}
	if len(parsed) == 0 {
		t.Fatal("expected at least one search result")
	}
	for _, h := range parsed {
		if !strings.HasPrefix(h.Fetch, `zerops_knowledge uri="zerops://`) {
			t.Errorf("store-doc hit must fetch via tool-call form; got fetch=%q", h.Fetch)
		}
	}
}

func TestKnowledgeTool_EmptyQuery(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{"query": ""})

	if !result.IsError {
		t.Error("expected IsError for empty query")
	}
}

// --- New Mode Tests ---

func TestKnowledgeTool_BriefingMode(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{
		"runtime":  "php-nginx@8.4",
		"services": []string{"postgresql@16"},
	})

	if result.IsError {
		t.Errorf("unexpected error: %s", getTextContent(t, result))
	}

	text := getTextContent(t, result)
	// Verify briefing contains stack-specific sections (no core — that's scope="infrastructure")
	if strings.Contains(text, "Zerops YAML rules of zcp") {
		t.Error("briefing should NOT contain core reference")
	}
	if !strings.Contains(text, "PHP") {
		t.Error("briefing missing PHP runtime delta")
	}
	if !strings.Contains(text, "PostgreSQL") {
		t.Error("briefing missing PostgreSQL card")
	}
}

func TestKnowledgeTool_RecipeMode(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{"recipe": "ghost"})

	if result.IsError {
		t.Errorf("unexpected error: %s", getTextContent(t, result))
	}

	text := getTextContent(t, result)
	if !strings.Contains(text, "maxContainers") {
		t.Error("recipe missing expected content")
	}
}

func TestKnowledgeTool_ModeMixError(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{
		"query":   "test",
		"runtime": "php@8",
	})

	if !result.IsError {
		t.Error("expected error for mixed modes")
	}
	// v8.96: rejection MUST name the specific modes the agent passed,
	// not just say "cannot mix" generically. The agent fixes the call
	// from this list alone — no rule re-derivation needed.
	body := extractText(result)
	if !strings.Contains(body, "MODE 1 query=") || !strings.Contains(body, "MODE 2 runtime=") {
		t.Errorf("v8.96: rejection must name the specific conflicting modes (MODE 1 query= + MODE 2 runtime=); got: %s", body)
	}
}

// TestKnowledgeTool_ModeMixError_AllFourCombination — v8.96. When the
// agent passes ALL FOUR modes, the rejection must list all four in the
// canonical order (MODE 4 → MODE 3 → MODE 2 → MODE 1) so the agent
// learns the taxonomy from the rejection alone.
func TestKnowledgeTool_ModeMixError_AllFourCombination(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{
		"query":   "anything",
		"runtime": "php@8",
		"scope":   "infrastructure",
		"recipe":  "php-hello-world",
	})
	if !result.IsError {
		t.Fatal("expected error when all four modes are passed together")
	}
	body := extractText(result)
	for _, want := range []string{"MODE 4 recipe=", "MODE 3 scope=", "MODE 2 runtime=", "MODE 1 query="} {
		if !strings.Contains(body, want) {
			t.Errorf("rejection must name %q; got: %s", want, body)
		}
	}
	// The remediation must tell the agent the positive form.
	if !strings.Contains(body, "Re-call with only one of") {
		t.Errorf("rejection must include positive remediation 'Re-call with only one of...': %s", body)
	}
}

// TestKnowledgeTool_FetchMode_ReturnsFullDocumentBody — run-23 F-25.
// A new fetch mode (URI=zerops://...) returns the full Document body
// for an explicit URI rather than a SearchResult list. Used by the
// refinement sub-agent to fetch a specific reference distillation atom
// on demand instead of preloading all 7 into the brief.
func TestKnowledgeTool_FetchMode_ReturnsFullDocumentBody(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{
		"uri": "zerops://themes/core",
	})

	if result.IsError {
		t.Fatalf("unexpected error: %s", getTextContent(t, result))
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, "Universal rules here") {
		t.Errorf("fetch mode should return full body of zerops://themes/core; got: %s", text)
	}
}

// TestKnowledgeTool_FetchMode_UnknownURI_Errors — fetch mode rejects
// an unknown URI with a recovery-class platform error so the agent can
// retry rather than treat the empty body as success.
func TestKnowledgeTool_FetchMode_UnknownURI_Errors(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{
		"uri": "zerops://themes/nonexistent",
	})
	if !result.IsError {
		t.Fatal("expected error for unknown uri")
	}
}

// TestKnowledgeTool_FetchMode_RejectsCombinedWithOtherModes — like
// other modes, fetch is exclusive.
func TestKnowledgeTool_FetchMode_RejectsCombinedWithOtherModes(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{
		"uri":   "zerops://themes/core",
		"query": "anything",
	})
	if !result.IsError {
		t.Fatal("expected error when uri + query are combined")
	}
}

func TestKnowledgeTool_NoModeError(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{})

	if !result.IsError {
		t.Error("expected error for no mode")
	}
	// v8.96: empty-call rejection must restate the decision tree (the
	// four mode names) so the agent picks one without re-fetching the
	// tool description.
	body := extractText(result)
	for _, want := range []string{"recipe", "scope", "runtime", "query"} {
		if !strings.Contains(body, want) {
			t.Errorf("empty-call rejection must mention %q to guide the next call: %s", want, body)
		}
	}
}

// --- Scope Mode Tests ---

func TestKnowledgeTool_ScopeInfrastructure_ReturnsCore(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{
		"scope": "infrastructure",
	})

	if result.IsError {
		t.Errorf("unexpected error: %s", getTextContent(t, result))
	}

	text := getTextContent(t, result)
	if !strings.Contains(text, "Zerops YAML rules of zcp") {
		t.Error("scope=infrastructure should return core reference content")
	}
	if !strings.Contains(text, "Universal rules here") {
		t.Error("scope=infrastructure should return full core content")
	}
}

func TestKnowledgeTool_RecipeMode_PrependsUniversals(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{"recipe": "ghost"})

	if result.IsError {
		t.Errorf("unexpected error: %s", getTextContent(t, result))
	}

	text := getTextContent(t, result)
	if !strings.Contains(text, "Platform rules") {
		t.Error("recipe should be prepended with the platform rules")
	}
	if !strings.Contains(text, "maxContainers") {
		t.Error("recipe should still contain original content")
	}
}

func TestKnowledgeTool_ScopeInvalid_Error(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{
		"scope": "unknown",
	})

	if !result.IsError {
		t.Error("expected error for unknown scope")
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, "Unknown scope") {
		t.Errorf("error should mention unknown scope, got: %s", text)
	}
}

func TestKnowledgeTool_ScopePlusBriefing_Error(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	result := callTool(t, srv, "zerops_knowledge", map[string]any{
		"scope":   "infrastructure",
		"runtime": "nodejs@22",
	})

	if !result.IsError {
		t.Error("expected error for mixed scope + briefing modes")
	}
}

// --- Scope + Live Stacks Tests ---

func TestKnowledgeTool_ScopeWithLiveStacks(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)

	tests := []struct {
		name        string
		client      platform.Client
		schemaCache *schema.Cache
		wantStacks  bool
		wantCore    bool
		wantDocs    bool
	}{
		{
			name:        "with_schema_cache",
			client:      platform.NewMock(),
			schemaCache: schema.NewCache(time.Hour, "", nil),
			wantStacks:  true,
			wantCore:    true,
			wantDocs:    true,
		},
		{
			name:        "nil_cache_no_stacks",
			client:      nil,
			schemaCache: nil,
			wantStacks:  false,
			wantCore:    true,
			wantDocs:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterKnowledge(srv, store, tt.client, tt.schemaCache, nil, nil)

			result := callTool(t, srv, "zerops_knowledge", map[string]any{"scope": "infrastructure"})
			if result.IsError {
				t.Fatalf("unexpected error: %s", getTextContent(t, result))
			}
			text := getTextContent(t, result)

			if tt.wantStacks {
				if !strings.Contains(text, "Available Service Stacks (live public schema)") {
					t.Error("scope with schema cache should include live stacks header")
				}
				if !strings.Contains(text, "nodejs") {
					t.Error("scope with schema cache should include nodejs in stacks")
				}
				// Stacks should appear before the rules of zcp
				sIdx := strings.Index(text, "Available Service Stacks")
				uIdx := strings.Index(text, "Zerops YAML rules of zcp")
				if sIdx >= uIdx {
					t.Error("stacks should appear before the rules of zcp")
				}
			} else if strings.Contains(text, "Available Service Stacks (live public schema)") {
				t.Error("scope without cache should NOT include live stacks")
			}
			if tt.wantCore && !strings.Contains(text, "Zerops YAML rules of zcp") {
				t.Error("scope should include core reference")
			}
			if tt.wantDocs && !strings.Contains(text, "Both YAML files") {
				t.Error("scope should include the configuration page of the docs")
			}
		})
	}
}

// --- No-dedup tests: every call returns full content ---

func TestKnowledgeTool_Scope_CallTwice_BothReturnFull(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	engine := testBootstrapEngine(t)
	RegisterKnowledge(srv, store, nil, nil, nil, engine)

	result1 := callTool(t, srv, "zerops_knowledge", map[string]any{"scope": "infrastructure"})
	if result1.IsError {
		t.Fatalf("first call error: %s", getTextContent(t, result1))
	}
	text1 := getTextContent(t, result1)

	result2 := callTool(t, srv, "zerops_knowledge", map[string]any{"scope": "infrastructure"})
	if result2.IsError {
		t.Fatalf("second call error: %s", getTextContent(t, result2))
	}
	text2 := getTextContent(t, result2)

	// Both calls should return identical full content (no dedup).
	if text1 != text2 {
		t.Error("second scope call should return same full content as first (no dedup)")
	}
	if !strings.Contains(text1, "Both YAML files") {
		t.Error("scope call should always include the configuration page of the docs")
	}
}

func TestKnowledgeTool_Briefing_CallTwice_SameKey_BothReturnFull(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	engine := testBootstrapEngine(t)
	RegisterKnowledge(srv, store, nil, nil, nil, engine)

	args := map[string]any{"runtime": "php-nginx@8.4", "services": []string{"postgresql@16"}}

	result1 := callTool(t, srv, "zerops_knowledge", args)
	if result1.IsError {
		t.Fatalf("first call error: %s", getTextContent(t, result1))
	}
	text1 := getTextContent(t, result1)
	if !strings.Contains(text1, "PHP") {
		t.Error("first briefing should include PHP content")
	}

	result2 := callTool(t, srv, "zerops_knowledge", args)
	if result2.IsError {
		t.Fatalf("second call error: %s", getTextContent(t, result2))
	}
	text2 := getTextContent(t, result2)

	// Both calls should return identical full content (no dedup stub).
	if text1 != text2 {
		t.Error("second briefing call should return same full content as first (no dedup)")
	}
	if strings.Contains(text2, "already loaded") {
		t.Error("no dedup stub should ever be returned")
	}
}

func TestKnowledgeTool_BriefingRuntime_EmptyServices(t *testing.T) {
	t.Parallel()
	store := testKnowledgeStore(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	tests := []struct {
		name string
		args map[string]any
	}{
		{
			name: "empty_services_array",
			args: map[string]any{
				"runtime":  "nodejs@22",
				"services": []string{},
			},
		},
		{
			name: "omitted_services",
			args: map[string]any{
				"runtime": "nodejs@22",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := callTool(t, srv, "zerops_knowledge", tt.args)
			if result.IsError {
				t.Errorf("should not error with runtime set: %s", getTextContent(t, result))
			}
			text := getTextContent(t, result)
			if !strings.Contains(text, "Node.js") {
				t.Error("briefing should contain Node.js runtime content")
			}
		})
	}
}

// testBootstrapEngine creates a workflow engine with an active bootstrap session.
func testBootstrapEngine(t *testing.T) *workflow.Engine {
	t.Helper()
	engine := workflow.NewEngine(t.TempDir(), workflow.EnvLocal, nil)
	if _, err := engine.BootstrapStart("proj-1", "test intent"); err != nil {
		t.Fatalf("bootstrap start: %v", err)
	}
	return engine
}

func TestResolveKnowledgeMode_Table(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		engine    *workflow.Engine
		inputMode string
		want      topology.Mode
	}{
		{
			name:      "nil_engine_returns_empty",
			engine:    nil,
			inputMode: "",
			want:      "",
		},
		{
			name:      "explicit_override_wins",
			engine:    nil,
			inputMode: "stage",
			want:      "stage",
		},
		{
			name:      "explicit_override_with_engine",
			engine:    testBootstrapEngine(t),
			inputMode: "simple",
			want:      "simple",
		},
		{
			name:      "bootstrap_no_plan_returns_empty",
			engine:    testBootstrapEngine(t),
			inputMode: "",
			want:      "", // discover step — plan not submitted yet, PlanMode() returns ""
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := resolveKnowledgeMode(tt.engine, tt.inputMode)
			if got != tt.want {
				t.Errorf("resolveKnowledgeMode() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestKnowledgeTool_BriefingWithModeOverride(t *testing.T) {
	t.Parallel()
	if !knowledge.SyncedCorpusPresent() {
		t.Skip(knowledge.UnsyncedCorpusMessage)
	}
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("GetEmbeddedStore: %v", err)
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	// Without mode: runtime guide content visible, no mode adaptation header.
	result := callTool(t, srv, "zerops_knowledge", map[string]any{
		"runtime": "go@1",
	})
	text := getTextContent(t, result)
	if !strings.Contains(text, "Go") || !strings.Contains(text, "on Zerops") {
		t.Errorf("briefing should contain Go runtime guide, got: %s", text[:min(200, len(text))])
	}

	// With mode=standard: runtime guide visible, mode handled by prependModeAdaptation in recipe path.
	result = callTool(t, srv, "zerops_knowledge", map[string]any{
		"runtime": "go@1",
		"mode":    "standard",
	})
	text = getTextContent(t, result)
	if !strings.Contains(text, "Go") || !strings.Contains(text, "on Zerops") {
		t.Errorf("standard mode briefing should contain Go runtime guide, got: %s", text[:min(200, len(text))])
	}

	// With mode=stage: runtime guide visible.
	result = callTool(t, srv, "zerops_knowledge", map[string]any{
		"runtime": "go@1",
		"mode":    "stage",
	})
	text = getTextContent(t, result)
	if !strings.Contains(text, "Go") || !strings.Contains(text, "on Zerops") {
		t.Errorf("stage mode briefing should contain Go runtime guide, got: %s", text[:min(200, len(text))])
	}
}

func TestKnowledgeTool_RecipeWithModeOverride(t *testing.T) {
	t.Parallel()
	if !knowledge.SyncedCorpusPresent() {
		t.Skip(knowledge.UnsyncedCorpusMessage)
	}
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("GetEmbeddedStore: %v", err)
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterKnowledge(srv, store, nil, nil, nil, nil)

	// Without mode: no mode adaptation header.
	result := callTool(t, srv, "zerops_knowledge", map[string]any{
		"recipe": "php-hello-world",
	})
	text := getTextContent(t, result)
	if strings.Contains(text, "Mode: dev") {
		t.Error("unfiltered recipe should NOT have mode adaptation header")
	}

	// With mode=standard: concise mode adaptation header pointing to dev setup block.
	result = callTool(t, srv, "zerops_knowledge", map[string]any{
		"recipe": "php-hello-world",
		"mode":   "standard",
	})
	text = getTextContent(t, result)
	if !strings.Contains(text, "Mode: dev") {
		t.Error("standard mode recipe should have mode adaptation header")
	}
	if !strings.Contains(text, "`dev`") {
		t.Error("standard mode recipe should point to dev setup block")
	}
}

// witness: internal/tools/knowledge.go | recovery := knowledgeRecovery(engine) → recovery := knowledgeRecovery(engine); if s, ok := store.(*knowledge.Store); ok { snapshot := *s; store = &snapshot }
func TestKnowledgeTool_KSRefresh_RepeatedSearchReadsTheRefreshedPage(t *testing.T) {
	t.Parallel()
	// These excerpts come from llms-full.txt before and after docs commit b6088572.
	const path = "agents/choose-cache"
	const uri = knowledge.DocsURIPrefix + path
	const title = "Agents > Choose Cache"
	const intro = "Use Valkey for caching and sessions. It works with Redis clients and libraries."
	const update = "Zerops no longer offers KeyDB. Valkey replaces it, and the application keeps its Redis client."
	store, err := knowledge.NewStore(map[string]*knowledge.Document{
		uri: {URI: uri, Title: title, Content: "# " + title + "\n\n" + intro + "\n"},
	})
	if err != nil {
		t.Fatal(err)
	}
	query := map[string]any{"query": "Valkey"}
	miss := map[string]any{"query": "KeyDB"}
	servers := map[string]*mcp.Server{}
	for name, engine := range map[string]*workflow.Engine{
		"Mate":       workflow.NewMateEngine(t.TempDir(), workflow.EnvContainer, store),
		"standalone": workflow.NewEngine(t.TempDir(), workflow.EnvContainer, store),
	} {
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		RegisterKnowledge(srv, store, nil, nil, nil, engine)
		servers[name] = srv
		got := getTextContent(t, callTool(t, srv, "zerops_knowledge", query))
		if !strings.Contains(got, intro) || strings.Contains(got, "KeyDB") {
			t.Fatalf("%s before refresh: %s", name, got)
		}
		if got := getTextContent(t, callTool(t, srv, "zerops_knowledge", miss)); got != "[]" {
			t.Fatalf("%s found KeyDB before refresh: %s", name, got)
		}
	}

	const bundle = "----------------------------------------\n\n# " + title +
		"\n\nSource: " + knowledge.DocsBaseURL + "/" + path + ".md\n\n\n" + intro + "\n" + update
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		body := bundle
		if r.URL.Path == "/"+knowledge.DocsBundleHashFile {
			body = knowledge.DocsBundleHash([]byte(bundle)) + "  llms-full.txt\n"
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	cfg := knowledge.DocsRefresh{BaseURL: knowledge.DocsBaseURL, Client: client, Log: io.Discard}
	if replaced, err := store.RefreshDocs(t.Context(), cfg, ""); err != nil || !replaced {
		t.Fatalf("RefreshDocs = %v, %v", replaced, err)
	}

	for name, srv := range servers {
		for _, args := range []map[string]any{{"uri": uri}, {"query": "KeyDB", "limit": 1}, query, miss} {
			if got := getTextContent(t, callTool(t, srv, "zerops_knowledge", args)); !strings.Contains(got, update) {
				t.Errorf("%s %v after refresh lacks KeyDB guidance: %s", name, args, got)
			}
		}
	}
}

// witness: internal/tools/knowledge.go | if engine.InMate() { → if false {
func TestKnowledgeTool_KSMate_OnlyAMatesSearchFindsAMatesPages(t *testing.T) {
	t.Parallel()
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("knowledge store: %v", err)
	}
	for _, tc := range []struct {
		name   string
		engine *workflow.Engine
		want   bool
	}{
		{"in a Mate", workflow.NewMateEngine(t.TempDir(), workflow.EnvContainer, nil), true},
		{"outside a Mate", workflow.NewEngine(t.TempDir(), workflow.EnvContainer, nil), false},
	} {
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		RegisterKnowledge(srv, store, nil, nil, nil, tc.engine)
		text := getTextContent(t, callTool(t, srv, "zerops_knowledge", map[string]any{"query": "git HQ repository push branch origin", "limit": 10}))
		if got := strings.Contains(text, "zerops://playbooks/hq-git"); got != tc.want {
			t.Errorf("%s: the search finds the hq-git playbook = %v, want %v: %s", tc.name, got, tc.want, text)
		}
	}
}
