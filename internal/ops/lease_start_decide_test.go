package ops

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

const (
	startTestOrigin  = "https://hq.example.test"
	startTestRepo    = startTestOrigin + "/git/org/app/web.git"
	startTestHead    = "2222222222222222222222222222222222222222"
	startTestWorking = "7777777777777777777777777777777777777777"
	startTestBranch  = "new-work"
)

// witness: internal/ops/lease_start_decide.go | case len(candidates) == 1 && candidates[0].Own && candidates[0].MergesByItself: → case len(candidates) == 1 && candidates[0].Own:
func TestLeaseStart_LPStartDecide_UsesTheOwnersDecision(t *testing.T) {
	t.Parallel()
	colleague := hq.StartCandidate{Number: 4, AcceptedVersion: 2, MergesByItself: true, AcceptedHead: "4444444444444444444444444444444444444444"}
	own := hq.StartCandidate{Number: 9, AcceptedVersion: 1, Own: true, AcceptedHead: "9999999999999999999999999999999999999999"}
	automatic := own
	automatic.MergesByItself = true
	older := []hq.StartCandidate{colleague, own}
	base4 := &topology.ChangeVersion{Number: 4, Version: 2}
	base9 := &topology.ChangeVersion{Number: 9, Version: 1}
	for _, tc := range []struct {
		name       string
		candidates []hq.StartCandidate
		setting    string
		request    LeaseStartRequest
		base       *topology.ChangeVersion
		without    []int
		ask        bool
		code       string
	}{
		{name: "no candidates", setting: hq.NewWorkAsk, without: []int{}},
		{name: "colleague even when merging by itself", candidates: []hq.StartCandidate{colleague}, setting: hq.NewWorkAsk, ask: true},
		{name: "several", candidates: older, setting: hq.NewWorkAsk, ask: true},
		{name: "explicit change", candidates: older, setting: hq.NewWorkMain, request: LeaseStartRequest{Base: base9}, base: base9, without: []int{4}},
		{name: "explicit main", candidates: older, setting: hq.NewWorkNewest, request: LeaseStartRequest{Base: &topology.ChangeVersion{}}, without: []int{4, 9}},
		{name: "main default", candidates: older, setting: hq.NewWorkMain, without: []int{4, 9}},
		{name: "newest default", candidates: older, setting: hq.NewWorkNewest, base: base4, without: []int{9}},
		{name: "default changed to main before asking", candidates: older, setting: hq.NewWorkMain,
			request: LeaseStartRequest{Ask: &LeaseStartAsk{Likely: 4}}, without: []int{4, 9}},
		{name: "only own and merging by itself", candidates: []hq.StartCandidate{automatic}, setting: hq.NewWorkAsk, base: base9, without: []int{}},
		{name: "only own with manual merge", candidates: []hq.StartCandidate{own}, setting: hq.NewWorkAsk, ask: true},
		{name: "stale answer", candidates: older, request: LeaseStartRequest{Base: &topology.ChangeVersion{Number: 4, Version: 1}}, code: "base_moved"},
		{name: "unknown likely", candidates: older, request: LeaseStartRequest{Ask: &LeaseStartAsk{Likely: 7}}, code: platform.ErrInvalidParameter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := decideStart(tc.candidates, tc.setting, tc.request, "web", nil)
			if tc.code != "" {
				var refused *platform.PlatformError
				if !errors.As(err, &refused) || refused.Code != tc.code {
					t.Fatalf("decision error = %v, want %s", err, tc.code)
				}
				return
			}
			if err != nil || got.Ask != tc.ask {
				t.Fatalf("ask = %v, error = %v, want ask = %v", got.Ask, err, tc.ask)
			}
			if !tc.ask && !reflect.DeepEqual(got.Start, &topology.LeaseStart{Base: tc.base, Without: tc.without}) {
				t.Fatalf("lease start = %#v, want base = %v and without = %v", got.Start, tc.base, tc.without)
			}
		})
	}
}

// witness: internal/ops/lease_start_decide.go | case request.Ask != nil && request.Ask.Reason == StartNothingInCommon: → case request.Ask != nil && request.Ask.Reason == "":
func TestLeaseStart_LPStartObvious_UnrelatedWorkStartsFromMainUnasked(t *testing.T) {
	t.Parallel()
	waiting := []hq.StartCandidate{
		{Number: 4, AcceptedVersion: 2, AcceptedHead: "4444444444444444444444444444444444444444"},
		{Number: 9, AcceptedVersion: 1, AcceptedHead: "9999999999999999999999999999999999999999"},
	}
	unrelated := LeaseStartRequest{Ask: &LeaseStartAsk{Work: "Solid pop-ups", Reason: StartNothingInCommon}}
	got, err := decideStart(waiting, hq.NewWorkAsk, unrelated, "web", nil)
	if err != nil || got.Ask || !reflect.DeepEqual(got.Start, &topology.LeaseStart{Without: []int{4, 9}}) {
		t.Fatalf("unrelated work: ask = %v, start = %#v, error = %v; want main without #4 and #9, unasked", got.Ask, got.Start, err)
	}
	overlapping := LeaseStartRequest{Ask: &LeaseStartAsk{Work: "Pop-ups", Likely: 4, Reason: StartSameFiles}}
	if got, err := decideStart(waiting, hq.NewWorkAsk, overlapping, "web", nil); err != nil || !got.Ask {
		t.Fatalf("work on the same files: ask = %v, error = %v; want the person asked", got.Ask, err)
	}
	if got, err := decideStart(waiting, hq.NewWorkNewest, unrelated, "web", nil); err != nil || got.Ask || got.Start.Base == nil || got.Start.Base.Number != 4 {
		t.Fatalf("owner's newest default: start = %#v, error = %v; want #4", got.Start, err)
	}
}

// witness: internal/ops/lease_checkout.go | base = cmp.Or(rec.StartHead, base) → base = cmp.Or(base, "")
func TestLeaseStart_LPStartCut_UsesTheFrozenHeadAndKeepsTheExcludedChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, from string
		base       *topology.ChangeVersion
	}{
		{name: "answered version", base: &topology.ChangeVersion{Number: 2, Version: 3}},
		{name: "exact accepted commit", from: startTestHead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gf, state := newStartGroup(t)
			working := startTestWorking
			state.Changes = []hq.MateChange{{Number: 2, Branch: "draft-two", State: hq.ChangeOpen, Repos: []hq.ChangeRepo{{Repo: "web", Head: &working}}}}
			gf.ssh.setHandler(func(_, command string) ([]byte, error) {
				if strings.Contains(command, "fetch -q --prune --filter=blob:none origin") {
					return leaseCheckoutAnswer(command, leaseBaseMarker+startTestHead+"\n"), nil
				}
				return nil, nil
			})
			result, err := LeaseAcquireStart(t.Context(), gf.deps, []string{groupHQPool, groupWebPool}, startTestRepo, startTestBranch, tc.from, LeaseStartRequest{Base: tc.base})
			if err != nil || len(result.Leases) != 2 {
				t.Fatalf("branch acquire = %+v, %v", result, err)
			}
			want := &topology.LeaseStart{Base: &topology.ChangeVersion{Number: 2, Version: 3}, Without: []int{5, 9}}
			for _, lease := range result.Leases {
				if !reflect.DeepEqual(lease.Start, want) {
					t.Fatalf("%s start = %+v, want %+v", lease.Alias, lease.Start, want)
				}
			}
			checkouts := gf.ssh.checkouts()
			if len(checkouts) == 0 {
				t.Fatal("no checkout reached the leased copies")
			}
			for _, call := range checkouts {
				wantCut := "checkout -q -f -B 'new-work' --no-track '" + startTestHead + "'"
				if !strings.Contains(call.command, wantCut) || !strings.Contains(call.command, "refs/changes/2/versions/3/head:") || strings.Contains(call.command, startTestWorking) {
					t.Errorf("%s did not cut from the version's kept accepted head", call.hostname)
				}
			}
			for _, r := range gf.records(t) {
				if r.Base != startTestHead || !reflect.DeepEqual(r.Start, want) {
					t.Errorf("%s's record did not keep its checkout base and excluded changes", r.alias())
				}
			}
			// A retry's from cannot move either copy, even if HQ is unavailable.
			gf.deps.StartSource.State = func() hq.MateRead { return hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}} }
			result, err = LeaseAcquireStart(t.Context(), gf.deps, []string{groupHQPool}, startTestRepo, startTestBranch, startTestWorking, LeaseStartRequest{})
			if err != nil || len(result.Leases) != 1 || !result.Leases[0].Reused || result.Leases[0].Alias != "hqpool-3" {
				t.Errorf("held branch acquire = %+v, %v", result, err)
			}
		})
	}
}

// witness: internal/ops/lease_group.go | candidates[i].AcceptedVersion != base.Version || →
func TestLeaseStart_LPStartMoved_HandsBackEveryReservationBeforeCut(t *testing.T) {
	t.Parallel()
	for _, pools := range [][]string{{groupHQPool}, {groupHQPool, groupWebPool}} {
		t.Run(strings.Join(pools, "+"), func(t *testing.T) {
			t.Parallel()
			gf, state := newStartGroup(t)
			moved := *state
			entries := slices.Clone(state.StartCandidates["web"])
			entries[0].AcceptedVersion++
			moved.StartCandidates = map[string][]hq.StartCandidate{"web": entries}
			firstState := gf.deps.StartSource.State
			gf.deps.StartSource.State = func() hq.MateRead {
				if poolIsReserved(t, gf.hq) {
					return hq.HeardMateRead(moved)
				}
				return firstState()
			}
			got, err := LeaseAcquireStart(t.Context(), gf.deps, pools, startTestRepo, startTestBranch, "", LeaseStartRequest{Base: &topology.ChangeVersion{Number: 2, Version: 3}})
			var pe *platform.PlatformError
			if !errors.As(err, &pe) || pe.Code != "base_moved" || !strings.Contains(pe.Suggestion, "ask again") || len(got.Leases) != 0 {
				t.Fatalf("moved base acquired %+v, %v", got, err)
			}
			assertStartNothingHeld(t, gf)
		})
	}
}

// witness: internal/ops/lease_checkout.go | for _, src := range sources { → for _, src := range sources[:len(sources)-1] {
// witness: internal/ops/lease_place.go | 		if slices.Contains(named, c.Number) && !accepted { → 		if false && !accepted {
func TestLeaseStart_LPStartCombine_CombinesOnlyWholeOpenChangesOfThisMate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		numbers []int
		refused bool
		card    int
	}{
		{name: "four own changes", numbers: []int{1, 2, 3, 4}},
		{name: "other Mate", numbers: []int{1, 9}, refused: true},
		{name: "settled", numbers: []int{1, 6}, refused: true},
		{name: "unknown", numbers: []int{1, 21}, refused: true},
		{name: "an unaccepted Draft", numbers: []int{1, 7}, card: 7},
		{name: "a Draft newer than its Accepted version", numbers: []int{1, 8}, card: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gf, state := newStartGroup(t)
			for i := 1; i <= 4; i++ {
				head := fmt.Sprintf("%040d", i)
				state.Changes = append(state.Changes, hq.MateChange{Number: i, Branch: fmt.Sprintf("work-%d", i), State: hq.ChangeOpen, AcceptedVersion: 1, Repos: []hq.ChangeRepo{{Repo: "web", Head: &head}}})
			}
			for _, n := range []int{7, 8} {
				head := fmt.Sprintf("%040d", n)
				state.Changes = append(state.Changes, hq.MateChange{Number: n, Branch: fmt.Sprintf("work-%d", n), State: hq.ChangeOpen, AcceptedVersion: n - 7, NewerThanAccepted: n == 8, Repos: []hq.ChangeRepo{{Repo: "web", Head: &head}}})
			}
			state.Changes = append(state.Changes, hq.MateChange{Number: 6, Branch: "settled", State: hq.ChangeMerged, Repos: []hq.ChangeRepo{{Repo: "web"}}})
			gf.ssh.setHandler(func(_, command string) ([]byte, error) {
				return leaseCheckoutAnswer(command, leaseBaseMarker+groupBase+"\n"), nil
			})
			got, err := LeaseAcquireStart(t.Context(), gf.deps, []string{groupHQPool}, startTestRepo, startTestBranch, "", LeaseStartRequest{Combine: tc.numbers})
			if tc.card != 0 {
				if err != nil || got.Offer == nil || got.Offer.Why != PlaceWhyNeeds || len(got.Offer.Places) != 2 || got.Offer.Places[1].Change != tc.card {
					t.Fatalf("combining unaccepted #%d = %+v, %v; want the person's needs card on it", tc.card, got.Offer, err)
				}
				assertStartNothingHeld(t, gf)
				return
			}
			if tc.refused {
				var pe *platform.PlatformError
				if !errors.As(err, &pe) || pe.Code != platform.ErrInvalidParameter || len(got.Leases) != 0 {
					t.Fatalf("invalid combination acquired %+v, %v", got, err)
				}
				assertStartNothingHeld(t, gf)
				return
			}
			if err != nil || len(got.Leases) != 1 || !reflect.DeepEqual(got.Leases[0].Start, &topology.LeaseStart{Without: []int{5, 9}, Combine: []int{1, 2, 3, 4}}) {
				t.Fatalf("combined acquire = %+v, %v", got, err)
			}
			cmds := gf.ssh.checkouts()
			if len(cmds) == 0 || !strings.Contains(cmds[0].command, "checkout -q -f --detach origin/main") {
				t.Fatal("combine did not start on main")
			}
			for _, change := range state.Changes[:4] {
				merge := "merge --no-edit --no-ff -m 'Combine " + change.Branch + "' '" + *change.Repos[0].Head + "'"
				if !strings.Contains(cmds[0].command, merge) {
					t.Errorf("combine omitted the working head of #%d", change.Number)
				}
			}
		})
	}
}

// witness: internal/ops/lease_group.go | Candidates: candidates, Ask: request.Ask → Candidates: candidates[:1], Ask: request.Ask
func TestLeaseStart_LPStartOffer_OffersCurrentChoicesWithoutHoldingACopy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, code string
		ask        *LeaseStartAsk
		hqDown     bool
		gitDown    bool
		published  bool
	}{
		{name: "read the choices"},
		{name: "ask with a likely change", ask: &LeaseStartAsk{Likely: 5, Reason: "same-files"}},
		{name: "likely is not a choice", ask: &LeaseStartAsk{Likely: 17, Reason: "same-files"}, code: platform.ErrInvalidParameter},
		{name: "HQ unavailable", hqDown: true, code: platform.ErrPrerequisiteMissing},
		{name: "Git down", gitDown: true, code: platform.ErrPrerequisiteMissing},
		{name: "published branch with HQ unavailable", published: true, hqDown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gf, state := newStartGroup(t)
			if tc.hqDown {
				gf.deps.StartSource.State = func() hq.MateRead { return hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}} }
			}
			if tc.gitDown {
				gf.deps.StartSource.Ref = func(context.Context, string, string) (string, error) { return "", errors.New("git did not answer") }
			}
			if tc.published {
				gf.deps.StartSource.Ref = func(context.Context, string, string) (string, error) { return groupBase, nil }
				gf.ssh.setHandler(func(_, cmd string) ([]byte, error) { return leaseCheckoutAnswer(cmd, ""), nil })
			}
			got, err := LeaseAcquireStart(t.Context(), gf.deps, []string{groupHQPool}, startTestRepo, startTestBranch, "", LeaseStartRequest{Ask: tc.ask})
			if tc.published {
				if err != nil || got.Offer != nil || len(got.Leases) != 1 || got.Leases[0].Start != nil {
					t.Fatalf("published acquire = %+v, %v, want the existing branch without a start offer", got, err)
				}
				return
			}
			if tc.code != "" {
				var pe *platform.PlatformError
				if !errors.As(err, &pe) || pe.Code != tc.code || got.Offer != nil {
					t.Fatalf("acquire refusal = %+v, %v; want %s", got, err, tc.code)
				}
			} else if err != nil || got.Offer == nil || got.Offer.Repo != "web" || !reflect.DeepEqual(got.Offer.Candidates, state.StartCandidates["web"]) || !reflect.DeepEqual(got.Offer.Ask, tc.ask) {
				t.Fatalf("start offer = %+v, %v; want the current choices for web and ask %+v", got.Offer, err, tc.ask)
			}
			assertStartNothingHeld(t, gf)
		})
	}
}

// witness: internal/ops/lease_group.go | (appID == nil || *appID != app) → appID == nil && app == ""
// witness: internal/ops/lease_group.go | (appID == nil || *appID != app) → appID != nil && *appID != app
// witness: internal/ops/lease_group.go | if errors.Is(cause, errNoHQRepository) { → if false {
// witness: internal/ops/lease_checkout.go | strings.HasSuffix(why, "' not found") → false
func TestLeaseStart_LPStartUnread_SaysWhyTheBranchWasNotRead(t *testing.T) {
	t.Parallel()
	const remote = startTestOrigin + "/git/org/app/web"
	const notFound = "remote: app_not_found\nfatal: repository '" + remote + "/' not found\n"
	own, other := "app", "another"
	for name, tt := range map[string]struct {
		app         *string
		git         string
		says, again string
	}{
		"the Mate moved to another application": {app: &other, git: notFound, says: "not in the application", again: "answers the same"},
		"the Mate has no application":           {git: notFound, says: "not in the application", again: "answers the same"},
		"the repository is gone":                {app: &own, git: notFound, says: "HQ has no repository \"web\"", again: "answers the same"},
		"HQ is down":                            {app: &own, git: "fatal: unable to access '" + remote + "/': The requested URL returned error: 503\n", says: "from HQ: git ended with \"The requested URL returned error: 503\"", again: "once HQ answers"},
		"git said nothing":                      {app: &own, says: "did not answer", again: "once HQ answers"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gf, state := newStartGroup(t)
			state.AppID = tt.app
			gf.deps.StartSource.Ref = func(context.Context, string, string) (string, error) { return "", remoteRefError(tt.git, remote) }

			_, err := LeaseAcquireStart(t.Context(), gf.deps, []string{groupHQPool}, startTestRepo, startTestBranch, "", LeaseStartRequest{})

			var pe *platform.PlatformError
			if !errors.As(err, &pe) || !strings.Contains(pe.Message, tt.says) || !strings.Contains(pe.Suggestion, tt.again) {
				t.Fatalf("refusal = %+v, want %q and %q", err, tt.says, tt.again)
			}
			assertStartNothingHeld(t, gf)
		})
	}
}

func newStartGroup(t *testing.T) (*groupFixture, *hq.MateFacts) {
	t.Helper()
	gf := newGroupFixture(t)
	gf.deps.HQAddress = func() string { return startTestOrigin }
	app := "app"
	state := &hq.MateFacts{AppID: &app, NewWorkStart: hq.NewWorkAsk, StartCandidates: map[string][]hq.StartCandidate{
		"web": {
			{Number: 2, AcceptedVersion: 3, AcceptedHead: startTestHead},
			{Number: 5, AcceptedVersion: 1},
			{Number: 9, AcceptedVersion: 4},
		},
	}}
	gf.deps.StartSource = LeaseStartSource{
		State: func() hq.MateRead {
			return hq.HeardMateRead(*state)
		},
		Ref: func(context.Context, string, string) (string, error) { return "", nil },
	}
	return gf, state
}

func poolIsReserved(t *testing.T, o *poolOrch) bool {
	t.Helper()
	containers, err := o.Containers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(containers, func(c platform.SwarmContainer) bool { return c.LockState != "" })
}

func assertStartNothingHeld(t *testing.T, gf *groupFixture) {
	t.Helper()
	if len(gf.records(t)) != 0 || poolIsReserved(t, gf.hq) || poolIsReserved(t, gf.web) || len(gf.ssh.checkouts()) != 0 {
		t.Fatal("a start that should reserve nothing kept a reservation or ran a checkout")
	}
}
