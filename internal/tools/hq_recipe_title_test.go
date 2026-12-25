// Tests for: tools/hq_recipe_parts.go and tools/hq_recipe_own.go — the
// titles of a part's or a managed service's recipe proposal: what one says
// as it opens, and which zcp reads back as its own.
package tools

import (
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// witness: internal/tools/hq_recipe_parts.go | 	case adds && !removes: → 	case adds:
// witness: internal/tools/hq_recipe_parts.go | 	case removes && !adds: → 	case removes:
// witness: internal/tools/hq_recipe_parts.go | 	{"Add ", " to the app's environments"}, → 	{"Add ", " to the environments"},
// witness: internal/tools/hq_recipe_parts.go | if at := strings.LastIndex(rest, " and "); at >= 0 { → if at := strings.Index(rest, " and "); at >= 0 {
func TestRecipeServiceTitle_NPTitle_SaysWhatTheProposalDoes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		tiers []recipeServiceTier
		hosts []string
		want  string
	}{
		{"every edit adds", []recipeServiceTier{{added: []string{"cache"}}, {}, {added: []string{"cache"}}}, []string{"cache"}, "Add cache to the app's environments"},
		{"several new parts", []recipeServiceTier{{added: []string{"api", "web", "worker"}}}, []string{"api", "web", "worker"}, "Add api, web and worker to the app's environments"},
		{"a host named and amid several", []recipeServiceTier{{added: []string{"api", "and", "web"}}}, []string{"api", "and", "web"}, "Add api, and and web to the app's environments"}, //nolint:dupword // The middle host is named "and".
		{"every edit removes", []recipeServiceTier{{removed: []string{"workerstage"}}, {removed: []string{"worker"}}}, []string{"workerstage"}, "Remove workerstage from the app's environments"},
		{"one tier adds, another removes", []recipeServiceTier{{added: []string{"worker"}}, {removed: []string{"worker"}}}, []string{"workerstage"}, "Update workerstage in the app's environments"},
		{"one tier adds and removes", []recipeServiceTier{{added: []string{"worker"}, removed: []string{"worker"}}}, []string{"workerstage"}, "Update workerstage in the app's environments"},
		{"nothing to tell", []recipeServiceTier{{refused: "a flow sequence"}}, []string{"cache"}, "Update cache in the app's environments"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := recipeServiceTitle(tc.tiers, tc.hosts...)
			if got != tc.want {
				t.Errorf("title = %q, want %q", got, tc.want)
			}
			if hosts := recipeTitleHosts(got); !slices.Equal(hosts, tc.hosts) {
				t.Errorf("%q reads back as the proposal of %q, want %q", got, hosts, tc.hosts)
			}
		})
	}
}

// witness: internal/tools/hq_recipe_own.go | |Add \S+(?:(?:, | and )\S+)* to the app's environments| → |
// witness: internal/tools/hq_recipe_own.go | |Remove \S+(?:(?:, | and )\S+)* from the app's environments →
// witness: internal/tools/hq_recipe_own.go | |Update \S+(?:(?:, | and )\S+)* in the app's environments| → |
// witness: internal/tools/hq_recipe_own.go | regexp.QuoteMeta(recipeAccessTitle) → regexp.QuoteMeta(recipeAccessTitle+"!")
// witness: internal/tools/hq_recipe_own.go | regexp.QuoteMeta(recipeLinksTitle) → regexp.QuoteMeta(recipeLinksTitle+"!")
// witness: internal/tools/hq_recipe_own.go | |Add \w+ and \d+ more to the app's environments` → `
// witness: internal/tools/hq_recipe_own.go | regexp.QuoteMeta(recipeVariablesTitle) → regexp.QuoteMeta(recipeVariablesTitle+"!")
func TestRecipeOwnSubject_NPTitleOwn_EveryTitleZcpGaveIsItsOwn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		subject string
		own     bool
	}{
		{"Add cache to the app's environments (#2)", true},
		{"Add api, web and worker to the app's environments (#3)", true},
		{"Remove workerstage from the app's environments (#4)", true},
		{"Update workerstage in the app's environments (#5)", true},
		{"Update cache in the app's environments (#6)", true},
		{"Update api and web in the app's environments (#7)", true},
		{"Update db's size in the app's environments (#8)", true},
		{"Link the app's parts in its environments (#11)", true},
		{"Set which parts are public in the app's environments (#15)", true},
		{"Add the variables the app reads to its environments (#12)", true},
		{"Add DIGEST_TOKEN to the app's environments (#13)", true},
		{"Add DIGEST_TOKEN and 3 more to the app's environments (#14)", true},
		{"Add a lean production to the app's environments (#9)", false},
		{"Remove cache from production (#10)", false},
	}
	for _, tc := range tests {
		if got := recipeOwnSubject.MatchString(tc.subject); got != tc.own {
			t.Errorf("%q read as zcp's own = %v, want %v", tc.subject, got, tc.own)
		}
	}
}

// witness: internal/tools/hq_recipe_links.go | len(all) <= recipeSharedTitleMax → true
// witness: internal/tools/hq_recipe_links.go | 	if first < 0 { → 	if first = max(first, 0); false {
// witness: internal/tools/hq_recipe_parts.go | 	if recipeSharedTitled(title) { → 	if false {
func TestRecipeSharedTitle_NPSharedTitle_NamesTheVariablesAndNeverAService(t *testing.T) {
	t.Parallel()
	tests := []struct {
		keys []string
		want string
	}{
		{[]string{"DIGEST_TOKEN"}, "Add DIGEST_TOKEN to the app's environments"},
		{[]string{"DIGEST_TOKEN", "REGION"}, "Add DIGEST_TOKEN and REGION to the app's environments"},
		{[]string{"cache", "digest_token"}, "Add digest_token and cache to the app's environments"},
		{[]string{"DIGEST_SIGNING_TOKEN", "GREETER_TOKEN", "PARTNER_TOKEN"}, "Add DIGEST_SIGNING_TOKEN and 2 more to the app's environments"},
		{[]string{"cache"}, recipeVariablesTitle},
	}
	for _, tc := range tests {
		got := recipeSharedTitle(tc.keys)
		if got != tc.want || !recipeWiringTitled(got) {
			t.Errorf("%v titled %q, want %q", tc.keys, got, tc.want)
		}
		if hosts := recipeTitleHosts(got); hosts != nil {
			t.Errorf("%q reads as the proposal of the services %q", got, hosts)
		}
	}
	if recipeWiringTitled("Add cache to the app's environments") {
		t.Error("a service's proposal reads as the variables'")
	}
}

// witness: internal/tools/hq_recipe_parts.go | 	if recipeProposesOnly(open, hosts...) { → 	if recipeProposes(open, hosts[0]) {
func TestRecipeProposalTitle_NPTitleOpen_TheOpenTitleOnlyForTheSameHosts(t *testing.T) {
	t.Parallel()
	change := func(title *string) *hq.MateChange {
		return &hq.MateChange{Number: 2, Title: title, State: hq.ChangeOpen}
	}
	titled := func(title string) *hq.MateChange { return change(&title) }
	adds := []recipeServiceTier{{added: []string{"api", "web"}}}
	tests := []struct {
		name string
		open *hq.MateChange
		want string
	}{
		{"no open change", nil, "Add api and web to the app's environments"},
		{"the open change proposes those hosts", titled("Update api and web in the app's environments"), "Update api and web in the app's environments"},
		{"the open change proposes the first host alone", titled("Add api to the app's environments"), "Add api and web to the app's environments"},
		{"the open change proposes them in another order", titled("Add web and api to the app's environments"), "Add api and web to the app's environments"},
		{"the open change is the setup proposal", titled(hq.RecipeProposalTitle), "Add api and web to the app's environments"},
		{"HQ names the open change no title", change(nil), "Add api and web to the app's environments"},
	}
	for _, tc := range tests {
		if got := recipeProposalTitle(tc.open, adds, "api", "web"); got != tc.want {
			t.Errorf("%s: title = %q, want %q", tc.name, got, tc.want)
		}
	}
}
