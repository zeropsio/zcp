// Tests for: zerops_origin action="request" (origin.go) — a Mate's agent
// asks whether finished work goes back to the repository it came from.
package tools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

func originPoolState(t *testing.T) string {
	t.Helper()
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
		Hostname: testPool, DevPool: &workflow.DevPoolRef{ServiceID: testPoolID},
		Stages: []topology.StageRef{{Hostname: "appstage", SetupName: "app"}},
		HQ:     &workflow.HQRepoRef{AppID: "a1", Repo: "app"},
	}); err != nil {
		t.Fatal(err)
	}
	return stateDir
}

// originPartState is the service metas of a project whose part appdev exists.
func originPartState(t *testing.T) string {
	t.Helper()
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: "appdev", BootstrapSession: "test", BootstrappedAt: "2026-10-17"}); err != nil {
		t.Fatal(err)
	}
	return stateDir
}

// originHQ writes the Mate's state ("" omits repos) and records HQ requests.
func originHQ(t *testing.T, repos string) (srv *mcp.Server, others func() []string) {
	t.Helper()
	srv, others, _ = originHQIn(t, t.TempDir(), repos)
	return srv, others
}

// originHQIn is originHQ (not for a parallel test: the identity is the process
// environment) for a project whose service metas live in stateDir;
// it also returns the fake HQ's address.
func originHQIn(t *testing.T, stateDir, repos string) (srv *mcp.Server, others func() []string, address string) {
	t.Helper()
	body := `{"rev":1,"projectId":"P_MATE","name":"Ada","face":"f","standupRequestedBy":null,"appId":"a1","changes":[],"chief":null`
	if repos != "" {
		body += `,"repos":` + repos
	}
	body += "}"
	var mu sync.Mutex
	var unexpected []string
	fake := httptest.NewServer(hqtest.StateRoute(body, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		unexpected = append(unexpected, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	})))
	t.Cleanup(fake.Close)
	hqtest.Link(t, fake.URL, "P_MATE", "good")
	t.Setenv("HOME", t.TempDir())
	srv = mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	RegisterOrigin(srv, fake.Client(), "P_MATE", stateDir)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), unexpected...)
	}, fake.URL
}

// A request for an origin writes nothing and names the repository the pair
// will wire.
func TestOriginRequest_WritesNothing_NamesTheRepositoryThePairWillWire(t *testing.T) {
	srv, others := originHQ(t, `[]`)

	result := callTool(t, srv, "zerops_origin", map[string]any{
		"action": "request", "url": "https://github.com/zeropsio/mate.git", "repo": "appdev", "why": "to deliver finished work back",
	})

	text := getTextContent(t, result)
	if result.IsError {
		t.Fatalf("want a request, got a refusal: %s", text)
	}
	var answer originAnswer
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		t.Fatalf("answer is not JSON: %v\n%s", err, text)
	}
	if answer.Requested == nil || answer.Connected != nil {
		t.Fatalf("want requested only: %s", text)
	}
	if got := answer.Requested.Origin; got.URL != "https://github.com/zeropsio/mate" || got.Repo != "appdev" || got.Why != "to deliver finished work back" {
		t.Errorf("requested.origin = %+v, want the canonical URL, repository appdev and the why", got)
	}
	for _, want := range []string{
		"Mate asks where the code of appdev is kept — on GitHub at https://github.com/zeropsio/mate, or in Mate, only following it",
		"Never ask for a token in the chat",
		"Either way take the code from HQ first: " + originFromHQ(repoRoute{host: "appdev"}),
		"Kept on GitHub: the checkout's origin is its repository in HQ, which mirrors GitHub both ways — ZCP keeps it there: never point origin at GitHub and never add GitHub as a remote. Work on it in its dev service as on any repository: `zcp git appdev fetch origin`",
		"a branch of your own (`zcp git appdev checkout -b <branch> origin/main`)",
		"`zcp git appdev push origin <branch>`, and open a draft with `zerops_workflow action=\"open-change\"",
		"Once the change has an accepted version, HQ alone puts that branch on GitHub and opens its pull request there. The person merges the accepted work in Mate",
		"Never push to GitHub — HQ alone does, and `zcp git` refuses it",
		"Never push `main` and never force-push",
		"Recorded, HQ brings the code in as main itself — the branch the person named, else the default branch — so take it from HQ as above and cut your own branch from main; never push that code as a branch of its own or copy its files in.",
		"HQ stays the origin and GitHub is only followed — in its dev service: `zcp git appdev remote add upstream https://github.com/zeropsio/mate && zcp git appdev remote set-url --push upstream no_push`",
		"take its new work in on a branch of your own with `zcp git appdev fetch upstream HEAD && zcp git appdev merge FETCH_HEAD`",
		"a private one is read with HQ's read token for it, and when HQ holds none, say so",
		// HQ takes main from GitHub: an existing history is never merged
		// onto the initial commit HQ seeds main with.
		"Connected, HQ takes the repository's `main` from GitHub, so `main` starts as GitHub's `main`: never clone it in and merge it, and never merge HQ's initial commit into its history",
		"your own setup goes in after it, as an ordinary change on a branch cut from that `main` — on GitHub a pull request, merged by squash",
		ops.CardPlace,
	} {
		if !strings.Contains(answer.NextActions, want) {
			t.Errorf("nextActions lacks %q: %s", want, answer.NextActions)
		}
	}
	// Kept in Mate is an answer HQ records, never a withdrawal, and its code
	// never comes in as a side branch of the agent's own.
	for _, never := range []string{"Declined", "withdraw it the same way too", "as a branch of its own ("} {
		if strings.Contains(answer.NextActions, never) {
			t.Errorf("nextActions says %q: %s", never, answer.NextActions)
		}
	}
	if strings.Contains(answer.NextActions, "allow-unrelated-histories") {
		t.Errorf("nextActions joins unrelated histories: %s", answer.NextActions)
	}
	// Every command runs in the dev service, where zcp answers git: none on
	// the mount, none in the agent's own shell, no helper of zcp's own written.
	for _, never := range []string{"own shell", "cd /var/www", "credential.https://github.com.helper", "(`git ", "&& git "} {
		if strings.Contains(answer.NextActions, never) {
			t.Errorf("nextActions says %q: %s", never, answer.NextActions)
		}
	}
	// The wiring is the one writer of a wired checkout's origin.
	if strings.Contains(answer.NextActions, "set-url origin") {
		t.Errorf("nextActions has the agent point origin itself: %s", answer.NextActions)
	}
	if got := others(); len(got) != 0 {
		t.Errorf("a request sent HQ more than its read: %v", got)
	}
}

// witness: internal/tools/origin.go | req.Repo = repo →
func TestOriginRequest_ORRepo_WiredPoolNamesItsRepoAndLease(t *testing.T) {
	t.Parallel()
	stateDir := originPoolState(t)
	app := "a1"
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "app"}}})
	for _, name := range []string{testPool, "appstage", "app"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			req := ops.OriginRequest{URL: "https://github.com/example/code", Repo: name, Why: "to deliver finished work back"}
			got, err := originAnswerOf(req, state, hq.Client{}, nil, stateDir)
			if err != nil {
				t.Fatal(err)
			}
			if got.Requested == nil || got.Requested.Origin.Repo != "app" {
				t.Fatalf("request for %q gave %+v, want repository app", name, got.Requested)
			}
			if !strings.Contains(got.NextActions, "in a lease of the dev pool "+testPool) ||
				!strings.Contains(got.NextActions, "zcp git <alias> fetch origin main") ||
				strings.Contains(got.NextActions, "zcp git "+testPool+" ") ||
				strings.Contains(got.NextActions, "zcp git appstage ") ||
				strings.Contains(got.NextActions, "zcp git app ") {
				t.Errorf("next actions did not take the code in a lease of %s: %s", testPool, got.NextActions)
			}
		})
	}
}

// An origin request refuses a URL with credentials.
func TestOriginRequest_URLWithCredentials_Refused(t *testing.T) {
	for _, url := range []string{
		"https://ghp_secret123@github.com/zeropsio/mate",
		"https://x-access-token:ghp_secret123@github.com/zeropsio/mate.git",
	} {
		srv, others := originHQ(t, `[]`)

		result := callTool(t, srv, "zerops_origin", map[string]any{
			"action": "request", "url": url, "repo": "appdev", "why": "to deliver finished work back",
		})

		text := getTextContent(t, result)
		if !result.IsError || !strings.Contains(text, "INVALID_PARAMETER") {
			t.Errorf("%s: want an INVALID_PARAMETER refusal, got: %s", url, text)
		}
		if strings.Contains(text, "ghp_secret123") {
			t.Errorf("the refusal echoes the credential: %s", text)
		}
		if strings.Contains(text, `"requested"`) {
			t.Errorf("a URL with a credential was asked: %s", text)
		}
		if got := others(); len(got) != 0 {
			t.Errorf("a refused request reached HQ: %v", got)
		}
	}
}

// A refused origin request never echoes the URL: not a token in its query or
// fragment, nor a credential in an address that does not parse.
func TestOriginRequest_RefusalNeverEchoesTheURL(t *testing.T) {
	for _, url := range []string{
		"https://gitlab.com/acme/app?private_token=glpat-SECRET",
		"https://github.com/acme/app#SECRET",
		"https://u:tok-SECRET@github.com/acme/%zz",
		"https://SECRET@github.com/acme/app",
		"http://github.com/acme/SECRET",
		"https://github.com/SECRET",
	} {
		srv, others := originHQ(t, `[]`)

		result := callTool(t, srv, "zerops_origin", map[string]any{
			"action": "request", "url": url, "repo": "appdev", "why": "to deliver finished work back",
		})

		text := getTextContent(t, result)
		if !result.IsError || !strings.Contains(text, "INVALID_PARAMETER") {
			t.Errorf("%s: want an INVALID_PARAMETER refusal, got: %s", url, text)
		}
		if strings.Contains(text, "SECRET") {
			t.Errorf("%s: the refusal echoes the URL: %s", url, text)
		}
		if got := others(); len(got) != 0 {
			t.Errorf("%s: a refused request reached HQ: %v", url, got)
		}
	}
}

// witness: internal/ops/origin_request.go | ref = paged → ref = ""
// An origin request naming a branch — in ref, or as the url's branch page —
// asks about the repository's own address with that branch, and its answer
// starts the agent's branch from that branch, not main; a ref naming another
// branch than the page, or one git takes for no branch, is refused.
func TestOriginRequest_ORRef_ABranchNamed_AskedWithTheBranch(t *testing.T) {
	for _, tc := range []struct{ url, ref, wantErr string }{
		{url: "https://github.com/acme/app/tree/release/2.1"},
		{url: "https://github.com/acme/app", ref: "release/2.1"},
		{url: "https://gitlab.com/acme/app/-/tree/release/2.1"},
		{url: "https://github.com/acme/app/tree/release/2.1", ref: "release/2.1"},
		{url: "https://github.com/acme/app", ref: "v2.1"},
		{url: "https://github.com/acme/app/tree/develop", ref: "release/2.1", wantErr: "another branch"},
		{url: "https://github.com/acme/app", ref: "a..b", wantErr: "not a branch or tag name"},
		{url: "https://github.com/acme/app", ref: "-x", wantErr: "not a branch or tag name"},
	} {
		srv, _, _ := originHQIn(t, originPartState(t), `[]`)
		args := map[string]any{"action": "request", "url": tc.url, "repo": "appdev", "why": "to deliver finished work back"}
		if tc.ref != "" {
			args["ref"] = tc.ref
		}
		result := callTool(t, srv, "zerops_origin", args)
		text := getTextContent(t, result)
		if tc.wantErr != "" {
			if !result.IsError || !strings.Contains(text, tc.wantErr) {
				t.Errorf("%s %q: want a refusal saying %q, got: %s", tc.url, tc.ref, tc.wantErr, text)
			}
			continue
		}
		want := "release/2.1"
		if tc.ref == "v2.1" {
			want = "v2.1"
		}
		if result.IsError || !strings.Contains(text, `"ref":"`+want+`"`) || strings.Contains(text, "/tree/") {
			t.Errorf("%s %q: want the repository asked with ref %s, got: %s", tc.url, tc.ref, want, text)
		}
		// HQ's mirror of GitHub holds its default branch alone and a tag is
		// no remote branch: the ref is fetched by name, the branch cut from
		// what came, both ways the code can be kept.
		var answer struct {
			NextActions string `json:"nextActions"`
		}
		if err := json.Unmarshal([]byte(text), &answer); err != nil {
			t.Fatalf("answer is not JSON: %v\n%s", err, text)
		}
		text = answer.NextActions
		address := strings.SplitN(strings.Replace(tc.url, "/-/tree/", "/tree/", 1), "/tree/", 2)[0]
		if (strings.Contains(address, "github.com") && !strings.Contains(text, "fetch "+address+" "+want)) || !strings.Contains(text, "fetch upstream "+want) || !strings.Contains(text, "checkout -b <branch> FETCH_HEAD") {
			t.Errorf("%s %q: the answer does not start the work from the fetched %s: %s", tc.url, tc.ref, want, text)
		}
		for _, remote := range []string{"origin/", "upstream/"} {
			if strings.Contains(text, remote+want) {
				t.Errorf("%s %q: the answer checks out %s%s, which no fetch brings: %s", tc.url, tc.ref, remote, want, text)
			}
		}
	}
	// A branch asked of an address HQ already follows: HQ's state names no
	// branch, so main is never said to be the asked one; it is fetched by name.
	srv, _ := originHQ(t, `[{"name":"appdev","origin":{"url":"https://github.com/acme/app","mode":"follow"}}]`)
	answer, text := originAnswerTo(t, srv, "https://github.com/acme/app/tree/develop")
	if answer.Connected == nil {
		t.Fatalf("want connected: %s", text)
	}
	for _, want := range []string{"fetch https://github.com/acme/app develop", "checkout -b <branch> FETCH_HEAD", "HQ's main is the branch HQ follows"} {
		if !strings.Contains(answer.NextActions, want) {
			t.Errorf("a followed address asked for develop lacks %q: %s", want, answer.NextActions)
		}
	}
	if strings.Contains(answer.NextActions, "brings the code in as main itself") || strings.Contains(answer.NextActions, "brings it in as main itself") {
		t.Errorf("a followed address asked for develop says main is develop: %s", answer.NextActions)
	}
}

// An origin request refuses an address past the repository, such as a page
// inside it, and says to give the repository's own address.
func TestOriginRequest_AddressPastTheRepository_RefusedAskingForTheRepositoryAddress(t *testing.T) {
	for _, url := range []string{
		"https://github.com/acme/app/blob/main/README.md",
		"https://github.com/acme/app/pull/7",
		"https://github.com/acme/app.git/info",
	} {
		srv, others := originHQ(t, `[]`)

		result := callTool(t, srv, "zerops_origin", map[string]any{
			"action": "request", "url": url, "repo": "appdev", "why": "to deliver finished work back",
		})

		text := getTextContent(t, result)
		if !result.IsError || !strings.Contains(text, "INVALID_PARAMETER") || strings.Contains(text, `"requested"`) {
			t.Errorf("%s: want an INVALID_PARAMETER refusal, got: %s", url, text)
		}
		if !strings.Contains(text, "give the repository address, e.g. https://github.com/acme/app") {
			t.Errorf("%s: the refusal does not say to give the repository address: %s", url, text)
		}
		if got := others(); len(got) != 0 {
			t.Errorf("%s: a refused request reached HQ: %v", url, got)
		}
	}
}

// An origin request for an origin already connected answers connected.
func TestOriginRequest_OriginAlreadyConnected_AnswersConnected(t *testing.T) {
	srv, _ := originHQ(t,
		`[{"name":"appdev","origin":{"url":"https://github.com/zeropsio/mate","mode":"github"}},{"name":"web","origin":{"url":"https://github.com/zeropsio/web","mode":"github"}}]`)

	result := callTool(t, srv, "zerops_origin", map[string]any{
		"action": "request", "url": "https://github.com/zeropsio/mate", "repo": "appdev", "why": "to deliver finished work back",
	})

	text := getTextContent(t, result)
	var answer originAnswer
	if err := json.Unmarshal([]byte(text), &answer); err != nil || result.IsError {
		t.Fatalf("want an answer, got: %s", text)
	}
	if answer.Requested != nil || answer.Connected == nil {
		t.Fatalf("want connected only: %s", text)
	}
	if got := answer.Connected; got.Origin.Repo != "appdev" || got.Repo != "appdev" {
		t.Errorf("connected = %+v, want appdev's own origin", got)
	}

	// Another repository's origin is not this one.
	result = callTool(t, srv, "zerops_origin", map[string]any{
		"action": "request", "url": "https://github.com/zeropsio/api", "repo": "apidev", "why": "to deliver finished work back",
	})
	if text := getTextContent(t, result); !strings.Contains(text, `"requested"`) {
		t.Errorf("a repository no origin is connected to answered: %s", text)
	}
}

// originAnswerTo asks zerops_origin for url under appdev and decodes its
// answer.
func originAnswerTo(t *testing.T, srv *mcp.Server, url string) (originAnswer, string) {
	t.Helper()
	result := callTool(t, srv, "zerops_origin", map[string]any{
		"action": "request", "url": url, "repo": "appdev", "why": "to deliver finished work back",
	})
	text := getTextContent(t, result)
	var answer originAnswer
	if err := json.Unmarshal([]byte(text), &answer); err != nil || result.IsError {
		t.Fatalf("want an answer, got: %s", text)
	}
	return answer, text
}

// An origin already connected to the repository answers connected.
func TestOriginRequest_OriginConnectedToTheRepository_AnswersConnected(t *testing.T) {
	srv, others := originHQ(t, `[{"name":"appdev","origin":{"url":"https://github.com/Acme/App","mode":"github"}},{"name":"web"}]`)

	answer, text := originAnswerTo(t, srv, "https://github.com/acme/app.git/")

	if answer.Requested != nil || answer.Connected == nil {
		t.Fatalf("want connected only: %s", text)
	}
	if got := answer.Connected; got.Repo != "appdev" || got.Origin.Repo != "appdev" || got.Origin.URL != "https://github.com/acme/app" {
		t.Errorf("connected = %+v, want https://github.com/acme/app held by appdev", got)
	}
	for _, want := range []string{
		"Nothing was asked: https://github.com/acme/app is already the origin of appdev in HQ.",
		"never ask for a token",
		originFromHQ(repoRoute{host: "appdev"}),
		"Kept on GitHub: the checkout's origin is its repository in HQ",
	} {
		if !strings.Contains(answer.NextActions, want) {
			t.Errorf("nextActions lacks %q: %s", want, answer.NextActions)
		}
	}
	if got := others(); !slices.Equal(got, []string{"GET /api/apps/a1/repos"}) {
		t.Errorf("beside the Mate's state a request sent HQ %v, want only the read of how GitHub answers", got)
	}

	// Another address for the same repository is asked.
	if answer, text := originAnswerTo(t, srv, "https://github.com/acme/api"); answer.Requested == nil || answer.Connected != nil {
		t.Errorf("an address that is not appdev's origin answered: %s", text)
	}
}

// The same origin connected under another repository names that repository.
func TestOriginRequest_OriginConnectedUnderAnotherRepository_NamesThatRepository(t *testing.T) {
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: "web", BootstrapSession: "test", BootstrappedAt: "2026-10-17"}); err != nil {
		t.Fatal(err)
	}
	srv, _, _ := originHQIn(t, stateDir,
		`[{"name":"appdev"},{"name":"web","origin":{"url":"https://github.com/acme/app","mode":"github"}}]`)

	answer, text := originAnswerTo(t, srv, "https://github.com/acme/app")

	if answer.Requested != nil || answer.Connected == nil {
		t.Fatalf("want connected only: %s", text)
	}
	if got := answer.Connected; got.Repo != "web" || got.Origin.Repo != "appdev" {
		t.Errorf("connected = %+v, want the origin held by web", got)
	}
	for _, want := range []string{
		"Nothing was asked: https://github.com/acme/app is already the origin of web in HQ, not of appdev.",
		"Its code lives in web: work there, and plan your parts into repository \"web\"",
		"never ask for a token",
		originFromHQ(repoRoute{host: "web"}),
	} {
		if !strings.Contains(answer.NextActions, want) {
			t.Errorf("nextActions lacks %q: %s", want, answer.NextActions)
		}
	}
}

// A state without repos cannot establish where code is kept.
// witness: internal/hq/mate_state.go | decodeMateFact(state, fields, "repos", &state.facts.Repos, true, false) → decodeMateFact(state, fields, "repos", &state.facts.Repos, false, false)
func TestOriginRequest_StateWithoutRepos_Refuses(t *testing.T) {
	older, _ := originHQ(t, "")
	result := callTool(t, older, "zerops_origin", map[string]any{"action": "request", "url": "https://github.com/acme/app", "repo": "appdev", "why": "to deliver finished work back"})
	if text := getTextContent(t, result); !result.IsError || !strings.Contains(text, "mate.repos is missing") || !strings.Contains(text, "nothing was asked") {
		t.Errorf("a missing repos part must prevent the ask: %s", text)
	}
}

// The same origin connected under a repository that is no service of this
// project — a sibling Mate's — names no host for it: the work goes into that
// repository, planned there, and its code is never fetched into the asked
// repository, from HQ or from GitHub's address, which would hold the same
// code in a second repository.
func TestOriginRequest_OriginConnectedUnderAnotherProjectsRepository_FetchesItFromHQ(t *testing.T) {
	for _, held := range []string{
		`{"name":"web","origin":{"url":"https://github.com/acme/app","mode":"follow"}}`,
		`{"name":"web","origin":{"url":"https://github.com/acme/app","mode":"github"}}`,
	} {
		srv, _, address := originHQIn(t, t.TempDir(), `[{"name":"appdev"},`+held+`]`)

		answer, text := originAnswerTo(t, srv, "https://github.com/acme/app")

		if answer.Requested != nil || answer.Connected == nil || answer.Connected.Repo != "web" {
			t.Fatalf("want connected, held by web: %s", text)
		}
		if strings.Contains(answer.NextActions, "ssh web") {
			t.Errorf("nextActions names web, no service of this project, as a host: %s", answer.NextActions)
		}
		if want := "send your plan with repository=\"web\""; !strings.Contains(answer.NextActions, want) {
			t.Errorf("nextActions lacks %q: %s", want, answer.NextActions)
		}
		for _, never := range []string{"fetch https://github.com/acme/app", "fetch " + address, hq.GitHubHelperConfig} {
			if strings.Contains(answer.NextActions, never) {
				t.Errorf("nextActions says %q: %s", never, answer.NextActions)
			}
		}
	}
}

// A connected origin's checkout is set up the way HQ says the person keeps
// its code, and only that way.
func TestOriginRequest_OriginConnectedToTheRepository_SetsUpTheWayHQSaysItIsKept(t *testing.T) {
	tests := []struct {
		mode        string
		want, never string
	}{
		{mode: "github", want: "Kept on GitHub: the checkout's origin is its repository in HQ", never: "Kept in Mate"},
		{mode: "follow", want: "Kept in Mate: HQ's main is the branch HQ follows", never: "Kept on GitHub"},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			srv, _ := originHQ(t, `[{"name":"appdev","origin":{"url":"https://github.com/acme/app","mode":"`+tt.mode+`"}}]`)

			answer, text := originAnswerTo(t, srv, "https://github.com/acme/app")

			if answer.Connected == nil {
				t.Fatalf("want connected: %s", text)
			}
			for _, want := range []string{tt.want, originFromHQ(repoRoute{host: "appdev"})} {
				if !strings.Contains(answer.NextActions, want) {
					t.Errorf("nextActions lacks %q: %s", want, answer.NextActions)
				}
			}
			for _, never := range []string{tt.never, "ask them"} {
				if strings.Contains(answer.NextActions, never) {
					t.Errorf("nextActions says %q though HQ says how the code is kept: %s", never, answer.NextActions)
				}
			}
		})
	}
}

// A code-volume pair's checkout is the volume, never the runtime's own
// /var/www: the origin's commands run through zcp git, which runs git in the
// directory the pair's record says its deploys run in — never a path on the
// mount.
func TestOriginRequest_CodeVolumePair_RunsInTheVolumeCheckout(t *testing.T) {
	stateDir := t.TempDir()
	writeVariantBPair(t, stateDir)
	srv, _, _ := originHQIn(t, stateDir, `[]`)

	result := callTool(t, srv, "zerops_origin", map[string]any{
		"action": "request", "url": "https://github.com/acme/app", "repo": "webdev", "why": "to deliver finished work back",
	})

	var answer originAnswer
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &answer); err != nil || result.IsError {
		t.Fatalf("want an answer, got: %s", getTextContent(t, result))
	}
	text := answer.NextActions
	for _, want := range []string{"`zcp git webdev fetch origin main", "`zcp git webdev fetch origin`", "`zcp git webdev remote add upstream"} {
		if !strings.Contains(text, want) {
			t.Errorf("answer lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "cd /var/www") {
		t.Errorf("answer runs git on the mount: %s", text)
	}
}

// A repository outside GitHub is only ever followed: HQ mounts and mints
// tokens for GitHub alone, so the ask offers no push back and no GitHub
// helper.
func TestOriginRequest_RepositoryOutsideGitHub_IsOnlyFollowed(t *testing.T) {
	srv, _, _ := originHQIn(t, originPartState(t), `[]`)

	answer, text := originAnswerTo(t, srv, "https://gitlab.com/acme/app")

	if answer.Answered == nil || answer.Requested != nil || answer.Connected != nil {
		t.Fatalf("want answered only: %s", text)
	}
	for _, want := range []string{
		"https://gitlab.com/acme/app is kept in Mate for repository \"appdev\": only followed, never pushed to",
		"`zcp git appdev remote add upstream https://gitlab.com/acme/app && zcp git appdev remote set-url --push upstream no_push`",
		"only a public one can be fetched",
		// HQ does not take main from outside GitHub: while main holds only
		// its initial commit, the followed history goes in as it is.
		"while `main` still holds only HQ's initial commit, its history goes in exactly as it is, as a branch of its own (`zcp git appdev fetch upstream HEAD && zcp git appdev checkout -b <branch> FETCH_HEAD && zcp git appdev push origin <branch>`)",
		"take its new work in on a branch of your own with `zcp git appdev fetch upstream HEAD && zcp git appdev merge FETCH_HEAD`",
		"HQ makes that history `main` on merge. Never merge or rebase it onto `main`'s initial commit, or merge that commit into it",
	} {
		if !strings.Contains(answer.NextActions, want) {
			t.Errorf("nextActions lacks %q: %s", want, answer.NextActions)
		}
	}
	for _, never := range []string{"Kept on GitHub", "zcp hq git-credential", "gh pr create", "set-url origin"} {
		if strings.Contains(answer.NextActions, never) {
			t.Errorf("nextActions offers %q for a repository outside GitHub: %s", never, answer.NextActions)
		}
	}
}

// witness: internal/tools/origin.go | 		return "take the code from HQ — " + originFromHQ(route) + " — then " + originFollowed(req, route) → 		return ""
// witness: internal/tools/origin.go | That is final and no message brings it, so go on with it now, → A message of its own tells you how it ended,
func TestOriginRequest_OROutside_KeptInMatePlansFirstIntoTheRepository(t *testing.T) {
	t.Parallel()
	app := "a1"
	asking := hq.NewMateState(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "app"}}})
	req := ops.OriginRequest{URL: "https://gitlab.com/pages/hugo", Repo: "app", Why: "to run it"}
	always := []string{
		"That is final and no message brings it, so go on with it now",
		"HQ records nothing for an address outside GitHub and holds none of its code, so no Owner or Admin records anything",
		"only a public one can be fetched",
	}
	for _, tc := range []struct {
		name     string
		stateDir string
		want     []string
		never    []string
	}{
		{"no part", t.TempDir(), []string{
			"no part of the app exists yet for \"app\", so plan first",
			"its files as https://gitlab.com/pages/hugo serves them on the web, never a clone",
			"zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"classic\" repository=\"app\" code=\"https://gitlab.com/pages/hugo\"",
			"Its birth brings the address's history in as `main` itself, before anything of Mate's own",
			"never push that history yourself",
		}, []string{"take the code from HQ", "Declined", "merge that history", "initial commit"}},
		{"a pool wired", originPoolState(t), []string{"take the code from HQ", "remote add upstream https://gitlab.com/pages/hugo"}, []string{"plan first", "Declined"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := originAnswerOf(req, asking, hq.Client{}, nil, tc.stateDir)
			if err != nil {
				t.Fatal(err)
			}
			if got.Answered == nil {
				t.Fatalf("want answered: %+v", got)
			}
			for _, want := range append(append([]string{}, always...), tc.want...) {
				if !strings.Contains(got.NextActions, want) {
					t.Errorf("nextActions lacks %q: %s", want, got.NextActions)
				}
			}
			for _, never := range tc.never {
				if strings.Contains(got.NextActions, never) {
					t.Errorf("nextActions says %q: %s", never, got.NextActions)
				}
			}
		})
	}
}

// witness: internal/tools/origin.go | 	noPart := pair == nil && route.host == "" && !route.leased() → 	noPart := false
// witness: internal/tools/origin.go | 	when := "Once they picked, HQ holds the code" → 	when := "HQ holds the code"
func TestOriginRequest_ORNoPart_TheCodeIsReadFromHQBeforeAnyDevCopy(t *testing.T) {
	t.Parallel()
	app := "a1"
	main := "5fd3e752aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	held := hq.NewMateState(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "app", MainHead: &main, Origin: &hq.RepoOrigin{URL: "https://github.com/example/code", Mode: hq.OriginOnGitHub}}}})
	asking := hq.NewMateState(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "app"}}})
	req := ops.OriginRequest{URL: "https://github.com/example/code", Repo: "app", Why: "to run it"}
	for _, tc := range []struct {
		name     string
		state    hq.MateState
		stateDir string
		want     string
	}{
		{"connected, no part", held, t.TempDir(), "HQ holds its code and no part of the app exists yet, so there is no dev copy to take it into: read it from HQ with `zcp repo app`"},
		{"asked, no part", asking, t.TempDir(), "Once they picked, HQ holds the code and no part of the app exists yet"},
		{"asked, a pool wired", asking, originPoolState(t), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := originAnswerOf(req, tc.state, hq.Client{}, nil, tc.stateDir)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if strings.Contains(got.NextActions, "zcp repo") {
					t.Errorf("a repository a part is wired to was sent to zcp repo: %s", got.NextActions)
				}
				return
			}
			if !strings.Contains(got.NextActions, tc.want) || !strings.Contains(got.NextActions, "never guess its stack") ||
				!strings.Contains(got.NextActions, `action="start" workflow="bootstrap" route="classic"`) {
				t.Errorf("next actions lack %q: %s", tc.want, got.NextActions)
			}
		})
	}
}

// TestOriginRequest_OROutsideRef_ANamedBranchLandsAsMainAtTheBirth: with no part
// yet, a branch or tag the person named outside GitHub is what the birth
// lands as main, so the words never send the agent to cut a branch of its
// own from it.
// witness: internal/tools/origin.go | 	case !noPart: → 	case true:
func TestOriginRequest_OROutsideRef_ANamedBranchLandsAsMainAtTheBirth(t *testing.T) {
	t.Parallel()
	app := "a1"
	asking := hq.NewMateState(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "app"}}})
	req := ops.OriginRequest{URL: "https://gitlab.com/pages/hugo", Repo: "app", Why: "to run it", Ref: "pages"}
	got, err := originAnswerOf(req, asking, hq.Client{}, nil, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if want := "The person named `pages`: the birth brings that branch or tag in as `main`."; !strings.Contains(got.NextActions, want) {
		t.Errorf("the words lack %q: %s", want, got.NextActions)
	}
	if never := "never from main"; strings.Contains(got.NextActions, never) {
		t.Errorf("the words say %q: %s", never, got.NextActions)
	}
}
