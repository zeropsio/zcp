// Tests for: tools/hq_change_description.go — the Mate's description of its
// change, the body of the change in HQ, run against a fake HQ that serves
// real git (hq_lab_test.go).
package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

func runningDraftLease(t *testing.T, dir, hqOrigin string, subdomainAccess bool) ops.LeaseDeps {
	t.Helper()
	pool := swarmPoolService("svc-pool", "devpool", "ACTIVE")
	pool.SubdomainAccess = subdomainAccess
	pool.Ports = []platform.Port{{Port: 9003, HTTPSupport: true}}
	client := leasePoolMock(true).WithServices([]platform.ServiceStack{pool}).WithService(&pool).
		WithServiceEnv(pool.ID, []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: leaseTestToken, Sensitive: true}})
	writeContractLeaseRecord(t, dir, pool.Name, pool.ID, "c-abc", 3, "feature", hqOrigin+"/git/org/app/code", "", &hq.RepoRef{AppID: "app", Repo: "code"})
	meta := &workflow.ServiceMeta{Hostname: pool.Name, DevPool: &workflow.DevPoolRef{ServiceID: pool.ID}, HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"}}
	if err := workflow.WriteServiceMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	checkout := draftCheckout{}
	ssh := &leaseStubSSH{fn: func(command string) ([]byte, error) {
		if strings.Contains(command, "zcp-devsup ctl status --json") {
			return []byte("{}\n@@zcp-devsup version 0\n" +
				`{"format":1,"servers":{"web":{"status":"running","previewPort":9003}}}` +
				"\n@@zcp-devsup status 0\n@@zcp-devsup declaration 1\n"), nil
		}
		return checkout.checkout(command)
	}}
	return ops.LeaseDeps{Client: client, ProjectID: "proj-1", StateDir: dir, SSH: ssh, Swarm: func(_, _ string) ops.SwarmAPI { return mateCopySwarm{} }}
}

// witness: internal/tools/hq_change_description.go | return next, true → return build, false
// witness: internal/tools/hq_change_description.go | r.Revision = handedRevisionOf(current.Revision) → r.Revision = nil
func TestDescribe_HCDescribe_HandoverReportsStanding(t *testing.T) {
	t.Parallel()
	const head = hqtest.PreviewHead
	workingDraft := recordedOpenChange(t, "draft.working")
	waitingDraft := recordedOpenChange(t, "draft.accepting.waiting")
	readyDraft := recordedOpenChange(t, "draft.ready")
	const draftURL = "https://devpool-abc1-9003.prg1.zerops.app"
	headPtr, olderHead := head, "older-revision"
	active := hq.PreviewBuild{ID: "accept-7", Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildBuilding, Repos: []hq.BuildRepo{{Repo: "code", Head: head}}}
	passed := active
	passed.State = hq.PreviewBuildPassed
	superseded := passed
	superseded.ID = "earlier-attempt"
	accepted := hq.MateChange{PreviewBuild: &passed, AcceptedVersion: 1, Repos: []hq.ChangeRepo{{Repo: "code", Head: &headPtr}}}
	merged := hq.MateChange{State: hq.ChangeMerged, AcceptedVersion: 1, Repos: []hq.ChangeRepo{{Repo: "code", Head: &headPtr, LandedHead: &headPtr}}}
	servers := ops.DevServerStates(t.Context(), leasePoolMock(true), "proj-1", &ops.DevServerResult{
		Hostname: "devpool-3", Pool: "devpool", Read: &ops.DevServers{
			Hostname: "devpool-3", Service: "devpool",
			State: devsup.State{Servers: map[string]devsup.ServerState{
				"web": {Status: devsup.StatusRunning, PreviewPort: 9003},
				"old": {Status: devsup.StatusStopped, PreviewPort: 9002},
			}},
		},
	})
	for _, tc := range []struct {
		name         string
		answer       string
		dirtyCopy    bool
		servers      []topology.DevServerState
		wantDraft    []string
		wantTurnEnd  bool
		wantDescribe bool
		build        *hq.PreviewBuild
		heard        *hq.MateChange
		wantBuild    hq.PreviewBuildState
		wantMessage  string
		wantLabels   []string
		born         *workflow.BirthDraft
		unrelated    bool // HQ judges the head a history of its own
		onGitHub     bool
		notWanted    string
		next         *hq.ChangeNext
	}{
		// witness: internal/tools/hq_change_description.go | case current != nil && unrelatedIn(current, repo): → case false:
		{name: "ready but unrelated to main", answer: readyDraft, servers: servers, unrelated: true, wantMessage: "cannot merge as it is", wantTurnEnd: true},
		// witness: internal/tools/hq_change_description.go | r.Message += " Its Preview builds only when the person accepts it in Mate." → r.Message += ""
		// witness: internal/tools/hq_change_description.go | if current.Next == nil || current.Next.Accepts() || current.Next.Waits(hq.NextWaitCore) { → if current != nil {
		// witness: internal/tools/hq_change_description.go | current.Next.Accepts() || current.Next.Waits(hq.NextWaitCore) → current.Next.Accepts()
		{name: "ready while HQ still judges it", answer: readyDraft, servers: servers, next: &hq.ChangeNext{Move: hq.NextWaitCore}, notWanted: "Nobody is asked", wantDraft: []string{draftURL}, wantMessage: "Its Preview builds only when the person accepts it", wantTurnEnd: true},
		{name: "ready while HQ asks nobody to accept it", answer: readyDraft, servers: servers, next: &hq.ChangeNext{Move: "wait-mate"}, notWanted: "only when the person accepts it", wantDraft: []string{draftURL}, wantMessage: "Nobody is asked to accept it yet (next: nobody until this Mate is updated or connected again)", wantTurnEnd: true},
		{name: "ready", answer: readyDraft, servers: servers, notWanted: "own tests", wantDraft: []string{draftURL}, wantMessage: "Its Preview builds only when the person accepts it", wantTurnEnd: true},
		// witness: internal/tools/hq_change_description.go | 		if r.testedAfterAccept { → 		if false {
		{name: "ready, on GitHub", answer: readyDraft, servers: servers, onGitHub: true, wantDraft: []string{draftURL}, wantMessage: "tell the person they have not run yet", wantTurnEnd: true},
		// witness: internal/tools/hq_change_description.go | in place of the three parts your instructions name → beside the three parts your instructions name
		{name: "ready, the Draft the code was brought in on", answer: readyDraft, servers: servers, born: &workflow.BirthDraft{Number: 7}, wantDraft: []string{draftURL}, wantMessage: "in place of the three parts your instructions name, in natural words of their language, with \"Draft\" and \"main\" kept as they are, and with no list, heading, setting or build in it:\n\n> Done, it runs in Draft #7. Your code is on main as it was.", wantTurnEnd: true},
		// witness: internal/tools/hq_change_description.go | if len(r.DraftURLs) == 0 { → if len(r.DraftURLs) != 0 {
		{name: "ready, brought in, its server not read", answer: readyDraft, born: &workflow.BirthDraft{Number: 7}, wantMessage: "that you can send on.\n\nIts server did not read as running just now", wantTurnEnd: true},
		{name: "ready, brought in, a part without a page", answer: readyDraft, born: &workflow.BirthDraft{Number: 7, Pageless: true}, wantMessage: "Once it is on main, it runs from there.\n\nAdd at most one sentence", wantTurnEnd: true},
		// witness: internal/tools/hq_change_description.go | so write its address only when the person asks for it, as work in progress%s. → so never write its address%s.
		{name: "ready, its address asked for", answer: readyDraft, servers: servers, wantDraft: []string{draftURL}, wantMessage: "write its address only when the person asks for it, as work in progress that anyone with the link can open, until its Preview passes.", wantTurnEnd: true},
		// witness: internal/tools/hq_change_description.go | which only people with access to the project open → which anyone opens
		{name: "ready without a running draft", answer: readyDraft, servers: []topology.DevServerState{{URL: draftURL, Status: "stopped"}}, wantMessage: "give its card, which only people with access to the project open", wantTurnEnd: true},
		{name: "another copy has work", answer: readyDraft, dirtyCopy: true, servers: servers},
		{name: "working", answer: workingDraft, wantDescribe: true},
		{name: "waiting while offline", answer: waitingDraft, wantTurnEnd: true},
		// witness: internal/tools/hq_change_description.go | "%s. Its Preview build was %s at this read. Mate shows its outcome. End your turn." → "%s. Its Preview build is %s at this read. Mate shows its outcome. End your turn."
		{name: "observed pending at this read", answer: waitingDraft, build: &active, wantBuild: hq.PreviewBuildBuilding, wantMessage: "was building at this read", wantTurnEnd: true},
		{name: "same attempt passed", answer: waitingDraft, build: &active, heard: &accepted, wantBuild: hq.PreviewBuildPassed, wantMessage: "Preview build result is passed", wantLabels: []string{"accepted version 1"}, wantTurnEnd: true},
		{name: "previous attempt passed", answer: waitingDraft, build: &active, heard: &hq.MateChange{PreviewBuild: &superseded, Repos: []hq.ChangeRepo{{Repo: "code", Head: &headPtr}}}, wantBuild: hq.PreviewBuildBuilding, wantTurnEnd: true},
		{name: "this revision merged while answering", heard: &merged, wantMessage: "merged into main", wantTurnEnd: true},
		{name: "another revision merged", heard: &hq.MateChange{State: hq.ChangeMerged, Repos: []hq.ChangeRepo{{Repo: "code", Head: &headPtr, LandedHead: &olderHead}}}, wantMessage: "Check the revision's current standing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var change *hq.Change
			var edit *workflow.EditChange
			if tc.answer != "" {
				if err := json.Unmarshal([]byte(tc.answer), &change); err != nil {
					t.Fatal(err)
				}
				change.PreviewBuild = tc.build
				if tc.next != nil {
					change.Next = tc.next
				}
				for i := range change.Repos {
					if tc.unrelated && change.Repos[i].Repo == "code" {
						change.Repos[i].Mergeability = hq.MergeUnrelated
					}
				}
				edit = editChange(change, "code", nil)
			}
			ref := &topology.BranchRef{Head: head, Published: true}
			copies := []workflow.EditCopy{{Name: "pool-1", Ref: ref}}
			if tc.dirtyCopy {
				copies = append(copies, workflow.EditCopy{Name: "pool-2", Ref: ref, Dirty: true})
			}
			step := workflow.PlanEdit(copies, edit, true)
			got := changeDescriptionResult{PullRequest: 7, Described: true, testedAfterAccept: tc.onGitHub}
			got.handover("code", head, step, change, tc.heard, tc.born, func() []topology.DevServerState { return tc.servers })
			if got.PreviewBuildState != tc.wantBuild || !strings.Contains(got.Message, tc.wantMessage) {
				t.Errorf("build state %q and message %q, want state %q and message containing %q", got.PreviewBuildState, got.Message, tc.wantBuild, tc.wantMessage)
			}
			if tc.notWanted != "" && strings.Contains(got.Message, tc.notWanted) {
				t.Errorf("message %q says %q", got.Message, tc.notWanted)
			}
			if tc.wantLabels != nil && !slices.Equal(got.Labels, tc.wantLabels) {
				t.Errorf("labels = %v, want %v", got.Labels, tc.wantLabels)
			}
			if !slices.Equal(got.DraftURLs, tc.wantDraft) {
				t.Errorf("draftUrls = %v, want %v", got.DraftURLs, tc.wantDraft)
			}
			if tc.answer == "" {
				if got.Revision != nil {
					t.Errorf("revision = %+v with no change HQ answered", got.Revision)
				}
			} else if got.Revision == nil || got.Revision.Text == "" || got.Revision.Text != change.Revision.Text || !maps.Equal(got.Revision.Heads, change.Revision.Heads) {
				t.Errorf("revision = %+v, want HQ's answered %+v", got.Revision, change.Revision)
			}
			if strings.Contains(got.Message, "Accept") || strings.Contains(got.Message, "Merge") {
				t.Errorf("handover narrates a person’s action: %q", got.Message)
			}
			if strings.Contains(got.Message, draftURL) {
				t.Errorf("handover = %q writes the Draft's address, which Mate shows", got.Message)
			}
			if strings.Contains(got.Message, "End your turn") != tc.wantTurnEnd {
				t.Errorf("handover = %q, want end of turn: %v", got.Message, tc.wantTurnEnd)
			}
			if strings.Contains(got.Message, "is not handed over: verify") != tc.wantDescribe {
				t.Errorf("handover = %q, want describe step: %v", got.Message, tc.wantDescribe)
			}
			t.Logf("%s: %s", step.Action, got.Message)
		})
	}
}

// witness: internal/tools/hq_change.go | return changeName(number, standing, settled || hq.RecipeChange(repos)) → return changeName(number, standing, settled)
func TestMateChangeName_HCRecipeName_ARecipeChangeIsAChange(t *testing.T) {
	t.Parallel()
	standing := hq.ChangeStanding{}
	for _, row := range []struct {
		repo, want string
	}{
		{hq.RecipeRepo, "change #13"},
		{"app", "draft #13"},
	} {
		got := mateChangeName(hq.MateChange{Number: 13, State: hq.ChangeOpen, Standing: standing, Repos: []hq.ChangeRepo{{Repo: row.repo}}})
		if got != row.want {
			t.Errorf("%s: named %q, want %q", row.repo, got, row.want)
		}
	}
	var opened hq.OpenedChange
	if err := json.Unmarshal([]byte(hqtest.Change(t, "open.recipe")), &opened); err != nil {
		t.Fatal(err)
	}
	if got := openedChangeName(changeTarget{Repo: hq.RecipeRepo}, opened, nil); got != "change #11" {
		t.Errorf("a recipe change HQ just opened: named %q, want change #11", got)
	}
	var code hq.OpenedChange
	if err := json.Unmarshal([]byte(hqtest.Change(t, "open")), &code); err != nil {
		t.Fatal(err)
	}
	if got := openedChangeName(changeTarget{Repo: "code"}, code, nil); got != "draft #8" {
		t.Errorf("a code change HQ just opened: named %q, want draft #8", got)
	}
}

// joinedDraftState is a Mate whose one open change is a code Draft on
// mate/p1/4 that the recipe repository joined to carry its new part's tier
// entries.
func joinedDraftState() hq.MateState {
	app := "app1"
	return hq.NewMateState(hq.MateFacts{ProjectID: "p1", AppID: &app, Changes: []hq.MateChange{{
		Number: 4, State: hq.ChangeOpen, Branch: "mate/p1/4",
		Repos: []hq.ChangeRepo{{Repo: "app"}, {Repo: hq.RecipeRepo}},
	}}})
}

// witness: internal/hq/self.go | return len(repos) == 1 && repos[0].Repo == RecipeRepo → return len(repos) > 0 && repos[len(repos)-1].Repo == RecipeRepo
// witness: internal/tools/hq_change_description.go | !newest.Recipe() || → !newest.Touches(hq.RecipeRepo) ||
// witness: internal/tools/hq_change_open.go | setup.State != hq.ChangeOpen || !setup.Recipe() { → setup.State != hq.ChangeOpen {
func TestRecipeChange_HCJoinedDraft_ADraftTheRecipeJoinedIsNoSetupChange(t *testing.T) {
	t.Parallel()
	state := joinedDraftState()
	changes, err := state.Changes(hq.RecipeRepo)
	if err != nil || len(changes) != 1 {
		t.Fatalf("the joined Draft does not touch the recipe repository: %v %+v", err, changes)
	}
	if got := mateChangeName(changes[0]); got != "draft #4" {
		t.Errorf("a Draft the recipe repository joined is named %q, want draft #4", got)
	}
	read := hq.HeardState(state)
	if got := describedSetupChange(read, "mate/p1/4"); got != nil {
		t.Errorf("a describe of the Draft's branch is answered as setup change #%d", got.Number)
	}
	if got := openSetupChangeOn(read, "mate/p1/4"); got != nil {
		t.Errorf("the Draft's branch is held by setup change #%d", got.Number)
	}
}

const describedWords = "## What it does\n\nShows how many todos are still open, above the list.\n\n" +
	"## How I checked it\n\nOpened the stage and counted."

// describe is zerops_workflow action="describe-change" in the lab.
func (l *hqLab) describe(service, words string) (text string, isError bool) {
	l.t.Helper()
	return l.describeTitled(service, "", words)
}

// describeTitled is describe-change with a title for the change.
func (l *hqLab) describeTitled(service, title, words string) (text string, isError bool) {
	l.t.Helper()
	res, typed, err := handleDescribeChange(context.Background(), l.hq.client(), ops.LeaseDeps{SSH: l.ssh, StateDir: l.stateDir, GitRelay: l.gitRelay}, l.rt, serverWork{}, WorkflowInput{Service: service, Title: title, Description: words})
	if err != nil {
		l.t.Fatalf("handleDescribeChange: %v", err)
	}
	if typed != nil {
		l.t.Error("a handler's typed output must stay nil — machine state rides in the text")
	}
	return resultText(l.t, res), res.IsError
}

// describeOn is describe-change naming the change by its branch, with
// describedWords.
func (l *hqLab) describeOn(branch string) (text string, isError bool) {
	l.t.Helper()
	res, typed, err := handleDescribeChange(context.Background(), l.hq.client(), ops.LeaseDeps{SSH: l.ssh, StateDir: l.stateDir, GitRelay: l.gitRelay}, l.rt, serverWork{}, WorkflowInput{Branch: branch, Description: describedWords})
	if err != nil {
		l.t.Fatalf("handleDescribeChange: %v", err)
	}
	if typed != nil {
		l.t.Error("a handler's typed output must stay nil — machine state rides in the text")
	}
	return resultText(l.t, res), res.IsError
}

// openedLab is a lab whose pair's work is up as change #1, open, and in the
// ledger as a describe that found it leaves it.
func openedLab(t *testing.T) *hqLab {
	t.Helper()
	lab := newHQLab(t)
	lab.wire()
	lab.write(map[string]string{"index.js": "the app\n"})
	lab.openRecorded()
	return lab
}

func TestDescribeChange(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// lab builds the state the words meet.
		lab      func(t *testing.T) *hqLab
		service  string
		title    string
		wantBody string
		// wantTitle is change #1's title after, "" for the one it opened with.
		wantTitle string
		wantKept  *workflow.ChangeDescription
		wantText  []string
		// wantChange is the change the ledger keeps after, 0 for none.
		wantChange int
	}{
		{
			name: "the open change takes the words at once", lab: openedLab,
			wantBody: describedWords, wantChange: 1,
			wantText: []string{`"described":true`, `"pullRequest":1`, "/changes/app-1/1"},
		},
		{
			name: "the stage half names the pair too", lab: openedLab, service: "appstage",
			wantBody: describedWords, wantChange: 1, wantText: []string{`"described":true`},
		},
		{
			name: "the words name this repository's change by a title of their own", lab: openedLab,
			title: "  Count the open todos above the list  ", wantTitle: "Count the open todos above the list",
			wantBody: describedWords, wantChange: 1, wantText: []string{`"described":true`},
		},
		{
			// Words describe the work a change carries; a change opened later carries
			// whatever the pair holds then, so nothing is kept for it.
			name: "no change yet: nothing to describe until one is open",
			lab: func(t *testing.T) *hqLab {
				t.Helper()
				lab := newHQLab(t)
				lab.wire()
				lab.git("checkout", "-q", "-b", "count-todos")
				return lab
			},
			wantText: []string{`"described":false`, "This Mate has no work open", "Describe its draft once it holds the work"},
		},
		{
			name: "an open change missing from the record is found and described",
			lab: func(t *testing.T) *hqLab {
				t.Helper()
				lab := openedLab(t)
				lab.forget(1)
				return lab
			},
			wantBody: describedWords, wantChange: 1, wantText: []string{`"described":true`, `"pullRequest":1`},
		},
		{
			name: "the change merged before the words reached it",
			lab: func(t *testing.T) *hqLab {
				t.Helper()
				lab := openedLab(t)
				lab.hq.merge()
				lab.snapshotMate(t.Context())
				return lab
			},
			wantText: []string{`"described":false`, "#1 is merged", "not written"},
		},
		{
			name: "the change was closed without merging",
			lab: func(t *testing.T) *hqLab {
				t.Helper()
				lab := openedLab(t)
				lab.hq.close(1)
				lab.snapshotMate(t.Context())
				return lab
			},
			wantText: []string{`"described":false`, "closed without merging", "not written"},
		},
		{
			name: "HQ answers the state but not the write: the words stay kept for that change",
			lab: func(t *testing.T) *hqLab {
				t.Helper()
				lab := openedLab(t)
				lab.hq.answerWith(http.StatusServiceUnavailable, "unavailable", 1000, nil)
				return lab
			},
			wantKept: &workflow.ChangeDescription{Text: describedWords, Change: 1, Try: &[]hq.TryItem{}}, wantChange: 1,
			wantText: []string{`"described":false`, `"kept":true`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := tt.lab(t)
			text, isError := lab.describeTitled(tt.service, tt.title, "\n"+describedWords+"\n\n")
			if isError {
				t.Fatalf("want an answer, got an error:\n%s", text)
			}
			for _, want := range tt.wantText {
				if !strings.Contains(text, want) {
					t.Errorf("the answer misses %q:\n%s", want, text)
				}
			}
			if change := lab.hq.change(1); change != nil && change.Body != tt.wantBody {
				t.Errorf("change #1's body = %q, want %q", change.Body, tt.wantBody)
			}
			if change := lab.hq.change(1); change != nil && tt.wantTitle != "" && change.Title != tt.wantTitle {
				t.Errorf("change #1's title = %q, want %q", change.Title, tt.wantTitle)
			}
			if strings.Contains(text, `"kept":true`) != (tt.wantKept != nil) {
				t.Errorf("the answer says kept=%v, want %v:\n%s", tt.wantKept == nil, tt.wantKept != nil, text)
			}
			ledger := lab.ledger()
			var got *workflow.ChangeDescription
			if len(ledger) == 1 {
				got = ledger[0].Description
			}
			var want *workflow.ChangeDescription
			if tt.wantKept != nil {
				// The words are kept for the commit they describe: the checkout's head.
				kept := *tt.wantKept
				kept.Heads = map[string]string{"appdev": lab.git("rev-parse", "HEAD")}
				want = &kept
			}
			if (got == nil) != (want == nil) || got != nil && !reflect.DeepEqual(got, want) {
				t.Errorf("kept = %+v, want %+v", got, want)
			}
			switch {
			case tt.wantChange == 0 && len(ledger) != 0:
				t.Errorf("the ledger keeps %+v, want no change", ledger)
			case tt.wantChange != 0 && (len(ledger) != 1 || ledger[0].Number != tt.wantChange):
				t.Errorf("the ledger keeps %+v, want change #%d", ledger, tt.wantChange)
			}
			if lab.hq.change(2) != nil {
				t.Errorf("describing a change opened one; it must never open one")
			}
		})
	}
}

// TestDescribeChange_Refusals: every refusal is said before HQ is asked
// anything, and keeps nothing.
func TestDescribeChange_Refusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		notEnrolled bool
		pairs       []string
		plainPair   string
		service     string
		title       string
		description string
		wantText    []string
	}{
		{name: "a Mate not enrolled with an HQ", notEnrolled: true, pairs: []string{"appdev"}, description: describedWords,
			wantText: []string{"PREREQUISITE_MISSING", "not linked"}},
		{name: "a NUL no description keeps", pairs: []string{"appdev"}, description: "words\x00more", wantText: []string{"INVALID_PARAMETER", "NUL"}},
		{name: "a title longer than HQ keeps", pairs: []string{"appdev"}, title: strings.Repeat("ä", changeTitleRunes+1), description: describedWords,
			wantText: []string{"INVALID_PARAMETER", "title", "120"}},
		{name: "a title of more than one line", pairs: []string{"appdev"}, title: "Count the todos\nand more", description: describedWords,
			wantText: []string{"INVALID_PARAMETER", "title", "one line"}},
		{name: "a title holding a NUL", pairs: []string{"appdev"}, title: "Count\x00", description: describedWords,
			wantText: []string{"INVALID_PARAMETER", "title", "NUL"}},
		{name: "more than a page", pairs: []string{"appdev"}, description: strings.Repeat("a", changeDescriptionMaxRunes+1),
			wantText: []string{"INVALID_PARAMETER", "20000"}},
		{name: "two pairs and no service", pairs: []string{"appdev", "apidev"}, description: describedWords,
			wantText: []string{"SERVICE_REQUIRED", `service=\"apidev\"`, `service=\"appdev\"`}},
		{name: "a service that is no pair", pairs: []string{"appdev"}, service: "db", description: describedWords,
			wantText: []string{"SERVICE_NOT_FOUND", `\"db\"`}},
		{name: "a pair with no repository in HQ", pairs: []string{"appdev"}, plainPair: "webdev", service: "webdev",
			description: describedWords, wantText: []string{"PREREQUISITE_MISSING", "webdev"}},
		{name: "no pair with a repository at all", plainPair: "webdev", description: describedWords,
			wantText: []string{"PREREQUISITE_MISSING", "no change to describe"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeHQ(t)
			link := fake.link(t)
			if tt.notEnrolled {
				link = &runtime.HQLink{}
			}
			stateDir := t.TempDir()
			for _, dev := range tt.pairs {
				if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
					Hostname: dev, Mode: topology.PlanModeStandard, Stages: []topology.StageRef{{Hostname: strings.TrimSuffix(dev, "dev") + "stage"}},
					BootstrapSession: "test", BootstrappedAt: "2026-10-02", GitPushState: topology.GitPushConfigured,
					HQ: &workflow.HQRepoRef{AppID: labApp, Repo: dev},
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tt.plainPair != "" {
				if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
					Hostname: tt.plainPair, Mode: topology.PlanModeStandard, Stages: []topology.StageRef{{Hostname: "webstage"}},
					BootstrapSession: "test", BootstrappedAt: "2026-10-02",
				}); err != nil {
					t.Fatal(err)
				}
			}

			res, _, err := handleDescribeChange(context.Background(), fake.client(), ops.LeaseDeps{StateDir: stateDir}, runtime.Info{HQ: link}, serverWork{},
				WorkflowInput{Service: tt.service, Title: tt.title, Description: tt.description})
			if err != nil {
				t.Fatalf("handleDescribeChange: %v", err)
			}
			text := resultText(t, res)
			if !res.IsError {
				t.Fatalf("want a refusal, got:\n%s", text)
			}
			for _, want := range tt.wantText {
				if !strings.Contains(text, want) {
					t.Errorf("the refusal misses %q:\n%s", want, text)
				}
			}
			if len(fake.calls) != 0 {
				t.Errorf("a refusal asked HQ %v; it must ask nothing", fake.calls)
			}
			kept, err := workflow.ListHQChanges(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range kept {
				if c.Description != nil {
					t.Errorf("change #%d of %v keeps %+v after a refusal", c.Number, c.Repos, c.Description)
				}
			}
		})
	}
}

// TestDescribeChange_MissingPictureNamesWhatIsKept: a refusal for a picture
// this Mate does not keep says which it does keep — the newest by id, the
// runs of them in one — and how long one is kept, so the Mate picks a kept
// one or retakes the screenshot instead of guessing.
func TestDescribeChange_MissingPictureNamesWhatIsKept(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		takes    int
		named    []string // ids the description shows
		wantText []string
	}{
		{name: "a run of kept pictures", takes: 3, named: []string{"shot-2", "shot-9"},
			wantText: []string{"shot-9", "keeps shot-1 to shot-3", "7 days", "zerops_browser screenshot=true"}},
		{name: "one kept picture", takes: 1, named: []string{"shot-4"},
			wantText: []string{"shot-4", "keeps shot-1,", "7 days"}},
		{name: "no kept picture", named: []string{"shot-7"},
			wantText: []string{"INVALID_PARAMETER", "shot-7", "keeps no picture", "zerops_browser"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := openedLab(t)
			for i := range tt.takes {
				keptScreenshot(t, lab.stateDir, fmt.Appendf(nil, "\x89PNG-%d", i), 800, 600)
			}
			var words strings.Builder
			for _, id := range tt.named {
				words.WriteString("![a page](" + id + ")\n")
			}
			text, isError := lab.describe("", words.String())
			if !isError {
				t.Fatalf("want a refusal, got:\n%s", text)
			}
			for _, want := range tt.wantText {
				if !strings.Contains(text, want) {
					t.Errorf("the refusal misses %q:\n%s", want, text)
				}
			}
		})
	}
}

// TestKeptPicturesWords: the kept ids read as runs, oldest first, and a long
// list keeps its newest runs.
func TestKeptPicturesWords(t *testing.T) {
	t.Parallel()
	many := []string{}
	for i := 1; i <= 40; i += 2 {
		many = append(many, fmt.Sprintf("shot-%d", i))
	}
	tests := []struct {
		ids  []string
		want string
	}{
		{nil, ""},
		{[]string{"shot-5"}, "shot-5"},
		{[]string{"shot-4", "shot-5"}, "shot-4, shot-5"},
		{[]string{"shot-4", "shot-50", "shot-51", "shot-52", "shot-69"}, "shot-4, shot-50 to shot-52, shot-69"},
		{many, "12 older pictures, shot-25, shot-27, shot-29, shot-31, shot-33, shot-35, shot-37, shot-39"},
		{many[:9], "1 older picture, shot-3, shot-5, shot-7, shot-9, shot-11, shot-13, shot-15, shot-17"},
	}
	for _, tt := range tests {
		if got := keptPicturesWords(tt.ids); got != tt.want {
			t.Errorf("keptPicturesWords(%v) = %q, want %q", tt.ids, got, tt.want)
		}
	}
}

// keptScreenshot keeps a picture the way zerops_browser does, and returns its
// id.
func keptScreenshot(t *testing.T, stateDir string, png []byte, width, height int) string {
	t.Helper()
	pic, err := workflow.KeepPicture(stateDir, png, width, height)
	if err != nil {
		t.Fatalf("KeepPicture: %v", err)
	}
	return pic.ID
}

// TestDescribeChange_Pictures: a picture the description names goes onto the
// change as its attachment — once per change, however often the change is
// described — and into the published body as an <img> whose width and height
// say its shape at the width the review shows it, at HQ's address. A picture
// HQ will not keep publishes nothing: never a body with a broken picture.
func TestDescribeChange_Pictures(t *testing.T) {
	t.Parallel()
	t.Run("attached once, published as an img with its size", func(t *testing.T) {
		t.Parallel()
		lab := openedLab(t)
		id := keptScreenshot(t, lab.stateDir, []byte("\x89PNG\r\n\x1a\n-a-screenshot"), 1280, 720)
		words := "## How I checked it\n\n![The count reads \"3 open\" & more](" + id + ")\n"
		for range 2 {
			if text, isError := lab.describe("", words); isError || !strings.Contains(text, `"described":true`) {
				t.Fatalf("not described:\n%s", text)
			}
		}
		if len(lab.hq.attachments) != 1 {
			t.Fatalf("attached %d times, want once per change", len(lab.hq.attachments))
		}
		want := `<img alt="The count reads &#34;3 open&#34; &amp; more" width="720" height="405" src="` +
			lab.hq.url + `/api/apps/app-1/changes/1/attachments/att-1">`
		if body := lab.hq.change(1).Body; !strings.Contains(body, want) || strings.Contains(body, "]("+id+")") {
			t.Errorf("published body = %q, want the picture as %s", body, want)
		}
	})

	t.Run("a picture HQ will not keep publishes nothing and drops the words", func(t *testing.T) {
		t.Parallel()
		lab := openedLab(t)
		id := keptScreenshot(t, lab.stateDir, []byte("not a png at all"), 800, 600)
		words := "![The count](" + id + ")"
		text, isError := lab.describe("", words)
		for _, want := range []string{"PREREQUISITE_MISSING", "Nothing was written onto draft #1", "not_raster", "dropped", "without that picture"} {
			if !isError || !strings.Contains(text, want) {
				t.Errorf("want a refusal saying %q, got:\n%s", want, text)
			}
		}
		if strings.Contains(text, "goes onto") {
			t.Errorf("HQ refuses that picture every time, yet the refusal promises the words go on:\n%s", text)
		}
		if body := lab.hq.change(1).Body; body != "" {
			t.Errorf("a body went onto the change with its picture refused: %q", body)
		}
		if kept := lab.kept(1); kept == nil || kept.Description != nil {
			t.Errorf("kept = %+v, want change #1 with the words dropped: they could never go on", kept)
		}
	})
}

// draftCheckout answers a Draft checkout's head read: clean or dirty, on
// branch feature at head (hqtest.PreviewHead when empty).
type draftCheckout struct {
	head  string
	dirty bool
}

func (c draftCheckout) checkout(command string) ([]byte, error) {
	if !strings.Contains(command, "checkout-head:") {
		return nil, fmt.Errorf("unexpected checkout command %s", command)
	}
	status := "clean"
	if c.dirty {
		status = "dirty"
	}
	return []byte("checkout-head:" + cmp.Or(c.head, hqtest.PreviewHead) + "\ncheckout-branch:feature\ncheckout-" + status), nil
}

// stateAnswerHQ is an HQ whose answer to the Mate's state read the test
// sets.
type stateAnswerHQ struct {
	mu   sync.Mutex
	mate string
	// refused is the part of the state HQ does not answer.
	refused hq.MatePart
}

func (h *stateAnswerHQ) set(mate string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.mate = mate
}

func (h *stateAnswerHQ) Do(req *http.Request) (*http.Response, error) {
	h.mu.Lock()
	mate, refused := h.mate, h.refused
	h.mu.Unlock()
	if refused != "" && strings.Contains(req.URL.RawQuery, string(refused)) {
		return nil, errors.New("HQ did not answer")
	}
	return hqtest.StateHQ(mate, nil).Do(req)
}

// writeDraftState makes d a Mate whose HQ answers one open change, #7 on
// branch feature of repository code, and records its dev pair apidev.
func writeDraftState(t *testing.T, d *devGitDeps) {
	t.Helper()
	const repo = "code"
	d.rt.MateEnabled = true
	d.rt.HQ.StatePath = filepath.Join(d.stateDir, "mate-state.json")
	answer, ok := d.rt.HQ.HTTP.(*stateAnswerHQ)
	if !ok {
		answer = &stateAnswerHQ{}
		d.rt.HQ.HTTP = answer
	}
	answer.set(hqtest.DraftState(repo))
	meta := &workflow.ServiceMeta{Hostname: "apidev", PrimarySetupName: "dev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: repo}}
	if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
		t.Fatal(err)
	}
}

// witness: internal/tools/workflow.go | input.Action != actionDescribeChange → input.Action != changeVerbDescribe
// witness: internal/tools/hq_change_description.go | input.ExpectedHead != "" && !topology.NamesCommit(workcopy.head, input.ExpectedHead) → false
// witness: internal/tools/hq_change_description.go | input.ExpectedHead != "" && !topology.IsCommitRef(input.ExpectedHead) → input.ExpectedHead != "" && !topology.IsCommitID(input.ExpectedHead)
func TestDescribeChange_HCRepairHead_DescribesOnlyTheRequestedPushedRepair(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, action, expected, code string
	}{
		{name: "pushed repair", expected: hqtest.PreviewHead},
		{name: "moved", expected: hqtest.PreviewMain, code: platform.ErrPrerequisiteMissing},
		{name: "abbreviated as git prints it", expected: hqtest.PreviewHead[:7]},
		{name: "not a commit", expected: "HEAD~1", code: platform.ErrInvalidParameter},
		{name: "another action", action: "list", expected: hqtest.PreviewHead, code: platform.ErrInvalidParameter},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			writeDraftState(t, &d)
			checkout := draftCheckout{}
			branch := "feature"
			d.ssh = &leaseStubSSH{fn: func(command string) ([]byte, error) {
				out, err := checkout.checkout(command)
				return []byte(strings.Replace(string(out), "checkout-branch:feature", "checkout-branch:"+branch, 1)), err
			}}
			const description = "Resolves the main merge conflicts and preserves the item count."
			var edit hq.ChangeEdit
			ready := strings.TrimSuffix(recordedOpenChange(t, "draft.ready"), "}") +
				`,"acceptedVersion":{"number":1,"repos":[{"repo":"code","head":"` + hqtest.PreviewMain + `"}]}}`
			d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
				if tt.code != "" {
					t.Errorf("refused repair sent %s to HQ", req.Method)
					return nil, errors.New("unexpected call to HQ")
				}
				switch req.Method + " " + req.URL.Path {
				case "PATCH /api/mate/changes/7":
					if err := json.NewDecoder(req.Body).Decode(&edit); err != nil {
						return nil, fmt.Errorf("decode repair description: %w", err)
					}
					// The dev service can switch to other work once HQ has saved the words.
					branch = "next-work"
					return previewTestAnswer(hqtest.Change(t, "edit.handover")), nil
				case "GET /api/mate/changes":
					return previewTestAnswer(`{"change":` + ready + `}`), nil
				default:
					return nil, fmt.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				}
			})
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			engine := workflow.NewEngine(d.stateDir, workflow.EnvContainer, nil)
			RegisterWorkflow(srv, d.client, d.httpClient, d.rt.ProjectID, nil, engine, nil, d.stateDir, "zcp", nil, d.ssh, d.rt, "")
			action := cmp.Or(tt.action, "describe-change")
			result := callTool(t, srv, "zerops_workflow", map[string]any{
				"action": action, "service": "apidev", "branch": "feature", "description": description, "expectedHead": tt.expected, "handover": true,
			})
			body := getTextContent(t, result)
			if tt.code != "" {
				var wire ErrorWire
				if err := json.Unmarshal([]byte(body), &wire); err != nil || !result.IsError || wire.Code != tt.code {
					t.Errorf("refusal = %s, want %s", body, tt.code)
				}
				if _, kept, err := workflow.ReadHQChange(d.stateDir, "app", 7); err != nil || kept {
					t.Errorf("kept a refused description: %t, %v", kept, err)
				}
				t.Logf("%s with %q returned %s", action, tt.expected, wire.Code)
				return
			}
			var answer changeDescriptionResult
			if err := json.Unmarshal([]byte(body), &answer); err != nil || result.IsError || !answer.Described ||
				answer.PullRequest != 7 || edit.ExpectedHeads["code"] != hqtest.PreviewHead || edit.Body == nil || *edit.Body != description || edit.Title != nil {
				t.Fatalf("describe = %s, edit = %+v, want Draft #7 described for the pushed repair", body, edit)
			}
			t.Logf("%s described Draft #%d for %v with standing %v", action, answer.PullRequest, edit.ExpectedHeads, answer.Labels)
		})
	}
}

// recordedOpenChange is change #7 as HQ answered the Mate's read of its open
// change on branch feature, with HQ's recorded standing standing.
func recordedOpenChange(t *testing.T, standing string) string {
	t.Helper()
	var answer struct {
		Change map[string]json.RawMessage `json:"change"`
	}
	if err := json.Unmarshal([]byte(hqtest.Change(t, "branch.open")), &answer); err != nil {
		t.Fatal(err)
	}
	answer.Change["standing"] = json.RawMessage(hqtest.Standing(t, standing))
	if standing != "draft.working" {
		answer.Change["next"] = json.RawMessage("null") // the recorded one is the working Draft's
	}
	data, err := json.Marshal(answer.Change)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// witness: internal/tools/hq_change_description.go | newest, err := read.ChangeOn("", branch) → newest, err := read.ChangeOn(hq.RecipeRepo, branch)
// witness: internal/tools/hq_change_description.go | (newest.State != hq.ChangeOpen && newest.State != hq.ChangeMerged) → newest.State == ""
// witness: internal/tools/hq_change_open.go | return hqc.ReadMate(hq.MatePartChanges) }, openSetupChangeOn); aimed { → return hqc.ReadMate(hq.MatePartChanges) }, describedSetupChange); aimed {
// witness: internal/tools/hq_change_description.go | return setupHandoverAnswer(input.Service, nil), true → return nil, false
// witness: internal/tools/hq_change_description.go | return err == nil && meta == nil → return err == nil || meta == nil
// witness: internal/tools/hq_change_description.go | if named != "" || !namesSetupRepository(stateDir, input.Service) { → if !namesSetupRepository(stateDir, input.Service) {
// witness: internal/tools/hq_change_open.go | if setup := setupChangeHolding(refused.Reason, state, branch); setup != nil { → if setup := setupChangeHolding(refused.Reason, state, branch); false && setup != nil {
// witness: internal/tools/hq_change_open.go | if err != nil || setup == nil || setup.State != hq.ChangeOpen || !setup.Recipe() { → if err != nil || setup == nil || !setup.Recipe() {
// witness: internal/tools/hq_change_open.go | if reason != reasonBranchInOtherRepo { → if false {
func TestHandover_HCSetupHandover_ASetupChangeTakesNoHandover(t *testing.T) {
	t.Parallel()
	change := func(number int, repo, branch, state string) string {
		return fmt.Sprintf(`{"number":%d,"repos":[{"repo":%q,"head":%q}],"branch":%q,"state":%q}`, number, repo, hqtest.PreviewHead, branch, state)
	}
	const open, describe = "open-change", actionDescribeChange
	inOtherRepo := `{"code":"conflict","reason":"branch_in_other_repo"}`
	for _, tc := range []struct {
		name, action, pair, service, branch, words string
		// checkout is the branch the dev checkout holds, "other" for none given.
		checkout string
		// more are further pairs of other repositories, hostname → repo.
		more    map[string]string
		changes []string
		// opened is HQ's answer to the open: its status and body; 0 for an
		// open HQ is never asked.
		status   int
		opened   string
		handover bool
		// wantCode is the refusal that stands, "" for any.
		wantCode string
	}{
		{name: "describe: the merged setup change's branch", action: describe, branch: "setup/cache-noeviction",
			changes: []string{change(35, hq.RecipeRepo, "setup/cache-noeviction", "merged")}, handover: true},
		{name: "describe: the open setup change's branch", action: describe, branch: "setup/lean",
			changes: []string{change(36, hq.RecipeRepo, "setup/lean", "open")}, handover: true},
		{name: "describe: the setup repository itself", action: describe, service: hq.RecipeRepo,
			changes: []string{change(36, hq.RecipeRepo, "setup/lean", "open")}, handover: true},
		{name: "describe: the setup repository with no setup change open", action: describe, service: hq.RecipeRepo,
			changes: []string{change(35, hq.RecipeRepo, "setup/cache-noeviction", "merged")}, handover: true},
		{name: "describe: a Draft on a branch a closed setup change once used", action: describe, branch: "feature",
			changes: []string{change(3, hq.RecipeRepo, "feature", "closed"), change(7, "code", "feature", "open")}},
		{name: "describe: a Draft on a branch a merged setup change once used", action: describe, branch: "feature",
			changes: []string{change(3, hq.RecipeRepo, "feature", "merged"), change(7, "code", "feature", "open")}},
		{name: "describe: a closed setup change's branch", action: describe, branch: "setup/dropped",
			changes: []string{change(4, hq.RecipeRepo, "setup/dropped", "closed")}},
		{name: "describe: a pair named after the setup repository", action: describe, pair: hq.RecipeRepo, service: hq.RecipeRepo, checkout: "main",
			changes: []string{change(36, hq.RecipeRepo, "setup/lean", "open")}},
		{name: "open: a code branch a merged setup change once used reaches HQ", action: open, branch: "fix-cache",
			changes: []string{change(12, hq.RecipeRepo, "fix-cache", "merged")}, status: http.StatusOK, opened: hqtest.Change(t, "open")},
		{name: "open: HQ refuses the open setup change's branch", action: open, branch: "setup/lean",
			changes: []string{change(36, hq.RecipeRepo, "setup/lean", "open")}, status: http.StatusConflict, opened: inOtherRepo, handover: true},
		{name: "open: HQ refuses a branch only a merged setup change of this Mate used", action: open, branch: "fix-cache",
			changes: []string{change(12, hq.RecipeRepo, "fix-cache", "merged")}, status: http.StatusConflict, opened: inOtherRepo},
		{name: "open: HQ refuses the branch as taken in its own repository", action: open, branch: "setup/lean",
			changes: []string{change(36, hq.RecipeRepo, "setup/lean", "open")}, status: http.StatusConflict, opened: `{"code":"conflict","reason":"branch_taken"}`},
		{name: "open: two repositories and no service on a branch a merged setup change once used", action: open, branch: "fix-cache",
			more: map[string]string{"webdev": "web"}, changes: []string{change(12, hq.RecipeRepo, "fix-cache", "merged")}, wantCode: platform.ErrServiceRequired},
		{name: "open: words before the push on a branch a merged setup change once used", action: open, branch: "fix-cache", words: "Fixes the cache.",
			changes: []string{change(12, hq.RecipeRepo, "fix-cache", "merged")}, wantCode: platform.ErrPrerequisiteMissing},
		{name: "describe: the setup repository with a code Draft's branch named", action: describe, service: hq.RecipeRepo, branch: "feature",
			changes: []string{change(36, hq.RecipeRepo, "setup/lean", "open"), change(7, "code", "feature", "open")}, wantCode: platform.ErrServiceNotFound},
		{name: "open: the setup repository with a code branch named", action: open, service: hq.RecipeRepo, branch: "feature",
			changes: []string{change(36, hq.RecipeRepo, "setup/lean", "open"), change(7, "code", "feature", "open")}, wantCode: platform.ErrServiceNotFound},
		{name: "open: the setup repository itself", action: open, service: hq.RecipeRepo,
			changes: []string{change(36, hq.RecipeRepo, "setup/lean", "open")}, handover: true},
		{name: "open: a pair named after the setup repository reaches HQ", action: open, pair: hq.RecipeRepo, service: hq.RecipeRepo, branch: "feature",
			changes: []string{change(36, hq.RecipeRepo, "setup/lean", "open")}, status: http.StatusOK, opened: hqtest.Change(t, "open")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeWiredPair(t, dir, cmp.Or(tc.pair, "appdev"), "code")
			for host, repo := range tc.more {
				writeWiredPair(t, dir, host, repo)
			}
			service := tc.service
			state := `{"projectId":"project","rev":1,"chief":null,"appId":"` + labApp + `","repos":[{"name":"code","mainHead":"` + hqtest.PreviewMain + `"}],` +
				`"changes":[` + strings.Join(tc.changes, ",") + `],"previewBuilds":[]}`
			rt := runtime.Info{InContainer: true, MateEnabled: true, OrgID: "org", HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project", Key: "test-key",
				StatePath: filepath.Join(dir, "mate-state.json"), HTTP: hqtest.StateHQ(state, nil)}}
			ssh := &stubSSHWithCommands{statusOutput: []byte("checkout-head:" + hqtest.PreviewMain + "\ncheckout-branch:" + cmp.Or(tc.checkout, "other") + "\ncheckout-clean\n")}
			neverPushed := func(context.Context, string, ...string) ([]byte, error) { return nil, nil }
			var asked []string
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				asked = append(asked, req.Method+" "+req.URL.Path)
				if tc.status != 0 && req.Method == http.MethodPost && req.URL.Path == "/api/mate/changes" {
					return previewTestRefusal(tc.status, tc.opened), nil
				}
				return nil, fmt.Errorf("unexpected %s %s", req.Method, req.URL.Path)
			})
			// An open without words reads no copy before it asks HQ.
			input := WorkflowInput{Action: tc.action, Service: service, Branch: tc.branch, Title: "Keep every key", Description: tc.words}
			handle := handleOpenChange
			if tc.action == describe {
				input.Description, handle = "Valkey keeps every key.", handleDescribeChange
			}

			result, _, err := handle(t.Context(), doer, ops.LeaseDeps{SSH: ssh, StateDir: dir, GitRelay: neverPushed}, rt, serverWork{}, input)

			if err != nil || result == nil {
				t.Fatalf("%s = %v, %v", tc.action, result, err)
			}
			body := resultText(t, result)
			var answer map[string]any
			if jsonErr := json.Unmarshal([]byte(body), &answer); jsonErr != nil {
				t.Fatalf("%s = %s: %v", tc.action, body, jsonErr)
			}
			_, named := answer["pullRequest"]
			_, refused := answer["code"]
			setup := !result.IsError && !named
			if setup != tc.handover {
				t.Errorf("%s = %s; want a setup hand-over answer: %v", tc.action, body, tc.handover)
			}
			if wantAsked := tc.status != 0; slices.Contains(asked, "POST /api/mate/changes") != wantAsked {
				t.Errorf("%s asked HQ %v; want the open asked of HQ: %v", tc.action, asked, wantAsked)
			}
			if !tc.handover && tc.status == 0 && !refused {
				t.Errorf("%s = %s; want the refusal to stand", tc.action, body)
			}
			if tc.wantCode != "" && answer["code"] != tc.wantCode {
				t.Errorf("%s = %s; want the %s refusal to stand", tc.action, body, tc.wantCode)
			}
		})
	}
}
