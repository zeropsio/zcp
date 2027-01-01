package ops

import (
	"reflect"
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// shop is an application of three repositories: a storefront calling its
// api, an api calling a search part, an admin calling the api, and a worker
// sharing only the api's secret.
func shop() []PartValues {
	return []PartValues{
		{Repo: "web", Part: "storestage", Values: map[string]string{"API_URL": "https://apistage-a012-3000.prg1.zerops.app"}},
		{Repo: "web", Part: "adminstage", Values: map[string]string{"API": "http://apistage:3000"}},
		{Repo: "api", Part: "apistage", Values: map[string]string{"SEARCH": "searchstage:7700", "CORS": "https://storestage-a012.prg1.zerops.app"}},
		{Repo: "search", Part: "searchstage", Values: map[string]string{"PORT": "7700"}},
		{Repo: "jobs", Part: "workerstage", Values: map[string]string{"TOKEN": "${apistage_API_TOKEN}"}},
	}
}

// witness: internal/ops/affected_parts.go | for joined := true; joined; { → for joined := true; joined; joined = false {
func TestAffectedParts_AFClosure_APartPointingAtTheSetJoinsUntilNoneDoes(t *testing.T) {
	t.Parallel()
	got := AffectedParts(Affecting{Parts: shop(), Touched: []string{"search"}, SubdomainHost: "a012.prg1.zerops.app"})
	want := []AffectedPart{
		{Repo: "api", Part: "apistage", Calls: []string{"searchstage", "storestage"}},
		{Repo: "search", Part: "searchstage", Changed: true},
		{Repo: "web", Part: "adminstage", Calls: []string{"apistage"}},
		{Repo: "web", Part: "storestage", Calls: []string{"apistage"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("affected = %+v, want %+v", got, want)
	}
}

// witness: internal/ops/affected_parts.go | if affected[p.Part] { → if affected[p.Part] || slices.Contains(in.Touched, p.Repo) {
func TestAffectedParts_AFAnyRepository_ACallerOfATouchedRepositoryJoinsAsACaller(t *testing.T) {
	t.Parallel()
	parts := []PartValues{
		{Repo: "web", Part: "storestage", Values: map[string]string{"API_URL": "http://apistage:3000"}},
		{Repo: "web", Part: "apistage"},
	}
	got := AffectedParts(Affecting{Parts: parts, Touched: []string{"web"}, Stated: []hq.PartRef{{Repo: "web", Part: "apistage"}}})
	want := []AffectedPart{
		{Repo: "web", Part: "apistage", Changed: true},
		{Repo: "web", Part: "storestage", Calls: []string{"apistage"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("affected = %+v, want %+v", got, want)
	}
}

// witness: internal/ops/wiring/wiring.go | found = append(found, n.addresses(value, parts)...) → found = append(found)
func TestAffectedParts_AFBackLink_AnOriginListNamingAPartLinksTheListsPart(t *testing.T) {
	t.Parallel()
	got := AffectedParts(Affecting{Parts: shop(), Touched: []string{"web"}, Stated: []hq.PartRef{{Repo: "web", Part: "storestage"}}, SubdomainHost: "a012.prg1.zerops.app"})
	want := []AffectedPart{
		{Repo: "api", Part: "apistage", Calls: []string{"storestage"}},
		{Repo: "web", Part: "adminstage", Calls: []string{"apistage"}},
		{Repo: "web", Part: "storestage", Changed: true, Calls: []string{"apistage"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("affected = %+v, want %+v", got, want)
	}
}

// witness: internal/ops/affected_parts.go | (in.Stated != nil && len(in.Stated) == 0) || slices.ContainsFunc → slices.ContainsFunc
func TestAffectedParts_AFEmpty_OnlyAddedPartsAndTheirCallersJoin(t *testing.T) {
	t.Parallel()
	parts := []PartValues{
		{Repo: "web", Part: "adminstage"},
		{Repo: "web", Part: "apistage"},
		{Repo: "web", Part: "storestage", Values: map[string]string{"API": "http://apistage:3000"}},
	}
	for _, tc := range []struct {
		name  string
		added []hq.PartRef
		want  []AffectedPart
	}{
		{name: "no parts"},
		{name: "new part", added: []hq.PartRef{{Repo: "web", Part: "apistage"}}, want: []AffectedPart{
			{Repo: "web", Part: "apistage", Changed: true},
			{Repo: "web", Part: "storestage", Calls: []string{"apistage"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := AffectedParts(Affecting{Parts: parts, Touched: []string{"web"}, Stated: []hq.PartRef{}, Added: tc.added})
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("affected = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A part the change adds is built from its head whatever its Mate stated; the
// rest of its repository is not.
// witness: internal/ops/affected_parts.go |  || slices.Contains(in.Added, part)) → )
func TestAffectedParts_AFAdded_AnAddedPartIsChangedWhateverIsStated(t *testing.T) {
	t.Parallel()
	in := Affecting{Touched: []string{"web"}, Stated: []hq.PartRef{{Repo: "web", Part: "adminstage"}}, Added: []hq.PartRef{{Repo: "web", Part: "storestage"}}}
	for part, want := range map[string]bool{"adminstage": true, "storestage": true, "docsstage": false} {
		if got := in.Changed(hq.PartRef{Repo: "web", Part: part}); got != want {
			t.Errorf("Changed(%s) = %v, want %v", part, got, want)
		}
	}
}

// witness: internal/ops/affected_parts.go | return touched(part.Repo) && (!stated || slices.Contains(in.Stated, part) || slices.Contains(in.Added, part)) → return touched(part.Repo) && (stated || true)
// witness: internal/ops/affected_parts.go | return touched(part.Repo) && (!stated || slices.Contains(in.Stated, part) || slices.Contains(in.Added, part)) → return !stated && touched(part.Repo) || slices.Contains(in.Stated, part)
func TestAffectedParts_AFStated_OnlyTheStatedPartsAreChanged(t *testing.T) {
	t.Parallel()
	parts := []PartValues{{Repo: "web", Part: "storestage"}, {Repo: "web", Part: "adminstage"}}
	got := AffectedParts(Affecting{Parts: parts, Touched: []string{"web"}, Stated: []hq.PartRef{{Repo: "web", Part: "adminstage"}}})
	want := []AffectedPart{{Repo: "web", Part: "adminstage", Changed: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("affected = %+v, want %+v", got, want)
	}
	// A stated part of a repository the change does not touch (merged
	// ahead) runs its main.
	ahead := AffectedParts(Affecting{Parts: append(slices.Clone(parts), PartValues{Repo: "api", Part: "apistage"}),
		Touched: []string{"web"}, Stated: []hq.PartRef{{Repo: "web", Part: "adminstage"}, {Repo: "api", Part: "apistage"}}})
	if !reflect.DeepEqual(ahead, want) {
		t.Errorf("with a part of another repository stated = %+v, want %+v", ahead, want)
	}
	every := AffectedParts(Affecting{Parts: parts, Touched: []string{"web"}})
	if len(every) != 2 || !every[0].Changed || !every[1].Changed {
		t.Errorf("with nothing stated = %+v, want every part of the touched repository changed", every)
	}
}
