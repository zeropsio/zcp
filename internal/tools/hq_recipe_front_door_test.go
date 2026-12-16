// Tests for: tools/hq_recipe_front_door.go — the front door call's verdict,
// the file it writes, and the pass's line; end to end over real git in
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
	if got := frontDoorFile("", "app"); got != hq.RecipeFrontDoor("app") || !strings.Contains(got, "\nhostname: app\n") {
		t.Errorf("front-door.yaml with none on main = %q, want zcp's file naming app", got)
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := frontDoorFile(tt.held, "api"); got != tt.want {
				t.Errorf("frontDoorFile(%q, api) = %q, want %q", tt.held, got, tt.want)
			}
		})
	}
}

// witness: internal/tools/hq_recipe_front_door.go | 	if len(public) < 2 || slices.Contains(runtimes, named) { → 	if len(runtimes) < 2 || slices.Contains(runtimes, named) {
func TestFrontDoorSteerLine_RPDoorSteer_SeveralPublicPartsAndNoFrontDoorSayTheCall(t *testing.T) {
	t.Parallel()
	call := `frontDoor="<hostname>"`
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
		{name: "several public parts, a private part named", runtimes: []string{"app", "api", "worker"}, public: []string{"app", "api"}, named: "worker"},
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
			if !strings.Contains(got, call) {
				t.Errorf("line = %q, want it to carry the call %s", got, call)
			}
			for _, part := range tt.public {
				if !strings.Contains(got, part) {
					t.Errorf("line = %q, want it to name the public part %s", got, part)
				}
			}
			if strings.Contains(got, "worker") {
				t.Errorf("line = %q, names the private part worker", got)
			}
		})
	}
}
