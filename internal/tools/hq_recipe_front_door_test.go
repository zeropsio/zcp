// Tests for: tools/hq_recipe_front_door.go — the front door call's verdict,
// the file it writes, and the pass's line; end to end over real git in
// hq_recipe_front_door_lab_test.go.
package tools

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// frontDoorTierHosts is the composer's naming of the lab's pair: its stage
// `appstage` runs as `app` in Stage and Small Production.
func frontDoorTierHosts() map[string]map[string]string {
	hosts := map[string]map[string]string{}
	for _, path := range recipeGroupTierPaths() {
		hosts[path] = map[string]string{"appstage": "app"}
	}
	return hosts
}

// witness: internal/tools/hq_recipe_front_door.go | if name := tierHostname(tierHosts, path, host); slices.Contains(runtimes, name) { → if name := tierHostname(nil, path, host); slices.Contains(runtimes, name) {
func TestDecideFrontDoor_RPDoorFile_TheFileNamesThePartAsTheTiersDo(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"appstage", "app", " appstage "} {
		got := decideFrontDoor(frontDoorTierHosts(), []string{"app", "api"}, []string{"app", "api"}, true, "", host)
		if got.refusal != "" || got.name != "app" || got.already {
			t.Errorf("frontDoor=%q = %+v, want the file naming app", host, got)
		}
	}
	if got, err := frontDoorFile("", "app"); err != nil || got != hq.RecipeFrontDoor("app") || !strings.Contains(got, "\nhostname: app\n") {
		t.Errorf("front-door.yaml with none on main = %q, want zcp's file naming app", got)
	}
}

// witness: internal/tools/hq_recipe_front_door.go | 	if name == "" { → 	if false {
func TestDecideFrontDoor_RPDoorRefuse_AHostNoGroupTierRuns(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"db", "appdev", "shop"} {
		got := decideFrontDoor(frontDoorTierHosts(), []string{"app", "api"}, []string{"app", "api"}, true, "", host)
		if got.name != "" || !strings.Contains(got.refusal, "run no "+host) || !strings.Contains(got.refusal, "app, api") {
			t.Errorf("frontDoor=%s = %+v, want it refused naming the runtimes app, api", host, got)
		}
	}
	if got := decideFrontDoor(frontDoorTierHosts(), nil, nil, false, "", "appstage"); got.name != "" || !strings.Contains(got.refusal, "neither a Stage nor a Small Production tier") {
		t.Errorf("frontDoor while main carries no group tier = %+v, want it refused", got)
	}
}

// witness: internal/tools/hq_recipe_front_door.go | 	if !slices.Contains(public, name) { → 	if false {
func TestDecideFrontDoor_RPDoorPrivate_APartTheTiersOpenToNobody(t *testing.T) {
	t.Parallel()
	runtimes := []string{"app", "api", "worker"}
	got := decideFrontDoor(frontDoorTierHosts(), runtimes, []string{"app", "api"}, true, "", "worker")
	if got.name != "" || !strings.Contains(got.refusal, "open worker to nobody") || !strings.Contains(got.refusal, "they open app, api") {
		t.Errorf("frontDoor=worker = %+v, want it refused naming the public parts app, api", got)
	}
	if got := decideFrontDoor(frontDoorTierHosts(), runtimes, nil, true, "", "appstage"); got.name != "" || !strings.Contains(got.refusal, "they open no part") {
		t.Errorf("frontDoor=appstage with no public part = %+v, want it refused", got)
	}
}

// witness: internal/tools/hq_recipe_front_door.go | 	return frontDoorVerdict{name: name, already: named == name} → 	return frontDoorVerdict{name: name}
func TestDecideFrontDoor_RPDoorNamed_AFrontDoorMainNamesProposesNothing(t *testing.T) {
	t.Parallel()
	if got := decideFrontDoor(frontDoorTierHosts(), []string{"app", "api"}, []string{"app", "api"}, true, "app", "appstage"); !got.already || got.name != "app" {
		t.Errorf("frontDoor=appstage over main naming app = %+v, want it already named", got)
	}
	if got := decideFrontDoor(frontDoorTierHosts(), []string{"app", "api"}, []string{"app", "api"}, true, "api", "appstage"); got.already {
		t.Errorf("frontDoor=appstage over main naming api = %+v, want the file written", got)
	}
}

// witness: internal/tools/hq_recipe_front_door.go | 	if at < 0 { → 	if true {
func TestFrontDoorFile_RPDoorKeep_KeepsThePersonsLines(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, held, want string
	}{
		{"a person's comment and other keys", "# the shop\nnote: kept\nhostname: app\n", "# the shop\nnote: kept\nhostname: api\n"},
		{"zcp's own file", hq.RecipeFrontDoor("app"), hq.RecipeFrontDoor("api")},
		{"no trailing newline", "# ours\nhostname: app", "# ours\nhostname: api\n"},
		{"none on main", "", hq.RecipeFrontDoor("api")},
		{"no top-level hostname line", "{hostname: app}\n", hq.RecipeFrontDoor("api")},
		{"two hostname lines", "hostname: app\nhostname: web\n", hq.RecipeFrontDoor("api")},
		{"a comment after the hostname", "hostname: app  # the shop\n", "hostname: api  # the shop\n"},
		{"a quoted hostname and its comment", "hostname: \"app\"\t# the shop\nnote: kept\n", "hostname: api\t# the shop\nnote: kept\n"},
		{"a comment line below", "hostname: app\n  # the shop\n", "hostname: api\n  # the shop\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got, err := frontDoorFile(tt.held, "api"); err != nil || got != tt.want {
				t.Errorf("frontDoorFile(%q, api) = %q, %v, want %q", tt.held, got, err, tt.want)
			}
		})
	}
}

// witness: internal/tools/hq_recipe_front_door.go | 		return "", errFrontDoorSeveralLines → 		return hq.RecipeFrontDoor(name), nil
func TestFrontDoorFile_RPDoorLines_AHostnameOverSeveralLinesIsNeverRewritten(t *testing.T) {
	t.Parallel()
	for _, held := range []string{
		"hostname: >-\n  app\n",
		"hostname: |\n  app\n",
		"# the shop\nhostname:\n  app\n",
		"hostname: \"app\n  \"\n",
		"hostname: ap\n  p\n",
	} {
		if got, err := frontDoorFile(held, "api"); !errors.Is(err, errFrontDoorSeveralLines) || got != "" {
			t.Errorf("frontDoorFile(%q, api) = %q, %v, want errFrontDoorSeveralLines", held, got, err)
		}
	}
}

// witness: internal/tools/hq_recipe_front_door.go | 	if len(public) < 2 || slices.Contains(public, named) { → 	if len(public) < 2 || slices.Contains(runtimes, named) {
func TestFrontDoorSteerLine_RPDoorSteer_SeveralPublicPartsAndNoFrontDoorTellTheAgent(t *testing.T) {
	t.Parallel()
	call := `frontDoor="<part>"`
	tests := []struct {
		name             string
		runtimes, public []string
		named            string
		steer            bool
	}{
		{name: "one part", runtimes: []string{"app"}, public: []string{"app"}},
		{name: "a storefront beside a worker", runtimes: []string{"app", "worker"}, public: []string{"app"}},
		{name: "one public part, its front door gone", runtimes: []string{"app", "worker"}, public: []string{"app"}, named: "shop"},
		{name: "several public parts, no front door", runtimes: []string{"app", "api", "worker"}, public: []string{"app", "api"}, steer: true},
		{name: "several public parts, front door named", runtimes: []string{"app", "api"}, public: []string{"app", "api"}, named: "app"},
		{name: "several public parts, a private part named", runtimes: []string{"app", "api", "worker"}, public: []string{"app", "api"}, named: "worker", steer: true},
		{name: "several public parts, front door gone", runtimes: []string{"app", "api"}, public: []string{"app", "api"}, named: "shop", steer: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := frontDoorSteerLine(tt.runtimes, tt.public, tt.named)
			if !tt.steer {
				if got != "" {
					t.Errorf("line = %q, want nothing", got)
				}
				return
			}
			if !strings.Contains(got, call) || !strings.Contains(got, "never ask the person unprompted") {
				t.Errorf("line = %q, want it to carry the call %s to the agent alone", got, call)
			}
			if offered := "(" + strings.Join(tt.public, ", ") + ")"; !strings.Contains(got, offered) {
				t.Errorf("line = %q, want it to offer exactly the public parts %s", got, offered)
			}
		})
	}
}

// witness: internal/tools/hq_recipe_front_door.go | 	case named != "" || !latest.OnMain(): → 	case !latest.OnMain():
func TestRecipeFrontDoorDeclined_RPDoorDecline_ATurnedDownFrontDoorIsNotRaisedAgain(t *testing.T) {
	t.Parallel()
	title := func(s string) *string { return &s }
	recipe := func(head, merged string) []hq.ChangeRepo {
		r := hq.ChangeRepo{Repo: hq.RecipeRepo}
		if head != "" {
			r.Head = &head
		}
		if merged != "" {
			r.MergedSha = &merged
		}
		return []hq.ChangeRepo{r}
	}
	merged := func(n int, t, sha string) hq.MateChange {
		return hq.MateChange{Number: n, Title: title(t), State: hq.ChangeMerged, Repos: recipe("", sha)}
	}
	closed := func(n int, t, head string) hq.MateChange {
		return hq.MateChange{Number: n, Title: title(t), State: hq.ChangeClosed, Branch: fmt.Sprintf("mate/p/%d", n), Repos: recipe(head, "")}
	}
	door, parts := recipeFrontDoorTitle("app"), "Add worker to the app's environments"
	tests := []struct {
		name    string
		changes []hq.MateChange
		named   string
		want    frontDoorNo
		closed  bool // the closed change's branch is read first
		earlier int  // merges before it that may have superseded it
	}{
		{name: "no front door proposal", changes: []hq.MateChange{merged(1, hq.RecipeProposalTitle, "m1")}},
		{name: "a person closed it unmerged", changes: []hq.MateChange{closed(2, door, "h2")}, want: frontDoorNo{said: true, at: "h2"}, closed: true},
		{name: "closed, its head unknown: the no stands unread", changes: []hq.MateChange{closed(2, door, "")}, want: frontDoorNo{said: true}, closed: true},
		{name: "closed after a merge that may have superseded it", changes: []hq.MateChange{merged(1, parts, "m1"), closed(2, door, "h2")},
			want: frontDoorNo{said: true, at: "h2"}, closed: true, earlier: 1},
		{name: "closed, then another part landed", changes: []hq.MateChange{closed(2, door, "h2"), merged(3, parts, "m3")}, want: frontDoorNo{said: true, at: "h2"}, closed: true},
		{name: "merged, then taken off main", changes: []hq.MateChange{merged(2, door, "m2")}, want: frontDoorNo{said: true, at: "m2"}},
		{name: "merged, taken off main, then another part landed", changes: []hq.MateChange{merged(2, door, "m2"), merged(3, parts, "m3")},
			want: frontDoorNo{said: true, at: "m2"}},
		{name: "carried to main by another landing, then taken off", changes: []hq.MateChange{
			{Number: 2, Title: title(door), State: hq.ChangeClosed, LandedWith: 3}, merged(3, parts, "m3")}, want: frontDoorNo{said: true, at: "m3"}},
		{name: "merged and still named", changes: []hq.MateChange{merged(2, door, "m2")}, named: "app"},
		{name: "merged, a part it named renamed", changes: []hq.MateChange{merged(2, door, "m2")}, named: "shop"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := recipeFrontDoorNoAt(recipeState{changes: tt.changes}, tt.named)
			if got.said != tt.want.said || got.at != tt.want.at {
				t.Errorf("no = {said %t, at %q}, want {said %t, at %q}", got.said, got.at, tt.want.said, tt.want.at)
			}
			if (got.closed != nil) != tt.closed {
				t.Errorf("closed = %v, want its branch read: %t", got.closed, tt.closed)
			}
			if got.closed != nil && len(got.earlier) != tt.earlier {
				t.Errorf("earlier merges = %d, want %d", len(got.earlier), tt.earlier)
			}
		})
	}
}

// TestFrontDoorNoStands_RPDoorNarrowed_OnlyANewPublicPartLiftsTheNo: a no
// over the parts public then still holds while no part is public that was
// not; a part made private since keeps it.
// witness: internal/tools/hq_recipe_front_door.go | 	return !slices.ContainsFunc(public, func(part string) bool { return !slices.Contains(then, part) }) → 	return len(public) == len(then)
func TestFrontDoorNoStands_RPDoorNarrowed_OnlyANewPublicPartLiftsTheNo(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		public, then []string
		stands       bool
	}{
		{name: "the same parts", public: []string{"app", "api"}, then: []string{"app", "api"}, stands: true},
		{name: "a part made public since", public: []string{"app", "api", "admin"}, then: []string{"app", "api"}},
		{name: "a part made private since", public: []string{"app", "api"}, then: []string{"app", "api", "admin"}, stands: true},
		{name: "one part swapped for another", public: []string{"app", "admin"}, then: []string{"app", "api"}},
		{name: "the tiers then opened nothing", public: []string{"app", "api"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := frontDoorNoStands(tt.public, tt.then); got != tt.stands {
				t.Errorf("stands = %t, want %t", got, tt.stands)
			}
		})
	}
}
