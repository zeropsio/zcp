// Tests for: tools/hq_recipe_front_door.go — the front door call's verdict,
// HQ's reading of the file, and the pass's line; end to end over real git in
// hq_recipe_front_door_lab_test.go.
package tools

import (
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
		got := decideFrontDoor(frontDoorTierHosts(), []string{"app", "api"}, true, "", host)
		if got.refusal != "" || got.name != "app" || got.already {
			t.Errorf("frontDoor=%q = %+v, want the file naming app", host, got)
		}
	}
	body := hq.RecipeFrontDoor("app")
	if want := "# The part people open: Mate names its address wherever it names the application's.\nhostname: app\n"; body != want {
		t.Errorf("front-door.yaml = %q, want %q", body, want)
	}
	if got := frontDoorNamed(body); got != "app" {
		t.Errorf("the file zcp writes reads as %q, want app", got)
	}
}

// witness: internal/tools/hq_recipe_front_door.go | 	if name == "" { → 	if false {
func TestDecideFrontDoor_RPDoorRefuse_AHostNoGroupTierRuns(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"db", "appdev", "shop"} {
		got := decideFrontDoor(frontDoorTierHosts(), []string{"app", "api"}, true, "", host)
		if got.name != "" || !strings.Contains(got.refusal, "run no "+host) || !strings.Contains(got.refusal, "app, api") {
			t.Errorf("frontDoor=%s = %+v, want it refused naming the runtimes app, api", host, got)
		}
	}
	if got := decideFrontDoor(frontDoorTierHosts(), nil, false, "", "appstage"); got.name != "" || !strings.Contains(got.refusal, "neither a Stage nor a Small Production tier") {
		t.Errorf("frontDoor while main carries no group tier = %+v, want it refused", got)
	}
}

// witness: internal/tools/hq_recipe_front_door.go | 	return frontDoorVerdict{name: name, already: named == name} → 	return frontDoorVerdict{name: name}
func TestDecideFrontDoor_RPDoorNamed_AFrontDoorMainNamesProposesNothing(t *testing.T) {
	t.Parallel()
	if got := decideFrontDoor(frontDoorTierHosts(), []string{"app", "api"}, true, "app", "appstage"); !got.already || got.name != "app" {
		t.Errorf("frontDoor=appstage over main naming app = %+v, want it already named", got)
	}
	if got := decideFrontDoor(frontDoorTierHosts(), []string{"app", "api"}, true, "api", "appstage"); got.already {
		t.Errorf("frontDoor=appstage over main naming api = %+v, want the file written", got)
	}
}

// witness: internal/tools/hq_recipe_front_door.go | var frontDoorHostname = regexp.MustCompile(`^[a-z][a-z0-9]{0,24}$`) → var frontDoorHostname = regexp.MustCompile(`^.+$`)
func TestFrontDoorNamed_RPDoorRead_ReadsTheHostnameAsHQDoes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, body, want string
	}{
		{"zcp's file", hq.RecipeFrontDoor("app"), "app"},
		{"a person's words and other keys", "# the shop\nnote: kept\nhostname: store2\n", "store2"},
		{"a capital letter", "hostname: App\n", ""},
		{"a leading digit", "hostname: 1app\n", ""},
		{"a dash", "hostname: my-app\n", ""},
		{"past 25 characters", "hostname: " + strings.Repeat("a", 26) + "\n", ""},
		{"not a string", "hostname: [app]\n", ""},
		{"no hostname", "frontDoor: app\n", ""},
		{"not a mapping", "- app\n", ""},
		{"not YAML", "hostname: [\n", ""},
		{"past 4 KiB", "hostname: app\n#" + strings.Repeat("x", 4096) + "\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := frontDoorNamed(tt.body); got != tt.want {
				t.Errorf("frontDoorNamed(%q) = %q, want %q", tt.body, got, tt.want)
			}
		})
	}
}

// witness: internal/tools/hq_recipe_front_door.go | 	if len(runtimes) < 2 || slices.Contains(runtimes, named) { → 	if len(runtimes) < 1 || slices.Contains(runtimes, named) {
func TestFrontDoorSteerLine_RPDoorSteer_SeveralPartsAndNoFrontDoorSayTheCall(t *testing.T) {
	t.Parallel()
	call := `zerops_workflow action="group-recipe" frontDoor="<hostname>"`
	tests := []struct {
		name     string
		runtimes []string
		named    string
		want     []string
	}{
		{name: "one part", runtimes: []string{"app"}},
		{name: "one part, its front door gone", runtimes: []string{"app"}, named: "shop"},
		{name: "several parts, no front door", runtimes: []string{"app", "api"}, want: []string{"names no front door", "(app, api)", "ask the person", call}},
		{name: "several parts, front door named", runtimes: []string{"app", "api"}, named: "app"},
		{name: "several parts, front door gone", runtimes: []string{"app", "api"}, named: "shop", want: []string{"shop, is no part", "(app, api)", call}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := frontDoorSteerLine(tt.runtimes, tt.named)
			if len(tt.want) == 0 && got != "" {
				t.Errorf("line = %q, want nothing", got)
			}
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("line = %q, want it to carry %q", got, w)
				}
			}
		})
	}
}
