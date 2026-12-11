package hq

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const stateFacts = `"rev":7,"projectId":"project","appId":"app","chief":{"projectId":"chief"},` +
	`"repos":[{"name":"web"}],"mergeLimited":true,"previewBuilds":[],"problems":[],` +
	`"inventoryBranches":[{"repo":"web","branch":"feature","state":"open","head":null}],` +
	`"startCandidates":{"web":[]},"newWorkStart":"ask","changes":[` +
	`{"number":3,"repos":[{"repo":"web"}],"branch":"feature","state":"open"},` +
	`{"number":2,"repos":[{"repo":"web"}],"branch":"sibling","state":"open","previewBuild":null},` +
	`{"number":1,"repos":[{"repo":"api"}],"branch":"elsewhere","state":"open"}]`

type mateStateDoer func(*http.Request) (*http.Response, error)

func (f mateStateDoer) Do(req *http.Request) (*http.Response, error) { return f(req) }

// readMateFrom is one read of the Mate's state from an HQ that answers status
// and body to GET /api/mate/state under the project key, and 404 to anything else.
func readMateFrom(t *testing.T, status int, body string) MateRead {
	t.Helper()
	id := Identity{Origin: "https://hq.example", Key: "key", ProjectID: "project"}
	doer := mateStateDoer(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != "/api/mate/state" || req.Header.Get("Authorization") != "Project key" {
			status, body = http.StatusNotFound, `{"code":"not_found"}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	return (Identity{State: NewHQMateStateSource(doer, id, filepath.Join(t.TempDir(), "state.json"))}).ReadMate(everyMatePart()...)
}

// knownOf is whether a fact's read answered it.
func knownOf[T any](_ T, err error) bool { return err == nil }

// knownFacts is whether each fact the Mate's state answers is known.
func knownFacts(read MateRead) map[string]bool {
	app := knownOf(read.App())
	repo := knownOf(read.Repo("web"))
	changes := knownOf(read.Changes("web"))
	change := knownOf(read.ChangeOn("web", "feature"))
	chief := knownOf(read.Chief())
	limited := knownOf(read.MergeLimited())
	builds := knownOf(read.PreviewBuilds())
	problems := knownOf(read.Problems())
	branch := knownOf(read.InventoryBranch("web", "feature"))
	candidates := knownOf(read.StartCandidates("web"))
	return map[string]bool{
		"app": app, "repo": repo, "changes": changes, "change": change, "chief": chief,
		"merge rule": limited, "preview builds": builds, "problems": problems, "inventory branch": branch, "start candidates": candidates,
	}
}

// witness: internal/hq/mate_state.go | path := mateStatePath + "?parts=" + strings.Join(names, ",") → path := mateStatePath
func TestMateRead_MSAsk_NamesRequestedPartsAndRefusesAnUnaskedPart(t *testing.T) {
	t.Parallel()
	id := Identity{Origin: "https://hq.example", Key: "key", ProjectID: "project"}
	doer := mateStateDoer(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("parts") != "repos" {
			return nil, fmt.Errorf("parts = %q, want repos", req.URL.Query().Get("parts"))
		}
		body := `{"mate":{"rev":1,"projectId":"project","appId":null,"repos":[]}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	read := (Identity{State: NewHQMateStateSource(doer, id, filepath.Join(t.TempDir(), "state.json"))}).ReadMate(MatePartRepos)
	if _, err := read.Repos(); err != nil {
		t.Fatalf("repositories: %v", err)
	}
	if _, err := read.MergeLimited(); err == nil || !strings.Contains(err.Error(), "read did not ask app") {
		t.Fatalf("unasked application part error = %v", err)
	}
}

// witness: internal/hq/mate_state.go | const mateStatePath = "/api/mate/state" → const mateStatePath = "/api/mate/self"
func TestMateRead_MSRead_AnswersOnlyFromHQsAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body string
		status     int
		heard      bool
		cause      string
	}{
		{name: "answered", status: http.StatusOK, body: `{"mate":{` + stateFacts + `}}`, heard: true},
		{name: "another project", status: http.StatusOK, body: `{"mate":{` + strings.Replace(stateFacts, `"projectId":"project"`, `"projectId":"other"`, 1) + `}}`, cause: "does not name this project"},
		{name: "no Mate", status: http.StatusNotFound, body: `{"code":"not_found","reason":"mate_not_found"}`, cause: "mate_not_found"},
		{name: "null Mate", status: http.StatusOK, body: `{"mate":null}`, cause: "must be an object"},
		{name: "refused", status: http.StatusForbidden, body: `{"code":"forbidden"}`, cause: "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			read := readMateFrom(t, tc.status, tc.body)
			heard := knownOf(read.State())
			if heard != tc.heard || (read.Err() == nil) != tc.heard || !strings.Contains(fmt.Sprint(read.Err()), tc.cause) {
				t.Fatalf("heard %t, error %v; want heard %t, cause %q", heard, read.Err(), tc.heard, tc.cause)
			}
			for name, known := range knownFacts(read) {
				if known != tc.heard {
					t.Errorf("%s known %t, want %t", name, known, tc.heard)
				}
			}
			if !tc.heard {
				return
			}
			app, appErr := read.App()
			repo, repoErr := read.Repo("web")
			changes, changesErr := read.Changes("web")
			change, changeErr := read.ChangeOn("web", "feature")
			chief, chiefErr := read.Chief()
			limited, limitedErr := read.MergeLimited()
			branch, branchErr := read.InventoryBranch("web", "feature")
			if err := errors.Join(appErr, repoErr, changesErr, changeErr, chiefErr, limitedErr, branchErr); err != nil {
				t.Fatalf("a heard read left facts unread: %v", err)
			}
			if app == nil || *app != "app" || repo == nil || repo.Name != "web" || len(changes) != 2 ||
				change == nil || change.Number != 3 || chief == nil || chief.ProjectID != "chief" || !limited ||
				branch == nil || branch.State != ChangeOpen {
				t.Errorf("facts app %v, repo %+v, changes %+v, Chief %+v, limited %t, branch %+v", app, repo, changes, chief, limited, branch)
			}
		})
	}
}

// witness: internal/hq/mate_read.go | return fmt.Errorf("the Mate's state was not read from HQ: %w", r.Cause) → return fmt.Errorf("the Mate's state was not read from HQ: %v", r.Cause)
func TestMateRead_MSDown_HQNotAnsweringIsUnavailable(t *testing.T) {
	t.Parallel()
	id := Identity{Origin: "https://hq.example", Key: "key", ProjectID: "project"}
	for name, doer := range map[string]mateStateDoer{
		"no connection": func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") },
		"503": func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(`{"code":"unavailable"}`)), Header: make(http.Header)}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			read := (Identity{State: NewHQMateStateSource(doer, id, filepath.Join(t.TempDir(), "state.json"))}).ReadMate(everyMatePart()...)
			var unavailable *UnavailableError
			if heard := knownOf(read.State()); heard || !errors.As(read.Err(), &unavailable) {
				t.Fatalf("heard %t, error %v; want HQ unavailable", heard, read.Err())
			}
			for fact, known := range knownFacts(read) {
				if known {
					t.Errorf("%s known while HQ is unavailable", fact)
				}
			}
		})
	}
}

// witness: internal/hq/mate_state.go | if err == nil && !jsonNull(raw) { → if !jsonNull(raw) {
func TestMateRead_MSPart_ContainsUnreadFacts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ field, old, newer string }{
		{"change entry", `"previewBuild":null`, `"previewBuild":"foreign"`},
		{"appId", `"appId":"app"`, `"appId":42`},
		{"repos", `"repos":[{"name":"web"}]`, `"repos":[{"name":42}]`},
		{"previewBuilds", `"previewBuilds":[]`, `"previewBuilds":{}`},
		{"problems", `"problems":[]`, `"problems":{}`},
		{"inventoryBranches", `"state":"open","head":null`, `"state":42,"head":null`},
		{"startCandidates", `"startCandidates":{"web":[]}`, `"startCandidates":[]`},
		{"mergeLimited", `"mergeLimited":true`, `"mergeLimited":"unknown"`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			t.Parallel()
			raw := `{"mate":{` + strings.Replace(stateFacts, tc.old, tc.newer, 1) + `}}`
			read, err := decodeMateAnswer([]byte(raw), "project", everyMatePart()...)
			if err != nil || read.Err() != nil {
				t.Fatalf("read %d, err %v, want a heard state", read.Kind, err)
			}
			app := knownOf(read.App())
			repo := knownOf(read.Repo("web"))
			builds := knownOf(read.PreviewBuilds())
			problems := knownOf(read.Problems())
			inventory := knownOf(read.InventoryBranch("web", "feature"))
			starts := knownOf(read.StartCandidates("web"))
			merge := knownOf(read.MergeLimited())
			chief := knownOf(read.Chief())
			sibling, siblingErr := read.ChangeOn("web", "sibling")
			siblingKnown := siblingErr == nil
			for field, known := range map[string]bool{
				"appId": app, "repos": repo, "previewBuilds": builds, "problems": problems,
				"inventoryBranches": inventory, "startCandidates": starts, "mergeLimited": merge,
				"chief": chief, "change entry": siblingKnown,
			} {
				if want := field != tc.field; known != want {
					t.Errorf("%s known %t, want %t", field, known, want)
				}
			}
			badChange := tc.field == "change entry"
			web, webErr := read.Changes("web")
			api, apiErr := read.Changes("api")
			feature, featureErr := read.ChangeOn("web", "feature")
			missing, missingErr := read.ChangeOn("web", "new")
			if (webErr != nil) != badChange || (!badChange && len(web) != 2) ||
				apiErr != nil || len(api) != 1 || featureErr != nil || feature == nil || feature.Number != 3 ||
				missingErr != nil || missing != nil || (badChange && sibling != nil) {
				t.Errorf("web %+v (%v), api %+v (%v), feature %+v (%v), sibling %+v, missing %+v (%v)",
					web, webErr, api, apiErr, feature, featureErr, sibling, missing, missingErr)
			}
			if badChange {
				if err := read.ChangeReadError(""); err == nil || !strings.Contains(err.Error(), "change #2 was not read") {
					t.Errorf("change problem = %v, want the unread change's number", err)
				}
			}
		})
	}
}

// witness: internal/hq/client.go | if header := resp.Header.Get("Mate-State-Rev"); rev != nil && header != "" { → if header := resp.Header.Get("Mate-State-Rev"); rev != nil {
func TestChangeWrite_MSWriteRev_ReadsAnAnswerWithOrWithoutTheRevision(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		header  http.Header
		wantRev int64
	}{
		{name: "without Mate-State-Rev", header: http.Header{}},
		{name: "with Mate-State-Rev", header: http.Header{"Mate-State-Rev": {"12"}}, wantRev: 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doer := mateStateDoer(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodPost || req.URL.Path != "/api/mate/changes" {
					return nil, fmt.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				}
				body := `{"created":true,"change":{"repo":"web","number":3,"branch":"feature","state":"open"}}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: tc.header}, nil
			})
			client, err := Open(doer, Identity{Origin: "https://hq.example", Key: "key", ProjectID: "project"})
			if err != nil {
				t.Fatal(err)
			}
			opened, err := client.OpenChange(t.Context(), "web", "Add a list", "feature")
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			if opened.StateRev != tc.wantRev || !opened.Created || opened.Change.Number != 3 || opened.Change.Branch != "feature" {
				t.Errorf("opened %+v, want change #3 on feature with revision %d", opened, tc.wantRev)
			}
		})
	}
}

// witness: internal/hq/mate_state.go | if !n.merges || heard == nil { → if heard == nil {
// witness: internal/hq/mate_state.go | {n.ended, heard.ended}, {n.closed, heard.closed} → {n.ended, heard.ended}
// witness: internal/hq/mate_state.go | previous.link != MateLinked) { → previous.link == MateLinked) {
// witness: internal/hq/mate_state.go | , {wakeDeliveries(n.wake), wakeDeliveries(heard.wake)}} { → } {
func TestMateStateFile_MSMoved_OnlyANewDeliveryAsks(t *testing.T) {
	t.Parallel()
	const heardFile = `{"link":"linked","builds":["b1"],"merged":["m1"],"ended":["e1"],"closed":["c1"],"wake":[{"delivery":"w1","number":15}]}`
	const down = `{"link":"not-linked","reason":"closed","builds":["b1"],"merged":["m1"],"ended":["e1"],"closed":["c1"]}`
	for _, tc := range []struct {
		name, heard, previous, now string
		asks                       bool
	}{
		{"no read answered yet", "", "", `{"link":"linked","builds":[],"merged":[]}`, true},
		{"the link went down", heardFile, heardFile, down, false},
		{"the link opened", heardFile, down, heardFile, true},
		{"a replacement with the link open", heardFile, heardFile, heardFile, false},
		{"a Preview build delivered", heardFile, heardFile, `{"link":"linked","builds":["b1","b2"],"merged":["m1"],"ended":["e1"],"closed":["c1"]}`, true},
		{"a merge delivered", heardFile, heardFile, `{"link":"linked","builds":["b1"],"merged":["m1","m2"],"ended":["e1"],"closed":["c1"]}`, true},
		{"an ended change delivered", heardFile, heardFile, `{"link":"linked","builds":["b1"],"merged":["m1"],"ended":["e1","e2"],"closed":["c1"]}`, true},
		{"a closed preview delivered", heardFile, heardFile, `{"link":"linked","builds":["b1"],"merged":["m1"],"ended":["e1"],"closed":["c1","c2"]}`, true},
		{"a wake delivered", heardFile, heardFile, `{"link":"linked","builds":["b1"],"merged":["m1"],"ended":["e1"],"closed":["c1"],"wake":[{"delivery":"w1","number":15},{"delivery":"w2","number":15}]}`, true},
		{"a wake already heard", heardFile, heardFile, `{"link":"linked","builds":["b1"],"merged":["m1"],"ended":["e1"],"closed":["c1"],"wake":[{"delivery":"w1","number":15}]}`, false},
		{"an older ID no longer named", heardFile, heardFile, `{"link":"linked","builds":[],"merged":["m1"]}`, false},
		{"a server that names no merge", heardFile, heardFile, `{"link":"linked","builds":["b1"]}`, true},
		{"a file zcp cannot read", heardFile, heardFile, `{"link":`, true},
	} {
		dir := t.TempDir()
		named := func(name, doc string) *MateStateNamed {
			if doc == "" {
				return nil
			}
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
			read := NewHQMateStateSource(nil, Identity{}, path).Named()
			return &read
		}
		if got := named("state.json", tc.now).Moved(named("heard.json", tc.heard), named("previous.json", tc.previous)); got != tc.asks {
			t.Errorf("%s: asks HQ = %t, want %t", tc.name, got, tc.asks)
		}
	}
}

// witness: internal/hq/mate_state.go | if file.Turn != nil && file.Turn.Running != nil { → if file.Turn != nil {
// witness: internal/hq/mate_state.go | named.turn, named.turns = MateTurn{Running: *file.Turn.Running, At: at}, true → named.turn, named.turns = MateTurn{At: at}, true
// witness: internal/hq/mate_state.go | if at, err := time.Parse(time.RFC3339Nano, file.Turn.At); err == nil { → if at, _ := time.Parse(time.RFC3339Nano, file.Turn.At); true {
func TestMateStateFile_MSTurn_ATurnIsReadOnlyWhole(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 10, 9, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, doc string
		want      MateTurn
		ok        bool
	}{
		{"a turn running", `{"link":"linked","turn":{"running":true,"at":"2026-12-10T09:30:00Z"}}`, MateTurn{Running: true, At: at}, true},
		{"no turn running", `{"link":"linked","turn":{"running":false,"at":"2026-12-10T09:30:00.000Z"}}`, MateTurn{At: at}, true},
		{"a server that says nothing of turns", `{"link":"linked","wake":[]}`, MateTurn{}, false},
		{"a turn without running", `{"link":"linked","turn":{"at":"2026-12-10T09:30:00Z"}}`, MateTurn{}, false},
		{"a turn whose time zcp cannot read", `{"link":"linked","turn":{"running":false,"at":"yesterday"}}`, MateTurn{}, false},
	} {
		path := filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(path, []byte(tc.doc), 0o600); err != nil {
			t.Fatal(err)
		}
		got, ok := NewHQMateStateSource(nil, Identity{}, path).Named().Turn()
		if ok != tc.ok || got.Running != tc.want.Running || !got.At.Equal(tc.want.At) {
			t.Errorf("%s: turn %+v (%t), want %+v (%t)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

// witness: internal/hq/mate_state.go | named.chiefs = true → named.chiefs = false
// witness: internal/hq/mate_state.go | (named.chief == nil || named.chief.ProjectID != "") → true
// witness: internal/hq/mate_state.go | named.chief = nil → named.chief = &Chief{ProjectID: "p-chief"}
func TestMateStateFile_MSChief_TheFileNamesTheChiefTheServerHolds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, doc string
		want      *Chief
		ok        bool
	}{
		{"a Chief named", `{"link":"linked","chief":{"projectId":"p-chief"}}`, &Chief{ProjectID: "p-chief"}, true},
		{"no Chief", `{"link":"not-linked","chief":null}`, nil, true},
		{"a server that holds no Chief value", `{"link":"linked","wake":[]}`, nil, false},
		{"a Chief without its project", `{"link":"linked","chief":{}}`, nil, false},
		{"a Chief zcp cannot read", `{"link":"linked","chief":"p-chief"}`, nil, false},
	} {
		path := filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(path, []byte(tc.doc), 0o600); err != nil {
			t.Fatal(err)
		}
		got, ok := NewHQMateStateSource(nil, Identity{}, path).Named().Chief()
		if ok != tc.ok || (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s: chief %+v (%t), want %+v (%t)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

// witness: internal/hq/identity.go | pooled:    strings.TrimSpace(getenv(EnvOrganisation)) == MatePoolOrganisation, → pooled:    false,
func TestMateRead_MSPool_AnUnclaimedPoolItemAsksHQNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, organisation string
		asks               int
	}{
		{name: "unclaimed", organisation: MatePoolOrganisation},
		{name: "claimed", organisation: "owner", asks: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var asked atomic.Int32
			hqServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"mate":{"rev":1,"projectId":"project"}}`)
			}))
			t.Cleanup(hqServer.Close)
			env := map[string]string{EnvOrigin: hqServer.URL, EnvKey: "key", EnvProjectID: "project", EnvOrganisation: tc.organisation}
			id := IdentityFrom(func(name string) string { return env[name] }, func() string { return "" })
			read := id.ReadMate(MatePartApp)
			if got := int(asked.Load()); got != tc.asks {
				t.Fatalf("HQ asked %d times, want %d", got, tc.asks)
			}
			if tc.asks == 0 && (!errors.Is(read.Err(), ErrNoIdentity) || id.Key != "") {
				t.Fatalf("an unclaimed pool item read %v holding a key %t; want no identity and no key", read.Err(), id.Key != "")
			}
			if tc.asks == 1 && read.Err() != nil {
				t.Fatalf("a claimed item's read failed: %v", read.Err())
			}
		})
	}
}
