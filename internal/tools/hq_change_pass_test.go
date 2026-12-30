// Tests for: what a pass, status, develop's start and the handoffs say of a
// Mate's several open changes (tools/hq_change.go hqChangesPass,
// hqChangeStanding, hq_change_status.go, hq_pair.go, workflow_release.go),
// run against a fake HQ that serves real git (hq_lab_test.go).
package tools

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// wirePoolPair records a pair keyed by the dev pool pool, its stage stage,
// wired to the lab's repository — a part of the same monorepo.
func (l *hqLab) wirePoolPair(pool, stage string) {
	l.t.Helper()
	if err := workflow.UpsertServiceMeta(l.stateDir, pool, func(m *workflow.ServiceMeta, _ bool) error {
		m.Hostname, m.Mode, m.Stages = pool, topology.PlanModeStandard, []topology.StageRef{{Hostname: stage}}
		m.BootstrapSession, m.BootstrappedAt, m.GitPushState = "test", "2026-10-02", topology.GitPushConfigured
		m.DevPool = &workflow.DevPoolRef{ServiceID: "svc-" + pool}
		m.HQ = &workflow.HQRepoRef{AppID: labApp, Repo: "appdev"}
		return nil
	}); err != nil {
		l.t.Fatal(err)
	}
}

// passReport runs a pass past the pair's backoff and answers its lines.
func (l *hqLab) passReport() string {
	l.t.Helper()
	elapseHQBackoff(l.t, l.stateDir)
	return strings.Join(l.wire(), "\n")
}

// describedChanges is twoOpenChanges with both changes described, ready for
// review.
func describedChanges(t *testing.T) *hqLab {
	t.Helper()
	lab := twoOpenChanges(t)
	for _, branch := range []string{"fix-login", "add-signup"} {
		if text, isError := lab.describeOn(branch); isError || !strings.Contains(text, `"described":true`) {
			t.Fatalf("describe %s: %s", branch, text)
		}
	}
	return lab
}

// TestHQPass_MergedChangeNamesItsLeasesAndStages: a merged change's note names
// its branch and the leases zcp still holds on that branch.
// A stage keeps what it runs, so the note names no call for it.
func TestHQPass_MergedChangeNamesItsLeasesAndStages(t *testing.T) {
	lab := newHQLab(t)
	lab.wire()
	lab.wirePoolPair("hqpool", "hqstage")
	lab.pushFromMain("fix-login", map[string]string{"login.js": "the fix\n"})
	if answer, text, isError := lab.openChangeFrom("fix-login", "Fix the login"); isError || !answer.Created {
		t.Fatalf("open: %s", text)
	}
	lab.leaseOf("hqpool", 4, "fix-login")
	lab.leaseOf("boxpool", 6, "fix-login")
	lab.leaseOf("hqpool", 5, "other-work")
	lab.hq.mergeChange("appdev", 1)

	report := lab.passReport()

	for _, want := range []string{"change #1 is merged", `"fix-login"`, "boxpool-6", "hqpool-4"} {
		if !strings.Contains(report, want) {
			t.Errorf("the merged note lacks %q:\n%s", want, report)
		}
	}
	if strings.Contains(report, ops.LeaseReleaseBranchCall("fix-login", "")) {
		t.Errorf("the merged note names a release for the agent to run:\n%s", report)
	}
	if strings.Contains(report, "hqpool-5") {
		t.Errorf("the merged note names a lease of another branch:\n%s", report)
	}
	if entries, _ := os.ReadDir(filepath.Join(lab.stateDir, "leases")); len(entries) != 3 {
		t.Errorf("the pass released a lease: %d records left, want 3", len(entries))
	}
}

// TestHQChangeStanding_SaysOnlyWhatChanged: a change's standing is said only
// when it is worth words — a draft with something pushed, a conflict — and
// only when it differs from what the agent was last told; an HQ that judges
// nothing says nothing. Behind main alone (HQ's recorded main-moved standing)
// asks nothing: a person updates the accepted change, and a merge of main
// handed over by the agent would undo their Accept; a real conflict asks for
// that merge. A change whose branch on GitHub holds work Mate did
// not put there (HQ's sending, reason diverged) is told to fetch that branch
// by GitHub's address, merge it in and push to origin — never to GitHub, never
// by force — and describe again. A person's own push through HQ's Git onto
// the branch (HQ's draftReason pushed_by_person) is told once to fetch origin,
// merge the branch in and push it — never rebase or force — and describe again.
// witness: internal/tools/hq_change.go | if step.Told() && !now.SameStep(told) { → if step.Told() {
// witness: internal/tools/hq_change_step.go | change.PushedByPerson = s.DraftReason == hq.DraftPushedByPerson && → change.PushedByPerson = false &&
// witness: internal/tools/hq_change_status.go | if !step.Asks() || facts.HeldByOthers(step) { → if true {
func TestHQChangeStanding_SaysOnlyWhatChanged(t *testing.T) {
	t.Parallel()
	t.Run("said on every read while it stands", askedWordsOnEveryRead)
	yes, no := true, false
	inStep := recordedStanding(t, "change.mergeable").Change
	mainMoved := recordedStanding(t, "change.main-moved").Change
	conflict := recordedStanding(t, "change.conflict").Change
	diverged := recordedStanding(t, "change.sending.diverged").Change
	onGitHub := workflow.GitHubBranch{URL: "https://github.com/acme/shop", Branch: "mate/6-badge"}
	at := changeAt
	byPerson := func() hq.MateChange {
		c := at(&no, nil, true)
		c.DraftReason, c.DraftBy = hq.DraftPushedByPerson, "bob"
		return c
	}
	peoples := at(&yes, diverged, true)
	peoples.Next = &hq.ChangeNext{Move: hq.NextReview, Who: hq.NextWho{People: []string{"ann"}}}
	told := func(step string) *workflow.HQChangeTold {
		return &workflow.HQChangeTold{State: hq.ChangeOpen, Step: step, Repo: "appsdev", Head: "1111111111111111111111111111111111111111"}
	}
	const repair, waits, github, person = "repair conflict", "conflict waits for its people", "take GitHub's commits", "take a person's push"
	tests := []struct {
		name     string
		now      hq.MateChange
		told     *workflow.HQChangeTold
		leases   []string
		gh       workflow.GitHubBranch
		want     []string // "" none: nothing said
		never    []string
		wantTold string
	}{
		{name: "ready, clean, in step", now: at(&yes, inStep, true)},
		{name: "a draft with a push", now: at(&no, nil, true), want: []string{"Draft #6 is not handed over", `action="describe-change" handover=true service="appsdev" branch="badge"`}, wantTold: "describe change"},
		{name: "a draft told already", now: at(&no, nil, true), told: told("describe change"), wantTold: "describe change"},
		{name: "nothing pushed yet", now: at(&no, nil, false)},
		{name: "a draft HQ shows no accepted side of", now: at(&yes, nil, true), told: told("handed over")},
		{name: "behind main, with a lease", now: at(&yes, mainMoved, true), told: told("handed over"), leases: []string{"hqpool-4"}},
		{name: "behind main, in its dev service", now: at(&yes, mainMoved, true), told: told("handed over")},
		{name: "a conflict after behind main", now: at(&yes, conflict, true), told: told("handed over"), wantTold: waits,
			want: []string{"no longer merges cleanly", "HQ does not ask this Mate to repair it", "change nothing on it"}, never: []string{"merge origin/main", "push origin"}},
		{name: "an automatic Merge a clash stopped, no clash judged now", now: at(&yes, &hq.StandingSide{Kind: hq.StandingNotMerged, Reason: "conflict"}, true), wantTold: "handed over"},
		{name: "a conflict shown, then told", now: at(&yes, &hq.StandingSide{Kind: hq.StandingConflict, Notice: "waiting"}, true), told: told(waits), wantTold: repair,
			want: []string{"HQ told this Mate to bring main in", "`zcp git appsdev fetch origin && zcp git appsdev merge origin/main`", "never rebase"}},
		{name: "a Merge ended by Not now, its conflict notice kept", now: at(&yes, &hq.StandingSide{Kind: hq.StandingNotMerged, Reason: "not now", Notice: "taken"}, true), told: told("handed over"), wantTold: repair,
			want: []string{"HQ told this Mate to bring main in", "merge origin/main"}},
		{name: "a told conflict said already", now: at(&yes, &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}, true), told: told(repair), wantTold: repair},
		{name: "an HQ that judges nothing", now: at(nil, nil, true)},
		{name: "diverged on GitHub", now: at(&yes, diverged, true), told: told("handed over"), gh: onGitHub, wantTold: github,
			want: []string{`its branch on GitHub ("mate/6-badge") holds commits Mate did not put there`,
				"`zcp git appsdev fetch https://github.com/acme/shop +refs/heads/mate/6-badge:refs/remotes/github/mate/6-badge && zcp git appsdev merge refs/remotes/github/mate/6-badge`",
				"`zcp git appsdev push origin badge`", "Never push to GitHub", "never rebase or force-push", `action="describe-change" handover=true service="appsdev" branch="badge"`},
			never: []string{"push https://github.com", "--force", "rebase origin"}},
		{name: "diverged on GitHub, with a lease", now: at(&yes, diverged, true), gh: onGitHub, leases: []string{"hqpool-4"}, wantTold: github,
			want: []string{"`zcp git hqpool-4 fetch https://github.com/acme/shop +refs/heads/mate/6-badge:refs/remotes/github/mate/6-badge && ", "zerops_lease action=sync lease=hqpool-4"}},
		{name: "diverged on GitHub, HQ naming its people", now: peoples, told: told("handed over"), gh: onGitHub, wantTold: "handed over"},
		{name: "a person's push through HQ's git", now: byPerson(), told: told("describe change"), wantTold: person,
			want: []string{"holds a push a person made to it through HQ's git", "`zcp git appsdev fetch origin && zcp git appsdev merge origin/badge`",
				"`zcp git appsdev push origin badge`", "never rebase or force-push", `action="describe-change" handover=true service="appsdev" branch="badge"`},
			never: []string{"--force", "rebase origin", "not handed over"}},
		{name: "a person's push, with a lease", now: byPerson(), leases: []string{"hqpool-4"},
			want: []string{"`zcp git hqpool-4 fetch origin && zcp git hqpool-4 merge origin/badge`", "zerops_lease action=sync lease=hqpool-4"}},
		{name: "a person's push told already", now: byPerson(), told: told(person), wantTold: person},
		{name: "diverged told already", now: at(&yes, diverged, true), told: told(github), gh: onGitHub, wantTold: github},
		{name: "diverged, its GitHub branch unnamed", now: at(&yes, diverged, true), wantTold: github,
			want: []string{"HQ names no GitHub branch to fetch them from"}, never: []string{"fetch https://"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := workflow.HQChange{AppID: labApp, Repos: []string{"appsdev"}, Number: 6, Branch: "badge", Told: tt.told}
			words, now := toldOf(c, tt.now, appsdevRoute(t), tt.leases, tt.gh)
			if strings.Contains(words, "(`git ") || strings.Contains(words, "own shell") {
				t.Errorf("words %q run git outside the dev service or a lease", words)
			}
			if len(tt.want) == 0 && words != "" {
				t.Errorf("said %q, want nothing", words)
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
			if now.State != hq.ChangeOpen || (tt.wantTold != "" && now.Step != tt.wantTold) {
				t.Errorf("told = %+v, want the standing read", now)
			}
		})
	}
	t.Run("a person's push as HQ's answer names it", func(t *testing.T) {
		t.Parallel()
		var s hq.MateChange
		if err := json.Unmarshal([]byte(hqtest.Change(t, "state.change.pushed-by-person")), &s); err != nil {
			t.Fatal(err)
		}
		if change := mateEditChange(hq.MateState{}, s, "code"); !change.PushedByPerson {
			t.Errorf("HQ's answer reads as %+v, want a person's push", change)
		}
		var described hq.MateChange
		if err := json.Unmarshal([]byte(hqtest.Change(t, "state.change.pushed-by-person.described")), &described); err != nil {
			t.Fatal(err)
		}
		if change := mateEditChange(hq.MateState{}, described, "code"); change.PushedByPerson {
			t.Errorf("a described change reads as a person's push: %+v", change)
		}
	})
	t.Run("its GitHub branch as HQ's answer names it", func(t *testing.T) {
		t.Parallel()
		var s hq.MateChange
		if err := json.Unmarshal([]byte(hqtest.Change(t, "state.change.diverged")), &s); err != nil {
			t.Fatal(err)
		}
		stateWith := func(mode string) hq.MateState {
			return hq.NewMateState(hq.MateFacts{Repos: []hq.MateRepo{{Name: "code", Origin: &hq.RepoOrigin{URL: "https://github.com/acme/code", Mode: mode}}}})
		}
		want := workflow.GitHubBranch{URL: "https://github.com/acme/code", Branch: "mate/7-work"}
		if got := mateEditChange(stateWith(hq.OriginOnGitHub), s, "code").GitHub; got != want {
			t.Errorf("on GitHub: %+v, want %+v", got, want)
		}
		if got := mateEditChange(stateWith(hq.OriginFollowed), s, "code").GitHub; got.URL != "" {
			t.Errorf("a followed origin, which HQ publishes no branch to, read as %+v", got)
		}
	})
}

// changeAt is change #6 on badge as HQ answers it: a Draft, ready or not, or
// with change the version accepted at its head, whose told clash and commits on
// GitHub are the Mate's.
func changeAt(ready *bool, change *hq.StandingSide, pushed bool) hq.MateChange {
	head := "1111111111111111111111111111111111111111"
	c := hq.MateChange{Number: 6, State: hq.ChangeOpen, Branch: "badge", Standing: hq.ChangeStanding{Change: change}, Repos: []hq.ChangeRepo{{Repo: "appsdev"}}}
	if pushed {
		c.Repos[0].Head = &head
	}
	if change != nil {
		c.AcceptedVersion, c.Repos[0].AcceptedHead = 1, &head
		if change.ClashTold() {
			c.Next = &hq.ChangeNext{Move: hq.NextMergeMain, Who: hq.NextWho{Mate: true, Group: "mate"}}
		}
		if divergedSide(change) {
			c.Next = &hq.ChangeNext{Move: hq.NextDescribe, Who: hq.NextWho{Mate: true, Group: "mate"}}
		}
	}
	if ready != nil {
		state, kind := "working", hq.DraftWorking
		if *ready {
			state, kind = hq.RevisionReady, hq.DraftReady
		}
		c.Revision = &hq.ChangeRevision{Heads: map[string]string{"appsdev": head}, State: state}
		if change == nil {
			c.Standing.Draft = &hq.StandingSide{Kind: kind}
		}
	}
	return c
}

// toldOf is what a pass tells of c as HQ's state names it (s), in route.
func toldOf(c workflow.HQChange, s hq.MateChange, route repoRoute, leases []string, gh workflow.GitHubBranch) (string, workflow.HQChangeTold) {
	change := mateEditChange(hq.MateState{}, s, c.Repos[0])
	change.GitHub = gh
	step := placedStep(workflow.ChangeStep(*change), route, leases, func() bool { return true })
	return hqChangeStanding(c, s, step, func(string) corePlace { return corePlace{route: route, leases: leases} })
}

// appsdevRoute is where git runs for appsdev, a repository wired to the pair
// of that name.
func appsdevRoute(t *testing.T) repoRoute {
	t.Helper()
	stateDir := t.TempDir()
	writeWiredPair(t, stateDir, "appsdev", "appsdev")
	return repoDevHost(stateDir, labApp, "appsdev")
}

// The commits of a change HQ brought main into (protocol.md, "A stacked change
// after a squash"): its head before, HQ's merge commit, the squash it brought
// in, and a push past HQ's merge commit.
const (
	corePushFrom   = "1111111111111111111111111111111111111111"
	corePushMerge  = "2222222222222222222222222222222222222222"
	corePushSquash = "3333333333333333333333333333333333333333"
	corePushLater  = "4444444444444444444444444444444444444444"
)

// recordedStanding is HQ's recorded standing name (hqtest.Standing).
func recordedStanding(t *testing.T, name string) hq.ChangeStanding {
	t.Helper()
	var standing hq.ChangeStanding
	if err := json.Unmarshal([]byte(hqtest.Standing(t, name)), &standing); err != nil {
		t.Fatal(err)
	}
	return standing
}

// corePushed is change #6 on badge, ready and clean, at head, carrying HQ's
// push bringing main in after #5 merged when push is set.
func corePushed(t *testing.T, head string, push bool, behind bool) hq.MateChange {
	t.Helper()
	c := hq.MateChange{Number: 6, State: hq.ChangeOpen, Branch: "badge", Revision: &hq.ChangeRevision{Heads: map[string]string{"appsdev": head}, State: hq.RevisionReady}, Standing: recordedStanding(t, "change.mergeable"), Repos: []hq.ChangeRepo{{Repo: "appsdev", Head: &head}}}
	if behind {
		c.Standing = recordedStanding(t, "change.main-moved")
	}
	if push {
		c.Repos[0].CorePush = &hq.CorePush{At: "2026-10-28T10:00:00Z", From: corePushFrom, Head: corePushMerge, Landed: 5, Squash: corePushSquash}
	}
	return c
}

// A clash of an accepted change with main is its Mate's repair, told with no
// person's ask: merge origin/main in — in a new dev copy where the change's
// copies ended at its Accept, in a lease of it where one stands, in the dev
// service otherwise — push and hand it over, which builds again under the
// person's kept Accept. Never a rebase, never a force.
// witness: internal/tools/hq_change_step.go | case len(leases) > 0: → case false:
// witness: internal/tools/hq_change_step.go | case route.pool != "": → case false:
func TestHQChangeStanding_CLAccepted_AClashIsRepairedAndHandedOver(t *testing.T) {
	t.Parallel()
	const handover = `action="describe-change" handover=true`
	pool := repoRoute{pool: "webpool"}
	tests := []struct {
		name   string
		route  repoRoute
		leases []string
		group  bool   // the clash is in the recipe repository alone
		draft  string // a newer Draft's kind on the branch
		want   []string
		never  []string
	}{
		{name: "the recipe repository alone", route: pool, group: true,
			want:  []string{"clashes with main only in the recipe repository", "zcp merges main in there itself", "never edit"},
			never: []string{"merge origin/main", "new dev copy"}},
		{name: "the recipe repository alone, a newer Draft handed over", route: pool, group: true, draft: hq.DraftReady,
			want:  []string{"clashes with main only in the recipe repository", "a newer Draft of it waits for the person", "send that Draft back, or accept it", "never edit"},
			never: []string{"merge origin/main", "zcp merges main in there itself"}},
		{name: "a dev pool, its copies ended at the Accept", route: pool,
			want: []string{"HQ told this Mate to bring main in", `in a new dev copy of it (` + "`" + `zerops_lease action="acquire" pool="webpool" branch="badge"` + "`" + `)`,
				"merge origin/main", "Resolve any conflicts", handover, "builds again under the person's kept acceptance"}},
		{name: "a lease still on the branch", route: pool, leases: []string{"webpool-3"},
			want:  []string{"in webpool-3, merge origin/main in", "`zcp git webpool-3 fetch origin && zcp git webpool-3 merge origin/main`", handover, "builds again under the person's kept acceptance"},
			never: []string{"new dev copy"}},
		{name: "a dev service", route: appsdevRoute(t),
			want:  []string{"in appsdev, merge origin/main in", "`zcp git appsdev fetch origin && zcp git appsdev merge origin/main`", handover, "builds again under the person's kept acceptance"},
			never: []string{"new dev copy"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			head := "1111111111111111111111111111111111111111"
			told := *recordedStanding(t, "change.conflict").Change
			told.Notice = "taken"
			now := hq.MateChange{Number: 6, State: hq.ChangeOpen, Branch: "badge", AcceptedVersion: 1,
				Standing: hq.ChangeStanding{Change: &told},
				Next:     &hq.ChangeNext{Move: hq.NextMergeMain, Who: hq.NextWho{Mate: true, Group: "mate"}},
				Repos:    []hq.ChangeRepo{{Repo: "appsdev", Head: &head, AcceptedHead: &head}},
				Revision: &hq.ChangeRevision{Heads: map[string]string{"appsdev": head}, State: hq.RevisionReady}}
			if tt.draft != "" {
				now.Standing.Draft = &hq.StandingSide{Kind: tt.draft}
				now.Next = &hq.ChangeNext{Move: hq.NextAccept, Who: hq.NextWho{People: []string{"ann"}}}
			}
			if tt.group {
				now.Repos = append(now.Repos, hq.ChangeRepo{Repo: hq.RecipeRepo, Head: &head, Mergeability: hq.MergeConflict})
			}
			c := workflow.HQChange{AppID: labApp, Repos: []string{"appsdev"}, Number: 6, Branch: "badge", Told: &workflow.HQChangeTold{State: hq.ChangeOpen, Step: workflow.EditHandedOver}}
			words, _ := toldOf(c, now, tt.route, tt.leases, workflow.GitHubBranch{})
			for _, want := range tt.want {
				if !strings.Contains(words, want) {
					t.Errorf("words %q lack %q", words, want)
				}
			}
			for _, never := range append(tt.never, "git rebase", "--force", "the person accepts") {
				if strings.Contains(words, never) {
					t.Errorf("words %q say %q", words, never)
				}
			}
		})
	}
}

// TestHQChangeStanding_CorePushAtHead_SaidOnce: HQ bringing main into a
// change by a merge commit of its own leaves the agent's branch where it was,
// so its next push is refused as non-fast-forward. While HQ's merge commit is
// the change's head the standing says so once — fetch and fast-forward, where
// the branch is checked out or in each lease of it — and never again for that
// commit; a push past it, or a change without the field, reads as today.
func TestHQChangeStanding_CorePushAtHead_SaidOnce(t *testing.T) {
	t.Parallel()
	const line = "HQ brought main into #6 after #5 merged: fetch and fast-forward `badge` before your next push"
	const ff = "`zcp git appsdev fetch origin && zcp git appsdev merge --ff-only origin/badge`"
	tests := []struct {
		name     string
		now      hq.MateChange
		leases   []string
		want     []string
		never    []string
		wantHead string
	}{
		{name: "at head, the checkout", now: corePushed(t, corePushMerge, true, false),
			want:  []string{line, ff, "in its dev service appsdev", "`-C /tmp/wt-badge`", "non-fast-forward", "nothing to describe again"},
			never: []string{"git rebase", "--force", "behind main", "your own shell", "never over ssh", "/tmp/badge"}, wantHead: corePushMerge},
		{name: "at head, leases of it", now: corePushed(t, corePushMerge, true, false), leases: []string{"boxpool-6", "hqpool-4"},
			want: []string{line,
				"`zcp git boxpool-6 fetch origin && zcp git boxpool-6 merge --ff-only origin/badge`",
				"`zcp git hqpool-4 fetch origin && zcp git hqpool-4 merge --ff-only origin/badge`"},
			never: []string{"in your own shell", "zcp git appsdev", "in its dev service"}, wantHead: corePushMerge},
		{name: "at head, and main moved on past the squash", now: corePushed(t, corePushMerge, true, true),
			want: []string{line, ff}, never: []string{"behind main", "merge origin/main"}, wantHead: corePushMerge},
		{name: "pushed past HQ's merge commit", now: corePushed(t, corePushLater, true, false), never: []string{"HQ brought main"}},
		{name: "no corePush, in step", now: corePushed(t, corePushLater, false, false), never: []string{"HQ brought main"}},
		{name: "no corePush, behind main", now: corePushed(t, corePushLater, false, true)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := workflow.HQChange{AppID: labApp, Repos: []string{"appsdev"}, Number: 6, Branch: "badge",
				Told: &workflow.HQChangeTold{State: hq.ChangeOpen, Step: workflow.EditHandedOver}}

			words, now := toldOf(c, tt.now, appsdevRoute(t), tt.leases, workflow.GitHubBranch{})

			if len(tt.want) == 0 && words != "" {
				t.Errorf("said %q, want nothing", words)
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
			told := ""
			if len(now.CorePushes) > 0 {
				told = now.CorePushes[0].Head
			}
			if told != tt.wantHead {
				t.Errorf("told HQ's merge commits %+v, want %q", now.CorePushes, tt.wantHead)
			}

			c.Told = &now
			if again, _ := toldOf(c, tt.now, appsdevRoute(t), tt.leases, workflow.GitHubBranch{}); again != "" {
				t.Errorf("the next pass says again: %q", again)
			}
		})
	}
}

// witness: internal/tools/hq_change.go | if in.Repo != hq.RecipeRepo && in.CorePushAtHead() { → if in.Repo != hq.RecipeRepo && len(now.CorePushes) == 0 && in.CorePushAtHead() {
// witness: internal/tools/hq_change.go | place := placeOf(push.Repo) → place := placeOf(pushes[0].Repo)
func TestHQChangeStanding_HCCorePushRepos_EachRepositoryIsSaidOnceAtItsPlace(t *testing.T) {
	t.Parallel()
	old, api, web := corePushFrom, corePushMerge, corePushLater
	change := func(apiHead, webHead *string) hq.MateChange {
		return hq.MateChange{Number: 6, State: hq.ChangeOpen, Branch: "badge", Standing: recordedStanding(t, "change.mergeable"), Repos: []hq.ChangeRepo{
			{Repo: hq.RecipeRepo, Head: &old, CorePush: &hq.CorePush{Head: old, Landed: 4}},
			{Repo: "api", Head: apiHead, CorePush: &hq.CorePush{Head: api, Landed: 5}},
			{Repo: "web", Head: webHead, CorePush: &hq.CorePush{Head: web, Landed: 5}},
		}}
	}
	placeOf := func(repo string) corePlace {
		return corePlace{route: repoRoute{host: repo}, leases: []string{repo + "-1"}}
	}
	const inAPI, inWeb = "`zcp git api-1 fetch origin && zcp git api-1 merge --ff-only origin/badge`", "`zcp git web-1 fetch origin && zcp git web-1 merge --ff-only origin/badge`"
	c := workflow.HQChange{AppID: labApp, Repos: []string{"api", "web"}, Number: 6, Branch: "badge"}
	step := workflow.EditStep{Action: workflow.EditHandedOver}

	both, now := hqChangeStanding(c, change(&api, &web), step, placeOf)
	if want := "HQ brought main into #6 in api and web after #5 merged"; !strings.HasPrefix(both, want) || !strings.Contains(both, "for api, in its lease: "+inAPI) || !strings.Contains(both, "for web, in its lease: "+inWeb) || strings.Contains(both, hq.RecipeRepo) {
		t.Errorf("both repositories: %q", both)
	}
	c.Told = &now
	if again, _ := hqChangeStanding(c, change(&api, &web), step, placeOf); again != "" {
		t.Errorf("said again: %q", again)
	}
	_, first := hqChangeStanding(workflow.HQChange{}, change(&api, &old), step, placeOf)
	c.Told = &first
	if second, _ := hqChangeStanding(c, change(&api, &web), step, placeOf); !strings.HasPrefix(second, "HQ brought main into #6 after #5 merged") || !strings.Contains(second, inWeb) || strings.Contains(second, inAPI) {
		t.Errorf("HQ's later merge commit in the second repository: %q", second)
	}
}

// TestHQPass_CorePushAtHead_ToldOnce: a change cut from another's branch is
// squashed past when that one merges; HQ brings main into it by a merge
// commit of its own, a fast-forward of its branch that keeps it described.
// The pass says once that HQ brought main in — fetch and fast-forward the
// branch before the next push — never that it is behind main or a draft, and
// the next pass says nothing more of it. The command it names takes HQ's
// merge commit, and a push from there goes through.
func TestHQPass_CorePushAtHead_ToldOnce(t *testing.T) {
	lab := newHQLab(t)
	lab.wire()
	lab.pushFromMain("fix-login", map[string]string{"login.js": "the fix\n"})
	if answer, text, isError := lab.openChangeFrom("fix-login", "Fix the login"); isError || !answer.Created {
		t.Fatalf("open fix-login: %s", text)
	}
	// Cut from fix-login: it needs the fix.
	lab.pushBranch("add-signup", map[string]string{"signup.js": "the signup\n"})
	if answer, text, isError := lab.openChangeFrom("add-signup", "Add the signup"); isError || !answer.Created {
		t.Fatalf("open add-signup: %s", text)
	}
	for _, branch := range []string{"fix-login", "add-signup"} {
		if text, isError := lab.describeOn(branch); isError || !strings.Contains(text, `"described":true`) {
			t.Fatalf("describe %s: %s", branch, text)
		}
	}
	lab.passReport()
	squash := lab.hq.mergeChange("appdev", 1)
	merge := lab.hq.bringMainIn("appdev", 2, 1, squash)

	report := lab.passReport()

	for _, want := range []string{"change #1 is merged",
		"HQ brought main into #2 after #1 merged: fetch and fast-forward `add-signup` before your next push",
		"`zcp git appdev fetch origin && zcp git appdev merge --ff-only origin/add-signup`", "nothing to describe again"} {
		if !strings.Contains(report, want) {
			t.Errorf("the pass lacks %q:\n%s", want, report)
		}
	}
	for _, never := range []string{`draft #2 on "add-signup" is behind main`, `draft #2 on "add-signup" is ready to hand over`} {
		if strings.Contains(report, never) {
			t.Errorf("the pass says %q of a change HQ brought main into:\n%s", never, report)
		}
	}
	if kept := lab.kept(2); kept == nil || kept.Told == nil || !slices.Equal(kept.Told.CorePushes, []workflow.HQCorePush{{Repo: "appdev", Head: merge, Landed: 1}}) {
		t.Errorf("the ledger keeps #2 told %+v, want HQ's merge commit %s", kept, merge)
	}
	if again := lab.passReport(); strings.Contains(again, "#2") {
		t.Errorf("the next pass says #2 again:\n%s", again)
	}

	lab.git("checkout", "-q", "add-signup")
	if out, err := lab.devGit().ExecSSH(t.Context(), "appdev", "cd /var/www && git fetch origin && git merge --ff-only origin/add-signup"); err != nil {
		t.Fatalf("the fast-forward the pass names: %v\n%s", err, out)
	}
	if head := lab.git("rev-parse", "HEAD"); head != merge {
		t.Fatalf("the fast-forward left add-signup at %s, want HQ's merge commit %s", head, merge)
	}
	lab.pushBranch("add-signup", map[string]string{"signup.js": "the signup, polished\n"})
}

// TestLeaseSyncRefusal_AfterHQsPush_NamesTheCause: a lease sync's push
// refused as non-fast-forward names HQ's own push as the cause when the
// change on the lease's branch carries it at its head — bring origin's branch
// in through `zcp git <alias>`, a fast-forward when the lease has no commits of its own since,
// never a rebase, then sync again; the Mate's state is read once, and only
// for that refusal. Any other refusal, a change without it, or no reader
// leave the refusal as it is.
func TestLeaseSyncRefusal_AfterHQsPush_NamesTheCause(t *testing.T) {
	t.Parallel()
	stateDir := kara(t)
	app := labApp
	nonFF := func() error {
		return platform.NewPlatformError(platform.ErrGitPushNonFastForward,
			"Origin's mate-test-badge has commits lease hqpool-4 lacks ([rejected] (fetch first)), so nothing was pushed and no other lease was touched",
			"Integrate origin/mate-test-badge in hqpool-4 over ssh, then sync again: zerops_lease action=sync lease=hqpool-4")
	}
	stateWith := func(push bool) func() hq.MateRead {
		badge := corePushed(t, corePushMerge, push, false)
		badge.Branch = "mate-test-badge"
		return func() hq.MateRead {
			return hq.HeardMateRead(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{badge}})
		}
	}

	reads := 0
	read := stateWith(true)
	named := corePushSyncRefusal(nonFF(), stateDir, "hqpool-4", func() hq.MateRead { reads++; return read() })

	pe := refusalOf(t, named)
	for _, want := range []string{"HQ brought main into #6 after #5 merged",
		"`zcp git hqpool-4 fetch origin`, then `zcp git hqpool-4 merge --no-edit origin/mate-test-badge`",
		"never rebase", ops.LeaseSyncCall("hqpool-4")} {
		if !strings.Contains(pe.Suggestion, want) {
			t.Errorf("the refusal's suggestion lacks %q: %s", want, pe.Suggestion)
		}
	}
	if pe.Code != platform.ErrGitPushNonFastForward || !strings.Contains(pe.Message, "fetch first") {
		t.Errorf("the refusal lost its code or message: %+v", pe)
	}
	if reads != 1 {
		t.Errorf("the Mate's state was read %d times, want once", reads)
	}

	if plain := refusalOf(t, corePushSyncRefusal(nonFF(), stateDir, "hqpool-4", stateWith(false))); strings.Contains(plain.Suggestion, "HQ brought main") {
		t.Errorf("a change without HQ's push names it: %s", plain.Suggestion)
	}
	if none := refusalOf(t, corePushSyncRefusal(nonFF(), stateDir, "hqpool-4", nil)); strings.Contains(none.Suggestion, "HQ brought main") {
		t.Errorf("with no reader the refusal names HQ's push: %s", none.Suggestion)
	}
	other := platform.NewPlatformError(platform.ErrPermissionDenied, "Origin refused branch mate-test-badge", "Push a branch of your own")
	reads = 0
	if got := corePushSyncRefusal(other, stateDir, "hqpool-4", func() hq.MateRead { reads++; return read() }); got != other || reads != 0 {
		t.Errorf("another refusal was changed (%v) or read the Mate's state %d times", got, reads)
	}
}

// TestDevelopStart_ListsTheOpenChangesOnAnHQThatKeepsOnePerBranch: develop's
// start lists the repository's open changes by number and branch and offers
// a fresh branch for new work.
func TestDevelopStart_ListsTheOpenChangesOnAnHQThatKeepsOnePerBranch(t *testing.T) {
	lab := twoOpenChanges(t)
	lab.mock.WithServices([]platform.ServiceStack{
		{ID: "svc-appdev", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{ID: "svc-appstage", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
	})

	text := lab.developStart()

	for _, want := range []string{`#1 on "fix-login"`, `#2 on "add-signup"`, "on a branch of its own", "cut from an up-to-date"} {
		if !strings.Contains(text, want) {
			t.Errorf("develop's start lacks %q:\n%s", want, text)
		}
	}
}

// TestOpenChangesOf_MarksAHandedChangeAsHanded: of the open changes the
// Mate's state names, develop's start labels the one a person handed this
// Mate "handed to you" and no other, so AGENTS.md's "What one change holds"
// never sends new work onto it or folds it (docs/spec-mate.md §10.10, MB-53).
// witness: internal/tools/hq_change_status.go | labels = append(labels, handedToYou) →
func TestOpenChangesOf_MarksAHandedChangeAsHanded(t *testing.T) {
	t.Parallel()
	state := hq.NewMateState(hq.MateFacts{Rev: 3, Changes: []hq.MateChange{
		{Number: 1, State: hq.ChangeOpen, Branch: "sort-orders", Repos: []hq.ChangeRepo{{Repo: "web"}}},
		{Number: 2, State: hq.ChangeOpen, Branch: "mate/gone/2", Handed: true, Repos: []hq.ChangeRepo{{Repo: "web"}}},
	}})
	handed := map[int]bool{}
	open, err := openChangesOf(state, "app-1", "web")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range open {
		handed[c.Number] = slices.Contains(openChangeLabels(c.Source == workflow.HQChangeFromHanded, nil, nil, time.Now()), handedToYou)
	}
	if want := map[int]bool{1: false, 2: true}; !maps.Equal(handed, want) {
		t.Errorf("open changes labelled handed = %v, want %v", handed, want)
	}
}

// TestChangeUpdatedWords_SaysHowLongAgoHQLastChangedIt: develop's start and
// status say when HQ last changed each open change — minutes under an hour,
// hours under two days, days after; nothing when HQ sent no time
// (docs/spec-mate.md §10.10, MB-53).
// witness: internal/tools/hq_change_status.go | case age < 48*time.Hour: → case age < 2*time.Hour:
func TestChangeUpdatedWords_SaysHowLongAgoHQLastChangedIt(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name, updatedAt, want string
	}{
		{name: "25 minutes ago", updatedAt: "2026-11-20T11:35:00Z", want: "25 min"},
		{name: "two hours and ten minutes ago", updatedAt: "2026-11-20T09:50:00Z", want: "2 h"},
		{name: "a day and a half ago", updatedAt: "2026-11-19T00:00:00Z", want: "36 h"},
		{name: "three days ago", updatedAt: "2026-11-17T12:00:00Z", want: "3 d"},
		{name: "HQ sent no time"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := changeUpdatedWords(&workflow.HQChangeTold{State: hq.ChangeOpen, UpdatedAt: tt.updatedAt}, now)
			if (tt.want == "") != (got == "") || !strings.Contains(got, tt.want) {
				t.Errorf("last update said as %q, want it to name %q", got, tt.want)
			}
		})
	}
}

// TestDevelopStart_ListsEveryOpenChangeOfTheMate_RecordedOrNot: develop's
// start lists every open change the Mate's state names in the repository —
// one opened outside this zcp, which its ledger never recorded, too — since
// every one of them counts toward the open changes HQ keeps a Mate there.
func TestDevelopStart_ListsEveryOpenChangeOfTheMate_RecordedOrNot(t *testing.T) {
	lab := twoOpenChanges(t)
	lab.mock.WithServices([]platform.ServiceStack{
		{ID: "svc-appdev", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{ID: "svc-appstage", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
	})
	hqc, ok := openHQ(lab.hq.client(), lab.rt)
	if !ok {
		t.Fatal("the lab's Mate is not linked")
	}
	// A released zcp opens its change naming no branch: HQ's default one.
	opened, err := hqc.OpenChange(t.Context(), "appdev", "Opened by a released zcp", "")
	if err != nil || !opened.Created {
		t.Fatalf("open the default change: %+v (%v)", opened, err)
	}
	lab.snapshotMate(t.Context())

	text := lab.developStart()

	for _, want := range []string{`#1 on "fix-login"`, `#2 on "add-signup"`, `#3 on "mate/` + labMate + `/3"`} {
		if !strings.Contains(text, want) {
			t.Errorf("develop's start lacks %q:\n%s", want, text)
		}
	}
}

// TestLaunchProduction_ListsEveryOpenChangeOnce: four pairs on one repository
// with two open changes: the launch refusal names the repository's changes
// once each, never once per pair.
func TestLaunchProduction_ListsEveryOpenChangeOnce(t *testing.T) {
	lab := twoOpenChanges(t)
	for _, pool := range []string{"hqpool", "webpool", "boxpool"} {
		if err := workflow.UpsertServiceMeta(lab.stateDir, pool, func(m *workflow.ServiceMeta, _ bool) error {
			m.Hostname, m.Mode, m.Stages = pool, topology.PlanModeStandard, []topology.StageRef{{Hostname: pool + "stage"}}
			m.BootstrapSession, m.BootstrappedAt, m.GitPushState = "test", "2026-10-02", topology.GitPushConfigured
			m.HQ = &workflow.HQRepoRef{AppID: labApp, Repo: "appdev"}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	text := resultText(t, hqLaunchProductionRefusal(lab.hq.client(), lab.rt, lab.stateDir, true))

	if !strings.Contains(text, "appdev draft #1 and draft #2") {
		t.Errorf("the refusal does not name appdev draft #1 and draft #2: %s", text)
	}
	// The refusal carries its words twice (guidance and blocker): each copy
	// names #1 once.
	if n, copies := strings.Count(text, "#1"), strings.Count(text, "Tell the person which work is still open"); n != copies {
		t.Errorf("the refusal names #1 %d times in %d copies of its words: %s", n, copies, text)
	}
}

// TestLeaseRelease_ResultNamesTheReleasedBranchsChange: a lease release's
// result names the change on each released lease's branch, read the way lease
// status reads it — once, through the reader it is handed — so a change merged
// since the last pass reads merged, never still open (rehearsal 2026-10-25, O4:
// the agent told the person a merged change was open), naming the branch's
// leases still held with the branch release; an open change reads open with
// its standing. HQ not answering, it is the ledger's, as last read.
func TestLeaseRelease_ResultNamesTheReleasedBranchsChange(t *testing.T) {
	lab := twoOpenChanges(t)
	released := lab.leaseOf("webpool", 4, "fix-login")
	kept := lab.leaseOf("apipool", 4, "fix-login")
	other := lab.leaseOf("webpool", 5, "add-signup")
	lab.hq.mergeChange("appdev", 1)
	lab.snapshotMate(t.Context())
	hqc, ok := openHQ(lab.hq.client(), lab.rt)
	if !ok {
		t.Fatal("the lab's Mate is not linked")
	}
	remote, err := hqc.RepoURL(labApp, "appdev")
	if err != nil {
		t.Fatal(err)
	}
	repo := topology.RepoIdentity(remote)
	// The release dropped the records of the leases it released.
	for _, alias := range []string{released, other} {
		if err := os.Remove(filepath.Join(lab.stateDir, "leases", alias+".json")); err != nil {
			t.Fatal(err)
		}
	}
	views := []ops.LeaseView{
		{Alias: released, Repo: repo, HQ: &hq.RepoRef{AppID: labApp, Repo: "appdev"}, Branch: "fix-login", State: ops.LeaseStateReleased},
		{Alias: other, Repo: repo, HQ: &hq.RepoRef{AppID: labApp, Repo: "appdev"}, Branch: "add-signup", State: ops.LeaseStateReleased},
	}
	reads := 0

	got := leaseReleaseChanges(lab.stateDir, views, func() hq.MateRead {
		reads++
		return hqIdentity(lab.rt).ReadMate(hq.MatePartChanges)
	})

	for _, want := range []string{"group appdev@fix-login: change #1 merged", kept, ops.LeaseReleaseBranchCall("fix-login", ""),
		"or start new work from main", "group appdev@add-signup: draft #2"} {
		if !strings.Contains(got, want) {
			t.Errorf("the release result lacks %q: %s", want, got)
		}
	}
	if strings.Contains(got, released) || strings.Contains(got, "as last read") || strings.Contains(got, "no change yet") {
		t.Errorf("the release result names the released lease as held, or reads HQ as unanswered: %s", got)
	}
	if reads != 1 {
		t.Errorf("the Mate's state was read %d times, want once", reads)
	}

	unanswered := leaseReleaseChanges(lab.stateDir, views[1:], func() hq.MateRead { return hq.MateRead{} })
	if !strings.Contains(unanswered, "as last read") || !strings.Contains(unanswered, "group appdev@add-signup: #2") {
		t.Errorf("with HQ not answering the release result is not the ledger's, as last read: %s", unanswered)
	}
}

// TestStatusHQChanges_OutsideAMate_AsLastRead: outside a Mate (an enrollment
// left in $HOME, pairs keeping their HQ records) status reads nothing of HQ,
// so the ledger's Changes section is labelled as last read, never as now.
func TestStatusHQChanges_OutsideAMate_AsLastRead(t *testing.T) {
	t.Parallel()
	stateDir := kara(t)
	if err := workflow.RecordHQChange(stateDir, workflow.HQChange{AppID: labApp, Repos: []string{"appsdev"}, Number: 2, Branch: "pool-previews"}); err != nil {
		t.Fatal(err)
	}

	changes, asLastRead, problems, standing, state := statusHQChanges(runtime.Info{InContainer: true}, stateDir, time.Now(), mateStatusRead(runtime.Info{InContainer: true}, true), true)

	if len(changes) == 0 || !asLastRead || len(problems) != 0 || standing != "" || state != nil {
		t.Errorf("outside a Mate status names %+v with asLastRead=%v, want the ledger's, as last read", changes, asLastRead)
	}
	if changes, asLastRead, problems, standing, state := statusHQChanges(runtime.Info{InContainer: true}, t.TempDir(), time.Now(), mateStatusRead(runtime.Info{InContainer: true}, true), true); len(changes) != 0 || asLastRead || len(problems) != 0 || standing != "" || state != nil {
		t.Errorf("with nothing to name status says %+v, asLastRead=%v", changes, asLastRead)
	}
}

// TestHandleRelease_NamesTheOpenChangesItLeavesOut: a release takes main only,
// so the person's handoff names the open changes the ledger keeps, per
// repository, as not in it.
func TestHandleRelease_NamesTheOpenChangesItLeavesOut(t *testing.T) {
	t.Parallel()
	stateDir := kara(t)
	for _, n := range []int{2, 6} {
		if err := workflow.RecordHQChange(stateDir, workflow.HQChange{AppID: labApp, Repos: []string{"appsdev"}, Number: n, Branch: "b"}); err != nil {
			t.Fatal(err)
		}
	}

	result, _, _ := handleRelease(context.Background(), nil, "", nil, WorkflowInput{}, stateDir, runtime.Info{MateEnabled: true})

	text := resultText(t, result)
	for _, want := range []string{"release-person-required", "leaves out work still open in appsdev #2 and #6"} {
		if !strings.Contains(text, want) {
			t.Errorf("the handoff lacks %q: %s", want, text)
		}
	}
}

// release is zerops_workflow action="release" in the lab.
func (l *hqLab) release() string {
	l.t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, l.mock, l.hq.client(), labMate, nil,
		workflow.NewEngine(l.stateDir, workflow.EnvContainer, nil), nil, l.stateDir, "", nil, l.ssh, l.rt, "")
	return getTextContent(l.t, callTool(l.t, srv, "zerops_workflow", map[string]any{"action": "release"}))
}

// TestHandleRelease_LeavesOutTheChangesHQSaysSettled: the person merges a
// change and asks for a release before any pass forgot it. The handoff reads
// the Mate's state once and names only the changes still open — never the
// merged one as left out — and writes nothing, so the pass still says the
// merge once. HQ not answering, it names the ledger's, as last read.
func TestHandleRelease_LeavesOutTheChangesHQSaysSettled(t *testing.T) {
	lab := twoOpenChanges(t)
	lab.hq.mergeChange("appdev", 1)
	lab.snapshotMate(t.Context())
	text := lab.release()

	if !strings.Contains(text, "release-person-required") || !strings.Contains(text, "leaves out work still open in appdev draft #2") {
		t.Errorf("the handoff does not name open #2 as left out: %s", text)
	}
	if strings.Contains(text, "#1") {
		t.Errorf("the handoff names merged #1 as an open change left out: %s", text)
	}
	if lab.kept(1) == nil {
		t.Error("the handoff forgot change #1: saying the merge, once, is the pass's")
	}

	lab.hq.answerMate(nil)
	text = lab.release()

	if !strings.Contains(text, "as last read") || !strings.Contains(text, "#1 and #2") {
		t.Errorf("with HQ down the handoff does not name the ledger's changes as last read: %s", text)
	}
}

// TestHQPass_ChangesTakeTheirTurnWithNoWiredPair: a Mate whose work is only in
// leases wires no pair (a dev-pool-only project). Its pass still takes the
// changes' turn while the ledger or an HQ lease names a repository: a change
// merged since is learned, said and forgotten, and a change a person handed
// the Mate in a leased repository is taken — never held for a pair's turn
// that never comes.
func TestHQPass_ChangesTakeTheirTurnWithNoWiredPair(t *testing.T) {
	lab := newHQLab(t)
	lab.wire()
	lab.pushFromMain("fix-login", map[string]string{"login.js": "the fix\n"})
	if answer, text, isError := lab.openChangeFrom("fix-login", "Fix the login"); isError || !answer.Created {
		t.Fatalf("open: %s", text)
	}
	lab.leaseOf("hqpool", 4, "fix-login")
	if err := os.Remove(filepath.Join(lab.stateDir, "services", "appdev.json")); err != nil {
		t.Fatal(err)
	}
	lab.hq.mergeChange("appdev", 1)

	report := strings.Join(lab.wire(), "\n")

	if !strings.Contains(report, "change #1 is merged") || !strings.Contains(report, "hqpool-4") {
		t.Errorf("with no wired pair the pass does not say #1 merged, naming its lease:\n%s", report)
	}
	if lab.kept(1) != nil {
		t.Error("with no wired pair the pass kept merged #1")
	}

	number := lab.hq.handOver("appdev", "Add the signup", "add-signup", map[string]string{"signup.js": "half a signup\n"})
	report = strings.Join(lab.wire(), "\n")

	if !strings.Contains(report, "handed") || lab.kept(number) == nil {
		t.Errorf("with an empty ledger and a lease of appdev the pass did not take handed #%d:\n%s", number, report)
	}
}

// askedWordsOnEveryRead: the pass says a standing once,
// at develop's start, but a person asks for that work turns later, in a turn
// that starts with a lease; so every read of the changes (status, and each
// turn's where) carries what a change whose branch on GitHub holds work Mate
// did not put there, or that took a person's push through HQ's Git, asks of
// the agent, while it stands, and nothing for a change in step.
func askedWordsOnEveryRead(t *testing.T) {
	t.Parallel()
	decode := func(name string) hq.MateChange {
		var s hq.MateChange
		if err := json.Unmarshal([]byte(hqtest.Change(t, name)), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	app := labApp
	inStep := decode("state.change.diverged")
	inStep.Standing = recordedStanding(t, "change.mergeable")
	tests := []struct {
		name   string
		change hq.MateChange
		want   []string
	}{
		{name: "diverged on GitHub", change: decode("state.change.diverged"),
			want: []string{"`zcp git codedev fetch https://github.com/acme/code +refs/heads/mate/7-work:refs/remotes/github/mate/7-work && zcp git codedev merge refs/remotes/github/mate/7-work`", "Never push to GitHub"}},
		{name: "a person's push through HQ's git", change: decode("state.change.pushed-by-person"),
			want: []string{"holds a push a person made to it through HQ's git", "`zcp git codedev fetch origin && zcp git codedev merge origin/both`"}},
		{name: "in step", change: inStep},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			writeWiredPair(t, stateDir, "codedev", "code")
			state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{tt.change},
				Repos: []hq.MateRepo{{Name: "code", Origin: &hq.RepoOrigin{URL: "https://github.com/acme/code", Mode: hq.OriginOnGitHub}}}})
			for read := range 2 {
				words := strings.Join(askedWords(stateDir, &state, hqChangesStatus(nil, nil, nil, recordedNow, &state), workflow.WhereFacts{}, ""), "\n")
				if len(tt.want) == 0 && words != "" {
					t.Errorf("read %d said %q, want nothing", read, words)
				}
				for _, want := range tt.want {
					if !strings.Contains(words, want) {
						t.Errorf("read %d: words %q lack %q", read, words, want)
					}
				}
			}
		})
	}
}

// TestChangesPass_HCPassLedger_OpenAfterTheStateReadStaysKept: an open another call makes
// lands in the ledger after the pass read the Mate's state, which does not
// list it yet. The pass judges only the changes the ledger listed before its
// read, so the new change is neither forgotten nor said to be no longer open.
// witness: internal/tools/hq_wiring.go | hqChangesPass(ctx, stateDir, state, ledger(), pace == hqPassNow, read) → hqChangesPass(ctx, stateDir, state, hqChanges(stateDir), pace == hqPassNow, read)
func TestChangesPass_HCPassLedger_OpenAfterTheStateReadStaysKept(t *testing.T) {
	lab := newHQLab(t)
	lab.wire()
	lab.snapshotMate(t.Context())
	var landed sync.Once
	lab.hq.after = func(r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/mate/state" {
			return
		}
		landed.Do(func() {
			if err := workflow.RecordHQChange(lab.stateDir, workflow.HQChange{
				AppID: labApp, Repos: []string{"appdev"}, Number: 1, Branch: "badge", Source: workflow.HQChangeFromOpen,
			}); err != nil {
				t.Error(err)
			}
		})
	}

	report := lab.passReport()

	if strings.Contains(report, "#1 is no longer open") {
		t.Errorf("the pass called the change opened after its read no longer open:\n%s", report)
	}
	if kept := lab.kept(1); kept == nil {
		t.Errorf("the pass forgot the change opened after its read:\n%s", report)
	}
}
