package workflow

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/workflow/where.go | slices.Contains(aliases, worktree.Name) → slices.Contains(aliases[:min(len(aliases), 1)], worktree.Name)
func TestWhere_WHCOPY_NamesWorkingCopies(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	two := 2
	change := &HQChangeLine{Number: 42, Branch: "feat/b", Labels: []string{"draft", "behind main"}}
	copies := []WhereCopy{
		{Name: "pool-1", Part: "api", Branch: "feat/a", Lease: true, State: "held", Unsaved: &topology.LeaseUnsaved{FileCount: 2, UnpushedCommits: 3}, HasHQ: true, DevServers: []topology.DevServerState{{Name: "api", Status: "running", URL: "http://api:3000"}, {Name: "jobs", Status: "stopped"}}},
		{Name: "pool-2", Part: "web", Branch: "feat/b", Lease: true, State: "held", Unsaved: &topology.LeaseUnsaved{}, HasHQ: true, Change: change, DevServers: []topology.DevServerState{}},
		{Name: "webdev", Part: "web", Branch: "main", Dirty: true, DevServers: []topology.DevServerState{{Name: "web", Status: "starting"}}},
	}
	header := "Where the work stands, read by zcp at 2026-11-25T12:00:00Z. A tool result you received after that is newer."
	first := "pool-1: part api, branch feat/a, 2 files uncommitted, 3 commits unpushed, no change yet; dev server api running at http://api:3000, dev server jobs stopped"
	second := "pool-2: part web, branch feat/b, clean, change #42 (draft · behind main); no dev server"
	firstNamed := strings.Replace(first, "pool-1:", "pool-1 (this conversation's):", 1)
	secondNamed := strings.Replace(second, "pool-2:", "pool-2 (this conversation's):", 1)
	dev := "webdev: part web, branch main, uncommitted changes; dev server web starting"
	for _, tc := range []struct {
		name  string
		facts WhereFacts
		want  string
	}{
		{"named second", WhereFacts{ReadAt: at, LeaseAliases: []string{"pool-2"}, Copies: copies}, header + "\n" + secondNamed + "\n" + first + "\n" + dev},
		{"two named leases", WhereFacts{ReadAt: at, LeaseAliases: []string{"pool-2", "webdev", "pool-1", "pool-2"}, Copies: copies}, header + "\n" + firstNamed + "\n" + secondNamed + "\n" + dev},
		{"no alias", WhereFacts{ReadAt: at, Copies: copies}, header + "\n" + first + "\n" + second + "\n" + dev},
		{"unknown alias", WhereFacts{ReadAt: at, LeaseAliases: []string{"missing"}, Copies: copies}, header + "\n" + first + "\n" + second + "\n" + dev},
		{"base has unpushed commits", WhereFacts{ReadAt: at, Copies: []WhereCopy{{Name: "appdev", Part: "api", Branch: "main", NothingToHandOver: true, BaseUnpushed: &two, DevServers: []topology.DevServerState{}}}}, header + "\nappdev: part api, branch main, 2 commits unpushed; no dev server"},
		{"base unpushed unread", WhereFacts{ReadAt: at, Copies: []WhereCopy{{Name: "appdev", Part: "api", Branch: "main", NothingToHandOver: true, DevServers: []topology.DevServerState{}}}}, header + "\nappdev: part api, branch main, unpushed commits not read; no dev server"},
		{"base dirty and unpushed", WhereFacts{ReadAt: at, Copies: []WhereCopy{{Name: "appdev", Part: "api", Branch: "main", Dirty: true, NothingToHandOver: true, BaseUnpushed: &two, DevServers: []topology.DevServerState{}}}}, header + "\nappdev: part api, branch main, uncommitted changes, 2 commits unpushed; no dev server"},
		{"parked and landed", WhereFacts{ReadAt: at, Copies: []WhereCopy{{Name: "pool-3", Part: "api", Branch: "feat/c", Lease: true, State: "parked", Unverified: true, HasHQ: true, Change: &HQChangeLine{Number: 43, LandedWith: 41}, ServersUnread: "lease parked"}}, Changes: []WhereChange{{HQChangeLine: HQChangeLine{Number: 44, Branch: "feat/d", Labels: []string{"draft"}}}}}, header + "\n" + "pool-3: part api, branch feat/c, parked (unverified), change #43 merged as part of #41; dev servers not read (lease parked)\nchange #44 feat/d (draft): no working copy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := RenderWhere(tc.facts); got != tc.want {
				t.Errorf("where text:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// witness: internal/workflow/where.go | len(facts.Copies)+len(facts.Stages)+len(facts.Changes) → len(facts.Copies)+len(facts.Changes)
func TestWhere_WHNoPart_SaysBuildOnZerops(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	header := "Where the work stands, read by zcp at 2026-12-12T08:00:00Z. A tool result you received after that is newer."
	stage := WhereStage{Hostname: "appstage", Part: "app", Version: "v1"}
	for _, tc := range []struct {
		name  string
		facts WhereFacts
		want  string
	}{
		{"empty project", WhereFacts{ReadAt: at}, header + "\n" + WhereNoPart},
		{"a stage alone", WhereFacts{ReadAt: at, Stages: []WhereStage{stage}}, header + "\nstage appstage (part app) runs v1"},
		{"a copy", WhereFacts{ReadAt: at, Copies: []WhereCopy{{Name: "appdev", Part: "app", Branch: "main", DevServers: []topology.DevServerState{}}}}, header + "\nappdev: part app, branch main, clean; no dev server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := RenderWhere(tc.facts); got != tc.want {
				t.Errorf("where text:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// witness: internal/workflow/where.go | 	if facts.EditSteps && len(facts.Uncopied) > 0 { → 	if len(facts.Uncopied) > 0 {
// witness: internal/workflow/where.go | strings.Join(calls, ", or ") → strings.Join(calls[:1], ", or ")
func TestWhere_WHPoolCopy_NamesTheAcquireOutsideTheAppFolder(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	header := "Where the work stands, read by zcp at 2026-12-20T00:00:00Z. A tool result you received after that is newer."
	stage := WhereStage{Hostname: "appstage", Part: "app", Version: "v1"}
	app := WherePool{Pool: "apppool", Part: "app"}
	web := WherePool{Pool: "webpool", Part: "web"}
	one := "This conversation holds no dev copy yet. /var/www is zcp's own folder, outside the app: write no file the person asks for there, however small. " +
		"Every change they ask for, a new file included, is made in a dev copy (zerops_lease action=\"acquire\" pool=\"apppool\" branch=\"<a new branch>\" for part app) " +
		"and handed over as a Draft: that is the change itself, not extra work."
	two := strings.Replace(one, "for part app)", "for part app, or zerops_lease action=\"acquire\" pool=\"webpool\" branch=\"<a new branch>\" for part web)", 1)
	for _, tc := range []struct {
		name  string
		facts WhereFacts
		want  string
	}{
		{"a Mate's pool with no copy", WhereFacts{ReadAt: at, EditSteps: true, Stages: []WhereStage{stage}, Uncopied: []WherePool{app}}, header + "\nstage appstage (part app) runs v1\n" + one},
		{"two pools", WhereFacts{ReadAt: at, EditSteps: true, Stages: []WhereStage{stage}, Uncopied: []WherePool{app, web}}, header + "\nstage appstage (part app) runs v1\n" + two},
		{"outside a Mate", WhereFacts{ReadAt: at, Stages: []WhereStage{stage}, Uncopied: []WherePool{app}}, header + "\nstage appstage (part app) runs v1"},
		{"every pool copied", WhereFacts{ReadAt: at, EditSteps: true, Stages: []WhereStage{stage}}, header + "\nstage appstage (part app) runs v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := RenderWhere(tc.facts); got != tc.want {
				t.Errorf("where text:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// witness: internal/workflow/where.go | 	if !facts.Chief && facts.StandupSince == "" && len(facts.Copies) → 	if !facts.Chief && len(facts.Copies)
// witness: internal/workflow/where.go | 	if facts.StandupSince != "" { → 	if false {
func TestWhere_WHStandup_SaysTheWorkWaitsForIt(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	header := "Where the work stands, read by zcp at 2026-12-20T00:00:00Z. A tool result you received after that is newer."
	standing := WhereStandingUp("2026-12-19T23:58:01Z")
	for _, tc := range []struct {
		name  string
		facts WhereFacts
		want  string
	}{
		{"before any part", WhereFacts{ReadAt: at, EditSteps: true, StandupSince: "2026-12-19T23:58:01Z"}, header + "\n" + standing},
		{"a stage being made", WhereFacts{ReadAt: at, EditSteps: true, StandupSince: "2026-12-19T23:58:01Z", Stages: []WhereStage{{Hostname: "appstage", Part: "app"}}}, header + "\nstage appstage (part app) runs no deployed version\n" + standing},
		{"after it", WhereFacts{ReadAt: at, EditSteps: true}, header + "\n" + WhereNoPart},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := RenderWhere(tc.facts); got != tc.want {
				t.Errorf("where text:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
	if !strings.Contains(standing, "2026-12-19T23:58:01Z") || !strings.Contains(standing, "zerops_lease action=\"acquire\" waits") {
		t.Errorf("stand-up line = %q, want its start and the acquire's wait", standing)
	}
}

// WH-DETACHED — A detached working copy's branch is named as detached, while a named branch keeps its name.
// witness: internal/workflow/where.go | branch = "(detached)" → branch = ""
func TestWhere_WHDetached_NamesTheBranch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		branch string
		want   string
	}{
		{branch: "", want: "dev: part api, branch (detached), clean; no dev server"},
		{branch: "feature", want: "dev: part api, branch feature, clean; no dev server"},
	} {
		t.Run(tc.branch, func(t *testing.T) {
			t.Parallel()
			workcopy := WhereCopy{Name: "dev", Part: "api", Branch: tc.branch, DevServers: []topology.DevServerState{}}
			if got := whereCopyLine(workcopy, false, 0); got != tc.want {
				t.Errorf("line = %q; want %q", got, tc.want)
			}
		})
	}
}

// witness: internal/workflow/where.go | if count == 1 { → if count == 0 {
func TestWhere_WHCounts_NamesSingularAndPluralWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		count int
		want  string
	}{
		{"one", 1, "pool-1: part api, branch feat, 1 file uncommitted, 1 commit unpushed; no dev server"},
		{"many", 2, "pool-1: part api, branch feat, 2 files uncommitted, 2 commits unpushed; no dev server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			worktree := WhereCopy{Name: "pool-1", Part: "api", Branch: "feat", Lease: true, State: "held", Unsaved: &topology.LeaseUnsaved{FileCount: tc.count, UnpushedCommits: tc.count}, DevServers: []topology.DevServerState{}}
			if got := whereCopyLine(worktree, false, 0); got != tc.want {
				t.Errorf("line = %q, want %q", got, tc.want)
			}
		})
	}
}

// WH-UNREAD — A fact that was not read says not read with why, never clean, none or nothing.
// witness: internal/workflow/where.go | work = "working copy not read (no answer)" → work = "clean"
func TestWhere_WHUNREAD_ExplainsMissingFacts(t *testing.T) {
	t.Parallel()
	facts := WhereFacts{
		ReadAt: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC),
		Copies: []WhereCopy{{Name: "pool-1", Part: "api", Branch: "feat", Lease: true, State: "held", ServersUnread: "ssh refused"}},
		Stages: []WhereStage{{Hostname: "apistage", Part: "api", Unread: "platform refused"}},
	}
	want := "Where the work stands, read by zcp at 2026-11-25T12:00:00Z. A tool result you received after that is newer.\n" +
		"pool-1: part api, branch feat, working copy not read (no answer); dev servers not read (ssh refused)\n" +
		"stage apistage (part api) version not read (platform refused)"
	if got := RenderWhere(facts); got != want {
		t.Errorf("where text:\n%s\nwant:\n%s", got, want)
	}
}

// WH-STAGE — A stage's line says the name of the version it runs exactly as the platform holds it, and says when it runs none.
// witness: internal/workflow/where.go | version := "runs " + stage.Version → version := "runs " + strings.Split(stage.Version, " ")[0]
func TestWhere_WHSTAGE_PreservesActiveVersionName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ version, want string }{
		{"main 7e2d4c1", "runs main 7e2d4c1"},
		{"feat/x 1a2b3c4-dirty", "runs feat/x 1a2b3c4-dirty"},
		{"release 20260930", "runs release 20260930"},
		{"", "runs no deployed version"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			t.Parallel()
			facts := WhereFacts{ReadAt: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC), Stages: []WhereStage{{Hostname: "apistage", Part: "api", Version: tc.version}}}
			want := "Where the work stands, read by zcp at 2026-11-25T12:00:00Z. A tool result you received after that is newer.\nstage apistage (part api) " + tc.want
			if got := RenderWhere(facts); got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

// WH-MAINRUN — A stage's line adds its main run's state as the runs value holds it, in words no agent reads as a build still running, the address main serves at, and the commit a failed main run failed at.
// witness: internal/workflow/where.go | 			version += mainRunWords(stage) → 			version += ""
// witness: internal/workflow/where.go | 		at = " at " + stage.MainAddress → 		at = ""
// witness: internal/workflow/where.go | 			words += " at " + stage.MainFailed[:min(7, len(stage.MainFailed))] → 			words += ""
func TestWhere_WHMAINRUN_StageLineSaysItsMainRunsState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ state, failed, address, want string }{
		{"building", "", "", "runs main 7e2d4c1; main's new version is building"},
		{"running", "", "https://apistage-1c2d.prg1.zerops.app", "runs main 7e2d4c1; main is built and serves at https://apistage-1c2d.prg1.zerops.app: that is its address"},
		{"running", "", "", "runs main 7e2d4c1; main is built and serves: its address, when it has one, is its stage service's subdomainUrl in zerops_discover"},
		{"asleep", "", "https://apistage-1c2d.prg1.zerops.app", "runs main 7e2d4c1; main is built and asleep at https://apistage-1c2d.prg1.zerops.app: opening it wakes it"},
		{"failed", "9f8e7d6c5b4a39281706f5e4d3c2b1a098765432", "", "runs main 7e2d4c1; main's newest build failed at 9f8e7d6"},
		{"", "", "", "runs main 7e2d4c1"},
	} {
		t.Run(tc.state+tc.address, func(t *testing.T) {
			t.Parallel()
			facts := WhereFacts{ReadAt: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC), Stages: []WhereStage{{Hostname: "apistage", Part: "api", Version: "main 7e2d4c1", MainRun: tc.state, MainFailed: tc.failed, MainAddress: tc.address}}}
			want := "Where the work stands, read by zcp at 2026-11-25T12:00:00Z. A tool result you received after that is newer.\nstage apistage (part api) " + tc.want
			if got := RenderWhere(facts); got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

// witness: internal/workflow/where.go | return fitWhereLines(lines, copies[:named]) → return fitWhereLines(lines, copies[:min(named, 1)])
func TestWhere_WHSIZE_KeepsNamedCopyAndWholeLines(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	aliases := []string{"pool-01", "pool-02", "pool-03", "pool-04", "pool-05", "pool-06", "pool-07", "pool-08", "pool-09", "pool-10", "pool-11", "pool-12", "pool-13", "pool-14", "pool-15", "pool-16", "pool-17", "pool-18", "pool-19", "pool-20", "pool-21", "pool-22", "pool-23", "pool-24", "pool-25", "pool-26", "pool-27", "pool-28", "pool-29", "pool-30"}
	for _, branch := range []string{"feature-with-a-long-name-for-work", "feature-\u754c\u754c\u754c\u754c\u754c\u754c\u754c\u754c\u754c\u754c\u754c\u754c\u754c\u754c\u754c\u754c"} {
		t.Run(branch, func(t *testing.T) {
			t.Parallel()
			facts := WhereFacts{ReadAt: at, LeaseAliases: []string{"pool-30"}}
			for _, alias := range aliases {
				facts.Copies = append(facts.Copies, WhereCopy{Name: alias, Part: "api", Branch: branch, Lease: true, State: "held", Unsaved: &topology.LeaseUnsaved{}, DevServers: []topology.DevServerState{}})
			}
			got := RenderWhere(facts)
			lines := strings.Split(got, "\n")
			if len(got) > WhereBudgetBytes || !utf8.ValidString(got) || !strings.HasPrefix(lines[0], "Where the work stands, read by zcp at ") || !strings.HasPrefix(lines[1], "pool-30 (this conversation's):") || !strings.HasPrefix(lines[2], "pool-01:") {
				t.Fatalf("bound or order: %d bytes\n%s", len(got), got)
			}
			wantLast := fmt.Sprintf("%d more lines: zerops_workflow action=\"status\" lists them.", 31-len(lines)+1)
			if lines[len(lines)-1] != wantLast {
				t.Errorf("last line %q, want %q", lines[len(lines)-1], wantLast)
			}
		})
	}
	{ // A long branch and reason must leave the named step and labels visible.
		facts := WhereFacts{ReadAt: at, LeaseAliases: []string{"pool-1"}, Copies: []WhereCopy{{
			Name: "pool-1", Part: "api", Branch: strings.Repeat("\u754c", 255), Lease: true, State: "held",
			Unsaved: &topology.LeaseUnsaved{}, HasHQ: true,
			Change: &HQChangeLine{Number: 7, Labels: []string{"ready", "GitHub's checks failed", "Could not check the build (" + strings.Repeat("\u754c", 300) + ")"}},
			Step:   &EditStep{Action: "handed over", Head: "abcdef0", Number: 7}, DevServers: []topology.DevServerState{},
		}}}
		got := RenderWhere(facts)
		if len(got) > WhereBudgetBytes || !utf8.ValidString(got) || !strings.Contains(got, "pool-1 (this conversation's):") || !strings.Contains(got, "handed over at abcdef0") || !strings.Contains(got, "GitHub's checks failed") || !strings.Contains(got, "Could not check the build") {
			t.Errorf("oversized named copy lost its step or labels: %d bytes\n%s", len(got), got)
		}
	}
	t.Run("oversized server list", func(t *testing.T) {
		t.Parallel()
		servers := make([]topology.DevServerState, 40)
		for i := range servers {
			servers[i] = topology.DevServerState{Name: "api", Status: "running"}
		}
		facts := WhereFacts{ReadAt: at, LeaseAliases: []string{"pool-1"}, Copies: []WhereCopy{{Name: "pool-1", Part: "api", Branch: "feature", Lease: true, State: "held", Unsaved: &topology.LeaseUnsaved{}, DevServers: servers}}}
		got := RenderWhere(facts)
		if len(got) > WhereBudgetBytes || !strings.Contains(got, "pool-1 (this conversation's):") || !strings.Contains(got, "dev server api running") || !strings.HasSuffix(got, "more (zcp status)") {
			t.Errorf("oversized server list: %d bytes\n%s", len(got), got)
		}
	})
	t.Run("two leases with long server lists", func(t *testing.T) {
		t.Parallel()
		servers := make([]topology.DevServerState, 30)
		for i := range servers {
			servers[i] = topology.DevServerState{Name: fmt.Sprintf("preview-server-%02d", i+1), Status: "running"}
		}
		facts := WhereFacts{
			ReadAt: at, LeaseAliases: []string{"pool-3", "pool-2"},
			Copies: []WhereCopy{
				{Name: "pool-1", Part: "api", Branch: "other", Lease: true, State: "held"},
				{Name: "pool-2", Part: "api", Branch: "feat/a", Task: "task-a", Lease: true, State: "held", DevServers: servers},
				{Name: "pool-3", Part: "web", Branch: "feat/b", Task: "task-b", Lease: true, State: "held", DevServers: servers},
			},
		}
		got := RenderWhere(facts)
		lines := strings.Split(got, "\n")
		if len(got) > WhereBudgetBytes || !utf8.ValidString(got) || len(lines) != 4 ||
			!strings.HasPrefix(lines[1], "pool-2 (this conversation's) [task task-a]:") ||
			!strings.HasPrefix(lines[2], "pool-3 (this conversation's) [task task-b]:") ||
			lines[3] != whereMoreLines(1) {
			t.Errorf("bounded where did not keep both lease headings and count the omitted copy: %d bytes\n%s", len(got), got)
		}
	})
}

type editPlanCase struct {
	name       string
	copies     []EditCopy
	change     *EditChange
	fresh      bool
	beforeEdit bool
	want       EditStep
}

func runEditCases(t *testing.T, cases []editPlanCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := PlanEdit(tc.copies, tc.change, tc.fresh, tc.beforeEdit); got != tc.want {
				t.Errorf("step = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// witness: internal/workflow/where.go | return EditStep{Action: "acquire"} → return EditStep{Action: EditUnknown}
func TestPlanEdit_WHAcquire_NoCopy(t *testing.T) {
	t.Parallel()
	runEditCases(t, []editPlanCase{{name: "none", fresh: true, want: EditStep{Action: "acquire"}}})
	text := RenderWhere(WhereFacts{EditSteps: true, Changes: []WhereChange{{HQChangeLine: HQChangeLine{Number: 7, Branch: "feature"}, Step: MissingEditCopyStep("feature", nil)}}})
	if !strings.Contains(text, "change #7 feature: no working copy; step: acquire") {
		t.Errorf("where should show the acquire step: %s", text)
	}
}

// witness: internal/workflow/where.go | return EditStep{Action: "checkout " + branch, Copy: classic.Name} → return EditStep{Action: "acquire"}
func TestWhere_WHCheckout_ClassicBranchNeedsCheckout(t *testing.T) {
	t.Parallel()
	zero := 0
	for _, tc := range []struct {
		name, want string
		classic    *WhereCopy
	}{
		{"classic", "change #7 feature: no working copy; step: checkout feature in appdev", &WhereCopy{Name: "appdev", Branch: "other", Step: &EditStep{Action: EditHandedOver}}},
		{"clean main", "change #7 feature: no working copy; step: checkout feature in appdev", &WhereCopy{Name: "appdev", Branch: "main", NothingToHandOver: true, BaseUnpushed: &zero}},
		{"a branch main holds", "change #7 feature: no working copy; step: checkout feature in appdev", &WhereCopy{Name: "appdev", Branch: "fresh", BaseUnpushed: &zero, Step: &EditStep{Action: "push", Copy: "appdev"}}},
		{"pool", "change #7 feature: no working copy; step: acquire", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			facts := WhereFacts{EditSteps: true, Changes: []WhereChange{{HQChangeLine: HQChangeLine{Number: 7, Branch: "feature"}, Step: MissingEditCopyStep("feature", tc.classic)}}}
			if got := RenderWhere(facts); !strings.Contains(got, tc.want) {
				t.Errorf("where = %q; want %q", got, tc.want)
			}
		})
	}
}

// witness: internal/workflow/where.go | if *classic.BaseUnpushed > 0 { → if *classic.BaseUnpushed < 0 {
func TestWhere_WHOccupied_ClassicBranchCannotBeMoved(t *testing.T) {
	t.Parallel()
	zero, one := 0, 1
	for _, tc := range []struct {
		name    string
		classic WhereCopy
		want    EditStep
	}{
		{"dirty even if handed over", WhereCopy{Name: "appdev", Branch: "other", Dirty: true, Step: &EditStep{Action: EditHandedOver}}, EditStep{Action: "occupied by other: ask the person"}},
		{"dirty main", WhereCopy{Name: "appdev", Branch: "main", Dirty: true, NothingToHandOver: true, BaseUnpushed: &zero}, EditStep{Action: "occupied by main: ask the person"}},
		{"unpushed main", WhereCopy{Name: "appdev", Branch: "main", NothingToHandOver: true, BaseUnpushed: &one}, EditStep{Action: "occupied by main: ask the person"}},
		{"main unpushed unread", WhereCopy{Name: "appdev", Branch: "main", NothingToHandOver: true}, EditStep{Action: EditUnknown, Reason: "checkout appdev unpushed commits were not read"}},
		{"main branch unread", WhereCopy{Name: "appdev", Branch: "main", WorkUnread: "no answer"}, EditStep{Action: EditUnknown, Reason: "checkout appdev branch was not read"}},
		{"dirty detached", WhereCopy{Name: "appdev", Dirty: true}, EditStep{Action: "occupied by (detached): ask the person"}},
		{"clean detached", WhereCopy{Name: "appdev"}, EditStep{Action: EditUnknown, Reason: "checkout appdev is not on a branch"}},
		{"clean but not handed over", WhereCopy{Name: "appdev", Branch: "other", Step: &EditStep{Action: "describe change"}}, EditStep{Action: "occupied by other: ask the person"}},
		{"handed over but conflicting", WhereCopy{Name: "appdev", Branch: "other", Step: &EditStep{Action: editRepairConflict, ReadyToSwitch: true}}, EditStep{Action: "checkout feature", Copy: "appdev"}},
		{"unread handover", WhereCopy{Name: "appdev", Branch: "other"}, EditStep{Action: EditUnknown, Reason: "checkout appdev handover has not been checked"}},
		{"HQ unread", WhereCopy{Name: "appdev", Branch: "other", Step: &EditStep{Action: EditUnknown, Reason: "HQ was not read"}}, EditStep{Action: EditUnknown, Reason: "HQ was not read"}},
		{"checkout unread", WhereCopy{Name: "appdev", WorkUnread: "no answer"}, EditStep{Action: EditUnknown, Reason: "checkout appdev branch was not read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := MissingEditCopyStep("feature", &tc.classic); got != tc.want {
				t.Errorf("step = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// witness: internal/workflow/where.go | if workcopy := copies[0]; workcopy.Unread != "" { → if workcopy := copies[0]; workcopy.Unread == "" {
func TestPlanEdit_WHCopyRead_UnreadCopy(t *testing.T) {
	t.Parallel()
	runEditCases(t, []editPlanCase{
		{name: "checkout", copies: []EditCopy{{Name: "pool-1", Unread: "checkout was not read"}}, fresh: true, want: EditStep{Action: EditUnknown, Copy: "pool-1", Reason: "checkout was not read"}},
	})
}

// witness: internal/workflow/where.go | return EditStep{Action: EditUnknown, Reason: "HQ was not read"} → return EditStep{Action: "open change with a description"}
func TestPlanEdit_WHFresh_LastHeardIsUnknown(t *testing.T) {
	t.Parallel()
	runEditCases(t, []editPlanCase{{name: "last heard", copies: []EditCopy{{Name: "pool-1", Ref: &topology.BranchRef{Head: "head", Published: true}}}, want: EditStep{Action: EditUnknown, Reason: "HQ was not read"}}})
}

// witness: internal/workflow/where.go | return EditStep{Action: "commit", Copy: workcopy.Name} → return EditStep{Action: "push", Copy: workcopy.Name}
func TestPlanEdit_WHCommit_DirtyBeforePush(t *testing.T) {
	t.Parallel()
	runEditCases(t, []editPlanCase{{name: "dirty and behind", copies: []EditCopy{{Name: "pool-1", Dirty: true, Ref: &topology.BranchRef{Head: "head", Published: true, Behind: 1}}}, fresh: true, want: EditStep{Action: "commit", Copy: "pool-1"}}})
}

// witness: internal/workflow/where.go | return EditStep{Action: "pull", Copy: workcopy.Name} → return EditStep{Action: "push", Copy: workcopy.Name}
func TestPlanEdit_WHPull_BehindBranch(t *testing.T) {
	t.Parallel()
	runEditCases(t, []editPlanCase{{name: "behind", copies: []EditCopy{{Name: "pool-1", Ref: &topology.BranchRef{Head: "head", Published: true, Behind: 2}}}, fresh: true, want: EditStep{Action: "pull", Copy: "pool-1"}}})
}

// witness: internal/workflow/where.go | return EditStep{Action: "pull then push", Copy: workcopy.Name} → return EditStep{Action: "pull", Copy: workcopy.Name}
func TestPlanEdit_WHDiverged_PullBeforePush(t *testing.T) {
	t.Parallel()
	runEditCases(t, []editPlanCase{
		{name: "diverged", copies: []EditCopy{{Name: "pool-1", Ref: &topology.BranchRef{Head: "head", Published: true, Ahead: 1, Behind: 2}}}, fresh: true, want: EditStep{Action: "pull then push", Copy: "pool-1"}},
		{name: "remote object missing", copies: []EditCopy{{Name: "pool-2", Ref: &topology.BranchRef{Head: "head", Published: true, HistoryUnknown: true}}}, fresh: true, want: EditStep{Action: "pull then push if needed", Copy: "pool-2"}},
	})
}

// witness: internal/workflow/where.go | if !workcopy.Ref.Published || workcopy.Ref.Ahead > 0 { → if !workcopy.Ref.Published && workcopy.Ref.Ahead > 0 {
func TestPlanEdit_WHPush_BranchRefNotOtherBranches(t *testing.T) {
	t.Parallel()
	runEditCases(t, []editPlanCase{
		{name: "unpublished", copies: []EditCopy{{Name: "pool-1", Ref: &topology.BranchRef{Head: "head"}}}, fresh: true, want: EditStep{Action: "push", Copy: "pool-1"}},
		{name: "ahead of own branch", copies: []EditCopy{{Name: "pool-2", Ref: &topology.BranchRef{Head: "head", Published: true, Ahead: 1}}}, fresh: true, want: EditStep{Action: "push", Copy: "pool-2"}},
	})
}

// witness: internal/workflow/where.go | return EditStep{Action: "open change with a description", Head: copies[0].Ref.Head} → return EditStep{Action: "handed over", Head: copies[0].Ref.Head}
func TestPlanEdit_WHOpen_PublishedWithoutChange(t *testing.T) {
	t.Parallel()
	runEditCases(t, []editPlanCase{{name: "no open change", copies: []EditCopy{{Name: "pool-1", Ref: &topology.BranchRef{Head: "head", Published: true}}}, fresh: true, want: EditStep{Action: "open change with a description", Head: "head"}}})
}

// witness: internal/workflow/where.go | change.Head != copies[0].Ref.Head → change.Head == copies[0].Ref.Head
func TestPlanEdit_WHHead_ChangeAtAnotherHead(t *testing.T) {
	t.Parallel()
	runEditCases(t, []editPlanCase{{name: "other head", copies: []EditCopy{{Name: "pool-1", Ref: &topology.BranchRef{Head: "new", Published: true}}}, change: &EditChange{Number: 7, Head: "old", DraftKind: hq.DraftReady}, fresh: true, want: EditStep{Action: EditUnknown, Reason: "HQ's change head differs from the checkout"}}})
}

// witness: internal/workflow/where.go | if change.DraftKind == hq.DraftWorking { → if change.DraftKind != hq.DraftWorking {
func TestPlanEdit_WHDescribe_DraftAtHead(t *testing.T) {
	t.Parallel()
	copies := []EditCopy{{Name: "pool-1", Ref: &topology.BranchRef{Head: "head", Published: true}}}
	describe := EditStep{Action: "describe change", Number: 7, Head: "head"}
	runEditCases(t, []editPlanCase{{name: "draft", copies: copies, change: &EditChange{Number: 7, Head: "head", DraftKind: hq.DraftWorking}, fresh: true, want: describe}})
}

// witness: internal/workflow/where.go | return EditStep{Action: EditHandedOver, Head: change.Head, Number: change.Number} → return EditStep{Action: "describe change", Head: change.Head, Number: change.Number}
func TestPlanEdit_WHHanded_ReadyOrAcceptedAtHead(t *testing.T) {
	t.Parallel()
	copies := []EditCopy{{Name: "pool-1", Ref: &topology.BranchRef{Head: "head", Published: true}}}
	handed := EditStep{Action: EditHandedOver, Number: 7, Head: "head"}
	unknown := EditStep{Action: EditUnknown, Reason: "HQ has not reported this draft ready or accepted"}
	runEditCases(t, []editPlanCase{
		{name: "ready", copies: copies, change: &EditChange{Number: 7, Head: "head", DraftKind: hq.DraftReady}, fresh: true, want: handed},
		{name: "accepted", copies: copies, change: &EditChange{Number: 7, Head: "head", AcceptedHead: "head"}, fresh: true, want: handed},
		{name: "accepted at another head", copies: copies, change: &EditChange{Number: 7, Head: "head", AcceptedHead: "old"}, fresh: true, want: unknown},
	})
}

// witness: internal/workflow/where.go | return planRecipeEdit(copies[0].Name, change, beforeEdit) → return EditStep{Action: EditHandedOver, Head: change.Head, Number: change.Number}
// witness: internal/workflow/where.go | case change.Next.Mates(hq.NextDescribe): → case false:
// witness: internal/workflow/where.go | case change.Next.Waits(hq.NextWaitCore): → case false:
// witness: internal/workflow/where.go | case change.Conflicts || change.Next.Mates(hq.NextMergeMain): → case change.Conflicts:
// witness: internal/workflow/where.go | change.Next.Waits(hq.NextWaitCore) && change.Validation == hq.RecipeValidationUnavailable: → false:
// witness: internal/workflow/where.go | case change.Next.Waits(hq.NextWaitSetup): → case false:
// witness: internal/workflow/where.go | classic.Step.Action != EditRecipeWaitsSetup && → true &&
func TestPlanEdit_WHRecipe_RecipeChangeAtHead(t *testing.T) {
	t.Parallel()
	const copyName, branch = "apppool-6", "production-keeps-secrets"
	copies := []EditCopy{{Name: copyName, Ref: &topology.BranchRef{Head: "head", Published: true}}}
	mates := func(move string) *hq.ChangeNext {
		return &hq.ChangeNext{Who: hq.NextWho{Mate: true, Group: "mate"}, Move: move}
	}
	waitCore := &hq.ChangeNext{Move: hq.NextWaitCore}
	recipe := func(next *hq.ChangeNext, edit func(*EditChange)) *EditChange {
		change := &EditChange{Number: 13, Repo: hq.RecipeRepo, Branch: branch, Head: "head", Next: next}
		if edit != nil {
			edit(change)
		}
		return change
	}
	invalid := hq.Problem{Code: "recipe_schema_invalid", What: "services[0].mode is not allowed.", Where: hq.ProblemWhere{File: "production/import.yml", Head: "head"},
		Next: hq.ProblemNext{Actor: hq.ProblemActorAuthor, Action: "Fix the tier and push."}}
	unchecked := hq.Problem{Code: "recipe_validation_unavailable", What: "HQ could not complete published-schema validation of this group head.",
		Where: hq.ProblemWhere{Head: "head"}, Next: hq.ProblemNext{Actor: "hq-operator", Action: "Restore the reads."}}
	handed := func(verdict string) EditStep {
		return EditStep{Action: EditHandedOver, Number: 13, Head: "head", Reason: verdict}
	}
	at := func(action, reason string) EditStep {
		return EditStep{Action: action, Copy: copyName, Branch: branch, Head: "head", Number: 13, Reason: reason}
	}
	verdict := func(v string) func(*EditChange) { return func(c *EditChange) { c.Verdict = v } }
	runEditCases(t, []editPlanCase{
		{name: "described before Core judged it", copies: copies, change: recipe(waitCore, nil), fresh: true, want: at(EditRecipeJudging, "")},
		{name: "a person merging it", copies: copies, change: recipe(&hq.ChangeNext{Move: "wait-merge"}, nil), fresh: true, want: handed("")},
		{name: "Core left it for a person", copies: copies, change: recipe(&hq.ChangeNext{Who: hq.NextWho{People: []string{"alice"}}, Move: "merge"}, verdict("recipe_changes_environments")), fresh: true,
			want: handed("recipe_changes_environments")},
		{name: "its Mate moved to another application", copies: copies, change: recipe(&hq.ChangeNext{Who: hq.NextWho{Group: "mergers"}, Move: "merge"}, verdict("author_not_in_app")), fresh: true,
			want: handed("author_not_in_app")},
		{name: "refused for a person nobody may merge for", copies: copies, change: recipe(nil, verdict("main_moved")), fresh: true, want: handed("main_moved")},
		{name: "Core holds it for a setup", copies: copies, change: recipe(&hq.ChangeNext{Move: hq.NextWaitSetup}, verdict("recipe_setup_not_on_main")), fresh: true,
			want: at(EditRecipeWaitsSetup, "a service its tiers build uses a setup main of its repository does not declare yet. Core lands it by itself once that setup is on main")},
		{name: "Core holds it for a setup another change carries", copies: copies, change: recipe(&hq.ChangeNext{Move: hq.NextWaitSetup}, func(c *EditChange) {
			c.Verdict, c.SetupCarrier = "recipe_setup_not_on_main", 8
			c.Unbuilt = []hq.RecipeBuild{{Host: "api", Repo: "app", Setup: "prod"}}
		}), fresh: true,
			want: at(EditRecipeWaitsSetup, `"api" builds setup "prod", which main of "app" does not declare yet. Core lands it by itself once that setup is on main: change #8 carries it, and this one lands once #8 is merged`)},
		{name: "in conflict with main", copies: copies, change: recipe(waitCore, func(c *EditChange) { c.Conflicts = true }), fresh: true, want: at(editRepairRecipeConflict, "")},
		{name: "Core refused a conflict", copies: copies, change: recipe(mates(hq.NextMergeMain), verdict("conflict")), fresh: true, want: at(editRepairRecipeConflict, "")},
		{name: "invalid head", copies: copies, change: recipe(mates(hq.NextDescribe), func(c *EditChange) {
			c.Validation, c.Findings, c.Verdict = hq.RecipeValidationInvalid, []hq.Problem{invalid}, "recipe_validation_invalid"
		}), fresh: true, want: at(editFixRecipe, "production/import.yml: services[0].mode is not allowed. Fix the tier and push.")},
		{name: "invalid head with more findings than shown", copies: copies, change: recipe(mates(hq.NextDescribe), func(c *EditChange) {
			c.Validation, c.Findings = hq.RecipeValidationInvalid, []hq.Problem{invalid, invalid, invalid, invalid}
		}), fresh: true, want: at(editFixRecipe, strings.Repeat("production/import.yml: services[0].mode is not allowed. Fix the tier and push.; ", 2)+
			"production/import.yml: services[0].mode is not allowed. Fix the tier and push.; and 1 more, which zerops_workflow action=status lists")},
		{name: "invalid head before Core judged it", copies: copies, change: recipe(waitCore, func(c *EditChange) {
			c.Validation, c.Findings = hq.RecipeValidationInvalid, []hq.Problem{invalid}
		}), fresh: true, want: at(EditRecipeJudging, "")},
		{name: "Core refused too many files", copies: copies, change: recipe(mates(hq.NextDescribe), verdict("files_past_bound")), fresh: true,
			want: at(editFixRecipe, "Core refused to land it: files_past_bound")},
		{name: "validation unavailable, Core reading it again", copies: copies, change: recipe(waitCore, func(c *EditChange) {
			c.Validation, c.Findings, c.Verdict = hq.RecipeValidationUnavailable, []hq.Problem{unchecked}, "recipe_validation_unavailable"
		}), fresh: true, want: at(EditRecipeWaits, "HQ could not complete published-schema validation of this group head. Restore the reads.")},
		{name: "validation unavailable with no finding", copies: copies, change: recipe(waitCore, func(c *EditChange) {
			c.Validation, c.Verdict = hq.RecipeValidationUnavailable, "recipe_validation_unavailable"
		}), fresh: true, want: at(EditRecipeWaits, "Core refused to land it: recipe_validation_unavailable")},
		{name: "validation unavailable, HQ naming no move", copies: copies, change: recipe(nil, func(c *EditChange) {
			c.Validation, c.Findings, c.Verdict = hq.RecipeValidationUnavailable, []hq.Problem{unchecked}, "recipe_validation_unavailable"
		}), fresh: true, want: at(EditRecipeWaits, "HQ could not complete published-schema validation of this group head. Restore the reads.")},
		{name: "behind main, not edited", copies: copies, change: recipe(waitCore, func(c *EditChange) { c.Behind = true }), fresh: true, want: at(EditRecipeJudging, "")},
		{name: "edited again behind main", copies: copies, change: recipe(waitCore, func(c *EditChange) { c.Behind = true }), fresh: true, beforeEdit: true,
			want: EditStep{Action: editRefreshRecipe, Copy: copyName, Branch: branch, Head: "head", Number: 13, ReadyToSwitch: true}},
		{name: "checkout moved past HQ's head", copies: copies, change: recipe(waitCore, func(c *EditChange) { c.Head = "older" }), fresh: true,
			want: EditStep{Action: EditUnknown, Reason: "HQ's change head differs from the checkout"}},
		{name: "HQ read cut short", copies: copies, change: recipe(waitCore, nil), fresh: false, want: EditStep{Action: EditUnknown, Reason: "HQ was not read"}},
		{name: "uncommitted recipe work", copies: []EditCopy{{Name: copyName, Dirty: true, Ref: &topology.BranchRef{Head: "head", Published: true}}},
			change: recipe(waitCore, nil), fresh: true, want: EditStep{Action: "commit", Copy: copyName}},
		{name: "code change with no Draft side", copies: copies, change: recipe(nil, func(c *EditChange) { c.Repo = "app" }), fresh: true,
			want: EditStep{Action: EditUnknown, Reason: "HQ has not reported this draft ready or accepted"}},
	})
	setupWait := at(EditRecipeWaitsSetup, "x")
	if words := setupWait.Words(); !strings.Contains(words, "Nothing in it is yours to do now") || strings.Contains(words, "person") {
		t.Errorf("setup wait words %q, want nothing for the agent and no person", words)
	}
	if _, free := handoverStep(&WhereCopy{Name: copyName, Branch: branch, Step: &setupWait}, EditStep{Action: "occupied"}); !free {
		t.Error("a checkout whose setup change waits for a setup holds the agent's next work")
	}
	for _, step := range []EditStep{at(editFixRecipe, "x"), at(EditRecipeWaits, "x"), at(EditRecipeJudging, ""), setupWait, at(editRepairRecipeConflict, ""), {Action: editRefreshRecipe, Number: 13, Copy: copyName}} {
		if words := step.Words(); !strings.Contains(strings.ToLower(words), "change #13") || strings.Contains(strings.ToLower(words), "draft") || strings.Contains(words, "Accepted") {
			t.Errorf("%s: words %q, want change #13 and no Draft words", step.Action, words)
		}
	}
}

// witness: internal/workflow/where.go | if change.DraftKind == hq.DraftAccepting { → if change.DraftKind == hq.DraftReady {
func TestPlanEdit_WHAccepting_AcceptBuildingAtHead(t *testing.T) {
	t.Parallel()
	copies := []EditCopy{{Name: "appdev", Ref: &topology.BranchRef{Head: "head", Published: true}}}
	accepting := EditStep{Action: EditAccepting, Number: 7, Head: "head"}
	runEditCases(t, []editPlanCase{
		{name: "accepting", copies: copies, change: &EditChange{Number: 7, Head: "head", DraftKind: hq.DraftAccepting}, fresh: true, want: accepting},
		{name: "accepting a newer draft", copies: copies, change: &EditChange{Number: 7, Head: "head", DraftKind: hq.DraftAccepting, AcceptedHead: "old"}, fresh: true, want: accepting},
	})
	classic := &WhereCopy{Name: "appdev", Branch: "feature", Step: &accepting}
	if got := MissingEditCopyStep("other", classic); got != (EditStep{Action: "checkout other", Copy: "appdev"}) {
		t.Errorf("a checkout whose draft is accepting gives %+v, want it free to move", got)
	}
}

// witness: internal/workflow/where.go | if change.DraftKind == hq.DraftFailed && !change.FailedElsewhere { → if change.DraftKind != hq.DraftFailed && !change.FailedElsewhere {
// witness: internal/workflow/where.go | verify its original readiness check in that Draft → verify any readiness check
func TestPlanEdit_WHRepair_FailedAcceptAtHead(t *testing.T) {
	t.Parallel()
	copies := []EditCopy{{Name: "appdev", Ref: &topology.BranchRef{Head: "head", Published: true}}}
	repair := EditStep{Action: editRepairPreview, Repo: "app", Copy: "appdev", Head: "head", Number: 7}
	runEditCases(t, []editPlanCase{
		{name: "first Accept failed", copies: copies, change: &EditChange{Number: 7, Repo: "app", Head: "head", DraftKind: hq.DraftFailed}, fresh: true, want: repair},
		{name: "new draft failed", copies: copies, change: &EditChange{Number: 7, Repo: "app", Head: "head", DraftKind: hq.DraftFailed, AcceptedHead: "old"}, fresh: true, want: repair},
	})
	for _, want := range []string{`zerops_check_log repo="app" change=7 expectedHead="head"`, "Fix the app in appdev",
		"verify its original readiness check in that Draft", "Ask before changing the check", "Keep the person's deployment instructions", "push and hand it over", "handover=true"} {
		if words := repair.Words(); !strings.Contains(words, want) {
			t.Errorf("repair words %q lack %q", words, want)
		}
	}
}

// witness: internal/workflow/where.go | call := `zerops_workflow action="describe-change" handover=true` → call := `zerops_workflow action="describe-change"`
// witness: internal/workflow/where.go | change.DraftKind == hq.DraftWorking && change.AcceptedHead != "" && change.AcceptedHead != change.Head → false
// witness: internal/workflow/where.go | , and HQ told this Mate to bring main in: fetch origin → : fetch origin
// witness: internal/workflow/where.go | 	if change.Conflicts && change.Told && change.DraftKind == "" → 	if change.Conflicts && change.DraftKind == ""
// witness: internal/workflow/where.go | . It builds again under the person's kept acceptance", step.Number → ", step.Number
// witness: internal/workflow/where.go | 		if change.RecipeClashOnly { → 		if false {
func TestPlanEdit_WHConflict_EndsRepairWithDescriptionOfThePushedHead(t *testing.T) {
	t.Parallel()
	const accepted = "aa0db2f75b8ff6d84565d776c6967fc2d7530762"
	const repaired = "aeab739e24f93a386063142a73426ca7dcf633b70"
	for _, tt := range []struct {
		name, head, checkout, draft, action string
		words                               []string
		move                                bool
	}{
		{"accepted conflict", accepted, accepted, "", editRepairConflict,
			[]string{"Change #7 at aa0db2f no longer merges cleanly", "HQ told this Mate to bring main in", `merge origin/main into "fix-items" in appdev`, "push", `action="describe-change" handover=true branch="fix-items" expectedHead=<the commit you pushed>`, "builds again under the person's kept acceptance"}, true},
		{"told, the recipe repository alone clashing", accepted, accepted, "", editRecipeRepairedByZcp,
			[]string{"clashes with main only in the recipe repository \"group\"", "zcp merges main in there itself", "Nothing in \"fix-items\" or in appdev is yours to do", "End your turn"}, true},
		{"accepted conflict HQ did not tell", accepted, accepted, "", EditHandedOver,
			[]string{"handed over at aa0db2f (change #7)"}, true},
		{"pushed repair draft", repaired, repaired, hq.DraftWorking, editDescribe,
			[]string{`action="describe-change" handover=true service="appdev" branch="fix-items" expectedHead="` + repaired + `"`}, false},
		{"checkout moved", accepted, repaired, "", EditUnknown,
			[]string{"HQ's change head differs from the checkout"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			copies := []EditCopy{{Name: "appdev", Ref: &topology.BranchRef{Head: tt.checkout, Published: true}}}
			change := &EditChange{Number: 7, Repo: "app", Branch: "fix-items", Head: tt.head, Behind: true,
				Conflicts: tt.draft == "", Told: tt.action != EditHandedOver, AcceptedHead: accepted, DraftKind: tt.draft,
				RecipeClashOnly: tt.action == editRecipeRepairedByZcp}
			step := PlanEdit(copies, change, true, true)
			if step.Action != tt.action {
				t.Errorf("action = %q, want %q", step.Action, tt.action)
			}
			for _, want := range tt.words {
				if got := step.Words(); !strings.Contains(got, want) {
					t.Errorf("words %q lack %q", got, want)
				}
			}
			classic := &WhereCopy{Name: "appdev", Branch: change.Branch, Step: &step}
			if moved := MissingEditCopyStep("other", classic).Action == "checkout other"; moved != tt.move {
				t.Errorf("can hand a classic copy to unrelated work = %t, want %t", moved, tt.move)
			}
		})
	}
}

// TestPlanEdit_WHBase_BehindAsksNothingBeforeTheNextEdit: a main that moved
// cleanly asks no merge before the next edit — a person updates an accepted
// change (spec-mate §10.10); only HQ's conflict asks one.
// witness: internal/workflow/where.go | 	if !handedOver { → 	if !handedOver || change.Behind {
func TestPlanEdit_WHBase_BehindAsksNothingBeforeTheNextEdit(t *testing.T) {
	t.Parallel()
	copies := []EditCopy{{Name: "appdev", Ref: &topology.BranchRef{Head: "head", Published: true}}}
	runEditCases(t, []editPlanCase{
		{name: "behind before edit", copies: copies, change: &EditChange{Number: 7, Head: "head", DraftKind: hq.DraftReady, Behind: true}, fresh: true, beforeEdit: true, want: EditStep{Action: EditHandedOver, Head: "head", Number: 7}},
		{name: "behind undescribed before edit", copies: copies, change: &EditChange{Number: 7, Head: "head", DraftKind: hq.DraftWorking, Behind: true}, fresh: true, beforeEdit: true, want: EditStep{Action: editDescribe, Head: "head", Number: 7}},
		{name: "current before edit", copies: copies, change: &EditChange{Number: 7, Head: "head", DraftKind: hq.DraftReady}, fresh: true, beforeEdit: true, want: EditStep{Action: EditHandedOver, Head: "head", Number: 7}},
		{name: "behind at handover", copies: copies, change: &EditChange{Number: 7, Head: "head", DraftKind: hq.DraftReady, Behind: true}, fresh: true, want: EditStep{Action: EditHandedOver, Head: "head", Number: 7}},
	})
}

// witness: internal/workflow/where.go | head = head[:7] → head = head[:8]
func TestEditStep_WHStepWords_NamesStepAndShortCommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		step   EditStep
		want   []string
		absent string
	}{
		{"copy", EditStep{Action: "push", Copy: "pool-2"}, []string{"push", "pool-2"}, ""},
		{"unread", EditStep{Action: EditUnknown, Reason: "HQ was not read"}, []string{"unknown", "HQ was not read"}, ""},
		{"short head", EditStep{Action: EditHandedOver, Head: "abcd", Number: 7}, []string{"handed over", "abcd", "#7"}, ""},
		{"full head", EditStep{Action: EditHandedOver, Head: "abcdef0123456789", Number: 7}, []string{"handed over", "abcdef0", "#7"}, "abcdef01"},
		{"acquire", EditStep{Action: "acquire"}, []string{"acquire"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.step.Words()
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Fatalf("step = %q, want %q", got, want)
				}
			}
			if tc.absent != "" && strings.Contains(got, tc.absent) {
				t.Fatalf("step = %q, must not include %q", got, tc.absent)
			}
		})
	}
}

// witness: internal/workflow/where.go | base += "step: " + worktree.Step.Words() + "; " → base += ""
func TestWhere_WHEditLine_ShowsStepAndStanding(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	facts := WhereFacts{ReadAt: at, LeaseAliases: []string{"pool-1"}, Copies: []WhereCopy{{Name: "pool-1", Part: "api", Branch: "feature", Lease: true, State: "held", Unsaved: &topology.LeaseUnsaved{}, HasHQ: true, Change: &HQChangeLine{Number: 7, Labels: []string{"Change mergeable"}}, Step: &EditStep{Action: "handed over", Head: "abcdef0", Number: 7}, DevServers: []topology.DevServerState{}}}}
	got := RenderWhere(facts)
	if !strings.Contains(got, "handed over at abcdef0") || !strings.Contains(got, "Change mergeable") {
		t.Errorf("where omitted the step or standing: %s", got)
	}
}

// witness: internal/workflow/where.go | return EditStep{Action: "read", Copy: workcopy.Name} → return EditStep{Action: "handed over", Copy: workcopy.Name}
func TestPlanEdit_WHGroup_AllCopiesBeforeHandover(t *testing.T) {
	t.Parallel()
	runEditCases(t, []editPlanCase{
		{name: "other unread", copies: []EditCopy{{Name: "pool-1", Ref: &topology.BranchRef{Head: "head", Published: true}}, {Name: "pool-2", Unread: "checkout unread"}}, change: &EditChange{Number: 7, Head: "head", DraftKind: hq.DraftReady}, fresh: true, want: EditStep{Action: "read", Copy: "pool-2"}},
		{name: "own work remains actionable", copies: []EditCopy{{Name: "pool-1", Dirty: true, Ref: &topology.BranchRef{Head: "head", Published: true}}, {Name: "pool-2", Unread: "checkout unread"}}, change: &EditChange{Number: 7, Head: "head", DraftKind: hq.DraftReady}, fresh: true, want: EditStep{Action: "commit", Copy: "pool-1"}},
		{name: "other dirty", copies: []EditCopy{{Name: "pool-1", Ref: &topology.BranchRef{Head: "head", Published: true}}, {Name: "pool-2", Dirty: true, Ref: &topology.BranchRef{Head: "head", Published: true}}}, change: &EditChange{Number: 7, Head: "head", DraftKind: hq.DraftReady}, fresh: true, want: EditStep{Action: "commit", Copy: "pool-2"}},
	})
}

// witness: internal/workflow/where.go | 		if len(facts.Repos) > 0 { → 		if false {
func TestWhere_WHRepoCode_ARepositoryHoldingCodeIsReadBeforeAnyPart(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	header := "Where the work stands, read by zcp at 2026-12-20T00:00:00Z. A tool result you received after that is newer."
	repos := []WhereRepo{{Name: "app", Main: "5fd3e752aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}
	line := "The application's repository app (main at 5fd3e75) already holds code, read from HQ without any dev copy: " +
		"before you plan a part, read it with `zcp repo app` (its files) and `zcp repo app <path>…` (a file or a folder), " +
		"and plan the parts from what it holds, never by guessing its stack or asking the person what it is written in."
	stage := WhereStage{Hostname: "appstage", Part: "app", Version: "v1"}
	for _, tc := range []struct {
		name  string
		facts WhereFacts
		want  string
	}{
		{"no part, code on main", WhereFacts{ReadAt: at, EditSteps: true, Repos: repos}, header + "\n" + WhereNoPart + "\n" + line},
		{"no part, no code", WhereFacts{ReadAt: at, EditSteps: true}, header + "\n" + WhereNoPart},
		{"a part exists", WhereFacts{ReadAt: at, Stages: []WhereStage{stage}, Repos: repos}, header + "\nstage appstage (part app) runs v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := RenderWhere(tc.facts); got != tc.want {
				t.Errorf("where text:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// witness: internal/workflow/where.go | 	if !facts.Chief && facts.StandupSince == "" → 	if facts.StandupSince == ""
func TestWhere_WHChief_AChiefIsNeverToldToBootstrap(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	header := "Where the work stands, read by zcp at 2026-12-21T00:00:00Z. A tool result you received after that is newer."
	repos := []WhereRepo{{Name: "app", Main: "5fd3e752aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}
	for _, tc := range []struct {
		name  string
		facts WhereFacts
		want  string
	}{
		{"an empty Chief project", WhereFacts{ReadAt: at, EditSteps: true, Chief: true}, header},
		{"a Chief whose HQ names code", WhereFacts{ReadAt: at, EditSteps: true, Chief: true, Repos: repos}, header},
		{"an empty Mate project", WhereFacts{ReadAt: at, EditSteps: true}, header + "\n" + WhereNoPart},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := RenderWhere(tc.facts); got != tc.want {
				t.Errorf("where text:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}
