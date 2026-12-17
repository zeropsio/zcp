package hq

import (
	"encoding/json"
	"reflect"
	"testing"
)

// witness: internal/hq/self.go | case r.StageHead.Named && r.StageHead.Commit != nil: → case false:
// witness: internal/hq/self.go | case !r.StageHead.Named && r.MainHead != nil: → case r.MainHead != nil:
// witness: internal/hq/mate_delivered.go | facts.Repos[i].StageHead = d.StageHead → _ = d
// witness: internal/hq/mate_delivered.go | 		(d.Type == DeliveryMerged || d.Type == DeliveryStage) && !listed(d.Repo), → 		d.Type == DeliveryMerged && !listed(d.Repo),
// witness: internal/hq/mate_delivered.go | 	case DeliveryStage: → 	case "nothing":
func TestMateDelivered_MSStage_TheStageCommitIsHQsStageHeadElseMain(t *testing.T) {
	t.Parallel()
	decode := func(raw string) MateRepo {
		var repo MateRepo
		if err := json.Unmarshal([]byte(raw), &repo); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		return repo
	}
	for raw, want := range map[string]string{
		`{"name":"api","mainHead":"m"}`:                  "m",
		`{"name":"api","mainHead":"m","stageHead":"s"}`:  "s",
		`{"name":"api","mainHead":"m","stageHead":null}`: "",
		`{"name":"api","mainHead":null}`:                 "",
	} {
		if got := decode(raw).Stage(); got != want {
			t.Errorf("%s: stage %q, want %q", raw, got, want)
		}
	}
	held, main := "s", "m"
	whole := HeardMateRead(MateFacts{Repos: []MateRepo{{Name: "api", MainHead: &main, StageHead: StageHead{Named: true, Commit: &held}}}})
	stage := func(read MateRead) string {
		repo, _ := read.Repo("api")
		if repo == nil {
			return "?"
		}
		return repo.Stage()
	}
	next := "n"
	for _, tc := range []struct {
		name  string
		d     MateDelivery
		want  string
		whole bool
	}{
		{"a merge from an HQ or a Mate server before stageHead moves it with main", MateDelivery{Type: DeliveryMerged, Repo: "api", Sha: "b"}, "b", false},
		{"a merge naming the held commit", MateDelivery{Type: DeliveryMerged, Repo: "api", Sha: "b", StageHead: StageHead{Named: true, Commit: &held}}, "s", false},
		{"a merge naming the moved main", MateDelivery{Type: DeliveryMerged, Repo: "api", Sha: "b", StageHead: StageHead{Named: true, Commit: &next}}, "n", false},
		{"an Update", MateDelivery{Type: DeliveryStage, Repo: "api", StageHead: StageHead{Named: true, Commit: &next}}, "n", false},
		{"a hold with none pinned", MateDelivery{Type: DeliveryStage, Repo: "api", StageHead: StageHead{Named: true}}, "", false},
		{"a stage of a repository the read does not list", MateDelivery{Type: DeliveryStage, Repo: "web", StageHead: StageHead{Named: true, Commit: &next}}, "s", true},
	} {
		got, ok := whole.Delivered(tc.d, nil)
		if s := stage(got); s != tc.want {
			t.Errorf("%s: stage %q, want %q", tc.name, s, tc.want)
		}
		if ok == tc.whole {
			t.Errorf("%s: patched %t, want %t", tc.name, ok, !tc.whole)
		}
	}
	if s := stage(whole); s != "s" {
		t.Fatalf("the whole read changed under its patches: stage %q", s)
	}
	var d MateDelivery
	if err := json.Unmarshal([]byte(`{"delivery":"x","type":"stage","repo":"api","stageHead":null}`), &d); err != nil || !d.StageHead.Named || d.StageHead.Commit != nil {
		t.Errorf("a stage delivery of null reads %+v (%v), want named with no commit", d.StageHead, err)
	}
}

// witness: internal/hq/mate_delivered.go | c.AcceptedVersion <= d.Version && ChangeIsOpen(c.State) → ChangeIsOpen(c.State)
// witness: internal/hq/mate_delivered.go | case d.Type == DeliveryChangeEnded, d.Type == DeliveryWake, → case d.Type == DeliveryChangeEnded,
// witness: internal/hq/mate_delivered.go | facts.Repos = slices.Clone(facts.Repos) → _ = 0
// witness: internal/hq/mate_delivered.go | 		(d.Type == DeliveryMerged || d.Type == DeliveryStage) && !listed(d.Repo), → 		false,
// witness: internal/hq/mate_delivered.go | case d.Type == DeliveryChangeEnded, → case false,
// witness: internal/hq/mate_delivered.go | func(b BuildRepo) bool { return !listed(b.Repo) }): → func(b BuildRepo) bool { return false }):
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
		whole bool // only a whole read holds the value
	}{
		{"a merge moves its repository's main", MateDelivery{Type: DeliveryMerged, Repo: "api", Sha: "b"}, nil, with(func(s *seen) { s.main = "b" }), false},
		{"a merge of a repository the read does not list", MateDelivery{Type: DeliveryMerged, Repo: "web", Sha: "b"}, nil, at, true},
		{"an end is learnt by a whole read", MateDelivery{Type: DeliveryChangeEnded, Number: 15, State: ChangeMerged}, nil, at, true},
		{"an end of a change the read does not list", MateDelivery{Type: DeliveryChangeEnded, Number: 20, State: ChangeMerged}, nil, at, true},
		// A wake is learnt by a whole read, whatever value it carries: a value
		// may be stale or, from an older HQ, absent.
		{"a wake with its value", MateDelivery{Type: DeliveryWake, Number: 15, Previews: &run, Branch: &branch}, nil, at, true},
		{"a wake of a change the read does not list", MateDelivery{Type: DeliveryWake, Number: 20, Previews: &run, Branch: &branch}, nil, at, true},
		{"a wake without its value from an older HQ", MateDelivery{Type: DeliveryWake, Number: 15}, nil, at, true},
		{"a late wake of a merged change", MateDelivery{Type: DeliveryWake, Number: 9, Previews: &stop, Branch: &branch}, nil, at, true},
		{"a build HQ answers queued", MateDelivery{Type: DeliveryBuild, ID: "b2"}, &PreviewBuild{ID: "b2", Number: 15, State: PreviewBuildQueued, Repos: []BuildRepo{{Repo: "api"}}}, with(func(s *seen) { s.builds = append(s.builds, "b2 queued") }), false},
		{"a build of a repository the read does not list", MateDelivery{Type: DeliveryBuild, ID: "b2"}, &PreviewBuild{ID: "b2", Number: 15, State: PreviewBuildQueued, Repos: []BuildRepo{{Repo: "api"}, {Repo: "web"}}}, at, true},
		{"a build HQ answers building", MateDelivery{Type: DeliveryBuild, ID: "b1"}, &PreviewBuild{ID: "b1", Number: 15, State: PreviewBuildBuilding}, with(func(s *seen) { s.builds = []string{"b1 building"} }), false},
		{"a build HQ answers passed", MateDelivery{Type: DeliveryBuild, ID: "b1"}, &PreviewBuild{ID: "b1", Number: 15, State: PreviewBuildPassed}, with(func(s *seen) { s.builds = nil }), false},
		{"a build HQ answers is no build of the Mate's", MateDelivery{Type: DeliveryBuild, ID: "b1"}, nil, with(func(s *seen) { s.builds = nil }), false},
	} {
		got, ok := whole.Delivered(tc.d, tc.build)
		if s := see(got); !reflect.DeepEqual(s, tc.want) {
			t.Errorf("%s: %+v, want %+v", tc.name, s, tc.want)
		}
		if ok == tc.whole {
			t.Errorf("%s: patched %v, want %v (a repository the read does not list is learnt by a whole read)", tc.name, ok, !tc.whole)
		}
		if ok && !got.Patched() {
			t.Errorf("%s: the patched read does not say it is patched", tc.name)
		}
		if s := see(whole); !reflect.DeepEqual(s, at) {
			t.Fatalf("%s: the whole read changed under its patch: %+v", tc.name, s)
		}
	}
	// A preview's close stops the previews of its version, and a late one,
	// of a version older than the change's latest Accepted, stops nothing.
	running := HeardMateRead(MateFacts{
		Repos:   []MateRepo{{Name: "api", MainHead: &main}},
		Changes: []MateChange{{Number: 15, State: ChangeOpen, Previews: PreviewsRun, AcceptedVersion: 2, Branch: "mate/15"}},
	})
	for _, tc := range []struct {
		version int
		want    string
	}{{2, PreviewsStop}, {1, PreviewsRun}} {
		closed, _ := running.Delivered(MateDelivery{Type: DeliveryPreviewClosed, Number: 15, Version: tc.version}, nil)
		if got := see(closed).previews15; got != tc.want {
			t.Errorf("the close of version %d of a change Accepted at 2: previews %q, want %q", tc.version, got, tc.want)
		}
	}
	if whole.Patched() {
		t.Error("a whole read says it is patched")
	}
}
