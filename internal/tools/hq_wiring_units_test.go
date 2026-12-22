package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/hq_wiring.go | if !m.DevIsPool() { → if m.Hostname != "" {
func TestHQPass_HWPoolApp_RecordsTheRepositoryInTheNewApplication(t *testing.T) {
	t.Parallel()
	const oldRemote = "https://hq.example/git/org/old/app.git"
	const newRemote = "https://hq.example/git/org/new/app.git"
	tests := []struct {
		name, app, remote, wantReport string
		unwired, refused, wired       bool
	}{
		{name: "Mate in another application", app: "new", remote: newRemote, wired: true, wantReport: "still in the one it left: #7"},
		{name: "new application refuses repository", app: "old", remote: oldRemote, refused: true, wantReport: "HQ refused a repository named"},
		{name: "pool has no repository", unwired: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			meta := &workflow.ServiceMeta{
				Hostname: testPool, DevPool: &workflow.DevPoolRef{ServiceID: testPoolID},
				Mode: topology.PlanModeStandard, Stages: []topology.StageRef{{Hostname: "appstage", SetupName: "app"}},
				BootstrapSession: "test", BootstrappedAt: "2026-11-30",
			}
			if !tt.unwired {
				meta.HQ = &workflow.HQRepoRef{AppID: "old", Repo: "app"}
				if err := workflow.RecordHQChange(stateDir, workflow.HQChange{AppID: "old", Repos: []string{"app"}, Number: 7, Branch: "fix-login"}); err != nil {
					t.Fatal(err)
				}
				meta.RemoteURL = oldRemote
			}
			if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
				t.Fatal(err)
			}
			rt := runtime.Info{InContainer: true, MateEnabled: true, OrgID: "org", HQ: &runtime.HQLink{
				Origin: "https://hq.example", ProjectID: "project", Key: "fixture-key",
			}}
			var ensured string
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				var input struct {
					Name string `json:"name"`
				}
				if req.Method != http.MethodPost || req.URL.Path != "/api/mate/repos" {
					t.Fatalf("unexpected HQ request: %s %s", req.Method, req.URL.Path)
				}
				if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
					t.Fatal(err)
				}
				if tt.refused {
					return previewTestRefusal(http.StatusConflict, `{"code":"conflict"}`), nil
				}
				ensured = input.Name
				return previewTestAnswer(`{"appId":"new","name":"app"}`), nil
			})
			hqc, ok := openHQ(doer, rt)
			if !ok {
				t.Fatal("could not open HQ")
			}
			app := "new"
			self := func() hq.MateRead { return hq.HeardMateRead(hq.MateFacts{AppID: &app}) }
			ssh := &hostLogSSH{}
			line, wired := passHQPair(t.Context(), doer, ssh, rt, stateDir, hqc, self, hqc.Address(), testPool)
			if wired != tt.wired || (tt.wantReport != "" && !strings.Contains(line, tt.wantReport)) {
				t.Errorf("pass wired = %v, report = %q", wired, line)
			}
			if len(ssh.hosts) != 0 {
				t.Errorf("repository pass ran SSH on %v", ssh.hosts)
			}
			got, err := workflow.FindServiceMeta(stateDir, testPool)
			if err != nil || got == nil {
				t.Fatalf("read pool pair: %v", err)
			}
			if tt.unwired {
				if got.HQ != nil || ensured != "" {
					t.Fatal("the pass gave an unwired pool its first repository")
				}
				return
			}
			if got.HQ == nil || got.HQ.AppID != tt.app || got.HQ.Repo != "app" || got.RemoteURL != tt.remote {
				t.Fatalf("pair points at %+v, %q; want app in %s", got.HQ, got.RemoteURL, tt.app)
			}
			if tt.wired && (ensured != "app" || got.GitPushState != topology.GitPushConfigured || got.TrackedRef != "main") {
				t.Errorf("ensured %q, record %+v, git-push %s, tracked ref %q", ensured, got.HQ, got.GitPushState, got.TrackedRef)
			}
		})
	}
}

type branchFailureSSH struct {
	stubSSHDeployer
	output string
	status int
}

func (s *branchFailureSSH) ExecSSHStdio(_ context.Context, _, _ string, _ io.Reader, stdout, _ io.Writer) (int, error) {
	return fakeRelayedSession([]byte(s.output), platform.ExitStatusError(s.status), stdout)
}

// witness: internal/tools/hq_wiring.go | status += ": " + detail → status = branchErr.Error()
func TestWireHQPair_HWBranch_ReportsGitFailureOrNamedRefusal(t *testing.T) {
	t.Parallel()
	const (
		prefix     = `repository "appdev" is ready in HQ, but appdev could not be put on "main"`
		exited     = ` (ssh appdev: exit status 128`
		retry      = `) — a branch cut from it could not land on "main"; retrying on the next pass.`
		gitFailure = `fatal: expected 'acknowledgments', received 'packfile'`
		remedy     = "\"main\" already exists and the working copy is on another branch: run `zcp git appdev checkout 'main'`."
		projectKey = "fixture-project-key"
	)
	for _, tc := range []struct {
		name       string
		output     string
		status     int
		wantLine   string
		wantRemedy string
	}{
		{
			name:     "last non-empty line follows the exit status",
			output:   "remote: counting objects\r\n  " + gitFailure + "\r\n\t\r\n",
			status:   128,
			wantLine: prefix + exited + ": " + gitFailure + retry,
		},
		{
			name:     "URL userinfo is redacted before the cap",
			output:   `fatal: unable to access 'https://git:` + strings.Repeat("fixture@", 30) + `@repo.example/app.git/': access denied`,
			status:   128,
			wantLine: prefix + exited + `: fatal: unable to access 'https://***@repo.example/app.git/': access denied` + retry,
		},
		{
			name:     "an echoed project key is redacted",
			output:   "fatal: remote refused " + projectKey,
			status:   128,
			wantLine: prefix + exited + ": fatal: remote refused [redacted]" + retry,
		},
		{
			name:     "200 characters include the ellipsis",
			output:   "fatal: " + strings.Repeat("é", 201),
			status:   128,
			wantLine: prefix + exited + ": fatal: " + strings.Repeat("é", 192) + "…" + retry,
		},
		{
			name:     "no output leaves the status alone",
			status:   128,
			wantLine: prefix + exited + retry,
		},
		{
			name:       "a named refusal retains its line and remedy",
			output:     "ZCP_BRANCH_REFUSED:ZCP_BRANCH_ELSEWHERE\n" + gitFailure,
			status:     5,
			wantLine:   prefix + " (ZCP_BRANCH_ELSEWHERE): in appdev's dev service, " + remedy,
			wantRemedy: "In appdev's dev service, " + remedy,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			meta := &workflow.ServiceMeta{Hostname: "appdev", Mode: topology.PlanModeStandard}
			if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
				t.Fatal(err)
			}
			rt := runtime.Info{InContainer: true, MateEnabled: true, OrgID: "org", HQ: &runtime.HQLink{
				Origin: "https://hq.example", ProjectID: "project", Key: projectKey,
			}}
			httpClient := refusingDoer{status: http.StatusOK, body: `{"appId":"app","name":"appdev"}`}
			hqc, ok := openHQ(httpClient, rt)
			if !ok {
				t.Fatal("could not open the HQ client")
			}
			ssh := &branchFailureSSH{output: tc.output, status: tc.status}

			got := wireHQPair(t.Context(), httpClient, ssh, rt, stateDir, hqc, lazySelf(func() hq.MateRead {
				return hqc.ReadMate(hq.MatePartRepos)
			}), meta, "appdev")

			if got.line != tc.wantLine {
				t.Errorf("line = %q, want %q", got.line, tc.wantLine)
			}
			if got.remedy != tc.wantRemedy || got.wired {
				t.Errorf("remedy = %q, wired = %t, want remedy %q and wired false", got.remedy, got.wired, tc.wantRemedy)
			}
		})
	}
}

// witness: internal/tools/hq_recipe.go | if appErr == nil && reposErr == nil && app != nil && listed != nil { → if appErr == nil && reposErr == nil && app != nil && listed != nil && false {
func TestRecipeRepository_HWRecipeRepo_AsksHQOnlyForAnUnlistedRepository(t *testing.T) {
	t.Parallel()
	app := "app-1"
	for _, tc := range []struct {
		name    string
		read    hq.MateRead
		ensured bool
	}{
		{name: "listed", read: hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: hq.RecipeRepo}}})},
		{name: "not listed", read: hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "appdev"}}}), ensured: true},
		{name: "state not read", read: hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}, ensured: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ensures := 0
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodPost || req.URL.Path != "/api/mate/repos" {
					t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				}
				ensures++
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"appId":"app-1","name":"group"}`))}, nil
			})
			hqc, err := hq.Open(doer, hq.Identity{Origin: "https://hq.example", Key: "unit-key", ProjectID: "p1"})
			if err != nil {
				t.Fatal(err)
			}
			repo, err := recipeRepository(t.Context(), hqc, tc.read)
			if err != nil || repo.AppID != app || repo.Name != hq.RecipeRepo || (ensures == 1) != tc.ensured || ensures > 1 {
				t.Errorf("repo = %+v, %v after %d ensures, want app-1/group with ensured %t", repo, err, ensures, tc.ensured)
			}
		})
	}
}

// witness: internal/tools/hq_github_mirror.go | stateRepos, err := state.Repos() → stateRepos, _ := state.Repos()
// witness: internal/tools/hq_wiring.go | workflow.HasHQToldMirror(stateDir) → false
// witness: internal/tools/hq_github_mirror.go | for _, repo := range workflow.HQToldRepos(stateDir, app) { → for _, repo := range []string{} {
func TestMirrorPass_HWMirrorUnread_KeepsTheMirrorTold(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const app = "app-1"
	tell := func(repo string) {
		if err := workflow.TellHQRepo(stateDir, app, repo, func(told *workflow.HQRepoTold) error {
			told.Mirror = "owner/" + repo
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	stateOf := func(repos string) hq.MateState {
		mate := `{"rev":1,"projectId":"p1","appId":"app-1","repos":` + repos + `,"changes":[],"chief":null}`
		id := hq.Identity{Origin: "https://hq.example", Key: "unit-key", ProjectID: "p1"}
		source := hq.NewHQMateStateSource(hqtest.StateHQ(mate, nil), id, filepath.Join(stateDir, "mate.json"))
		state, err := source.Read(hq.MatePartRepos).State()
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	// Told mirrored, and no change, pair or lease names either repository
	// any more: the pass still turns to them.
	tell("appdev")
	tell("olddev")
	if !hqChangesHaveRepo(stateDir, nil) {
		t.Error("a told mirror alone does not bring the repository pass")
	}
	hqMirrorPass(t.Context(), stateDir, hq.Client{}, stateOf(`"not a list"`), nil, false)
	if told := workflow.ReadHQRepoTold(stateDir, app, "appdev"); told.Mirror != "owner/appdev" {
		t.Errorf("an unread list of repositories forgot the mirror told: %+v", told)
	}
	// Told mirrored, the state no longer names it github: its remote, now
	// none, is read and the stop said once.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"repos":[{"name":"appdev","remote":null}]}`)
	}))
	t.Cleanup(srv.Close)
	hqc, err := hq.Open(srv.Client(), hq.Identity{Origin: srv.URL, Key: "unit-key", ProjectID: "p1"})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Join(hqMirrorPass(t.Context(), stateDir, hqc, stateOf(`[{"name":"appdev"}]`), nil, false), "\n")
	for _, repo := range []string{"appdev", "olddev"} {
		said := `repository "` + repo + `": HQ no longer mirrors it to GitHub (owner/` + repo + ")"
		if told := workflow.ReadHQRepoTold(stateDir, app, repo); told.Mirror != "" || strings.Count(lines, said) != 1 {
			t.Errorf("%s: a list read without the mirror kept it told or did not say its stop once: %+v\n%s", repo, told, lines)
		}
	}
}

// plainCheckoutSSH answers the plain-project door's reads of each dev
// service's checkout: its origin, and its root commits carrying code
// (ops.ReadRepositoryRoots). The wiring command answers as a wiring that
// went through does.
type plainCheckoutSSH struct {
	stubSSHDeployer
	origins, roots map[string]string
}

func (s *plainCheckoutSSH) ExecSSH(_ context.Context, host, command string) ([]byte, error) {
	if strings.Contains(command, "--max-parents=0") {
		if root := s.roots[host]; root != "" {
			return []byte("@@zcp-root " + root + "\n"), nil
		}
		return nil, nil
	}
	return []byte(s.origins[host] + "\n"), nil
}

func (s *plainCheckoutSSH) ExecSSHStdin(ctx context.Context, host, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, host, command)
}

// witness: internal/tools/hq_project.go | projectRepositoryDoor(id.Origin)); line != "" { → mateRepositoryDoor); line != "" {
func TestReconcileHQRepositories_HWPlainOneRepo_AMonorepoIsOneRepositoryAtThePlainDoor(t *testing.T) {
	t.Parallel()
	const appRemote = "https://hq.example/git/org/app-1/appdev.git"
	tests := []struct {
		name          string
		appWired      bool
		webRoot       string
		wantRepos     []string
		wantWebRefuse bool
	}{
		{name: "the dev holds the repository a wired pair is wired to", appWired: true, webRoot: "c0de", wantWebRefuse: true},
		{name: "both devs hold one repository, neither wired yet", webRoot: "c0de", wantRepos: []string{"appdev"}, wantWebRefuse: true},
		{name: "two repositories", appWired: true, webRoot: "beef", wantRepos: []string{"webdev"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			ssh := &plainCheckoutSSH{origins: map[string]string{}, roots: map[string]string{"appdev": "c0de", "webdev": tt.webRoot}}
			for _, pair := range [][2]string{{"appdev", "appstage"}, {"webdev", "webstage"}} {
				meta := &workflow.ServiceMeta{
					Hostname: pair[0], Mode: topology.PlanModeStandard, Stages: []topology.StageRef{{Hostname: pair[1]}},
					BootstrapSession: "test", BootstrappedAt: "2026-12-14",
				}
				if pair[0] == "appdev" && tt.appWired {
					meta.RemoteURL = appRemote
					ssh.origins["appdev"] = appRemote
				}
				if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
					t.Fatal(err)
				}
			}
			var asked []string
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.URL.Path == "/api/project/self":
					return previewTestAnswer(`{"orgId":"org","projectId":"p1","appId":"app-1"}`), nil
				case req.URL.Path == "/api/project/repos":
					var in struct {
						Name string `json:"name"`
					}
					if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
						t.Fatal(err)
					}
					asked = append(asked, in.Name)
					return previewTestAnswer(`{"appId":"app-1","name":"` + in.Name + `"}`), nil
				case strings.HasSuffix(req.URL.Path, ".git/info/refs"):
					return previewTestAnswer(""), nil
				}
				t.Errorf("unexpected HQ request: %s %s", req.Method, req.URL.Path)
				return previewTestRefusal(http.StatusNotFound, `{"code":"not_found"}`), nil
			})
			rt := runtime.Info{InContainer: true, OrgID: "org", HQ: &runtime.HQLink{
				Origin: "https://hq.example", ProjectID: "p1", Key: "fixture-key",
			}}

			report := reconcileHQRepositories(t.Context(), nil, doer, ssh, rt, stateDir, hqPassNow)

			if strings.Join(asked, ",") != strings.Join(tt.wantRepos, ",") {
				t.Errorf("HQ was asked for repositories %q, want %q; report %q", asked, tt.wantRepos, report)
			}
			web, err := workflow.FindServiceMeta(stateDir, "webdev")
			if err != nil || web == nil {
				t.Fatalf("webdev's record: %v", err)
			}
			line := reportLine(report, "webdev")
			if !tt.wantWebRefuse {
				if web.RemoteURL != "https://hq.example/git/org/app-1/webdev.git" {
					t.Errorf("webdev's remote = %q, want its own repository; report %q", web.RemoteURL, report)
				}
				return
			}
			if web.RemoteURL != "" {
				t.Errorf("webdev was wired to %q", web.RemoteURL)
			}
			for _, want := range []string{`wired to "appdev"`, "a monorepo is one repository", "a stage per part", `"webstage"`} {
				if !strings.Contains(line, want) {
					t.Errorf("the line lacks %q: %q", want, line)
				}
			}
			if strings.Contains(line, "pool-migrate") {
				t.Errorf("a plain project's pair, which pool-migrate refuses, is told to migrate: %q", line)
			}
		})
	}
}
