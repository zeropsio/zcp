// Tests for: ops/bundle/group_service_in.go (group_setup_SENTENCES.md).
package bundle

import "testing"

// witness: internal/ops/bundle/group.go | in.name == "" { → in.name == "" && !policy.pairs {
// witness: internal/ops/bundle/group_service_in.go | if policy.pairs && slices.Contains(plan.inputs.MainTiers[policy.importPath()], host) { → if false {
// witness: internal/ops/bundle/group_service_in.go | listed := plan.inputs.MainTiers[tier.importPath()] → var listed []string
// witness: internal/ops/bundle/group_service_in.go | 		if onMain(policy) { → 		if !onMain(policy) {
// witness: internal/ops/bundle/group.go | slices.Concat(inputs.DraftParts, inputs.promotedElsewhere(otherMates)) → inputs.DraftParts
func TestBuildGroupRecipe_GSElsewhere_AServiceOfAnotherMateIsAsTheTierOnMainHasIt(t *testing.T) {
	t.Parallel()
	in := kioskAsItRuns()
	in.OtherMates = []string{"mailpit", "cache", "apidev", "apistage", "kioskdev", "ghost"}
	in.MainTiers = map[string][]string{groupTiers[0].importPath(): {"mailpit", "cache", "apidev", "apistage", "kioskdev", "maildev"}, groupTiers[1].importPath(): {"api", "cache"}, groupTiers[2].importPath(): {"api"}}
	in.ProjectEnvs = []ProjectEnvVar{
		{Key: "SMTP_HOST", Value: "mailpit"}, {Key: "CACHE_URL", Value: "redis://cache:6379"},
		{Key: "API_URL", Value: "http://apistage:3000"}, {Key: "KIOSK_URL", Value: "http://kioskdev:3000"},
		{Key: "GHOST_HOST", Value: "ghost"}, {Key: "OWN_HOST", Value: "maildev"},
	}
	// This Mate's own copy has no public build; the tier on main creates one.
	in.ProjectHostnames = append(in.ProjectHostnames, "maildev")
	layout, _, err := BuildGroupRecipe(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, tier := range layout.Tiers {
		want := map[string]string{"SMTP_HOST": "", "CACHE_URL": "redis://cache:6379", "API_URL": "http://api:3000", "KIOSK_URL": "http://kiosk:3000", "GHOST_HOST": "", "OWN_HOST": ""}
		switch tier.Title {
		case "AI Agent":
			want = map[string]string{"SMTP_HOST": "mailpit", "CACHE_URL": "redis://cache:6379", "API_URL": "http://apistage:3000", "KIOSK_URL": "http://kioskdev:3000", "GHOST_HOST": "", "OWN_HOST": "maildev"}
		case "Small Production":
			want["CACHE_URL"] = ""
		}
		for key, value := range want {
			if got, written := tierVaultValue(t, tier.ImportYAML, "", key); got != value || !written {
				t.Errorf("%s holds %s as %q (written %v), want %q", tier.Title, key, got, written, value)
			}
		}
	}
}
