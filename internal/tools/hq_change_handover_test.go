package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// handoverRig is a Mate with Draft #7 on branch feature of repository code,
// its dev pair apidev on the Draft's pushed head, and an HQ whose change
// routes answer is given and whose writes the rig records.
type handoverRig struct {
	d     devGitDeps
	srv   *mcp.Server
	mu    sync.Mutex
	edits []hq.ChangeEdit
	posts []string
}

func newHandoverRig(t *testing.T, answer func(req *http.Request) (*http.Response, error)) *handoverRig {
	t.Helper()
	rig := &handoverRig{d: previewTestDeps(t)}
	writeDraftState(t, &rig.d)
	rig.d.ssh = &leaseStubSSH{fn: draftCheckout{}.checkout}
	ready := recordedOpenChange(t, "draft.ready")
	rig.d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodPatch:
			var edit hq.ChangeEdit
			if err := json.NewDecoder(req.Body).Decode(&edit); err != nil {
				return nil, fmt.Errorf("decode edit: %w", err)
			}
			rig.mu.Lock()
			rig.edits = append(rig.edits, edit)
			rig.mu.Unlock()
		case req.Method == http.MethodPost:
			rig.mu.Lock()
			rig.posts = append(rig.posts, req.URL.Path)
			rig.mu.Unlock()
		case req.Method+" "+req.URL.Path == "GET /api/mate/changes":
			return previewTestAnswer(`{"change":` + ready + `}`), nil
		}
		return answer(req)
	})
	rig.srv = mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	engine := workflow.NewEngine(rig.d.stateDir, workflow.EnvContainer, nil)
	RegisterWorkflow(rig.srv, rig.d.client, rig.d.httpClient, rig.d.rt.ProjectID, nil, engine, nil, rig.d.stateDir, "zcp", nil, rig.d.ssh, rig.d.rt, "")
	return rig
}

func (r *handoverRig) call(t *testing.T, input map[string]any) (string, bool) {
	t.Helper()
	result := callTool(t, r.srv, "zerops_workflow", input)
	return getTextContent(t, result), result.IsError
}

func (r *handoverRig) written() ([]hq.ChangeEdit, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.edits, r.posts
}

func refusalCode(t *testing.T, body string) string {
	t.Helper()
	var wire ErrorWire
	if err := json.Unmarshal([]byte(body), &wire); err != nil {
		t.Fatalf("refusal %s: %v", body, err)
	}
	return wire.Code
}

// witness: internal/tools/hq_change_description.go | if input.Handover.Bool() { → if true {
func TestDescribeChange_HCWorkNote_KeepsTheDraftWorking(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(hqtest.Change(t, "edit.working")), nil
	})
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count."})
	edits, _ := rig.written()
	if failed || len(edits) != 1 || edits[0].Handover || edits[0].Builds != "" ||
		len(edits[0].ExpectedHeads) != 1 || edits[0].ExpectedHeads["code"] != hqtest.PreviewHead ||
		edits[0].Body == nil || *edits[0].Body != "Adds the item count." {
		t.Fatalf("working note = %s, edits = %+v, want the body pinned to code's pushed head", body, edits)
	}
	if !strings.Contains(body, "stays working") || strings.Contains(body, "handed over") {
		t.Errorf("working note words = %s, want the Draft kept working", body)
	}
	t.Logf("working note sent %+v and said %s", edits[0], body)
}

// A working note written for one revision never lands on a newer one HQ
// holds (head_moved), and one that changed nothing on a handed-over Draft
// says the Draft is still offered.
// witness: internal/tools/hq_change_description.go | edit.ExpectedHeads = ask.Heads → _ = ask.Heads
// witness: internal/tools/hq_change_description.go | if draft := standing.Draft; draft != nil && draft.Kind == hq.DraftReady { → if false {
func TestDescribeChange_HCWorkNotePin_PinsTheNoteAndReadsTheStanding(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(withStanding(t, hqtest.Change(t, "edit.working"), "draft.ready")), nil
	})
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count."})
	edits, _ := rig.written()
	if failed || len(edits) != 1 || edits[0].Handover || edits[0].ExpectedHeads["code"] != hqtest.PreviewHead {
		t.Fatalf("working note = %s, edits = %+v, want a note pinned to code's pushed head", body, edits)
	}
	if strings.Contains(body, "stays working") || !strings.Contains(body, "handover stands") {
		t.Errorf("unchanged note on a ready Draft = %s, want the handover standing", body)
	}
}

// withStanding is a recorded change answer with HQ's recorded standing name.
func withStanding(t *testing.T, answer, standing string) string {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(answer), &fields); err != nil {
		t.Fatal(err)
	}
	target := fields
	if inner, ok := fields["change"]; ok {
		if err := json.Unmarshal(inner, &target); err != nil {
			t.Fatal(err)
		}
	}
	target["standing"] = json.RawMessage(hqtest.Standing(t, standing))
	if _, ok := fields["change"]; ok {
		data, err := json.Marshal(target)
		if err != nil {
			t.Fatal(err)
		}
		fields["change"] = data
	}
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A repository joined to the change whose branch stands at main holds no head
// in HQ's revision, so the handover pins the repositories with a head alone
// and needs no copy of the other.
// witness: internal/tools/hq_change_description.go | pins := make(map[string]string, len(held)) → pins := map[string]string{"web": ""}
func TestDescribeChange_HCHandoverAtMain_PinsOnlyTheReposWithAHead(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(hqtest.Change(t, "edit.handover")), nil
	})
	joined := strings.Replace(hqtest.DraftState("code"), `"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"}]`,
		`"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"},{"repo":"web","head":null}]`, 1)
	rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(joined)
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	edits, _ := rig.written()
	if failed || len(edits) != 1 || len(edits[0].ExpectedHeads) != 1 || edits[0].ExpectedHeads["code"] != hqtest.PreviewHead {
		t.Fatalf("handover with web at main = %s, edits = %+v, want code's head alone", body, edits)
	}
}

// witness: internal/tools/hq_change_description.go | ask = &handoverAsk{Heads: heads, Builds: input.Builds, Handover: true} → ask = &handoverAsk{Heads: heads, Handover: true}
// witness: internal/tools/hq_change_description.go | case r.Handover != nil && repo != hq.RecipeRepo: → case false:
// witness: internal/hq/changes.go | if edit.Handover && change.Handover == nil { → if false {
func TestDescribeChange_HCHandover_SendsTheHeadsAndReadsTheAcknowledgement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, builds, recording, want, code string
	}{
		{name: "code only", recording: "edit.handover", want: "pending"},
		{name: "builds changed", builds: "changed", recording: "edit.handover-builds", want: "queued"},
		{name: "unacknowledged", recording: "edit.working", code: platform.ErrAPIError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
				return previewTestAnswer(hqtest.Change(t, tc.recording)), nil
			})
			input := map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true}
			if tc.builds != "" {
				input["builds"] = tc.builds
			}
			body, failed := rig.call(t, input)
			edits, _ := rig.written()
			if len(edits) != 1 || !edits[0].Handover || edits[0].Builds != tc.builds || edits[0].ExpectedHeads["code"] != hqtest.PreviewHead || len(edits[0].ExpectedHeads) != 1 {
				t.Fatalf("handover sent %+v, want handover at code's pushed head with builds %q", edits, tc.builds)
			}
			if tc.code != "" {
				if !failed || refusalCode(t, body) != tc.code || !strings.Contains(body, "not handed over") {
					t.Errorf("unacknowledged handover = %s, want %s naming it not handed over", body, tc.code)
				}
				return
			}
			var answer changeDescriptionResult
			if err := json.Unmarshal([]byte(body), &answer); err != nil || failed || answer.Handover == nil || string(answer.Handover.BuildCheck) != tc.want {
				t.Fatalf("handover = %s, want buildCheck %s", body, tc.want)
			}
			if !strings.Contains(answer.Message, "handed over at") || strings.Contains(answer.Message, "not handed over") {
				t.Errorf("handover message = %s, want handed over at the pushed head", answer.Message)
			}
			t.Logf("handover %s answered %s", tc.name, answer.Message)
		})
	}
}

// A handover offers only the commit the agent stands on: a copy with
// uncommitted work is refused before HQ is asked, so the person never judges
// a Preview built without what the agent ran. A working note from the same
// copy offers nothing and is sent.
// witness: internal/tools/hq_change_description.go | if addressed.dirty && repo != hq.RecipeRepo { → if false {
func TestDescribeChange_HCHandoverDirty_RefusesBeforeHQ(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(hqtest.Change(t, "edit.working")), nil
	})
	rig.d.ssh = &leaseStubSSH{fn: draftCheckout{dirty: true}.checkout}
	rig.srv = mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	engine := workflow.NewEngine(rig.d.stateDir, workflow.EnvContainer, nil)
	RegisterWorkflow(rig.srv, rig.d.client, rig.d.httpClient, rig.d.rt.ProjectID, nil, engine, nil, rig.d.stateDir, "zcp", nil, rig.d.ssh, rig.d.rt, "")
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true, "builds": "changed"})
	if edits, _ := rig.written(); len(edits) != 0 {
		t.Fatalf("dirty handover sent %+v, want nothing sent", edits)
	}
	if !failed || refusalCode(t, body) != platform.ErrPrerequisiteMissing || !strings.Contains(body, "Nothing was handed over") || !strings.Contains(body, "uncommitted work") {
		t.Fatalf("dirty handover = %s, want PREREQUISITE_MISSING naming the uncommitted work", body)
	}
	body, failed = rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count."})
	if edits, _ := rig.written(); failed || len(edits) != 1 || edits[0].Handover {
		t.Fatalf("working note from a dirty copy = %s, edits %+v, want the note sent", body, edits)
	}
}

// hostCheckouts answers each dev service's checkout read from its own copy.
type hostCheckouts struct {
	*leaseStubSSH
	hosts map[string]draftCheckout
}

func (h hostCheckouts) ExecSSH(_ context.Context, host, command string) ([]byte, error) {
	return h.hosts[host].checkout(command)
}

func (h hostCheckouts) ExecSSHStdin(ctx context.Context, host, command string, _ []byte) ([]byte, error) {
	return h.ExecSSH(ctx, host, command)
}

// A dirty copy of another repository the change spans is work the handover
// would not offer as well: refused before HQ is asked, naming that repository.
// witness: internal/tools/hq_change_description.go | if len(dirty) > 0 { → if false {
// witness: internal/tools/hq_change_description.go | return head, !dirty, true → return head, !dirty || true, true
func TestDescribeChange_HCHandoverDirtyOther_RefusesAnotherRepositorysDirtyCopy(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(req *http.Request) (*http.Response, error) {
		t.Errorf("a handover with a dirty web copy sent %s %s", req.Method, req.URL.Path)
		return nil, errors.New("unexpected call to HQ")
	})
	two := strings.Replace(hqtest.DraftState("code"), `"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"}]`,
		`"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"},{"repo":"web","head":"`+hqtest.PreviewHead+`"}]`, 1)
	rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(two)
	if err := workflow.WriteServiceMeta(rig.d.stateDir, &workflow.ServiceMeta{Hostname: "webdev", PrimarySetupName: "dev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "web"}}); err != nil {
		t.Fatal(err)
	}
	rig.d.ssh = hostCheckouts{leaseStubSSH: &leaseStubSSH{}, hosts: map[string]draftCheckout{"apidev": {}, "webdev": {dirty: true}}}
	rig.srv = mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	engine := workflow.NewEngine(rig.d.stateDir, workflow.EnvContainer, nil)
	RegisterWorkflow(rig.srv, rig.d.client, rig.d.httpClient, rig.d.rt.ProjectID, nil, engine, nil, rig.d.stateDir, "zcp", nil, rig.d.ssh, rig.d.rt, "")
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	if !failed || refusalCode(t, body) != platform.ErrPrerequisiteMissing || !strings.Contains(body, "in web holds uncommitted work") {
		t.Fatalf("handover with a dirty web copy = %s, want PREREQUISITE_MISSING naming web", body)
	}
}

// A handover always names the addressed copy's commit, also where HQ holds no
// head of that repository yet, so HQ never takes an offer without it.
// witness: internal/tools/hq_change_description.go | held[target.Repo] = cmp.Or(held[target.Repo], addressed.head) → _ = cmp.Or(held[target.Repo], addressed.head)
func TestDescribeChange_HCHandoverAddressed_PinsTheAddressedCommitHQHasNoHeadOf(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(*http.Request) (*http.Response, error) {
		return previewTestAnswer(hqtest.Change(t, "edit.handover")), nil
	})
	unpushed := strings.Replace(hqtest.DraftState("code"), `"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"}]`,
		`"repos":[{"repo":"code","head":null},{"repo":"web","head":"`+hqtest.PreviewHead+`"}]`, 1)
	rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(unpushed)
	if err := workflow.WriteServiceMeta(rig.d.stateDir, &workflow.ServiceMeta{Hostname: "webdev", PrimarySetupName: "dev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "web"}}); err != nil {
		t.Fatal(err)
	}
	rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	edits, _ := rig.written()
	if len(edits) != 1 || edits[0].ExpectedHeads["code"] != hqtest.PreviewHead || edits[0].ExpectedHeads["web"] != hqtest.PreviewHead {
		t.Fatalf("handover sent %+v, want code's commit beside web's", edits)
	}
}

// A handover whose answer never came is not repeated blind: standing is read
// first, so the same input never offers heads that moved meanwhile.
// witness: internal/tools/hq_change_description.go | case handover: → case false:
func TestDescribeChange_HCHandoverUnknown_ReadsStandingBeforeAgain(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("connection reset")
	})
	body, _ := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	if !strings.Contains(body, "whether it was taken is not known") || !strings.Contains(body, "action=status first") || strings.Contains(body, "same input") {
		t.Fatalf("unknown handover = %s, want standing read first, never the same input again", body)
	}
}

// A handover names the copy's commit: a classic copy holding another branch
// at another commit runs work the handover would not offer, so it refuses;
// one whose clean tree is the branch's pushed head runs exactly it.
// witness: internal/tools/hq_change_description.go | if !addressed.servesDraft() { → if false {
func TestHandoverCopyRefusal_HCHandoverOffBranch_OnlyTheCopyThatRunsTheHead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		copy   descriptionCopy
		repo   string
		refuse string
	}{
		{name: "on the branch", copy: descriptionCopy{name: "appdev", branch: "feature"}, repo: "code"},
		{name: "another branch at the pushed head", copy: descriptionCopy{name: "appdev", branch: "feature", checkout: "other", atPushed: true}, repo: "code"},
		{name: "another branch", copy: descriptionCopy{name: "appdev", branch: "feature", checkout: "other"}, repo: "code", refuse: `holds "other", not "feature"`},
		{name: "dirty", copy: descriptionCopy{name: "appdev", branch: "feature", dirty: true}, repo: "code", refuse: "uncommitted work"},
		{name: "recipe dirty", copy: descriptionCopy{name: "appdev", branch: "feature", dirty: true}, repo: hq.RecipeRepo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := handoverCopyRefusal(tc.copy, tc.repo)
			var refusal *platform.PlatformError
			switch {
			case tc.refuse == "" && err != nil:
				t.Fatalf("refused %v, want the handover allowed", err)
			case tc.refuse != "" && (!errors.As(err, &refusal) || refusal.Code != platform.ErrPrerequisiteMissing || !strings.Contains(refusal.Message, tc.refuse)):
				t.Fatalf("refusal = %v, want PREREQUISITE_MISSING with %q", err, tc.refuse)
			}
		})
	}
}

// witness: internal/tools/hq_change_description.go | if len(missing) > 0 { → if false {
func TestDescribeChange_HCHandoverCopies_RefusesAHandoverMissingARepository(t *testing.T) {
	t.Parallel()
	rig := newHandoverRig(t, func(req *http.Request) (*http.Response, error) {
		t.Errorf("a handover missing a repository sent %s %s", req.Method, req.URL.Path)
		return nil, errors.New("unexpected call to HQ")
	})
	two := strings.Replace(hqtest.DraftState("code"), `"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"}]`,
		`"repos":[{"repo":"code","head":"`+hqtest.PreviewHead+`"},{"repo":"web","head":"`+hqtest.PreviewHead+`"}]`, 1)
	rig.d.rt.HQ.HTTP.(*stateAnswerHQ).set(two)
	body, failed := rig.call(t, map[string]any{"action": "describe-change", "service": "apidev", "branch": "feature", "description": "Adds the item count.", "handover": true})
	if !failed || refusalCode(t, body) != platform.ErrPrerequisiteMissing || !strings.Contains(body, "web") {
		t.Errorf("handover without web's copy = %s, want PREREQUISITE_MISSING naming web", body)
	}
	t.Logf("refused: %s", body)
}

// witness: internal/tools/hq_change_description.go | input.Builds != "" && !input.Handover.Bool() → false
func TestDescribeChange_HCHandoverArgs_RefusesBuildsOutsideAHandover(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		input map[string]any
	}{
		{"builds without handover", map[string]any{"action": "describe-change", "builds": "changed"}},
		{"builds other than changed", map[string]any{"action": "describe-change", "handover": true, "builds": "all"}},
		{"handover on another action", map[string]any{"action": "list", "handover": true}},
		{"builds on another action", map[string]any{"action": "list", "builds": "changed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newHandoverRig(t, func(req *http.Request) (*http.Response, error) {
				t.Errorf("refused input sent %s %s", req.Method, req.URL.Path)
				return nil, errors.New("unexpected call to HQ")
			})
			tc.input["service"], tc.input["branch"], tc.input["description"] = "apidev", "feature", "Adds the item count."
			body, failed := rig.call(t, tc.input)
			if !failed || refusalCode(t, body) != platform.ErrInvalidParameter {
				t.Errorf("%s = %s, want INVALID_PARAMETER", tc.name, body)
			}
		})
	}
}

// witness: internal/tools/hq_change_retry_build.go | refused.Reason == "build_open": → refused.Reason == "build_opened":
func TestRetryBuild_HCRetryBuild_AsksHQForANewBuildOfTheHandedOverRevision(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, recording, want string
		status                int
	}{
		{name: "queued", recording: "retry-build.queued", want: "is queued"},
		{name: "build open", recording: "retry-build.build-open", status: http.StatusConflict, want: "already running"},
		{name: "not ready", recording: "retry-build.not-ready", status: http.StatusConflict, want: "hand over again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newHandoverRig(t, func(req *http.Request) (*http.Response, error) {
				if req.Method+" "+req.URL.Path != "POST /api/mate/changes/7/retry-build" {
					return nil, fmt.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				}
				if tc.status != 0 {
					return previewTestRefusal(tc.status, hqtest.Change(t, tc.recording)), nil
				}
				return previewTestAnswer(hqtest.Change(t, tc.recording)), nil
			})
			body, failed := rig.call(t, map[string]any{"action": "retry-build", "service": "apidev", "branch": "feature"})
			_, posts := rig.written()
			var answer retryBuildResult
			if err := json.Unmarshal([]byte(body), &answer); err != nil || failed || len(posts) != 1 || answer.PullRequest != 7 || !strings.Contains(answer.Message, tc.want) {
				t.Fatalf("retry-build = %s (posts %v), want #7 saying %q", body, posts, tc.want)
			}
			if tc.status == 0 && answer.BuildID != "build-8" {
				t.Errorf("retry-build build = %q, want build-8", answer.BuildID)
			}
			t.Logf("retry-build %s: %s", tc.name, answer.Message)
		})
	}
}
