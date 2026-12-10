package workflow

import (
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/runtime"
)

// witness: internal/workflow/bootstrap_guide_assembly.go | stage: serves the Preview for accepted versions → stage: preview
func TestBootstrapGuide_BGURLs_LabelsStageByEnvironment(t *testing.T) {
	t.Parallel()
	urls := []RuntimeURL{
		{Hostname: "appdev", Role: RuntimeURLRoleDev, URL: "https://dev.example"},
		{Hostname: "appstage", Role: RuntimeURLRoleStage, URL: "https://stage.example", Handoff: true},
	}
	const draft = "Once the draft is ready, tell the person they can open it in Mate."
	const missing = "No runtime URL could be resolved yet — subdomain access may still be propagating. Re-check via `zerops_workflow action=\"status\"` or `zerops_discover`.\n"
	const footer = "\nA hostname not listed above could not be resolved yet — this never blocks close; re-check via `zerops_discover` if needed.\n"
	const standalone = "## Runtime URLs\n\n" +
		"**Hand this URL back to the user as their " + "preview** — a copy with test data, never \"online\", \"live\" or \"stage\", nothing to install or share (stage half — the dev container is idle by design, do not hand that one back): https://stage.example\n\n" +
		"| Hostname | Role | URL |\n|---|---|---|\n" +
		"| `appdev` | dev | https://dev.example |\n" +
		"| `appstage` | stage (handoff) | https://stage.example |\n" + footer
	const mate = "## Runtime URLs\n\n" + draft + "\n\n" +
		"| Hostname | Role | URL |\n|---|---|---|\n" +
		"| `appdev` | dev | https://dev.example |\n" +
		"| `appstage` | stage: serves the Preview for accepted versions | https://stage.example |\n" + footer
	for _, tc := range []struct {
		name string
		urls []RuntimeURL
		mate bool
		want string
	}{
		{"mate stage", urls, true, mate},
		{"mate unresolved", nil, true, "## Runtime URLs\n\n" + draft + "\n\n" + missing},
		{"standalone stage", urls, false, standalone},
		{"standalone unresolved", nil, false, "## Runtime URLs\n\n" + missing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := FormatRuntimeURLsForGuide(tc.urls, tc.mate, draft); got != tc.want {
				t.Errorf("guide = %q, want %q", got, tc.want)
			}
		})
	}
}

// witness: internal/workflow/engine.go | if e.recipeCorpus != nil && !e.mate { → if e.recipeCorpus != nil {
func TestBootstrapDiscover_BGMateClassic_NoRecipeRouteInAMate(t *testing.T) {
	t.Parallel()
	const intent = "Build a Laravel weather dashboard"
	store, err := knowledge.NewStore(map[string]*knowledge.Document{
		"zerops://recipes/laravel-minimal": {
			URI:        "zerops://recipes/laravel-minimal",
			Title:      "Laravel Minimal",
			Languages:  []string{"php"},
			Frameworks: []string{"laravel"},
			ImportYAML: "services:\n  - hostname: appdev\n    type: php-apache@8.4\n  - hostname: appstage\n    type: php-apache@8.4\n",
		},
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	routes := func(eng *Engine) []BootstrapRoute {
		resp, err := eng.BootstrapDiscover("proj-1", intent, nil, runtime.Info{})
		if err != nil {
			t.Fatalf("BootstrapDiscover: %v", err)
		}
		got := make([]BootstrapRoute, 0, len(resp.RouteOptions))
		for _, o := range resp.RouteOptions {
			got = append(got, o.Route)
		}
		return got
	}
	if got := routes(NewEngine(t.TempDir(), EnvContainer, store)); !slices.Contains(got, BootstrapRouteRecipe) {
		t.Fatalf("standalone menu %v lacks the recipe", got)
	}
	mate := NewMateEngine(t.TempDir(), EnvContainer, store)
	if got := routes(mate); slices.Contains(got, BootstrapRouteRecipe) || !slices.Contains(got, BootstrapRouteClassic) {
		t.Fatalf("Mate menu %v must offer classic and no recipe", got)
	}
	if _, err := mate.BootstrapStartWithRoute("proj-1", intent, BootstrapRouteRecipe, "laravel-minimal"); err == nil || !strings.Contains(err.Error(), "route=classic") {
		t.Fatalf("Mate recipe route: err = %v, want a refusal naming route=classic", err)
	}
}
