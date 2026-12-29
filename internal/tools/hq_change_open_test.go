// Tests for: tools/hq_change_open.go — the agent opens its change from a
// branch of its own, run against a fake HQ that serves real git
// (hq_lab_test.go).
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

const (
	openTaskOrigin   = "https://hq.example.test"
	openTaskBranch   = "feature"
	openTaskRepo     = "web"
	openTaskLeaseID  = "devpool-3/2026-10-23T18:00:00Z"
	openTaskID       = "task-1"
	namedTaskID      = "f0f88f88-c5a4-4a2d-8da8-60a716f6eecc"
	openTaskEndpoint = "/api/mate/changes"
)

// witness: internal/tools/hq_change_description.go | acquireBranch, refusal := changeBranchOf(branch) → acquireBranch, refusal := changeBranchOf(target.Branch)
func TestOpenChange_HCLeaseBranch_RefusesMovedCheckout(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	for _, tc := range []struct {
		name, checkout, acquire string
	}{
		{"new work on another branch", "new-draft", "new-draft"},
		{"checkout on main", "main", "<branch>"},
		{"detached checkout", "", "<branch>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir, rt := openTaskState(t, openTaskRepo, "")
			// The repository's first pair does not own the addressed lease.
			if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
				Hostname: "anotherpool", HQ: &workflow.HQRepoRef{AppID: "app", Repo: openTaskRepo},
				DevPool: &workflow.DevPoolRef{ServiceID: "svc-anotherpool"},
			}); err != nil {
				t.Fatal(err)
			}
			ssh := &stubSSH{output: []byte("checkout-head:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\ncheckout-branch:" + tc.checkout + "\ncheckout-clean\n")}
			doer := checkLogDoer(func(*http.Request) (*http.Response, error) {
				t.Fatal("open reached HQ with a checkout on the wrong branch")
				return nil, errors.New("unexpected request to HQ")
			})
			res, _, err := handleOpenChange(t.Context(), doer, ops.LeaseDeps{StateDir: stateDir, SSH: ssh}, rt, serverWork{},
				WorkflowInput{Service: "devpool-3", Title: "The work", Description: "The draft's work."})
			if err != nil || res == nil || !res.IsError {
				t.Fatalf("open = %v, %v, want a tool refusal", res, err)
			}
			var refusal ErrorWire
			want := fmt.Sprintf(`zerops_lease action=acquire branch=%q pool="devpool"`, tc.acquire)
			if err := json.Unmarshal([]byte(resultText(t, res)), &refusal); err != nil ||
				refusal.Code != platform.ErrPrerequisiteMissing || !strings.Contains(refusal.Suggestion, want) {
				t.Fatalf("open refusal = %+v, %v, want %s with %q", refusal, err, platform.ErrPrerequisiteMissing, want)
			}
		})
	}
}

// witness: internal/tools/hq_change.go | case standing != nil: → case standing != nil && standing.Draft != nil:
func TestOpenChange_HCOpenWords_NamesTheDraftUntilAccept(t *testing.T) {
	t.Parallel()
	app := "app"
	draft := &hq.StandingSide{Kind: hq.DraftWorking}
	for _, tc := range []struct {
		name     string
		created  bool
		standing hq.ChangeStanding
		known    []hq.MateChange
		want     string
	}{
		{name: "new branch", created: true, want: `Draft #7 is open in "web" for the branch "feature"`},
		{name: "existing draft", standing: hq.ChangeStanding{Draft: draft}, want: `Draft #7 on "feature" is already open`},
		{name: "accepted standing", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: "ready"}}, want: `Change #7 on "feature" is already open`},
		{
			name:  "accepted with newer draft work",
			known: []hq.MateChange{{Number: 7, Branch: "feature", State: hq.ChangeOpen, Standing: hq.ChangeStanding{Draft: draft}, AcceptedVersion: 1, Repos: []hq.ChangeRepo{{Repo: "web"}}}},
			want:  `Change #7 on "feature" is already open`,
		},
		{
			name:  "standing unavailable for this change",
			known: []hq.MateChange{{Number: 8, Branch: "feature", State: hq.ChangeOpen, AcceptedVersion: 1, Repos: []hq.ChangeRepo{{Repo: "web"}}}},
			want:  `#7 on "feature" is already open`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opened := hq.OpenedChange{Created: tc.created, Change: hq.Change{Number: 7, Branch: "feature", State: hq.ChangeOpen, Standing: tc.standing, Repos: []hq.ChangeRepo{{Repo: "web"}}}}
			target := changeTarget{AppID: app, Repo: "web", Branch: "feature"}
			state := hq.MateFacts{AppID: &app, Changes: tc.known}
			if got := openChangeWords(target, nil, repoRoute{}, "", nil, opened, "", hq.HeardMateRead(state), true); !strings.HasPrefix(got, tc.want) {
				t.Errorf("open answer = %q, want it to start with %q", got, tc.want)
			}
		})
	}
}

// witness: internal/hq/changes.go | json:"task,omitempty" → json:"taskId,omitempty"
func TestOpenChange_HCOpenTask_CarriesOnlyTheBranchLeaseTask(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	for _, tc := range []struct {
		name, service, repo, recorded, wantTask string
		tellFirst, classic, handed              bool
	}{
		{name: "tell before open", service: "devpool-3", repo: openTaskRepo, tellFirst: true, wantTask: openTaskID},
		{name: "branch", repo: openTaskRepo, recorded: openTaskID, wantTask: openTaskID},
		{name: "handed change", service: "devpool-3", repo: openTaskRepo, recorded: openTaskID, wantTask: openTaskID, handed: true},
		{name: "untold lease", service: "devpool-3", repo: openTaskRepo},
		{name: "classic pair", service: "webdev", repo: openTaskRepo, recorded: openTaskID, classic: true},
		{name: "recipe", service: "devpool-3", repo: hq.RecipeRepo, recorded: openTaskID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir, rt := openTaskState(t, tc.repo, tc.recorded)
			if tc.tellFirst {
				noOpen := checkLogDoer(func(*http.Request) (*http.Response, error) {
					return nil, errors.New("no change was open on the lease branch")
				})
				answer, err := BindLeaseTask(t.Context(), stateDir, rt, noOpen, openTaskLeaseID, openTaskID)
				if err != nil || answer.Task != openTaskID || answer.Opened != nil || answer.Error != "" {
					t.Fatalf("tell before open = %+v, %v", answer, err)
				}
			}
			if tc.classic {
				if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: "webdev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: tc.repo}}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.handed {
				writeOpenTaskState(t, rt, `[{"number":7,"repos":[{"repo":"web"}],"branch":"feature","state":"open","handed":true}]`)
			}
			doer := checkLogDoer(func(r *http.Request) (*http.Response, error) {
				assertTaskOpenRequest(t, r, tc.repo, tc.wantTask)
				return taskOpenAnswer(http.StatusOK, fmt.Sprintf(`{"change":{"number":7,"repos":[{"repo":%q}],"branch":"feature","state":"open"},"created":%t}`, tc.repo, !tc.handed)), nil
			})
			res, _, err := handleOpenChange(t.Context(), doer, ops.LeaseDeps{StateDir: stateDir}, rt, serverWork{},
				WorkflowInput{Service: tc.service, Branch: openTaskBranch, Title: "The work"})
			if err != nil || res.IsError {
				t.Fatalf("open = %v, %v", res, err)
			}
			var answer changeOpenResult
			if err := json.Unmarshal([]byte(resultText(t, res)), &answer); err != nil || answer.PullRequest != 7 || answer.Branch != openTaskBranch || answer.Created == tc.handed {
				t.Fatalf("open = %+v, %v; want change #7 on %s, created %t", answer, err, openTaskBranch, !tc.handed)
			}
			if tc.handed {
				kept := changesIn(hqChanges(stateDir), "app", tc.repo)
				if len(kept) != 1 || kept[0].Source != workflow.HQChangeFromHanded {
					t.Fatalf("handed change ledger = %+v, want a handed change", kept)
				}
			}
		})
	}
}

// witness: internal/tools/hq_change_open.go | opening.Task = task →
func TestOpenChange_HCNamedTask_SendsTheNamedTaskAtOpen(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	for _, tc := range []struct {
		name, service, lease string
		handed               bool
	}{
		{name: "classic pair", service: "webdev"},
		{name: "unbound lease", service: "devpool-3"},
		{name: "handed change", service: "devpool-3", handed: true},
		{name: "matching bound lease", service: "devpool-3", lease: namedTaskID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, rt := openTaskState(t, openTaskRepo, tc.lease)
			if tc.service == "webdev" {
				if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
					Hostname: tc.service, HQ: &workflow.HQRepoRef{AppID: "app", Repo: openTaskRepo},
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.handed {
				writeOpenTaskState(t, rt, `[{"number":7,"repos":[{"repo":"web"}],"branch":"feature","state":"open","handed":true}]`)
			}
			doer := checkLogDoer(func(r *http.Request) (*http.Response, error) {
				assertTaskOpenRequest(t, r, openTaskRepo, namedTaskID)
				return taskOpenAnswer(http.StatusOK, `{"change":{"number":7,"repos":[{"repo":"web"}],"branch":"feature","state":"open"}}`), nil
			})
			res, _, err := handleOpenChange(t.Context(), doer, ops.LeaseDeps{StateDir: dir}, rt, serverWork{},
				WorkflowInput{Service: tc.service, Branch: openTaskBranch, Title: "The work", Task: " " + namedTaskID + " "})
			if err != nil || res.IsError {
				t.Fatalf("open = %v, %v, want the change", res, err)
			}
			var answer changeOpenResult
			if err := json.Unmarshal([]byte(resultText(t, res)), &answer); err != nil || answer.Task != namedTaskID {
				t.Fatalf("opening task = %q, %v, want %q", answer.Task, err, namedTaskID)
			}
			if kept := changesIn(hqChanges(dir), "app", openTaskRepo); len(kept) != 1 {
				t.Fatalf("kept = %+v, want the change from HQ's opening write", kept)
			}
		})
	}
}

// witness: internal/tools/hq_change_open.go | if opening.Task != "" && opening.Task != task { → if opening.Task != "" && target.Lease == "" && opening.Task != task {
func TestOpenChange_HCTaskMismatch_RefusesBeforeHQ(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	for _, service := range []string{"devpool-3", ""} {
		t.Run("service="+service, func(t *testing.T) {
			dir, rt := openTaskState(t, openTaskRepo, openTaskID)
			unexpected := checkLogDoer(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("open reached HQ with conflicting tasks")
			})
			res, _, err := handleOpenChange(t.Context(), unexpected, ops.LeaseDeps{StateDir: dir}, rt, serverWork{},
				WorkflowInput{Service: service, Branch: openTaskBranch, Title: "The work", Task: namedTaskID})
			if err != nil || !res.IsError {
				t.Fatalf("open = %v, %v, want a refusal", res, err)
			}
			var answer ErrorWire
			if err := json.Unmarshal([]byte(resultText(t, res)), &answer); err != nil || answer.APICode != "task_differs" {
				t.Fatalf("refusal = %+v, %v, want task_differs", answer, err)
			}
		})
	}
}

// witness: internal/tools/hq_change_task.go | pe.APICode = reason → pe.APICode = ""
func TestOpenChange_HCTaskRefusal_PreservesHQReason(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	for _, tc := range []struct{ reason, code string }{
		{"not_taken_here", platform.ErrPrerequisiteMissing},
		{"task_differs", platform.ErrInvalidParameter},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			stateDir, rt := openTaskState(t, openTaskRepo, openTaskID)
			doer := checkLogDoer(func(r *http.Request) (*http.Response, error) {
				assertTaskOpenRequest(t, r, openTaskRepo, openTaskID)
				return taskOpenAnswer(http.StatusConflict, fmt.Sprintf(`{"code":"conflict","reason":%q}`, tc.reason)), nil
			})
			res, _, err := handleOpenChange(t.Context(), doer, ops.LeaseDeps{StateDir: stateDir}, rt, serverWork{},
				WorkflowInput{Service: "devpool-3", Title: "The work"})
			if err != nil || !res.IsError {
				t.Fatalf("open = %v, %v; want a refusal", res, err)
			}
			var answer ErrorWire
			if err := json.Unmarshal([]byte(resultText(t, res)), &answer); err != nil || answer.APICode != tc.reason || answer.Code != tc.code || answer.Class != platform.ClassRefused {
				t.Fatalf("open = %+v, %v; want refusal %s (%s)", answer, err, tc.reason, tc.code)
			}
			if kept := hqChanges(stateDir); len(kept) != 0 {
				t.Fatalf("refused opening left changes in the ledger: %+v", kept)
			}
		})
	}
}

// witness: internal/tools/hq_change_open.go | refusal.APICode = reasonTooManyOpen → refusal.APICode = ""
func TestOpenChange_HCOpenLimit_CarriesHQsReasonBesideTheWords(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	for i := 1; i <= labOpenCap; i++ {
		if answer, text, isError := lab.openChangeFrom(fmt.Sprintf("work-%d", i), fmt.Sprintf("Work %d", i)); isError || !answer.Created {
			t.Fatalf("open #%d: %s", i, text)
		}
	}
	// With the Mate's state, then with none to read.
	for _, stateRead := range []bool{true, false} {
		if !stateRead {
			lab.hq.answerMate(nil)
		}
		_, text, isError := lab.openChangeFrom("work-6", "Work 6")
		var answer ErrorWire
		if err := json.Unmarshal([]byte(text), &answer); err != nil || !isError {
			t.Fatalf("state read %t: want a refusal, got %v: %s", stateRead, err, text)
		}
		if !stateRead {
			if answer.Code != platform.ErrAPIError || answer.APICode != "" ||
				!strings.Contains(answer.Error, "is unknown") || !strings.Contains(answer.Error, "Nothing was asked") {
				t.Errorf("with no state, want the unread refusal before an HQ request: %s", text)
			}
			continue
		}
		if answer.Code != platform.ErrPrerequisiteMissing || answer.APICode != "too_many_open" || answer.Class != platform.ClassRefused {
			t.Errorf("state read %t: code %q, apiCode %q, class %q; want %q, too_many_open, refused", stateRead, answer.Code, answer.APICode, answer.Class, platform.ErrPrerequisiteMissing)
		}
		if !strings.Contains(answer.Error, "Nothing was opened") || !strings.Contains(answer.Suggestion, "must merge or an open draft must be discarded") {
			t.Errorf("state read %t: the refusal lost its words: %s", stateRead, text)
		}
		for i := 1; i <= labOpenCap; i++ {
			named := fmt.Sprintf(`#%d on "work-%d"`, i, i)
			if !strings.Contains(answer.Error, named) {
				t.Errorf("want the refusal to name %s: %s", named, answer.Error)
			}
		}
	}
}

// witness: internal/tools/hq_change_open.go | c, err := state.ChangeOn(target.Repo, branch) → c, err := state.ChangeOn(target.Repo, "other")
func TestOpenChange_HCBranchRead_MatchesTheAddressedBranch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, branch string
		wantNumber   int
	}{
		{name: "matching change", branch: "feature", wantNumber: 7},
		{name: "sibling change", branch: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := "app"
			state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{
				{Number: 7, Branch: tc.branch, State: hq.ChangeOpen, Repos: []hq.ChangeRepo{{Repo: "web"}}},
			}})
			lost := &hq.RefusedError{Status: http.StatusBadGateway}
			target := changeTarget{AppID: app, Repo: "web", Branch: "feature"}
			opened, refusal := openUnanswered(target, target.Branch, lost, state)
			if opened.Change.Number != tc.wantNumber {
				t.Fatalf("answered change #%d, want #%d", opened.Change.Number, tc.wantNumber)
			}
			if tc.wantNumber == 0 {
				if refusal == nil || !strings.Contains(refusal.Message, "is unknown") {
					t.Fatalf("open refusal = %v, want unknown outcome", refusal)
				}
			} else if refusal != nil || opened.Change.Branch != target.Branch || opened.Created {
				t.Fatalf("open = %+v, refusal %v, want existing change on %s", opened, refusal, target.Branch)
			}
		})
	}
}

// witness: internal/tools/hq_change_task.go | return c.Branch == lease.Branch → return c.Branch != lease.Branch
func TestLeaseTask_HCLateTask_ReusesTheKnownOpenChange(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	const openOnBranch = `[{"number":7,"repos":[{"repo":"web"}],"branch":"feature","state":"open"}]`
	const reused = `{"change":{"number":7,"repos":[{"repo":"web"}],"branch":"feature","state":"open"},"created":false}`
	for _, tc := range []struct {
		name, state string
		status      int
	}{
		{name: "open in the Mate state", state: openOnBranch, status: http.StatusOK},
		{name: "no open change on the branch", state: `[{"number":7,"repos":[{"repo":"web"}],"branch":"other","state":"open"},{"number":8,"repos":[{"repo":"web"}],"branch":"feature","state":"closed"}]`},
		{name: "HQ unavailable", state: openOnBranch, status: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir, rt := openTaskState(t, openTaskRepo, "")
			writeOpenTaskState(t, rt, tc.state)
			deps := ops.LeaseDeps{StateDir: stateDir}
			input := WorkflowInput{Service: "devpool-3", Title: "The work"}
			doer := checkLogDoer(func(r *http.Request) (*http.Response, error) {
				if tc.status == 0 {
					return nil, errors.New("no change was open on the lease branch")
				}
				assertTaskOpenRequest(t, r, openTaskRepo, openTaskID)
				if tc.status == http.StatusServiceUnavailable {
					return taskOpenAnswer(tc.status, `{"code":"unavailable"}`), nil
				}
				return taskOpenAnswer(tc.status, reused), nil
			})
			answer, err := BindLeaseTask(t.Context(), stateDir, rt, doer, openTaskLeaseID, openTaskID)
			if err != nil || answer.Task != openTaskID || answer.LeaseID != openTaskLeaseID {
				t.Fatalf("tell = %+v, %v; want the persisted task", answer, err)
			}
			if tc.status == http.StatusOK {
				if answer.Opened == nil || *answer.Opened != (ops.LeaseTaskChange{Repo: openTaskRepo, Number: 7}) || answer.Error != "" {
					t.Fatalf("tell = %+v; want change #7 in web", answer)
				}
			} else if answer.Opened != nil || (answer.Error != "") != (tc.status == http.StatusServiceUnavailable) {
				t.Fatalf("tell = %+v; want only the task and any HQ error", answer)
			}
			if tc.status == http.StatusServiceUnavailable {
				recovered := checkLogDoer(func(r *http.Request) (*http.Response, error) {
					assertTaskOpenRequest(t, r, openTaskRepo, openTaskID)
					return taskOpenAnswer(http.StatusOK, reused), nil
				})
				res, _, err := handleOpenChange(t.Context(), recovered, deps, rt, serverWork{}, input)
				if err != nil || res.IsError {
					t.Fatalf("open after HQ recovered = %v, %v", res, err)
				}
			}
		})
	}
}

func openTaskState(t *testing.T, repo, task string, start ...*topology.LeaseStart) (string, runtime.Info) {
	t.Helper()
	dir := t.TempDir()
	placement := &hq.RepoRef{AppID: "app", Repo: repo}
	writeContractLeaseRecord(t, dir, "devpool", "svc-pool", "c-abc", 3, openTaskBranch, openTaskOrigin+"/git/org/app/"+repo, task, placement, start...)
	rt := runtime.Info{InContainer: true, MateEnabled: true, OrgID: "org", HQ: &runtime.HQLink{
		Origin: openTaskOrigin, ProjectID: "project", Key: "unit-key", StatePath: filepath.Join(dir, "mate-state.json"),
	}}
	writeOpenTaskState(t, rt, "[]")
	return dir, rt
}

// Two pools hold one branch of a repository: the call the open tells names the
// copy the open was made from, and that copy is the one its describe reads.
// witness: internal/tools/hq_change_open.go | handTo, route := handoverService(stateDir, target, input.Service, route) → handTo := ""
// witness: internal/tools/hq_change_description.go | name = fmt.Sprintf("%s (pool %s, branch %q)", c.name, c.pool, c.branch) → name = c.name
func TestOpenChange_HCOpenCopy_TheToldCallNamesTheCopy(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	for _, tc := range []struct{ name, service, told string }{
		{"from a lease", "devpool-3", `service="devpool-3" branch="feature"`},
		{"from the branch", "", `service="<devpool-3 or webpool-2, the copy with the work>" branch="feature"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, rt := openTaskState(t, openTaskRepo, "")
			writeContractLeaseRecord(t, dir, "webpool", "svc-web", "c-web", 2, openTaskBranch, openTaskOrigin+"/git/org/app/"+openTaskRepo, "", &hq.RepoRef{AppID: "app", Repo: openTaskRepo})
			doer := checkLogDoer(func(*http.Request) (*http.Response, error) {
				return taskOpenAnswer(http.StatusOK, `{"change":{"number":7,"repos":[{"repo":"web"}],"branch":"feature","state":"open"},"created":true}`), nil
			})
			res, _, err := handleOpenChange(t.Context(), doer, ops.LeaseDeps{StateDir: dir}, rt, serverWork{}, WorkflowInput{Service: tc.service, Branch: openTaskBranch, Title: "The work"})
			if err != nil || res.IsError {
				t.Fatalf("open = %v, %v", res, err)
			}
			var answer changeOpenResult
			if err := json.Unmarshal([]byte(resultText(t, res)), &answer); err != nil || !strings.Contains(answer.Message, tc.told) {
				t.Fatalf("open says %q (%v), want its call to say %s", answer.Message, err, tc.told)
			}
			target, err := resolveChangeTarget(dir, changeAsk{Service: tc.service, Branch: openTaskBranch, Verb: "describe"})
			if err != nil {
				t.Fatal(err)
			}
			copies, err := descriptionCandidates(dir, target, tc.service)
			if err != nil {
				t.Fatal(err)
			}
			got, err := uniqueDescriptionCopy(copies)
			if tc.service != "" {
				if err != nil || got.name != tc.service {
					t.Fatalf("the told call reads copy %q, %v; want %s", got.name, err, tc.service)
				}
				return
			}
			for _, want := range []string{`devpool-3 (pool devpool, branch "feature")`, `webpool-2 (pool webpool, branch "feature")`} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %v does not name %s", err, want)
				}
			}
		})
	}
}

// witness: internal/tools/hq_change_open.go | case "base_moved", "base_not_held": → case "base_moved":
// witness: internal/ops/lease_task.go | return LeaseOpening{}, LeaseStartRefused() → return LeaseOpening{}, LeaseBaseMoved()
func TestOpenChange_HCOpenBase_CarriesTheVersionAndReleasesRefusedStarts(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	const created = `{"change":{"number":7,"repos":[{"repo":"web"}],"branch":"feature","state":"open"},"created":true}`
	base := topology.ChangeVersion{Number: 2, Version: 3}
	for _, tc := range []struct {
		name, reason string
		dirty        bool
	}{
		{name: "open"},
		{name: "base moved", reason: "base_moved"},
		{name: "base not held", reason: "base_not_held"},
		{name: "unsaved edits", reason: "base_moved", dirty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, rt := openTaskState(t, openTaskRepo, openTaskID, &topology.LeaseStart{Base: &base, Without: []int{4}})
			orch := &fakeOrchestrator{reserved: true}
			deps := acquireCLIDeps(t, orch)
			deps.StateDir = dir
			deps.SSH = &leaseStubSSH{fn: func(command string) ([]byte, error) {
				switch {
				case strings.Contains(command, "rev-list"):
					return []byte("0\n"), nil
				case strings.Contains(command, "status"):
					if tc.dirty {
						return []byte("?? note\n"), nil
					}
					return nil, nil
				default:
					return nil, fmt.Errorf("unexpected SSH command %q", command)
				}
			}}
			doer := checkLogDoer(func(r *http.Request) (*http.Response, error) {
				var body struct {
					Repo   string                 `json:"repo"`
					Branch string                 `json:"branch"`
					Task   string                 `json:"task"`
					Base   topology.ChangeVersion `json:"base"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.Method != http.MethodPost || r.URL.Path != openTaskEndpoint ||
					body.Base != base || body.Repo != openTaskRepo || body.Branch != openTaskBranch || body.Task != openTaskID {
					t.Fatalf("open %s %+v (%v), want %s on %s with task %s and base %+v", r.URL.Path, body, err, openTaskRepo, openTaskBranch, openTaskID, base)
				}
				if tc.reason != "" {
					return taskOpenAnswer(http.StatusConflict, fmt.Sprintf(`{"code":"conflict","reason":%q}`, tc.reason)), nil
				}
				return taskOpenAnswer(http.StatusOK, created), nil
			})
			input := WorkflowInput{Service: "devpool-3", Title: "The work"}
			res, _, err := handleOpenChange(t.Context(), doer, deps, rt, serverWork{}, input)
			if err != nil || res.IsError != (tc.reason != "") {
				t.Fatalf("open = %v, %v", res, err)
			}
			kept := hqChanges(dir)
			if tc.reason == "" {
				if len(kept) != 1 || kept[0].Number != 7 || kept[0].Branch != openTaskBranch {
					t.Fatalf("open ledger = %+v, want change #7 on %s", kept, openTaskBranch)
				}
				return
			}
			var refusal ErrorWire
			if err := json.Unmarshal([]byte(resultText(t, res)), &refusal); err != nil || refusal.Code != "base_moved" ||
				refusal.APICode != tc.reason || !strings.Contains(refusal.Suggestion, "ask again") {
				t.Fatalf("open refusal = %+v, %v, want %s with fresh acquire guidance", refusal, err, tc.reason)
			}
			_, held, err := ops.LeaseTarget(dir, input.Service)
			orch.mu.Lock()
			reserved := orch.reserved
			orch.mu.Unlock()
			if err != nil || held != tc.dirty || reserved != tc.dirty || len(kept) != 0 {
				t.Fatalf("after refusal: ledger=%+v held=%t reserved=%t err=%v, want empty ledger and capacity held only with unsaved edits", kept, held, reserved, err)
			}
			if tc.dirty {
				unexpected := checkLogDoer(func(*http.Request) (*http.Response, error) {
					t.Fatal("open sent the refused base again")
					return nil, errors.New("unexpected open")
				})
				retry, _, err := handleOpenChange(t.Context(), unexpected, deps, rt, serverWork{}, input)
				if err != nil || !retry.IsError || !strings.Contains(resultText(t, retry), "Acquire under a new branch name") {
					t.Fatalf("open retry = %v, %v, want a refusal naming a new branch", retry, err)
				}
			}
		})
	}
}

// witness: internal/tools/hq_change_open.go | result.Holds = opened.Change.Holds →
func TestOpenChange_HCOpenHolds_CarriesHQsFourHoldings(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	for _, tc := range []struct {
		name string
		body string
		want []hq.ChangeHolding
	}{
		{name: "four holdings",
			body: `{"change":{"number":7,"repos":[{"repo":"web"}],"branch":"feature","state":"open","holds":[{"number":1,"admitted":"combined"},{"number":2,"admitted":"combined"},{"number":3,"admitted":"combined"},{"number":4,"admitted":"combined"}]},"created":true}`,
			want: []hq.ChangeHolding{{Number: 1, Admitted: "combined"}, {Number: 2, Admitted: "combined"}, {Number: 3, Admitted: "combined"}, {Number: 4, Admitted: "combined"}}},
		{name: "no holdings", body: `{"change":{"number":7,"repos":[{"repo":"web"}],"branch":"feature","state":"open"},"created":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, rt := openTaskState(t, openTaskRepo, "", &topology.LeaseStart{Without: []int{}})
			doer := checkLogDoer(func(r *http.Request) (*http.Response, error) {
				var body map[string]string
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["branch"] != openTaskBranch {
					t.Fatalf("open combined branch = %+v, %v, want %s without a base", body, err, openTaskBranch)
				}
				if _, hasBase := body["base"]; hasBase {
					t.Fatalf("open declared a base for the combined branch: %+v", body)
				}
				return taskOpenAnswer(http.StatusOK, tc.body), nil
			})
			res, _, err := handleOpenChange(t.Context(), doer, ops.LeaseDeps{StateDir: dir}, rt, serverWork{}, WorkflowInput{Service: "devpool-3", Title: "The work"})
			if err != nil || res.IsError {
				t.Fatalf("open = %v, %v", res, err)
			}
			var answer changeOpenResult
			if err := json.Unmarshal([]byte(resultText(t, res)), &answer); err != nil || !slices.Equal(answer.Holds, tc.want) {
				t.Fatalf("open holds = %+v, %v, want %+v", answer.Holds, err, tc.want)
			}
		})
	}
}

// witness: internal/tools/hq_change_open.go | result.Revision = handedRevisionOf(opened.Change.Revision) →
func TestOpenChange_HCOpenRevision_CarriesHQsDraftRevision(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	head := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name string
		body string
		want *handedRevision
	}{
		{name: "a draft",
			body: `{"change":{"number":7,"repos":[{"repo":"web","head":"` + head + `"}],"branch":"feature","state":"open","revision":{"heads":{"web":"` + head + `"},"text":"text-3","state":"working"}},"created":true}`,
			want: &handedRevision{Heads: map[string]string{"web": head}, Text: "text-3"}},
		{name: "no revision", body: `{"change":{"number":7,"repos":[{"repo":"web"}],"branch":"feature","state":"open"},"created":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, rt := openTaskState(t, openTaskRepo, "", &topology.LeaseStart{Without: []int{}})
			doer := checkLogDoer(func(*http.Request) (*http.Response, error) {
				return taskOpenAnswer(http.StatusOK, tc.body), nil
			})
			res, _, err := handleOpenChange(t.Context(), doer, ops.LeaseDeps{StateDir: dir}, rt, serverWork{}, WorkflowInput{Service: "devpool-3", Title: "The work"})
			if err != nil || res.IsError {
				t.Fatalf("open = %v, %v", res, err)
			}
			var answer changeOpenResult
			if err := json.Unmarshal([]byte(resultText(t, res)), &answer); err != nil || !reflect.DeepEqual(answer.Revision, tc.want) {
				t.Fatalf("open revision = %+v, %v, want %+v", answer.Revision, err, tc.want)
			}
		})
	}
}

func writeOpenTaskState(t *testing.T, rt runtime.Info, changes string) {
	t.Helper()
	rt.HQ.HTTP = hqtest.StateHQ(`{"rev":1,"projectId":"project","appId":"app","repos":[],"changes":`+changes+`,"chief":null}`, nil)
}

func assertTaskOpenRequest(t *testing.T, r *http.Request, repo, task string) {
	t.Helper()
	var body map[string]string
	err := json.NewDecoder(r.Body).Decode(&body)
	got, has := body["task"]
	if err != nil || r.Method != http.MethodPost || r.URL.Path != openTaskEndpoint || body["repo"] != repo || body["branch"] != openTaskBranch || got != task || has != (task != "") {
		t.Fatalf("%s %s %+v (%v); want open of %s on %s with task %q", r.Method, r.URL.Path, body, err, repo, openTaskBranch, task)
	}
}

func taskOpenAnswer(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

// openChangeFrom is zerops_workflow action="open-change" in the lab.
func (l *hqLab) openChangeFrom(branch, title string) (changeOpenResult, string, bool) {
	l.t.Helper()
	res, typed, err := handleOpenChange(context.Background(), l.hq.client(), ops.LeaseDeps{SSH: l.ssh, StateDir: l.stateDir, GitRelay: l.gitRelay}, l.rt, serverWork{}, WorkflowInput{Service: "appdev", Branch: branch, Title: title})
	if err != nil {
		l.t.Fatalf("handleOpenChange: %v", err)
	}
	if typed != nil {
		l.t.Error("a handler's typed output must stay nil — machine state rides in the text")
	}
	text := resultText(l.t, res)
	var answer changeOpenResult
	if !res.IsError {
		if err := json.Unmarshal([]byte(text), &answer); err != nil {
			l.t.Fatalf("answer is not JSON: %v\n%s", err, text)
		}
	}
	if !res.IsError {
		l.snapshotMate(l.t.Context())
	}
	return answer, text, res.IsError
}

// pushBranch commits the pair's work and pushes it to branch, as the agent's
// own git does.
func (l *hqLab) pushBranch(branch string, files map[string]string) {
	l.t.Helper()
	l.git("checkout", "-q", "-B", branch)
	l.write(files)
	l.git("add", "-A")
	l.git("-c", "user.name=mate", "-c", "user.email=mate@example.invalid", "commit", "-qm", "The work")
	if out, err := l.devGit().ExecSSH(l.t.Context(), "appdev", "cd /var/www && git push -q origin "+branch); err != nil {
		l.t.Fatalf("pushing %s: %v\n%s", branch, err, out)
	}
}

// The agent pushes a branch of its own and opens its change from it: HQ binds
// the change to that branch, the pair records it, and the change can be
// described for the person's review.
func TestOpenChange_OpensTheChangeOnTheAgentsOwnBranch(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	lab.pushBranch("fix-login", map[string]string{"login.js": "the fix\n"})

	answer, text, isError := lab.openChangeFrom("refs/heads/fix-login", "Fix the login")

	if isError || !answer.Created || answer.PullRequest != 1 || answer.Branch != "fix-login" {
		t.Fatalf("want change #1 opened on fix-login, got: %s", text)
	}
	if !strings.HasSuffix(answer.PullRequestURL, "/changes/"+labApp+"/1") || !strings.Contains(answer.Message, `action="describe-change"`) {
		t.Errorf("the answer names no link or next step: %s", text)
	}
	if kept := lab.kept(1); kept == nil || kept.Branch != "fix-login" {
		t.Errorf("the ledger keeps %+v, want change #1 on fix-login", kept)
	}
	hqc, _ := openHQ(lab.hq.client(), lab.rt)
	lab.snapshotMate(t.Context())
	read := hqc.ReadMate(hq.MatePartChanges)
	state, err := read.State()
	var changes []hq.MateChange
	if err == nil {
		changes, err = state.Changes("")
	}
	if err != nil || len(changes) != 1 || changes[0].Repos[0].Head == nil || *changes[0].Repos[0].Head != lab.git("rev-parse", "HEAD") {
		t.Fatalf("HQ's change does not hold the pushed branch: %+v (%v, %v)", changes, err, read.Err())
	}
	if words, isError := lab.describe("appdev", describedWords); isError || !strings.Contains(words, `"described":true`) {
		t.Errorf("the opened change could not be described: %s", words)
	}
}

// A branch HQ keeps for itself or GitHub's default branch, one HQ cannot
// name, or one another Mate's open change holds, opens nothing and says what
// to do instead; so does a call whose addressed checkout is on main.
func TestOpenChange_RefusesABranchThatIsNotTheAgentsOwn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, branch string
		// refusal, when set, is the {code, reason} HQ answers the open with.
		refusal *hq.RefusedError
		want    string
	}{
		{name: "implicit branch on main", branch: " ", want: "addressed checkout"},
		{name: "main", branch: "main", want: "a branch of your own"},
		{name: "main as a ref", branch: "refs/heads/main", want: "a branch of your own"},
		{name: "a tag", branch: "refs/tags/v1", want: "a branch of your own"},
		{name: "HQ's mate/ namespace", branch: "mate/fix-login", want: "a branch of your own"},
		{name: "not a branch name", branch: "fix login", want: "not a branch name"},
		{name: "a name HQ cannot take", branch: "fix-login",
			refusal: &hq.RefusedError{Status: http.StatusBadRequest, Code: "invalid", Reason: "invalid_ref"}, want: "not a branch name"},
		{name: "another Mate's work", branch: "shared", want: "Other work already holds"},
		{name: "GitHub's default branch", branch: "master",
			refusal: &hq.RefusedError{Status: http.StatusConflict, Code: "conflict", Reason: "protected_ref"}, want: "GitHub's default branch move only by a merge"},
		{name: "a branch GitHub keeps for pull requests", branch: "release",
			refusal: &hq.RefusedError{Status: http.StatusConflict, Code: "conflict", Reason: "branch_protected"}, want: "for pull requests, so HQ cannot move it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newHQLab(t)
			lab.wire()
			lab.hq.openForAnotherMate("appdev", "shared")
			if tt.refusal != nil {
				lab.hq.refuseWith(tt.refusal.Status, tt.refusal.Code, tt.refusal.Reason, 1, func(r *http.Request) bool {
					return r.Method == http.MethodPost && r.URL.Path == "/api/mate/changes"
				})
			}

			_, text, isError := lab.openChangeFrom(tt.branch, "Fix the login")

			if !isError || !strings.Contains(text, tt.want) {
				t.Errorf("want a refusal naming %q, got isError=%v: %s", tt.want, isError, text)
			}
			if kept := lab.ledger(); len(kept) != 0 {
				t.Errorf("a refused open recorded %+v", kept)
			}
		})
	}
}

// TestOpenChange_ForgetsTheChangesTheStateItReadNamesSettled: change #1
// merges and the agent opens #2 before any pass learned it. open-change
// forgets #1 by the Mate's state it
// read anyway, and says the merge once, so a describe naming no branch then
// puts its words on #2 at the first call.
func TestOpenChange_ForgetsTheChangesTheStateItReadNamesSettled(t *testing.T) {
	lab := newHQLab(t)
	lab.wire()
	lab.pushFromMain("fix-login", map[string]string{"login.js": "the fix\n"})
	if first, text, isError := lab.openChangeFrom("fix-login", "Fix the login"); isError || !first.Created {
		t.Fatalf("the first open: %s", text)
	}
	lab.hq.mergeChange("appdev", 1)
	lab.snapshotMate(t.Context())
	lab.pushFromMain("add-signup", map[string]string{"signup.js": "the signup\n"})

	answer, text, isError := lab.openChangeFrom("add-signup", "Add the signup")

	if isError || !answer.Created || answer.PullRequest != 2 {
		t.Fatalf("want change #2 opened: %s", text)
	}
	if lab.kept(1) != nil {
		t.Error("open-change kept merged #1, which the Mate's state it read names merged")
	}
	if !strings.Contains(text, "#1 is merged") {
		t.Errorf("open-change does not say #1 merged, which no pass said yet: %s", text)
	}
	if described, isError := lab.describe("appdev", describedWords); isError || !strings.Contains(described, `"described":true`) {
		t.Errorf("a describe naming no branch did not put its words on #2: %s", described)
	}
}

// In a repository whose code is kept on GitHub, the work is pushed to origin,
// HQ, like any other, and the change's pull request is HQ's: the answer adds
// that HQ alone pushes to GitHub, puts the agent's branch there and opens its
// pull request, and the person merges it in Mate, and records the way the
// code is kept. Where HQ keeps the code, the answer is as it always was.
func TestOpenChange_InARepositoryKeptOnGitHubThePullRequestIsHQs(t *testing.T) {
	t.Parallel()
	const github = "https://github.com/acme/app"
	for _, tc := range []struct {
		name    string
		origin  *hq.RepoOrigin
		message string
		want    []string
	}{
		{
			name: "kept on GitHub", origin: &hq.RepoOrigin{URL: github, Mode: hq.OriginOnGitHub},
			want: []string{
				"Draft #1 is open in \"appdev\" for the branch \"fix-login\": push the work there (`zcp git appdev push origin fix-login`) — never force-push",
				`action="describe-change"`,
				"HQ alone pushes to GitHub and opens pull requests.",
				"Once the draft has an accepted version, HQ puts the branch there and opens its pull request.",
				"If GitHub already holds a branch of that name, HQ continues it by fast-forward, so the branch must hold GitHub's tip of it",
				"The person merges the accepted change in Mate",
			},
		},
		{
			name: "kept on GitHub, which HQ cannot reach", origin: &hq.RepoOrigin{URL: github, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped},
			want: []string{
				"HQ cannot reach the repository on GitHub now, so the branch and its pull request go there only once a person reconnects it in Mate.",
				"never push there yourself",
			},
		},
		{
			name:    "kept in HQ",
			message: "Draft #1 is open in \"appdev\" for the branch \"fix-login\": push the work there (`zcp git appdev push origin fix-login`) — never force-push — and once the requested work is committed and pushed, hand it over with zerops_workflow action=\"describe-change\" handover=true service=\"appdev\" branch=\"fix-login\" expectedHead=<the commit you pushed> try=[{setup, path, caption} of each page to open] description=\"…\" (markdown).",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lab := newHQLab(t)
			lab.wire()
			if tc.origin != nil {
				lab.hq.keepOn(*tc.origin)
				lab.snapshotMate(t.Context())
			}
			lab.snapshotMate(t.Context())
			lab.pushBranch("fix-login", map[string]string{"login.js": "the fix\n"})

			answer, text, isError := lab.openChangeFrom("fix-login", "Fix the login")

			if isError || !answer.Created {
				t.Fatalf("want change #1 opened: %s", text)
			}
			if tc.message != "" && answer.Message != tc.message {
				t.Errorf("message = %q, want %q", answer.Message, tc.message)
			}
			for _, want := range tc.want {
				if !strings.Contains(answer.Message, want) {
					t.Errorf("message lacks %q: %s", want, answer.Message)
				}
			}
			if tc.origin != nil {
				if got := lab.meta().HQ.Origin; got == nil || got.Mode != tc.origin.Mode {
					t.Errorf("the pair's record of how its code is kept = %+v, want %q", got, tc.origin.Mode)
				}
			}
		})
	}
}

// witness: internal/tools/hq_change_open.go | if err := workflow.RecordHQWaitingOpen(stateDir, w); err != nil { → if err := error(nil); err != nil {
func TestOpenChange_HCOpenWait_KeepsTheRefusedBranchAndNamesTheSlots(t *testing.T) {
	t.Parallel()
	lab := newHQLab(t)
	lab.wire()
	for i := 1; i <= labOpenCap; i++ {
		if answer, text, isError := lab.openChangeFrom(fmt.Sprintf("work-%d", i), fmt.Sprintf("Work %d", i)); isError || !answer.Created {
			t.Fatalf("open #%d: %s", i, text)
		}
	}

	_, text, isError := lab.openChangeFrom("guestbook", "Sign the guestbook")

	if !isError {
		t.Fatalf("want the open past the limit refused: %s", text)
	}
	waiting := workflow.ListHQWaitingOpens(lab.stateDir)
	if len(waiting) != 1 || waiting[0].Branch != "guestbook" || waiting[0].Title != "Sign the guestbook" || waiting[0].Repo != "appdev" {
		t.Fatalf("waiting opens = %+v; want the refused branch kept with its title", waiting)
	}
	changes := hqChangesStatus(lab.ledger(), nil, workflow.ListHQWaitingOpens(lab.stateDir), time.Now(), nil)
	listed := false
	for _, repo := range changes {
		for _, w := range repo.Waiting {
			listed = listed || (repo.Repo == "appdev" && w.Branch == "guestbook" && w.Title == "Sign the guestbook")
		}
	}
	if !listed {
		t.Errorf("status changes = %+v; want the waiting branch listed", changes)
	}

	// The refusal names each Draft holding a slot by number, branch, title
	// and when HQ last changed it.
	app := "app-1"
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	title := "Old work"
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{
		{Number: 3, State: hq.ChangeOpen, Branch: "old-work", Title: title, UpdatedAt: "2026-11-30T12:00:00Z", Repos: []hq.ChangeRepo{{Repo: "web"}}},
	}})
	refusal := tooManyOpen(changeTarget{AppID: app, Repo: "web"}, "guestbook", state, now)
	for _, want := range []string{`#3 on "old-work"`, `"Old work"`, "3 d"} {
		if !strings.Contains(refusal.Message, want) {
			t.Errorf("the refusal does not name %s: %s", want, refusal.Message)
		}
	}
}

// witness: internal/tools/hq_change_open.go | result.Joined = opened.Joined → result.Joined = false
func TestOpenChange_HCOpenJoin_AnOpenFromAnotherRepositorysLeaseJoinsTheBranchsChange(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	dir, rt := openTaskState(t, openTaskRepo, "")
	writeOpenTaskState(t, rt, `[{"number":7,"repos":[{"repo":"api"}],"branch":"feature","state":"open"}]`)
	doer := checkLogDoer(func(r *http.Request) (*http.Response, error) {
		assertTaskOpenRequest(t, r, openTaskRepo, "")
		return taskOpenAnswer(http.StatusOK, `{"change":{"number":7,"repos":[{"repo":"api"},{"repo":"web"}],"branch":"feature","state":"open"},"created":false,"joined":true}`), nil
	})
	res, _, err := handleOpenChange(t.Context(), doer, ops.LeaseDeps{StateDir: dir}, rt, serverWork{},
		WorkflowInput{Service: "devpool-3", Branch: openTaskBranch, Title: "The work"})
	if err != nil || res.IsError {
		t.Fatalf("open = %v, %v", res, err)
	}
	var answer changeOpenResult
	if err := json.Unmarshal([]byte(resultText(t, res)), &answer); err != nil || answer.PullRequest != 7 || answer.Created ||
		!answer.Joined || !slices.Equal(answer.Repos, []string{"api", "web"}) || !strings.Contains(answer.Message, "now spans api and web") {
		t.Fatalf("open = %+v, %v; want change #7 joined, spanning api and web", answer, err)
	}
	if kept := hqChanges(dir); len(kept) != 1 || kept[0].Number != 7 || !kept[0].Touches("web") || !kept[0].Touches("api") {
		t.Fatalf("ledger = %+v, want change #7 touching api and web", kept)
	}
}

// witness: internal/tools/hq_change_open.go | case reasonBaseOneRepo: → case "base_one":
func TestOpenChange_HCBaseOneRepo_NamesTheRefusal(t *testing.T) {
	// non-parallel: openHQ reads the live identity before the supplied link.
	dir, rt := openTaskState(t, openTaskRepo, "")
	doer := checkLogDoer(func(*http.Request) (*http.Response, error) {
		return taskOpenAnswer(http.StatusConflict, `{"code":"conflict","reason":"base_one_repo"}`), nil
	})
	res, _, err := handleOpenChange(t.Context(), doer, ops.LeaseDeps{StateDir: dir}, rt, serverWork{},
		WorkflowInput{Service: "devpool-3", Branch: openTaskBranch, Title: "The work"})
	if err != nil || !res.IsError {
		t.Fatalf("open = %v, %v, want a refusal", res, err)
	}
	var refusal ErrorWire
	if err := json.Unmarshal([]byte(resultText(t, res)), &refusal); err != nil || refusal.APICode != "base_one_repo" ||
		!strings.Contains(refusal.Error, "stays in its one code repository") {
		t.Fatalf("refusal = %+v, %v, want base_one_repo named", refusal, err)
	}
	if kept := hqChanges(dir); len(kept) != 0 {
		t.Fatalf("ledger = %+v, want nothing kept for a refused open", kept)
	}
}

// witness: internal/workflow/hq_changes.go | if repo != "" && !kept.Touches(repo) { → if repo != "" && len(kept.Repos) == 0 {
func TestChangeLedger_HCLedger_AChangeIsKeptByItsNumberAcrossRepositories(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, repo := range []string{"web", "api"} {
		if err := recordHQChange(dir, "app", []string{repo}, 7, "feature", "", workflow.HQChangeFromOpen); err != nil {
			t.Fatal(err)
		}
	}
	kept := hqChanges(dir)
	if len(kept) != 1 || kept[0].Number != 7 || !slices.Equal(kept[0].Repos, []string{"web", "api"}) {
		t.Fatalf("ledger = %+v, want one change #7 touching web and api", kept)
	}
	for _, repo := range []string{"web", "api"} {
		if in := changesIn(kept, "app", repo); len(in) != 1 || in[0].Number != 7 {
			t.Errorf("changes in %s = %+v, want #7", repo, in)
		}
	}
}
