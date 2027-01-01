package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
)

type checkLogDoer func(*http.Request) (*http.Response, error)

func (d checkLogDoer) Do(r *http.Request) (*http.Response, error) { return d(r) }

// RunGit is git against an HQ whose repositories hold nothing these units
// read: a scratch starts empty, a branch fetch finds no branch and a commit
// fetch no such commit, so a hand-over carries no removal of parts and a
// preview's values read fails, without a git process.
func (checkLogDoer) RunGit(_ context.Context, _ string, _ []string, _ io.Reader, args []string) (stdout, stderr []byte, err error) {
	switch {
	case !slices.Contains(args, "fetch"):
		return nil, nil, nil
	case strings.Contains(args[len(args)-1], "refs/heads/"):
		_, ref, _ := strings.Cut(args[len(args)-1], ":")
		return nil, []byte("fatal: couldn't find remote ref " + ref), checkLogGitExitError(128)
	default:
		return nil, []byte("fatal: remote error: upload-pack: not our ref " + args[len(args)-1]), checkLogGitExitError(128)
	}
}

// checkLogGitExitError is a git exit as RunGit answers it.
type checkLogGitExitError int

func (e checkLogGitExitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e checkLogGitExitError) ExitCode() int { return int(e) }

// witness: internal/tools/hq_check_log.go | client.FailingChecks(ctx, in.Change) → client.FailingChecks(ctx, in.Change+1)
func TestCheckLog_KL1_AsksHQForTheChecksOrOneChecksLog(t *testing.T) {
	// non-parallel: opening the live identity also reads the process environment.
	const listAnswer = `{"repos":[{"repo":"app","head":"abc123","checks":[]}]}`
	const logAnswer = `{"check":{"id":138175492335,"name":"build","conclusion":"failure","url":"https://github.com/example/check"},"head":"abc123","lines":400,"whole":true,"selected":41,"entries":[]}`
	tests := []struct {
		name, path, response string
		args                 map[string]any
		status               int
		wantError            bool
	}{
		{"list", "/api/mate/changes/7/checks", listAnswer, map[string]any{"repo": "app", "change": 7}, 200, false},
		{"range", "/api/mate/changes/7/checks/138175492335/log?from=300&repo=app&to=340", logAnswer, map[string]any{"repo": "app", "change": 7, "check": int64(138175492335), "from": 300, "to": 340}, 200, false},
		{"last lines", "/api/mate/changes/7/checks/138175492335/log?repo=app", logAnswer, map[string]any{"repo": "app", "change": 7, "check": int64(138175492335)}, 200, false},
		{"superseded log", "/api/mate/changes/7/checks/42/log?repo=app", `{"check":{"id":42,"name":"build"},"repo":"app","head":"old","whole":true,"entries":[]}`, map[string]any{"repo": "app", "change": 7, "check": 42}, 200, false},
		{"review setup", "/api/mate/changes/7/checks", `{"repos":[{"repo":"app","head":"new","checks":[]}],"previewBuild":{"repos":[{"repo":"app","head":"new"}],"parts":[{"part":"stage","setup":"api","stage":"stage.example","outcome":"failed","phase":"health","reason":"unhealthy","probe":{"url":"https://stage.example/health","status":503,"at":"2026-11-26T20:00:00Z"}}]}}`, map[string]any{"repo": "app", "change": 7, "setup": "api"}, 200, false},
		{"pattern", "/api/mate/changes/7/checks/138175492335/log?match=fail%7Cerror&repo=app", logAnswer, map[string]any{"repo": "app", "change": 7, "check": int64(138175492335), "match": "fail|error"}, 200, false},
		{"invalid values reach HQ", "/api/mate/changes/7/checks/0/log?from=0&match=&repo=app", `{"code":"invalid","reason":"check"}`, map[string]any{"repo": "app", "change": 7, "check": 0, "from": 0, "match": ""}, 400, true},
		{"unavailable is not retried", "/api/mate/changes/7/checks", `{"code":"unavailable"}`, map[string]any{"repo": "app", "change": 7}, 503, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []struct {
				method, path string
				authorized   bool
			}
			doer := checkLogDoer(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				requests = append(requests, struct {
					method, path string
					authorized   bool
				}{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization") == "Project unit-key"})
				mu.Unlock()
				if _, isCheck := tt.args["check"]; isCheck && r.URL.RequestURI() == "/api/mate/changes/7/checks" && tt.status == 200 {
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(listAnswer))}, nil
				}
				return &http.Response{StatusCode: tt.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tt.response))}, nil
			})
			rt := runtime.Info{InContainer: true, MateEnabled: true, HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "p1", Key: "unit-key"}}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			RegisterCheckLog(srv, doer, rt, nil, nil, "p1")
			ctx := context.Background()
			st, ct := mcp.NewInMemoryTransports()
			serverSession, err := srv.Connect(ctx, st, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer serverSession.Close()
			client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
			session, err := client.Connect(ctx, ct, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			listed, err := session.ListTools(ctx, &mcp.ListToolsParams{})
			if err != nil || len(listed.Tools) != 1 {
				t.Fatalf("list tools: %+v, %v", listed, err)
			}
			tool := listed.Tools[0]
			if tool.Name != "zerops_check_log" || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint || tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
				t.Fatalf("tool annotations: %+v", tool)
			}
			result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool.Name, Arguments: tt.args})
			if err != nil || result == nil || result.IsError != tt.wantError || result.StructuredContent != nil {
				t.Fatalf("call result: %+v, %v", result, err)
			}
			if tt.wantError && tt.status == 400 && refusalText(result) != "HQ says `check` is not valid." {
				t.Errorf("HQ's invalid field: %q", extractText(result))
			}
			if tt.name == "superseded log" && !strings.Contains(extractText(result), "This log is for commit old. The change's checks are now those of abc123.") {
				t.Errorf("superseded answer: %q", extractText(result))
			}
			if tt.name == "review setup" && !strings.Contains(extractText(result), "https://stage.example/health") {
				t.Errorf("setup answer: %q", extractText(result))
			}
			mu.Lock()
			defer mu.Unlock()
			wantCount := 1
			if _, isCheck := tt.args["check"]; isCheck && tt.status == 200 {
				wantCount = 2
			}
			if len(requests) != wantCount || requests[0].method != http.MethodGet || requests[0].path != tt.path || !requests[0].authorized {
				t.Errorf("requests = %+v, want authorized GET %s and, after a log, the current checks", requests, tt.path)
			}
			if wantCount == 2 && len(requests) == 2 && (requests[1].method != http.MethodGet || requests[1].path != "/api/mate/changes/7/checks" || !requests[1].authorized) {
				t.Errorf("current checks request = %+v", requests[1])
			}
		})
	}
	for _, tt := range []struct {
		name string
		rt   runtime.Info
	}{
		{"standalone", runtime.Info{MateEnabled: true, HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "p1", Key: "unit-key"}}},
		{"disabled", runtime.Info{InContainer: true, HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "p1", Key: "unit-key"}}},
		{"no key", runtime.Info{InContainer: true, MateEnabled: true, HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "p1"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			RegisterCheckLog(srv, nil, tt.rt, nil, nil, "p1")
			ctx := context.Background()
			st, ct := mcp.NewInMemoryTransports()
			ss, err := srv.Connect(ctx, st, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ss.Close()
			client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
			session, err := client.Connect(ctx, ct, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			listed, err := session.ListTools(ctx, &mcp.ListToolsParams{})
			if err != nil || len(listed.Tools) != 0 {
				t.Fatalf("unavailable tool listed: %+v, %v", listed, err)
			}
		})
	}
}

// witness: internal/tools/hq_check_log.go | if topology.NamesCommit(r.Head, expected) { → if in.Head != nil && topology.NamesCommit(*in.Head, expected) {
// witness: internal/tools/hq_check_log.go | HQ holds no failed Preview build in %s: → HQ's failed Preview build in %s is for commit null:
// witness: internal/tools/hq_check_log.go | if log.Head == nil || !topology.NamesCommit(*log.Head, expected) { → if false {
// witness: internal/tools/hq_check_log.go | same method, path and port → a method, path and port of your choosing
func TestCheckLog_KLRepair_ReadsOnlyTheFailedRevisionAndPreservesReadiness(t *testing.T) {
	// non-parallel: opening the live identity also reads the process environment.
	// HQ's answers: #9's first Accept failed in web alone, each accepted head
	// null; #7's Rebuild of its Accepted version failed, and check 1's log.
	var recorded hq.ChecksAnswer
	if err := json.Unmarshal([]byte(hqtest.Change(t, "checks.failed-accept")), &recorded); err != nil {
		t.Fatal(err)
	}
	code, web := recorded.PreviewBuild.Heads()["code"], recorded.PreviewBuild.Heads()["web"]
	status := http.StatusInternalServerError
	// failedIn is #9's answer with web's part failed in phase, as zcp's own
	// finish named it.
	failedIn := func(phase string) string {
		var answer hq.ChecksAnswer
		if err := json.Unmarshal([]byte(hqtest.Change(t, "checks.failed-accept")), &answer); err != nil {
			t.Fatal(err)
		}
		for i, part := range answer.PreviewBuild.Parts {
			if part.Repo == "web" {
				part.Phase, part.Service, part.AppVersionID = phase, "webc9", "v6"
				part.Reason = "the readiness check GET /healthz on port 3000 did not pass"
				part.Probe = &hq.PreviewBuildProbe{URL: "https://preview.example/healthz", Status: &status, At: "2026-12-01T11:53:00Z"}
				answer.PreviewBuild.Parts[i] = part
			}
		}
		body, err := json.Marshal(answer)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	readiness := []string{"same method, path and port", "Ask the person before changing the check", "Follow their deployment instructions", "The failed Preview build gives no permission to deploy.", "zerops://atoms/develop-mate-accept"}
	for _, tt := range []struct {
		name, checks string
		change       int
		args         map[string]any
		want         []string
		refused      bool
	}{
		{"a first Accept's failed build", hqtest.Change(t, "checks.failed-accept"), 9, map[string]any{"repo": "web", "expectedHead": web},
			[]string{"setup web", "Call zerops_check_log with setup"}, false},
		{"another commit's build", hqtest.Change(t, "checks.failed-accept"), 9, map[string]any{"repo": "web", "expectedHead": code},
			[]string{"The failed Preview build covered commit " + web + " in web"}, true},
		{"no failed build", `{"repos":[{"repo":"web","head":null,"checks":[]}]}`, 9, map[string]any{"repo": "web", "expectedHead": web},
			[]string{"HQ holds no failed Preview build in web"}, true},
		{"deploy readiness", failedIn("deploy"), 9, map[string]any{"repo": "web", "setup": "web", "expectedHead": web},
			append([]string{"the readiness check GET /healthz on port 3000 did not pass"}, readiness...), false},
		{"health probe", failedIn("health"), 9, map[string]any{"repo": "web", "setup": "web", "expectedHead": web},
			append([]string{"Probe https://preview.example/healthz", "HTTP 500"}, readiness...), false},
		{"the log's commit", hqtest.Change(t, "checks.failed-build"), 7, map[string]any{"repo": "code", "check": 1, "expectedHead": hqtest.PreviewHead},
			[]string{"build (failure), check run 1, commit " + hqtest.PreviewHead}, false},
		{"another commit's log", hqtest.Change(t, "checks.failed-build"), 7, map[string]any{"repo": "code", "check": 1, "expectedHead": hqtest.PreviewMain},
			[]string{"The selected log is for commit " + hqtest.PreviewHead}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checks := fmt.Sprintf("/api/mate/changes/%d/checks", tt.change)
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case checks:
					return previewTestAnswer(tt.checks), nil
				case checks + "/1/log":
					return previewTestAnswer(hqtest.Change(t, "checks.log")), nil
				}
				t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
				return previewTestAnswer(`{}`), nil
			})
			rt := runtime.Info{InContainer: true, MateEnabled: true, HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "p1", Key: "unit-key"}}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			RegisterCheckLog(srv, doer, rt, nil, nil, "p1")
			tt.args["change"] = tt.change
			result := callTool(t, srv, "zerops_check_log", tt.args)
			got := extractText(result)
			if result.IsError != tt.refused || result.StructuredContent != nil {
				t.Fatalf("answer = %q, want refusal=%t", got, tt.refused)
			}
			for _, text := range tt.want {
				if !strings.Contains(got, text) {
					t.Errorf("answer %q lacks %q", got, text)
				}
			}
		})
	}
}

// witness: internal/tools/hq_check_log.go | if !log.Whole { → if log.Whole {
func TestCheckLog_KL2_SaysHQsAnswerAsLines(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, answer, want string
		log                bool
	}{
		{"checks", `{"repos":[{"repo":"app","head":"abc123","checks":[{"id":138175492335,"name":"build","conclusion":"failure","url":"https://github.com/check/1"},{"id":138175492336,"name":"lint","conclusion":"timed_out","url":"https://github.com/check/2"}]}]}`, "Failing checks for #7 in app at commit abc123:\n- build: failure, check run 138175492335, https://github.com/check/1\n- lint: timed_out, check run 138175492336, https://github.com/check/2", false},
		{"none", `{"repos":[{"repo":"app","head":"abc123","checks":[]}]}`, "No check run is failing on commit abc123.", false},
		{"no head", `{"repos":[{"repo":"app","head":null,"checks":[]}]}`, "No GitHub check to read in app: #7 has no Accepted version yet, and GitHub checks are read on its accepted head. HQ checks a revision that changes a stage when it is described; that check shows here as a Preview build.", false},
		{"whole log", `{"check":{"id":138175492335,"name":"build","conclusion":"failure","url":"https://github.com/check/1"},"head":"abc123","lines":400,"whole":true,"selected":5,"entries":[{"n":301,"text":"starting"},{"n":302,"text":"long line","cut":true},{"n":303,"text":"failed"}]}`, "build (failure), check run 138175492335, commit abc123: 400 lines read, 5 selected, 3 shown.\n301: starting\n302: long line …[cut]\n303: failed", true},
		{"partial log", `{"check":{"id":138175492335,"name":"build","conclusion":"failure","url":"https://github.com/check/1"},"head":"abc123","lines":400,"whole":false,"selected":5,"entries":[{"n":301,"text":"starting"},{"n":302,"text":"long line","cut":true},{"n":303,"text":"failed"}]}`, "build (failure), check run 138175492335, commit abc123: 400 lines read, 5 selected, 3 shown. The log is longer than HQ reads: these are of its first part.\n301: starting\n302: long line …[cut]\n303: failed", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var checks hq.ChecksAnswer
			var log *hq.CheckLogAnswer
			if tt.log {
				log = &hq.CheckLogAnswer{}
				if err := json.Unmarshal([]byte(tt.answer), log); err != nil {
					t.Fatal(err)
				}
			} else if err := json.Unmarshal([]byte(tt.answer), &checks); err != nil {
				t.Fatal(err)
			}
			if got := checkLogText("app", 7, checks, nil, log); got != tt.want {
				t.Errorf("answer = %q, want %q", got, tt.want)
			}
		})
	}
}

// witness: internal/hq/checks.go | return a.Repos → return a.Repos[:1]
// witness: internal/tools/hq_check_log.go | if topology.NamesCommit(r.Head, expected) { → if false {
// witness: internal/tools/hq_check_log.go | built = append(built, → built = append(built[:0],
func TestCheckLog_KLREPOS_NoRepositoryNamedReadsEachOne(t *testing.T) {
	t.Parallel()
	web, api := strings.Repeat("a", 40), strings.Repeat("b", 40)
	failing := []hq.Check{{ID: 42, Name: "build", URL: "https://github.com/check/42"}}
	checks := hq.ChecksAnswer{Repos: []hq.ChecksRepo{{Repo: "web", Head: &web}, {Repo: "api", Head: &api, Checks: failing}}}
	if got := checkLogText("", 7, checks, nil, nil); !strings.HasPrefix(got, "Failing checks for #7 in api at commit "+api) {
		t.Errorf("checks failing in the second repository: %q", got)
	}
	if got := checkLogText("web", 7, checks, nil, nil); got != "No check run is failing on commit "+web+"." {
		t.Errorf("the named repository's: %q", got)
	}
	checks.Repos[1].Checks = nil
	if got := checkLogText("", 7, checks, nil, nil); got != "No check run is failing on commit "+web+" in web and "+api+" in api." {
		t.Errorf("none failing: %q", got)
	}
	checks.PreviewBuild = &hq.PreviewBuild{Repos: []hq.BuildRepo{{Repo: "web", Head: web}, {Repo: "api", Head: api}}}
	if refusal := checkLogHeadRefusal("", api, checks, nil); refusal != nil {
		t.Errorf("a repair of the second repository's commit is refused: %v", refusal)
	}
	expected := strings.Repeat("c", 40)
	refusal := checkLogHeadRefusal("", expected, checks, nil)
	if refusal == nil || refusal.Code != platform.ErrPrerequisiteMissing ||
		!strings.Contains(refusal.Message, "commit "+web+" in web") ||
		!strings.Contains(refusal.Message, "commit "+api+" in api") {
		t.Errorf("want both commits of the failed Preview build in the refusal, got %v", refusal)
	}
	want := "The repair addresses commit " + expected + ". The failed Preview build covered commit " + web + " in web."
	if refusal := checkLogHeadRefusal("web", expected, checks, nil); refusal == nil || refusal.Message != want {
		t.Errorf("web refusal = %v, want %q", refusal, want)
	}
}

// witness: internal/tools/hq_check_log.go | The failed Preview build covered %s. → The Preview build failed at %s.
func TestCheckLog_KLCoverage_RefusalNamesCommitsWithoutBlamingAPassingPart(t *testing.T) {
	t.Parallel()
	var checks hq.ChecksAnswer
	if err := json.Unmarshal([]byte(hqtest.Change(t, "checks.failed-accept")), &checks); err != nil {
		t.Fatal(err)
	}
	heads := checks.PreviewBuild.Heads()
	expected := strings.Repeat("c", 40)
	for _, tt := range []struct {
		name, repo, covered string
	}{
		{"passing part", "code", "commit " + heads["code"] + " in code"},
		{"both parts", "", "commit " + heads["code"] + " in code and commit " + heads["web"] + " in web"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			want := "The repair addresses commit " + expected + ". The failed Preview build covered " + tt.covered + "."
			if refusal := checkLogHeadRefusal(tt.repo, expected, checks, nil); refusal == nil || refusal.Message != want {
				t.Errorf("refusal = %v, want %q", refusal, want)
			}
		})
	}
}

// witness: internal/tools/hq_check_log.go | refusal.Reason == "actions_not_granted" → refusal.Reason == "other"
func TestCheckLog_KL3_SaysEachRefusalAndWhetherToAskAgain(t *testing.T) {
	t.Parallel()
	const own = "This Mate reads checks for its own open and merged changes. See `status` for the list."
	const later = "GitHub or HQ did not answer; nothing to fix on your side, ask again later."
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"actions grant", &hq.RefusedError{Status: 409, Code: "conflict", Reason: "actions_not_granted"}, "HQ's GitHub app may not read Actions logs for this repository (it lacks Actions: read). Nothing reads the log until a person grants it on GitHub: tell your owner. The checks' pages are in the list."},
		{"no log", &hq.RefusedError{Status: 409, Code: "conflict", Reason: "check_has_no_log"}, "GitHub keeps no log for this check run: it is not a GitHub Actions job, is still running, or its log expired."},
		{"not this head", &hq.RefusedError{Status: 404, Code: "not_found", Reason: "check_not_found"}, "No such check run on this change's commits. Call the tool without `check` for the ones failing now."},
		{"another Mate", &hq.RefusedError{Status: 403, Code: "forbidden", Reason: "not_your_change"}, own},
		{"closed", &hq.RefusedError{Status: 409, Code: "conflict", Reason: "change_not_open", State: "closed"}, "#7 was closed."},
		{"not open", &hq.RefusedError{Status: 409, Code: "conflict", Reason: "change_not_open"}, "#7 is not open."},
		{"no change", &hq.RefusedError{Status: 404, Code: "change_not_found", Reason: "change_not_found"}, own},
		{"invalid match", &hq.RefusedError{Status: 400, Code: "invalid", Reason: "match"}, "HQ says `match` is not valid."},
		{"invalid range", &hq.RefusedError{Status: 400, Code: "invalid", Reason: "to"}, "HQ says `to` is not valid."},
		{"github unavailable", &hq.RefusedError{Status: 409, Code: "conflict", Reason: "github_unavailable"}, later},
		{"hq unavailable", &hq.UnavailableError{Code: "unavailable"}, later},
		{"no answer", &hq.UnavailableError{}, later},
		{"503", &hq.RefusedError{Status: 503}, later},
		{"another refusal", &hq.RefusedError{Status: 404, Code: "project_not_found", Reason: "project_not_found"}, "HQ refused the check read (hq refused: 404 project_not_found)."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := checkLogRefusal(7, tt.err); got != tt.want {
				t.Errorf("refusal = %q, want %q", got, tt.want)
			}
		})
	}
}

// witness: internal/tools/hq_check_log.go | if checks.PreviewBuild != nil && len(checks.PreviewBuild.Parts) > 0 { → if checks.PreviewBuild == nil && len(checks.PreviewBuild.Parts) > 0 {
// witness: internal/tools/hq_check_log.go | if part.Outcome != reviewOutcomeFailed { → if part.Outcome == reviewOutcomeFailed {
func TestCheckLog_KL4_ListsReviewPartsBesideGitHub(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, repo, answer string
		change             int
		want, absent       []string
	}{
		{"both sources", "app", `{"repos":[{"repo":"app","head":"new","checks":[{"id":9,"name":"test","conclusion":"failure","url":"https://github.example/9"}]}],"previewBuild":{"repos":[{"repo":"app","head":"new"}],"parts":[{"repo":"code","part":"apistage","setup":"api","role":"changed","service":"apic7","outcome":"failed","phase":"build","appVersionId":"v1","reason":"compile failed"}]}}`, 7,
			[]string{"test: failure, check run 9", "Preview build failed", "setup api, preview apic7, phase build, app version v1: compile failed"}, nil},
		// HQ's answer: #9's first Accept failed in web, code's part passing.
		{"a part that passed", "code", hqtest.Change(t, "checks.failed-accept"), 9, []string{"Preview build failed", "setup web"}, []string{"setup api"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var checks hq.ChecksAnswer
			if err := json.Unmarshal([]byte(tt.answer), &checks); err != nil {
				t.Fatal(err)
			}
			got := checkLogText(tt.repo, tt.change, checks, nil, nil)
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Errorf("answer %q lacks %q", got, want)
				}
			}
			for _, absent := range tt.absent {
				if strings.Contains(got, absent) {
					t.Errorf("answer %q lists %q", got, absent)
				}
			}
		})
	}
}

// witness: internal/tools/hq_check_log.go | if part.Setup != setup { → if part.Setup == setup {
// witness: internal/tools/hq_check_log.go | projectID, part.Service, part.AppVersionID, pick.read()) → projectID, part.Setup, part.AppVersionID, pick.read())
// witness: internal/tools/hq_check_log.go | if part.AppVersionID == "" { → if false {
func TestCheckLog_KL5_ReadsTheNamedReviewPartAndKeepsReadFailuresDistinct(t *testing.T) {
	t.Parallel()
	status := 503
	head := "new"
	checks := hq.ChecksAnswer{Repos: []hq.ChecksRepo{{Repo: "code", Head: &head}}, PreviewBuild: &hq.PreviewBuild{Parts: []hq.PreviewBuildPart{
		{PreviewPart: hq.PreviewPart{Repo: "code", Part: "stage", Setup: "api", Role: topology.PreviewChanged}, Service: "stage", Outcome: "failed", Phase: "build", AppVersionID: "v1", Reason: "build failed"},
		{PreviewPart: hq.PreviewPart{Repo: "code", Part: "webstage", Setup: "web", Role: topology.PreviewChanged}, Service: "webc7", Outcome: "failed", Phase: "health", AppVersionID: "v2", Reason: "unhealthy", Probe: &hq.PreviewBuildProbe{URL: "https://web.example/health", Status: &status, At: "2026-11-26T20:00:00Z"}},
		{PreviewPart: hq.PreviewPart{Repo: "code", Part: "workerstage", Setup: "worker", Role: topology.PreviewChanged}, Service: "stage", Outcome: "failed", Phase: "build", Reason: "zerops.yaml has no setup worker"},
	}, Repos: []hq.BuildRepo{{Repo: "code", Head: "old"}}}}
	tests := []struct {
		name, setup string
		fetcher     *platform.MockLogFetcher
		want        []string
	}{
		{"build lines", "api", platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{{Facility: "local0", Tag: "zbuilder@v1", Message: "compile error"}}), []string{"setup api", "compile error"}},
		{"no log", "api", platform.NewMockLogFetcher(), []string{"platform keeps no log for this version"}},
		{"read error", "api", platform.NewMockLogFetcher().WithError(errors.New("backend down")), []string{"could not be read", "backend down"}},
		{"health", "web", platform.NewMockLogFetcher(), []string{"setup web", "https://web.example/health", "HTTP 503"}},
		{"no version built", "worker", platform.NewMockLogFetcher().WithError(errors.New("backend down")), []string{"setup worker", "zerops.yaml has no setup worker", "No app version was built"}},
		{"missing", "other", platform.NewMockLogFetcher(), []string{"No failing Preview build part for setup other"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc", Name: "stage"}}).
				WithServiceAppVersions("svc", []platform.AppVersionEvent{{ID: "v1"}}).
				WithLogAccess(&platform.LogAccess{URL: "https://logs.example"})
			got := reviewBuildLog(context.Background(), client, tt.fetcher, "p1", tt.setup, checks, nil, logPick{})
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Errorf("answer %q lacks %q", got, want)
				}
			}
			if tt.name == "read error" && strings.Contains(got, "no log") {
				t.Errorf("read error was called no log: %q", got)
			}
			if tt.name == "no version built" && strings.Contains(got, "could not be read") {
				t.Errorf("a part with no version was called a failed read: %q", got)
			}
		})
	}
}

// witness: internal/tools/hq_check_log.go | b.WriteString(buildCauseWords(lines) + → b.WriteString("" +
func TestCheckLog_KLCAUSE_ABuildLogsKnownCauseIsSaidWithItsRepair(t *testing.T) {
	t.Parallel()
	client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc", Name: "stage"}}).
		WithServiceAppVersions("svc", []platform.AppVersionEvent{{ID: "v1"}}).
		WithLogAccess(&platform.LogAccess{URL: "https://logs.example"})
	checks := hq.ChecksAnswer{PreviewBuild: &hq.PreviewBuild{State: hq.PreviewBuildFailed, Parts: []hq.PreviewBuildPart{
		{PreviewPart: hq.PreviewPart{Repo: "code", Part: "stage", Setup: "api"}, Service: "stage", Outcome: "failed", Phase: "build", AppVersionID: "v1"},
	}}}
	read := func(line string) string {
		fetcher := platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{{Facility: "local0", Tag: "zbuilder@v1", Message: line}})
		return reviewBuildLog(context.Background(), client, fetcher, "p1", "api", checks, nil, logPick{})
	}
	if got := read("failed to spawn helper thread: Os { code: 11, kind: WouldBlock }"); !strings.Contains(got, "CARGO_BUILD_JOBS=4") {
		t.Errorf("answer %q does not say how to cap the build's jobs", got)
	}
	if got := read("error[E0308]: mismatched types"); !strings.Contains(got, ": . Last platform log lines:") {
		t.Errorf("answer %q says a cause the log does not name", got)
	}
}

// witness: internal/tools/hq_check_log.go | name, strings.Join(lines, "\n") → name, strings.Join(lastLines(lines), "\n")
// witness: internal/tools/hq_check_log.go | !p.match.MatchString(line) → false
// witness: internal/tools/hq_check_log.go | return platform.LogLimitMax → return reviewLogLines
func TestCheckLog_KLSEARCH_APreviewBuildLogIsSearched(t *testing.T) {
	t.Parallel()
	entries := make([]platform.LogEntry, 0, 301)
	entries = append(entries, platform.LogEntry{Facility: "local0", Tag: "zbuilder@v1", Message: "error: failed to spawn helper thread"})
	for range 300 {
		entries = append(entries, platform.LogEntry{Facility: "local0", Tag: "zbuilder@v1", Message: "Compiling"})
	}
	client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc", Name: "stage"}}).
		WithServiceAppVersions("svc", []platform.AppVersionEvent{{ID: "v1"}}).
		WithLogAccess(&platform.LogAccess{URL: "https://logs.example"})
	checks := hq.ChecksAnswer{PreviewBuild: &hq.PreviewBuild{State: hq.PreviewBuildFailed, Parts: []hq.PreviewBuildPart{
		{PreviewPart: hq.PreviewPart{Repo: "code", Part: "stage", Setup: "api"}, Service: "stage", Outcome: "failed", Phase: "build", AppVersionID: "v1"},
	}}}
	// The container's memory alert stands before the build's own last lines.
	read := append([]string{"OOM Alert: Process 'next-build' terminated"}, slices.Repeat([]string{"Compiling"}, reviewLogLines)...)
	if got := (logPick{}).words("platform", read); !strings.Contains(got, "OOM Alert") {
		t.Error("the lines read lost the container's memory alert")
	}
	match, two := "(?i)ERROR", int64(2)
	for _, tt := range []struct {
		name string
		in   CheckLogInput
		want string
	}{
		{"match", CheckLogInput{Setup: "api", Match: &match}, " platform log: 301 lines read, 1 selected, the last 1 shown.\n1: error: failed to spawn helper thread"},
		{"range", CheckLogInput{Setup: "api", From: &two, To: &two}, " platform log: 301 lines read, 1 selected, the last 1 shown.\n2: Compiling"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pick, err := logPickOf(tt.in)
			if err != nil {
				t.Fatal(err)
			}
			got := reviewBuildLog(context.Background(), client, platform.NewMockLogFetcher().WithEntries(entries), "p1", "api", checks, nil, pick)
			if !strings.HasSuffix(got, tt.want) {
				t.Errorf("answer %q lacks %q", got, tt.want)
			}
		})
	}
	bad := "("
	if _, err := logPickOf(CheckLogInput{Setup: "api", Match: &bad}); err == nil {
		t.Error("a pattern that is no RE2 was taken")
	}
}

// witness: internal/tools/hq_check_log.go | if part.Phase == reviewPhaseDeploy { → if false {
// witness: internal/tools/hq_check_log.go | strings.Join(lines, "\n"), reasonRedaction, maskReviewLogCredentials) → strings.Join(lines, "\n"), reasonRedaction, func(s string) string { return s })
// witness: internal/tools/hq_check_log.go | return readinessRepairWords + " " + acceptAgainWords → return readinessRepairWords
// witness: internal/tools/hq_check_log.go | if change != nil && !change.Next.Mates(hq.NextDescribe) && !change.Next.Mates(hq.NextMergeMain) { → if false {
// witness: internal/tools/hq_check_log.go | !change.Next.Mates(hq.NextDescribe) && !change.Next.Mates(hq.NextMergeMain) → !change.Next.Mates(hq.NextDescribe)
// witness: internal/tools/hq_check_log.go | (build.Origin == hq.PreviewBuildAccept || build.Origin == hq.PreviewBuildRebuild) → build.Origin == hq.PreviewBuildAccept
func TestCheckLog_KLDeployLog_ADeployFailureReadsItsRuntimeLog(t *testing.T) {
	t.Parallel()
	created := "2026-11-26T20:00:00Z"
	checks := hq.ChecksAnswer{PreviewBuild: &hq.PreviewBuild{Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildFailed, Parts: []hq.PreviewBuildPart{
		{PreviewPart: hq.PreviewPart{Repo: "code", Part: "stage", Setup: "api", Role: topology.PreviewChanged}, Service: "stage", Outcome: "failed", Phase: "deploy", AppVersionID: "v1", Reason: "deploy failed"},
	}, Repos: []hq.BuildRepo{{Repo: "code", Head: "head"}}}}
	client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc", Name: "stage"}}).
		WithServiceAppVersions("svc", []platform.AppVersionEvent{{ID: "v1", Build: &platform.BuildInfo{ContainerCreationStart: &created}}}).
		WithLogAccess(&platform.LogAccess{URL: "https://logs.example"})
	fetcher := platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{
		{Facility: "local0", Tag: "zbuilder@v1", Timestamp: "2026-11-26T19:59:00Z", ContainerID: "builder", Message: "build finished"},
		{Facility: "local0", Tag: "api", Timestamp: "2026-11-26T20:00:05Z", ContainerID: "runtime", Message: "panic: connect https://user:hunter2@db.example refused"},
	})
	got := reviewBuildLog(context.Background(), client, fetcher, "project", "api", checks, nil, logPick{})
	for _, want := range []string{"phase deploy", "Last runtime log lines:", "panic: connect", "Repair the app in the Draft",
		"dev copies stay through a failed build", "acquire the Draft's branch again", "hand over an empty commit", "builds the repair with no new press"} {
		if !strings.Contains(got, want) {
			t.Errorf("answer %q lacks %q", got, want)
		}
	}
	checks.PreviewBuild.Origin = hq.PreviewBuildRebuild
	if rebuilt := reviewBuildLog(context.Background(), client, fetcher, "project", "api", checks, nil, logPick{}); !strings.Contains(rebuilt, "builds the repair with no new press") {
		t.Errorf("a Rebuild's failure, which keeps the Accept, asks for no repair: %q", rebuilt)
	}
	author := "ann"
	third := hq.MateChange{AuthorUserID: &author, Next: &hq.ChangeNext{Who: hq.NextWho{People: []string{author}}, Move: hq.NextAccept}}
	if left := reviewBuildLog(context.Background(), client, fetcher, "project", "api", checks, &third, logPick{}); strings.Contains(left, "Repair the app in the Draft") || !strings.Contains(left, "next: its author accepts it") {
		t.Errorf("a failure HQ gave back to its author still orders the repair: %q", left)
	}
	clashing := hq.MateChange{AuthorUserID: &author, Next: &hq.ChangeNext{Who: hq.NextWho{Mate: true}, Move: hq.NextMergeMain}}
	if both := reviewBuildLog(context.Background(), client, fetcher, "project", "api", checks, &clashing, logPick{}); !strings.Contains(both, "Repair the app in the Draft") {
		t.Errorf("a failed build that clashes too asks for no repair of the build: %q", both)
	}
	for _, absent := range []string{"build finished", "hunter2"} {
		if strings.Contains(got, absent) {
			t.Errorf("answer %q shows %q", got, absent)
		}
	}
}

// witness: internal/hq/client.go | State: refusal.State → State: ""
func TestCheckLog_KL6_SaysTheChangeStateInHQsRefusal(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ state, want string }{
		{"closed", "#7 was closed."},
		{"", "#7 is not open."},
	} {
		t.Run(tt.state, func(t *testing.T) {
			t.Parallel()
			body := `{"code":"conflict","reason":"change_not_open","state":"` + tt.state + `"}`
			doer := checkLogDoer(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusConflict, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			client, err := hq.Open(doer, hq.Identity{Origin: "https://hq.example", ProjectID: "p1", Key: "unit-key"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.FailingChecks(context.Background(), 7)
			if got := checkLogRefusal(7, err); got != tt.want {
				t.Errorf("refusal = %q, want %q", got, tt.want)
			}
		})
	}
}

// witness: internal/tools/hq_check_log.go | log.Head != nil && ran.Head != nil && *log.Head != *ran.Head { → log.Head != nil && ran.Head != nil && *log.Head == *ran.Head {
func TestCheckLog_KL7_LabelsTheLogWithItsOwnHead(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, current, logged string
		wantSuperseded        bool
	}{
		{"current", "new", "new", false},
		{"superseded", "new", "old", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := checkLogText("app", 7, hq.ChecksAnswer{Repos: []hq.ChecksRepo{{Repo: "app", Head: &tt.current}}}, nil, &hq.CheckLogAnswer{Repo: "app", Head: &tt.logged, Whole: true})
			if !strings.Contains(got, "commit "+tt.logged+":") || strings.Contains(got, "This log is for commit old. The change's checks are now those of new.") != tt.wantSuperseded {
				t.Errorf("answer = %q", got)
			}
		})
	}
}

// witness: internal/tools/hq_check_log.go | strings.Join(reviewLogWithoutBanner(lines), "\n") → strings.Join(lines, "\n")
func TestCheckLog_KL8_OmitsTheCompleteStartupBanner(t *testing.T) {
	t.Parallel()
	const recordedLog = `BUILD appVersionId: yZHABS53Q9AQ3B9rW2vz6A
┏━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━┓
┃   ZEROPS BUILD CONTAINER STARTED   ┃
┗━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━┛

Zerops will now prepare the container
and run your build commands based on
the zerops.yml instructions.


@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@@@@@@@@@@@@@             @@@@@@@@@@@@@@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@@@@@@                           @@@@@@@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@                                     @@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@            @@@@@@@@@@@@@            @@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@       @@@@@@@@@@@@@@@@@@@@@@        @@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@       @@@@@@@@@@@@@@@@@             @@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@       @@@@@@@@@@@@@              @@@@@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@       @@@@@@@@@              @@@@@@@@@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@    @@@@@@@              @@@@@@@@    @@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@@@@@@@@              @@@@@@@@@       @@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@@@@              @@@@@@@@@@@@@       @@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@            @@@@@@@@@@@@@@@@@@       @@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@        @@@@@@@@@@@@@@@@@@@@@@       @@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@            @@@@@@@@@@@@@            @@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@                                     @@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@@@@@@                           @@@@@@@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@@@@@@@@@@@@@             @@@@@@@@@@@@@@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@
@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@



┏━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━┓
┃   DOWNLOADING APPLICATION SOURCE CODE   ┃
┗━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━┛

Zerops is now downloading your application,
source, and unpacking it on the container.

[BUILD INFO] Application source code downloaded in 0s. Downloaded size 2.1 KiB. Extracted size 3.2 KiB.`
	const recordedBody = `┏━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━┓
┃   DOWNLOADING APPLICATION SOURCE CODE   ┃
┗━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━┛

Zerops is now downloading your application,
source, and unpacking it on the container.

[BUILD INFO] Application source code downloaded in 0s. Downloaded size 2.1 KiB. Extracted size 3.2 KiB.`
	for _, tc := range []struct {
		name, log, want string
	}{
		{"complete", recordedLog, recordedBody},
		{"truncated", "┃   ZEROPS BUILD CONTAINER STARTED   ┃\n@@@@@@@@@@@@@@@@@@@@\n@@@@@@        @@@@@@", "┃   ZEROPS BUILD CONTAINER STARTED   ┃\n@@@@@@@@@@@@@@@@@@@@\n@@@@@@        @@@@@@"},
		{"ordinary log", "compiling\ncompile error", "compiling\ncompile error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc", Name: "stage"}}).
				WithServiceAppVersions("svc", []platform.AppVersionEvent{{ID: "v1"}}).
				WithLogAccess(&platform.LogAccess{URL: "https://logs.example"})
			fetcher := platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{{Facility: "local0", Tag: "zbuilder@v1", Message: tc.log}})
			checks := hq.ChecksAnswer{PreviewBuild: &hq.PreviewBuild{Parts: []hq.PreviewBuildPart{{PreviewPart: hq.PreviewPart{Repo: "code", Part: "stage", Setup: "api", Role: topology.PreviewChanged}, Service: "stage", Phase: "build", AppVersionID: "v1", Reason: "failed"}}, Repos: []hq.BuildRepo{{Repo: "code", Head: "head"}}}}
			got := reviewBuildLog(context.Background(), client, fetcher, "project", "api", checks, nil, logPick{})
			const prefix = " Last platform log lines:\n"
			_, body, found := strings.Cut(got, prefix)
			if !found || body != tc.want {
				t.Errorf("log = %q, want %q", body, tc.want)
			}
		})
	}
}

// TestCheckLog_KL9_SaysThePreviewBuildBeforeAnyCheckFails: with no failing
// check, the list says HQ's row for the change's latest Preview build —
// queued since when and not taken, or taken with its last reported phase,
// its wait and reason — and never names a commit null before an Accepted
// version; a failed build the list already names is not said twice.
// witness: internal/tools/hq_check_log.go | case len(heads) == 0: → case len(heads) == 0 && false:
// witness: internal/tools/hq_check_log.go | b.WriteString(", not taken yet") → b.WriteString("")
func TestCheckLog_KL9_SaysThePreviewBuildBeforeAnyCheckFails(t *testing.T) {
	t.Parallel()
	queued := &hq.PreviewBuild{ID: "b1", Number: 7, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildQueued, Wait: "offline", At: "2026-12-11T09:00:00.000Z", Repos: []hq.BuildRepo{{Repo: "app", Head: "abc1234"}}}
	building := &hq.PreviewBuild{ID: "b2", Number: 7, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildBuilding, TakeID: "t", At: "2026-12-11T09:05:00.000Z", Repos: []hq.BuildRepo{{Repo: "app", Head: "abc1234"}},
		Steps: []hq.PreviewBuildStep{{Part: "appstage", Phase: "build", State: "passed"}, {Part: "appstage", Phase: "deploy", State: "started"}}}
	failed := &hq.PreviewBuild{ID: "b3", Number: 7, Origin: hq.PreviewBuildAccept, State: hq.PreviewBuildFailed, Repos: []hq.BuildRepo{{Repo: "app", Head: "abc1234"}},
		Parts: []hq.PreviewBuildPart{{PreviewPart: hq.PreviewPart{Setup: "app"}, Outcome: reviewOutcomeFailed, Reason: "x"}}}
	tests := []struct {
		name          string
		head          *string
		build, failed *hq.PreviewBuild
		want, absent  []string
	}{
		{name: "queued before a first Accept", build: queued,
			want:   []string{"#7 has no Accepted version yet", "Preview build of #7 (accept) at commit abc1234: queued since 2026-12-11T09:00:00.000Z, not taken yet, waiting: offline.", "has no failure to read"},
			absent: []string{"null"}},
		{name: "taken, deploying", build: building,
			want: []string{"building since 2026-12-11T09:05:00.000Z, taken, part appstage at phase deploy started."}},
		{name: "the failed build the list names", build: failed, failed: failed, absent: []string{"Preview build of #7"}},
		{name: "no build in HQ's state", absent: []string{"Preview build of"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checks := hq.ChecksAnswer{Repos: []hq.ChecksRepo{{Repo: "app", Head: tt.head}}, PreviewBuild: tt.failed}
			got := checkLogText("app", 7, checks, nil, nil) + currentBuildWords(tt.build, tt.failed)
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Errorf("answer %q lacks %q", got, want)
				}
			}
			for _, absent := range tt.absent {
				if strings.Contains(got, absent) {
					t.Errorf("answer %q says %q", got, absent)
				}
			}
		})
	}
}
