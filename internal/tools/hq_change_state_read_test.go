package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

type taskStateSource struct{ read hq.MateRead }

func (s taskStateSource) Read(...hq.MatePart) hq.MateRead { return s.read }

func (taskStateSource) Watch(context.Context) (<-chan struct{}, error) {
	return nil, errors.ErrUnsupported
}

func (taskStateSource) Named() hq.MateStateNamed { return hq.MateStateNamed{} }

// witness: internal/tools/hq_change_task.go | if stateErr != nil { → if stateErr != nil && false {
func TestOpenBoundTask_HCTaskRead_AsksOnlyForAKnownOpenChange(t *testing.T) {
	t.Parallel()
	app := "app"
	open := hq.MateFacts{AppID: &app, Changes: []hq.MateChange{{Branch: "fix", Number: 7, State: hq.ChangeOpen, Repos: []hq.ChangeRepo{{Repo: "web"}}}}}
	for _, tc := range []struct {
		name, why, linkErr string
		read               hq.MateRead
		number             int
		noAddress          bool
	}{
		{name: "nothing read", why: "not read from HQ", noAddress: true},
		{name: "HQ unavailable", read: hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}, why: "not read from HQ"},
		{name: "unreadable", read: hq.MateRead{Kind: hq.MateUnreadable, Cause: errors.New("invalid project")}, why: "invalid project"},
		{name: "outside this Mate's application", read: hq.HeardMateRead(hq.MateFacts{}), why: "outside this Mate's application"},
		{name: "known absence", read: hq.HeardMateRead(hq.MateFacts{AppID: &app})},
		{name: "open", read: hq.HeardMateRead(open), number: 7},
		{name: "open with no HQ address", read: hq.HeardMateRead(open), noAddress: true, linkErr: "cannot address its HQ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			identity := hq.Identity{Origin: "https://hq.example.test", ProjectID: "project", Key: "test-key", State: taskStateSource{read: tc.read}}
			if tc.noAddress {
				identity.Origin = ""
			}
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				calls++
				var asked struct {
					Task   string `json:"task"`
					Repo   string `json:"repo"`
					Branch string `json:"branch"`
				}
				if err := json.NewDecoder(req.Body).Decode(&asked); err != nil {
					t.Fatal(err)
				}
				if req.Method != http.MethodPost || req.URL.Path != "/api/mate/changes" ||
					asked.Task != "task-1" || asked.Repo != "web" || asked.Branch != "fix" {
					t.Fatalf("request %s %s %+v", req.Method, req.URL.Path, asked)
				}
				reply := previewTestAnswer(`{"created":false,"change":{"number":7,"branch":"fix"}}`)
				return reply, nil
			})
			got, err := openBoundTask(t.Context(), identity, doer, t.TempDir(), ops.LeaseTargetInfo{
				HQ: &hq.RepoRef{AppID: app, Repo: "web"}, Branch: "fix", Task: "task-1",
			})
			switch {
			case tc.why != "":
				if err == nil || !strings.Contains(err.Error(), "unknown, nothing was asked") || !strings.Contains(err.Error(), tc.why) {
					t.Errorf("error %v, want unknown with %s", err, tc.why)
				}
			case tc.linkErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.linkErr) {
					t.Errorf("error %v, want the link failure %s", err, tc.linkErr)
				}
			case err != nil:
				t.Errorf("link task: %v", err)
			}
			if got.Number != tc.number || (calls == 1) != (tc.number > 0) || calls > 1 {
				t.Errorf("linked %+v with %d calls, want number %d", got, calls, tc.number)
			}
		})
	}
}

// witness: internal/tools/hq_merge_limited.go | return "someone with merge access" → return "the person"
func TestWhere_HCStateRead_NamesUnreadFacts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mate, unread string
		wantChanges        bool
	}{
		{name: "HQ unavailable", unread: "not read from HQ"},
		{name: "a change and the merge rule are unread", mate: `{"rev":7,"projectId":"project","appId":"app","repos":[],"chief":null,"mergeLimited":"unknown","changes":[` +
			`{"number":3,"repos":[{"repo":"web"}],"branch":"feature","state":"open"},` +
			`{"number":2,"repos":[{"repo":"api"}],"branch":"sibling","state":"open","previewBuild":"foreign"},` +
			`{"number":1,"repos":[{"repo":"api"}],"branch":"elsewhere","state":"open"}]}`,
			unread: "api change #2 was not read", wantChanges: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var doer hq.Doer = checkLogDoer(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("connection refused")
			})
			if tc.mate != "" {
				doer = hqtest.StateHQ(tc.mate, nil)
			}
			rt := runtime.Info{InContainer: true, MateEnabled: true, HQ: &runtime.HQLink{Origin: "https://hq.example.test",
				ProjectID: "project", Key: "test-key", StatePath: filepath.Join(dir, "state.json"), HTTP: doer}}
			project := platform.NewMock().WithProject(&platform.Project{ID: "project", Name: "Where"})
			answer, err := WhereAnswer(t.Context(), ops.LeaseDeps{Client: project, ProjectID: "project", StateDir: dir},
				rt, nil, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(answer, tc.unread) || strings.Contains(answer, "HQ cannot be reached") {
				t.Errorf("where = %q, want %q", answer, tc.unread)
			}
			for _, change := range []string{"change #3 feature", "change #1 elsewhere"} {
				if strings.Contains(answer, change) != tc.wantChanges {
					t.Errorf("where = %q, want %q present %t", answer, change, tc.wantChanges)
				}
			}
			if strings.Contains(answer, "change #2 sibling") {
				t.Errorf("where reported an unread change as decoded: %s", answer)
			}
			guidance := resultText(t, hqReleaseHandoff(rt, dir))
			if !strings.Contains(guidance, "Who can merge or release is unknown") ||
				!strings.Contains(guidance, "someone with merge access") || strings.Contains(guidance, "They can also release") {
				t.Errorf("release guidance = %s, want unknown merge access", guidance)
			}
			t.Log(answer)
		})
	}
}

// witness: internal/tools/workflow_release.go | if state, err := read.State(); err == nil && runsOutside(state) { → if state, err := read.State(); err == nil && runsOutside(state) && false {
func TestRelease_HCReleaseOutside_PromisesNoCard(t *testing.T) {
	t.Parallel()
	for production, outside := range map[string]bool{"outside": true, "zerops": false, "git": false} {
		t.Run(production, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			mate := `{"rev":7,"projectId":"project","appId":"app","repos":[],"changes":[],"chief":null,"mates":1,"production":"` + production + `"}`
			rt := runtime.Info{InContainer: true, MateEnabled: true, HQ: &runtime.HQLink{Origin: "https://hq.example.test",
				ProjectID: "project", Key: "test-key", StatePath: filepath.Join(dir, "state.json"), HTTP: hqtest.StateHQ(mate, nil)}}
			said := resultText(t, hqReleaseHandoff(rt, dir))
			if !outside && !strings.Contains(said, ops.ReleaseOutcomeNote) {
				t.Errorf("production %s: the handoff lacks the release outcome advice: %s", production, said)
			}
			if strings.Contains(said, "zerops_propose_release") == outside || strings.Contains(said, "Mate tells you production's address") == outside ||
				strings.Contains(said, "the way they deploy it themselves") != outside {
				t.Errorf("production %s: handoff = %s", production, said)
			}
		})
	}
}
