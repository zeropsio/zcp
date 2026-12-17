package knowledge

import (
	"strings"
	"testing"
)

// witness: internal/knowledge/sections.go | return runtimeNormalizer[topology.CanonicalBaseName(runtime)] → return runtimeNormalizer[strings.Split(runtime, "@")[0]]
// witness: internal/knowledge/sections.go | base := topology.CanonicalBaseName(svc) → base := strings.Split(svc, "@")[0]
func TestGetBriefing_BFSpelling_OSAndVariantChangeNothing(t *testing.T) {
	t.Parallel()
	store := testStoreWithCore(t)
	tests := []struct {
		name, runtime, bareRuntime string
		services, bareServices     []string
		want                       string
	}{
		{"runtime", "alpine/nodejs@22", "nodejs@22", nil, nil, "SSR patterns"},
		{"runtime among the services", "", "", []string{"ubuntu/nodejs@22"}, []string{"nodejs@22"}, "SSR patterns"},
		{"managed service", "", "", []string{"postgresql:single@18"}, []string{"postgresql@18"}, "Choose Database"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := store.GetBriefing(tt.runtime, tt.services, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			bare, err := store.GetBriefing(tt.bareRuntime, tt.bareServices, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(got, tt.want) || got != bare {
				t.Errorf("briefing = %q, want the one of the bare type with %q: %q", got, tt.want, bare)
			}
		})
	}
}

// witness: internal/knowledge/briefing.go | s.matchingRecipes(slug) → s.matchingRecipes(strings.Split(runtime, "@")[0])
func TestGetBriefing_BFPHP_PHPRecipesAreHinted(t *testing.T) {
	t.Parallel()
	briefing, err := testStoreWithCore(t).GetBriefing("php-nginx@8.4", nil, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(briefing, "- `laravel`") {
		t.Errorf("briefing has no hint on the Laravel recipe: %q", briefing)
	}
}
