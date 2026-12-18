// Tests for: the readers of a Mate's changes that moved from the pair's
// record to the change ledger (workflow.HQChange) — pool-migrate's work
// branch.
package tools

import (
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// TestPoolMigrateWorkBranch_TheLedgersOneChangeOfTheRepository: in a Mate the
// work's branch is the one open change the ledger keeps in the dev's
// repository; with several, none names the work, and the dev checkout's own
// branch does.
func TestPoolMigrateWorkBranch_TheLedgersOneChangeOfTheRepository(t *testing.T) {
	t.Parallel()
	meta := &workflow.ServiceMeta{Hostname: "appdev", HQ: &workflow.HQRepoRef{AppID: labApp, Repo: "appdev"}}
	census := &ops.PoolMigrateCensus{Trees: []ops.PoolMigrateTree{{Branch: "feat"}}}
	rt := runtime.Info{MateEnabled: true}
	one := []workflow.HQChange{
		{AppID: labApp, Repos: []string{"appdev"}, Number: 7, Branch: "fix-login"},
		{AppID: labApp, Repos: []string{"apidev"}, Number: 2, Branch: "api-work"},
	}
	if got := poolMigrateWorkBranchOf(meta, census, rt, one); got.Branch != "fix-login" || got.Source != poolMigrateWorkFromChange {
		t.Errorf("work branch = %+v, want fix-login from the change", got)
	}
	several := append(slices.Clone(one), workflow.HQChange{AppID: labApp, Repos: []string{"appdev"}, Number: 8, Branch: "add-signup"})
	if got := poolMigrateWorkBranchOf(meta, census, rt, several); got.Branch != "feat" || got.Source != poolMigrateWorkFromCurrent {
		t.Errorf("work branch with several changes = %+v, want the checkout's own feat", got)
	}
}

// TestLearnChangeLanding_ReadsAMissingChangeByTheStatesWindow: a change the
// ledger keeps that a current Mate state no longer lists settled beyond its
// window.
// witness: internal/tools/hq_change.go | return changeUnlisted, nil → return changeUnknown, nil
func TestLearnChangeLanding_ReadsAMissingChangeByTheStatesWindow(t *testing.T) {
	t.Parallel()
	app := labApp
	settled := make([]hq.MateChange, 0, 10)
	for i := range 10 {
		settled = append(settled, hq.MateChange{Number: 20 - i, State: hq.ChangeMerged, Repos: []hq.ChangeRepo{{Repo: "appsdev"}}})
	}
	tests := []struct {
		name      string
		state     hq.MateState
		wantWords string // "" nothing said
		wantKept  bool
	}{
		{name: "settled beyond the list", state: hq.NewMateState(hq.MateFacts{Rev: 10, AppID: &app, Changes: settled}), wantWords: "no longer open"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			c := workflow.HQChange{AppID: labApp, Repos: []string{"appsdev"}, Number: 2, Branch: "pool-previews"}
			if err := workflow.RecordHQChange(stateDir, c); err != nil {
				t.Fatal(err)
			}

			words := learnChangeLanding(stateDir, c, tt.state, c.Repos[0], repoRoute{})

			if tt.wantWords == "" && words != "" || !strings.Contains(words, tt.wantWords) {
				t.Errorf("said %q, want %q", words, tt.wantWords)
			}
			if strings.Contains(words, "closed without merging") {
				t.Errorf("a change settled out of the window is said closed: %q", words)
			}
			if _, found, err := workflow.ReadHQChange(stateDir, labApp, 2); err != nil || found != tt.wantKept {
				t.Errorf("kept = %v (%v), want %v", found, err, tt.wantKept)
			}
		})
	}
}

// TestLearnChangeLanding_HCClosedLanded_SaysWhatIsOnMain: a
// change across two repositories whose Merge landed the first and was refused
// in the second, then dropped, is said with what of it is on main by each
// repository's landing (mergedSha) — never "closed without merging" or "none
// of its work is on main" — and the pass in the landed repository brings main
// up to date there — asked by whichever repository's pass learns it first,
// since that pass forgets the change, and by close-change, which records it
// told. A branch that moved on after its landed head says those commits are
// not on main. A change closed with nothing landed reads as before.
// witness: internal/tools/hq_change.go | 	landed := hq.LandedRepos(repos) → 	landed := []string(nil)
// witness: internal/tools/hq_change.go | 			at = repoDevHost(stateDir, appID, r) → 			continue
// witness: internal/tools/hq_change.go | *r.Head != *r.LandedHead { → *r.Head != *r.LandedHead && false {
func TestLearnChangeLanding_HCClosedLanded_SaysWhatIsOnMain(t *testing.T) {
	t.Parallel()
	app := labApp
	sha := "2222222222222222222222222222222222222222"
	landedHead, laterHead := "3333333333333333333333333333333333333333", "4444444444444444444444444444444444444444"
	tests := []struct {
		name  string
		repos []hq.ChangeRepo
		repo  string
		want  []string
		never []string
	}{
		{name: "api landed, web refused, dropped; the api pass", repo: "apidev",
			repos: []hq.ChangeRepo{{Repo: "apidev", MergedSha: &sha}, {Repo: "webdev"}},
			want:  []string{"was closed after its work in apidev reached \"main\"", "none of its work in webdev is on \"main\"", "bring it up to date"},
			never: []string{"without merging", "none of its work is on"}},
		{name: "api landed, web refused, dropped; the web pass", repo: "webdev",
			repos: []hq.ChangeRepo{{Repo: "apidev", MergedSha: &sha}, {Repo: "webdev"}},
			want:  []string{"was closed after its work in apidev reached \"main\"", "none of its work in webdev is on \"main\"", "for apidev, bring it up to date"},
			never: []string{"without merging", "for webdev"}},
		{name: "api landed, then pushed again, then dropped", repo: "apidev",
			repos: []hq.ChangeRepo{{Repo: "apidev", MergedSha: &sha, LandedHead: &landedHead, Head: &laterHead}, {Repo: "webdev"}},
			want:  []string{"its branch in apidev holds commits after the one that landed, which are not on \"main\""}},
		{name: "nothing landed", repo: "apidev",
			repos: []hq.ChangeRepo{{Repo: "apidev"}, {Repo: "webdev"}},
			want:  []string{"was closed without merging — none of its work is on \"main\""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			c := workflow.HQChange{AppID: labApp, Repos: []string{"apidev", "webdev"}, Number: 4, Branch: "orders"}
			if err := workflow.RecordHQChange(stateDir, c); err != nil {
				t.Fatal(err)
			}
			state := hq.NewMateState(hq.MateFacts{Rev: 3, AppID: &app, Changes: []hq.MateChange{{Number: 4, State: hq.ChangeClosed, Branch: "orders", Repos: tt.repos}}})

			words := learnChangeLanding(stateDir, c, state, tt.repo, repoRoute{})
			if landed := hq.LandedRepos(tt.repos); len(landed) > 0 {
				closing := landedMainWords(stateDir, changeTarget{AppID: labApp, Repo: tt.repo}, tt.repos)
				if !strings.Contains(closing, "ring it up to date") {
					t.Errorf("close-change asks no refresh of main in %v: %q", landed, closing)
				}
			}

			for _, want := range tt.want {
				if !strings.Contains(words, want) {
					t.Errorf("words %q lack %q", words, want)
				}
			}
			for _, never := range tt.never {
				if strings.Contains(words, never) {
					t.Errorf("words %q say %q", words, never)
				}
			}
		})
	}
}
