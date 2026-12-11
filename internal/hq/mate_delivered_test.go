package hq

import (
	"reflect"
	"testing"
)

// witness: internal/hq/mate_delivered.go | c.AcceptedVersion <= d.Version && ChangeIsOpen(c.State) → ChangeIsOpen(c.State)
// witness: internal/hq/mate_delivered.go | if c == nil && d.Previews != nil { → if false {
// witness: internal/hq/mate_delivered.go | if c == nil || !ChangeIsOpen(c.State) { → if c == nil {
// witness: internal/hq/mate_delivered.go | facts.Repos = slices.Clone(facts.Repos) → _ = 0
// witness: internal/hq/mate_delivered.go | if build != nil && (build.State == PreviewBuildQueued || build.State == PreviewBuildBuilding) { → if build != nil {
func TestMateDelivered_MSDelivered_AValuePatchesTheLastWholeRead(t *testing.T) {
	t.Parallel()
	main, run, stop, branch := "a", PreviewsRun, PreviewsStop, "cart"
	whole := HeardMateRead(MateFacts{
		Repos: []MateRepo{{Name: "api", MainHead: &main}},
		Changes: []MateChange{
			{Number: 15, State: ChangeOpen, Previews: PreviewsStop, AcceptedVersion: 2, Branch: "mate/15"},
			{Number: 9, State: ChangeMerged},
		},
		PreviewBuilds: []PreviewBuild{{ID: "b1", Number: 15, State: PreviewBuildQueued}},
	})
	type seen struct {
		main, state15, previews15, branch15, state9, previews20 string
		listed20                                                bool
		builds                                                  []string
	}
	see := func(read MateRead) seen {
		var s seen
		if repo, _ := read.Repo("api"); repo != nil && repo.MainHead != nil {
			s.main = *repo.MainHead
		}
		if c, _ := read.Change(15); c != nil {
			s.state15, s.previews15, s.branch15 = c.State, c.Previews, c.Branch
		}
		if c, _ := read.Change(9); c != nil {
			s.state9 = c.State + "/" + c.Previews + "/" + c.Branch
		}
		if c, _ := read.Change(20); c != nil {
			s.listed20, s.previews20 = true, c.Previews
		}
		builds, _ := read.PreviewBuilds()
		for _, b := range builds {
			s.builds = append(s.builds, b.ID+" "+string(b.State))
		}
		return s
	}
	at := seen{main: "a", state15: ChangeOpen, previews15: PreviewsStop, branch15: "mate/15", state9: ChangeMerged + "//", builds: []string{"b1 queued"}}
	with := func(change func(*seen)) seen {
		s := at
		s.builds = append([]string(nil), at.builds...)
		change(&s)
		return s
	}
	for _, tc := range []struct {
		name  string
		d     MateDelivery
		build *PreviewBuild
		want  seen
	}{
		{"a merge moves its repository's main", MateDelivery{Type: DeliveryMerged, Repo: "api", Sha: "b"}, nil, with(func(s *seen) { s.main = "b" })},
		{"a merge of a repository the read does not list", MateDelivery{Type: DeliveryMerged, Repo: "web", Sha: "b"}, nil, at},
		{"an end sets its change's state", MateDelivery{Type: DeliveryChangeEnded, Number: 15, State: ChangeMerged}, nil, with(func(s *seen) { s.state15, s.previews15 = ChangeMerged, "" })},
		{"an end of a change the read does not list", MateDelivery{Type: DeliveryChangeEnded, Number: 20, State: ChangeMerged}, nil, at},
		{"a wake runs its change's previews on its branch", MateDelivery{Type: DeliveryWake, Number: 15, Previews: &run, Branch: &branch}, nil, with(func(s *seen) { s.previews15, s.branch15 = PreviewsRun, "cart" })},
		{"a wake of a change the read does not list", MateDelivery{Type: DeliveryWake, Number: 20, Previews: &run, Branch: &branch}, nil, with(func(s *seen) { s.listed20, s.previews20 = true, PreviewsRun })},
		{"a wake without its value from an older HQ", MateDelivery{Type: DeliveryWake, Number: 20}, nil, at},
		{"a late wake of a merged change", MateDelivery{Type: DeliveryWake, Number: 9, Previews: &stop, Branch: &branch}, nil, at},
		{"a build HQ answers queued", MateDelivery{Type: DeliveryBuild, ID: "b2"}, &PreviewBuild{ID: "b2", Number: 15, State: PreviewBuildQueued}, with(func(s *seen) { s.builds = append(s.builds, "b2 queued") })},
		{"a build HQ answers building", MateDelivery{Type: DeliveryBuild, ID: "b1"}, &PreviewBuild{ID: "b1", Number: 15, State: PreviewBuildBuilding}, with(func(s *seen) { s.builds = []string{"b1 building"} })},
		{"a build HQ answers passed", MateDelivery{Type: DeliveryBuild, ID: "b1"}, &PreviewBuild{ID: "b1", Number: 15, State: PreviewBuildPassed}, with(func(s *seen) { s.builds = nil })},
		{"a build HQ answers is no build of the Mate's", MateDelivery{Type: DeliveryBuild, ID: "b1"}, nil, with(func(s *seen) { s.builds = nil })},
	} {
		got := whole.Delivered(tc.d, tc.build)
		if s := see(got); !reflect.DeepEqual(s, tc.want) {
			t.Errorf("%s: %+v, want %+v", tc.name, s, tc.want)
		}
		if !got.Patched() {
			t.Errorf("%s: the patched read does not say it is patched", tc.name)
		}
		if s := see(whole); !reflect.DeepEqual(s, at) {
			t.Fatalf("%s: the whole read changed under its patch: %+v", tc.name, s)
		}
	}
	// A preview's close stops the previews of its version, and a late one,
	// of a version older than the change's latest Accepted, stops nothing.
	running := whole.Delivered(MateDelivery{Type: DeliveryWake, Number: 15, Previews: &run}, nil)
	for _, tc := range []struct {
		version int
		want    string
	}{{2, PreviewsStop}, {1, PreviewsRun}} {
		closed := running.Delivered(MateDelivery{Type: DeliveryPreviewClosed, Number: 15, Version: tc.version}, nil)
		if got := see(closed).previews15; got != tc.want {
			t.Errorf("the close of version %d of a change Accepted at 2: previews %q, want %q", tc.version, got, tc.want)
		}
	}
	if whole.Patched() {
		t.Error("a whole read says it is patched")
	}
}
