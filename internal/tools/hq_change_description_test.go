// Tests for: tools/hq_change_description.go — the Mate's description of its
// change, the body of the change in HQ, run against a fake HQ that serves
// real git (hq_lab_test.go).
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/hq_change_description.go | urls := runningDraftURLs(readDraftServers(ctx, deps, []descriptionCopy{workcopy})) → urls := runningDraftURLs(readDraftServers(ctx, deps, []descriptionCopy{workcopy})); if servesHTTP == nil && len(urls) == 0 { return nil }
func TestDescribe_HCDraftPicture_RequiresEvidenceBeforePublishing(t *testing.T) {
	t.Parallel()
	const words = "Displays the count of open items."
	const png = "\x89PNG\r\n\x1a\n-screenshot"
	const picturePath = "/api/apps/app/changes/code/7/attachments/att-1"
	for _, tc := range []struct {
		name                         string
		serves, lease, open, picture bool
		reason, url                  string
		refuse                       bool
	}{
		{name: "recorded HTTP without a picture", serves: true, refuse: true},
		{name: "running pool without an HTTP record", lease: true, refuse: true, url: "https://devpool-abc1-9003.prg1.zerops.app"},
		{name: "open a running pool without an HTTP record or URL", lease: true, open: true, refuse: true},
		{name: "kept picture", serves: true, picture: true},
		{name: "non-HTTP"},
		{name: "recorded HTTP with a reason", serves: true, reason: "The Draft is an API with no user-facing page.", refuse: true},
		{name: "open without a picture", serves: true, open: true, refuse: true},
		{name: "open a non-HTTP Draft with a reason", open: true, reason: "The change runs as a background worker."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			pair := writeWorkBuildState(t, &d, "code", false, "", "")
			pair.SetServesHTTP(pair.Hostname, tc.serves)
			if err := workflow.WriteServiceMeta(d.stateDir, pair); err != nil {
				t.Fatal(err)
			}
			input := WorkflowInput{Service: pair.Hostname, Branch: "feature", Title: "Show open items", Description: words, NoPictureReason: tc.reason}
			wantBody := words
			if tc.picture {
				id := keptScreenshot(t, d.stateDir, []byte(png), 1280, 720)
				input.Description += "\n\n![Open items](" + id + ")"
				wantBody += "\n\n" + `<img alt="Open items" width="720" height="405" src="https://hq.example` + picturePath + `">`
			}
			if tc.reason != "" {
				wantBody += "\n\n**Why there is no picture**\n\n" + tc.reason
			}
			checkout := workBuildCase{}
			deps := ops.LeaseDeps{StateDir: d.stateDir, SSH: &leaseStubSSH{fn: checkout.checkout}}
			if tc.lease {
				input.Service = "devpool-3"
				deps = runningDraftLease(t, d.stateDir, d.rt.HQ.Origin, tc.url != "")
			}
			deps.GitRelay = func(context.Context, string, ...string) ([]byte, error) {
				return []byte(hqtest.PreviewHead + "\trefs/heads/feature\n"), nil
			}
			var edit hq.ChangeEdit
			var attachments []string
			openedAtHQ := false
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				switch req.Method + " " + req.URL.Path {
				case "POST /api/mate/changes":
					if tc.open {
						openedAtHQ = true
						answer := previewTestAnswer(`{"created":true,"change":` + hqtest.ChangeEditReady + `}`)
						answer.Header.Set("Mate-State-Rev", "2")
						return answer, nil
					}
				case "GET /api/mate/changes":
					return previewTestAnswer(`{"change":` + hqtest.ChangeEditReady + `}`), nil
				case "POST /api/mate/changes/code/7/attachments":
					data, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, fmt.Errorf("read attached picture: %w", err)
					}
					attachments = append(attachments, string(data))
					answer := previewTestAnswer(`{"id":"att-1","path":"` + picturePath + `"}`)
					answer.Header.Set("Mate-State-Rev", "3")
					return answer, nil
				case "PATCH /api/mate/changes/code/7":
					if err := json.NewDecoder(req.Body).Decode(&edit); err != nil {
						return nil, fmt.Errorf("decode description: %w", err)
					}
					answer := previewTestAnswer(hqtest.ChangeEditReady)
					answer.Header.Set("Mate-State-Rev", "4")
					return answer, nil
				}
				t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				return nil, fmt.Errorf("unexpected change request %s", req.Method)
			})
			run := handleDescribeChange
			if tc.open {
				run = handleOpenChange
			}
			result, _, err := run(t.Context(), doer, deps, d.rt, input)
			if err != nil || result == nil {
				t.Fatalf("change result = %v, %v", result, err)
			}
			body := resultText(t, result)
			if tc.refuse {
				var wire ErrorWire
				if err := json.Unmarshal([]byte(body), &wire); err != nil {
					t.Fatal(err)
				}
				call := "shoot="
				if tc.url != "" {
					call = "zerops_browser url=" + tc.url + " screenshot=true"
				}
				if !result.IsError || wire.Code != platform.ErrPrerequisiteMissing || !strings.Contains(wire.Suggestion, call) ||
					!strings.Contains(wire.Suggestion, "shoot=") || !strings.Contains(wire.Suggestion, "](shot-N)") {
					t.Errorf("describe result = %s, want %s and %s", body, platform.ErrPrerequisiteMissing, call)
				}
				_, found, err := workflow.ReadHQChange(d.stateDir, "app", "code", 7)
				if err != nil || openedAtHQ || found || edit.Body != nil || len(attachments) != 0 {
					t.Fatalf("refused description reached the ledger or HQ: opened=%t kept=%t edit=%+v attachments=%d err=%v",
						openedAtHQ, found, edit, len(attachments), err)
				}
				t.Logf("description refused with %s and %s. No opening, description or picture reached HQ.", wire.Code, call)
				return
			}
			var described changeDescriptionResult
			if tc.open {
				var opened struct {
					changeOpenResult
					Description changeDescriptionResult `json:"description"`
				}
				if err := json.Unmarshal([]byte(body), &opened); err != nil || !openedAtHQ || !opened.Created || opened.PullRequest != 7 {
					t.Fatalf("open result = %s, want opened draft #7", body)
				}
				described = opened.Description
			} else if err := json.Unmarshal([]byte(body), &described); err != nil {
				t.Fatal(err)
			}
			if result.IsError || !described.Described || edit.Body == nil || *edit.Body != wantBody || edit.ExpectedHead != hqtest.PreviewHead {
				t.Fatalf("describe result = %s, edit = %+v, want the described revision with %q", body, edit, wantBody)
			}
			var wantAttachments []string
			if tc.picture {
				wantAttachments = []string{png}
			}
			if !slices.Equal(attachments, wantAttachments) {
				t.Errorf("HQ received %d attachments, want %d with the kept bytes", len(attachments), len(wantAttachments))
			}
			t.Logf("revision %s published %q with %d attachments", edit.ExpectedHead, *edit.Body, len(attachments))
		})
	}
}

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
	checkout := workBuildCase{}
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
func TestDescribe_HCDescribe_HandoverReportsStanding(t *testing.T) {
	t.Parallel()
	const head = hqtest.PreviewHead
	const workingDraft = `{"number":7,"head":"` + head + `","standing":` + hqtest.ChangeDraftWorking + `}`
	const waitingDraft = `{"number":7,"head":"` + head + `","standing":` + hqtest.ChangeDraftWaitStage + `}`
	const draftURL = "https://devpool-abc1-9003.prg1.zerops.app"
	headPtr, olderHead := head, "older-revision"
	active := hq.PreviewBuild{ID: "accept-7", Head: head, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildBuilding}
	passed := active
	passed.State = hq.PreviewBuildPassed
	superseded := passed
	superseded.ID = "earlier-attempt"
	accepted := hq.MateChange{Head: &headPtr, PreviewBuild: &passed, AcceptedVersion: 1}
	merged := hq.MateChange{Head: &headPtr, LandedHead: &headPtr, State: hq.ChangeMerged, AcceptedVersion: 1}
	workVersion, laterVersion := "work-version", "later-version"
	build := &hq.PreviewBuild{Parts: []hq.PreviewBuildPart{{
		PreviewStage: hq.PreviewStage{Part: "appstage"}, AppVersionID: workVersion,
	}}}
	current := []mate.PreviewStage{{Repo: "code", Part: "appstage", AppVersionID: &workVersion}}
	replaced := []mate.PreviewStage{{Repo: "code", Part: "appstage", AppVersionID: &laterVersion}}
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
		preview      *[]mate.PreviewStage
		wantDraft    []string
		wantTurnEnd  bool
		wantPreview  bool
		wantDescribe bool
		build        *hq.PreviewBuild
		heard        *hq.MateChange
		wantBuild    hq.PreviewBuildState
		wantMessage  string
		wantLabels   []string
	}{
		{name: "ready after another build superseded the Preview", answer: hqtest.ChangeEditReady, servers: servers, preview: &replaced, wantDraft: []string{draftURL}, wantTurnEnd: true},
		{name: "ready and already on Preview", answer: hqtest.ChangeEditReady, servers: servers, preview: &current, wantDraft: []string{draftURL}, wantTurnEnd: true, wantPreview: true},
		{name: "ready without a running draft", answer: hqtest.ChangeEditReady, servers: []topology.DevServerState{{URL: draftURL, Status: "stopped"}}, wantTurnEnd: true},
		{name: "another copy has work", answer: hqtest.ChangeEditReady, dirtyCopy: true, servers: servers},
		{name: "working", answer: workingDraft, wantDescribe: true},
		{name: "waiting on the Preview stage", answer: waitingDraft, wantTurnEnd: true},
		{name: "observed pending at this read", answer: waitingDraft, build: &active, wantBuild: hq.PreviewBuildBuilding, wantMessage: "was building at this read", wantTurnEnd: true},
		{name: "same attempt passed", answer: waitingDraft, build: &active, heard: &accepted, wantBuild: hq.PreviewBuildPassed, wantMessage: "Preview build result is passed", wantLabels: []string{"accepted version 1"}, wantTurnEnd: true},
		{name: "previous attempt passed", answer: waitingDraft, build: &active, heard: &hq.MateChange{Head: &headPtr, PreviewBuild: &superseded}, wantBuild: hq.PreviewBuildBuilding, wantTurnEnd: true},
		{name: "this revision merged while answering", heard: &merged, wantMessage: "merged into main", wantTurnEnd: true},
		{name: "another revision merged", heard: &hq.MateChange{Head: &headPtr, LandedHead: &olderHead, State: hq.ChangeMerged}, wantMessage: "Check the revision's current standing"},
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
				edit = editChange(change, "code")
			}
			ref := &topology.BranchRef{Head: head, Published: true}
			copies := []workflow.EditCopy{{Name: "pool-1", Ref: ref}}
			if tc.dirtyCopy {
				copies = append(copies, workflow.EditCopy{Name: "pool-2", Ref: ref, Dirty: true})
			}
			step := workflow.PlanEdit(copies, edit, true, false)
			got := changeDescriptionResult{PullRequest: 7, Described: true}
			alreadyOnPreview := previewRunsWorkBuild("code", build, tc.preview)
			got.handover(head, step, change, tc.heard, alreadyOnPreview, func() []topology.DevServerState { return tc.servers })
			if got.PreviewBuildState != tc.wantBuild || !strings.Contains(got.Message, tc.wantMessage) {
				t.Errorf("build state %q and message %q, want state %q and message containing %q", got.PreviewBuildState, got.Message, tc.wantBuild, tc.wantMessage)
			}
			if tc.wantLabels != nil && !slices.Equal(got.Labels, tc.wantLabels) {
				t.Errorf("labels = %v, want %v", got.Labels, tc.wantLabels)
			}
			if !slices.Equal(got.DraftURLs, tc.wantDraft) {
				t.Errorf("draftUrls = %v, want %v", got.DraftURLs, tc.wantDraft)
			}
			if strings.Contains(got.Message, "Accept") || strings.Contains(got.Message, "Merge") {
				t.Errorf("handover narrates a person’s action: %q", got.Message)
			}
			if strings.Contains(got.Message, "The running Draft address is "+draftURL) != (len(tc.wantDraft) > 0) {
				t.Errorf("handover = %q, want to offer addresses %v", got.Message, tc.wantDraft)
			}
			onPreview := fmt.Sprintf("Draft #%d is already on the Preview", got.PullRequest)
			if strings.Contains(got.Message, onPreview) != tc.wantPreview {
				t.Errorf("handover = %q, want Preview confirmation: %v", got.Message, tc.wantPreview)
			}
			if strings.Contains(got.Message, "End your turn") != tc.wantTurnEnd {
				t.Errorf("handover = %q, want end of turn: %v", got.Message, tc.wantTurnEnd)
			}
			if strings.Contains(got.Message, "describe change") != tc.wantDescribe {
				t.Errorf("handover = %q, want describe step: %v", got.Message, tc.wantDescribe)
			}
			t.Logf("%s: %s", step.Action, got.Message)
		})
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
	res, typed, err := handleDescribeChange(context.Background(), l.hq.srv.Client(), ops.LeaseDeps{SSH: l.ssh, StateDir: l.stateDir, GitRelay: l.gitRelay}, l.rt, WorkflowInput{Service: service, Title: title, Description: words})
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
	res, typed, err := handleDescribeChange(context.Background(), l.hq.srv.Client(), ops.LeaseDeps{SSH: l.ssh, StateDir: l.stateDir, GitRelay: l.gitRelay}, l.rt, WorkflowInput{Branch: branch, Description: describedWords})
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
			wantText: []string{`"described":true`, `"pullRequest":1`, "/changes/app-1/appdev/1"},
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
			wantKept: &workflow.ChangeDescription{Text: describedWords, Change: 1}, wantChange: 1,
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
				kept.Head = lab.git("rev-parse", "HEAD")
				want = &kept
			}
			if (got == nil) != (want == nil) || got != nil && *got != *want {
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
		{name: "no words", pairs: []string{"appdev"}, description: " \n\t ", wantText: []string{"INVALID_PARAMETER", "description"}},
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
					HQ: &workflow.HQRepoRef{AppID: labApp, Repo: dev, Change: 1},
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

			res, _, err := handleDescribeChange(context.Background(), fake.srv.Client(), ops.LeaseDeps{StateDir: stateDir}, runtime.Info{HQ: link},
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
			for _, dev := range tt.pairs {
				if m, _ := workflow.FindServiceMeta(stateDir, dev); m.HQ.ChangeDescription != nil {
					t.Errorf("%s keeps %+v after a refusal", dev, m.HQ.ChangeDescription)
				}
			}
			kept, err := workflow.ListHQChanges(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range kept {
				if c.Description != nil {
					t.Errorf("change #%d of %s keeps %+v after a refusal", c.Number, c.Repo, c.Description)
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
			lab.hq.srv.URL + `/api/apps/app-1/changes/appdev/1/attachments/att-1">`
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
