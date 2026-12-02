package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

type taskStateSource struct{ read hq.MateRead }

func (s taskStateSource) Read() hq.MateRead { return s.read }

func (taskStateSource) Watch(context.Context) (<-chan struct{}, error) {
	return nil, errors.ErrUnsupported
}

// witness: internal/tools/hq_change_task.go | if stateErr != nil { → if stateErr != nil && false {
func TestOpenBoundTask_HCTaskRead_AsksOnlyForAKnownOpenChange(t *testing.T) {
	t.Parallel()
	app := "app"
	open := hq.MateState{AppID: &app, Changes: []hq.MateChange{{Repo: "web", Branch: "fix", Number: 7, State: hq.ChangeOpen}}}
	for _, tc := range []struct {
		name, why, linkErr string
		read               hq.MateRead
		number             int
		noAddress          bool
	}{
		{name: "absent", why: "has not written", noAddress: true},
		{name: "unheard", read: hq.MateRead{Kind: hq.MateUnheard, Reason: "starting"}, why: "starting"},
		{name: "unreadable", read: hq.MateRead{Kind: hq.MateUnreadable, Cause: errors.New("invalid project")}, why: "invalid project"},
		{name: "outside this Mate's application", read: hq.HeardMateRead(hq.MateState{}, hq.MateLinkLinked), why: "outside this Mate's application"},
		{name: "known absence", read: hq.HeardMateRead(hq.MateState{AppID: &app}, hq.MateLinkLinked)},
		{name: "open", read: hq.HeardMateRead(open, hq.MateLinkLinked), number: 7},
		{name: "open with no HQ address", read: hq.HeardMateRead(open, hq.MateLinkLinked), noAddress: true, linkErr: "cannot address its HQ"},
		{name: "last heard open", read: hq.HeardMateRead(open, hq.MateLinkNotLinked), number: 7},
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
				reply.Header.Set("Mate-State-Rev", "8")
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
		name, body, unread string
		wantChanges        bool
	}{
		{name: "unheard", body: `{"link":"not-linked","reason":"starting","mate":null}`, unread: "starting"},
		{name: "a change and the merge rule are unread", body: `{"link":"linked","mate":{"rev":7,"projectId":"project","appId":"app","repos":[],"chief":null,"mergeLimited":"unknown","changes":[` +
			`{"repo":"web","number":3,"branch":"feature","state":"open"},` +
			`{"repo":"api","number":2,"branch":"sibling","state":"open","previewBuild":"foreign"},` +
			`{"repo":"api","number":1,"branch":"elsewhere","state":"open"}]}}`,
			unread: "api change #2 was not read", wantChanges: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "state.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			unlock, err := hq.LockMateState(filepath.Join(dir, "state.lock"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(unlock)
			rt := runtime.Info{InContainer: true, MateEnabled: true,
				HQ: &runtime.HQLink{ProjectID: "project", StatePath: path}}
			project := platform.NewMock().WithProject(&platform.Project{ID: "project", Name: "Where"})
			answer, err := WhereAnswer(t.Context(), ops.LeaseDeps{Client: project, ProjectID: "project", StateDir: dir},
				rt, nil, time.Now(), nil)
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
