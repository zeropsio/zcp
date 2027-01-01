package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi" //nolint:gosec // G504: the fake serves git's own http-backend through CGI, in a test
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/testexec"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// The lab every HQ delivery test runs in: a fake HQ that obeys its contract
// (@t3tools/shared/hqChanges) — the Mate's API, and git over HTTPS with HQ's
// ref rules, served by git's own http-backend — and a pair whose dev half's
// checkout is a real repository the SSH stand-in runs every command in.

const (
	labKey        = "the-project-key"
	labCredential = "the-mate-credential"
	labMate       = "p-mate"
	labApp        = "app-1"
	labOrg        = "org-1"
)

// fakeHQ is HQ as a Mate meets it. A Mate pushes only to the branch of its
// own open change, only forward; nobody deletes a branch; `main` moves only
// by HQ's merge (merge). Every 503 it answers carries Retry-After.
type fakeHQ struct {
	t        *testing.T
	root     string
	refsFile string
	srv      *httptest.Server
	caFile   string
	// lab answers every git this fake and the case around it run; url is
	// the address the fake is named by, and http what reaches it there.
	lab  *labGit
	url  string
	http *http.Client

	mu sync.Mutex
	// lands is whether HQ's Core answers a Mate's ask to land
	// (POST …/land): the first change into an empty repository, carrying a
	// history of its own, made main; else the route is unknown, as before.
	lands bool
	// taskChange is the change of the task this Mate works on, 0 for none: HQ
	// answers every open in its repository with it, whatever branch is asked.
	taskChange int
	// mate is HQ's answer to the Mate's state read; nil answers it 503.
	mate  []byte
	appID string
	rev   int64
	// appName is the application's name HQ answers, "" for none.
	appName string
	// frontDoor is the front door HQ read from the recipe's main and answers
	// in the Mate's state, "" for none (nameFrontDoor).
	frontDoor string
	repos     map[string]bool
	changes   []labChange
	// verdicts is Core's last refusal to land each change at its head, by
	// "<repo>#<number>": what the Mate's state names as the change's verdict.
	verdicts map[string]string
	// nexts is HQ's next move on each change, by repo#number; nil for none.
	nexts       map[string]*hq.ChangeNext
	attachments map[string][]byte
	// handovers are the handovers HQ took, in order.
	handovers []labHandover
	// failing is how many of the next requests failOn matches — any, when
	// nil — are answered failStatus with failCode, and failReason when one
	// is set, instead of being served.
	failing    int
	failStatus int
	failCode   string
	failReason string
	failOn     func(*http.Request) bool
	// setupParts are the services HQ takes out of the setup with the one
	// asked for, by that one; without an entry it goes alone, under the
	// name Stage and Production give it too. setupAnswer,
	// when set, answers that ask in HQ's place (nil for the lab's own
	// answer), and setupAsks are the asks HQ got, in order.
	setupParts  map[string][]string
	setupAnswer func(hq.SetupAsk) *hq.SetupFates
	setupAsks   []hq.SetupAsk
	// unobserved: HQ refuses what a Mate observes (/api/mate/observe).
	unobserved bool
	// observed, when set, answers what a Mate observes, from its request.
	observed func(hq.ObservationRequest) string
	calls    []string
	// credential is the one Git credential HQ takes now from the dev service's
	// git: a new one sent over the link revokes the one before. The project
	// key, which the Mate's API and zcp's own git present, does not change.
	credential string
	// origins are the origins connected to the application's repositories,
	// by name; a repository without one is kept by HQ alone. The repository
	// list (GET /api/apps/:appId/repos) reads one kept on GitHub as a remote
	// the organisation's GitHub app connects (via "app"), and a followed one
	// as a remote reached with a person's token (via "token"), as HQ does.
	origins map[string]hq.RepoOrigin
	first   map[string]string
	// diverged is since when GitHub's default branch and HQ's `main` have
	// diverged, by repository, for a repository the app mirrors.
	diverged map[string]string
	// archived names the repositories whose GitHub repository is archived:
	// their app remote reads invalidSince and githubState archived.
	archived map[string]bool
	// connections is what HQ says of a repository's connection, where a test
	// gives one.
	connections map[string]*hq.Connection
	// handed are the changes a person handed the lab's Mate from a Mate that
	// is gone, by repo#number.
	handed map[string]bool
	// described is the head each change was described at, by repo#number: a
	// change is ready while its branch is still there.
	described map[string]string
	// corePushes are HQ's own pushes on changes' branches, by repo#number:
	// what the Mate's state carries as each change's corePush (bringMainIn).
	corePushes map[string]hq.CorePush
	// before runs as each request arrives, after once it is served; neither
	// with f.mu held, so a test orders requests of passes running at once
	// and acts as HQ between them (around).
	before, after func(*http.Request)
	// losing is how many of the next API requests loseOn matches — any,
	// when nil — HQ serves whole and then never answers: the connection is
	// dropped, or answered loseStatus (a balancer's 502 or 504) when one is
	// set, as a call that timed out after HQ acted on it meets.
	losing     int
	loseStatus int
	loseOn     func(*http.Request) bool
}

// labOpenCap is how many open changes a Mate holds off task in a repository.
const labOpenCap = 5

func newFakeHQ(t *testing.T) *fakeHQ {
	t.Helper()
	requireGitForLab(t)
	return newFakeHQReady(t)
}

func newFakeHQReady(t *testing.T) *fakeHQ {
	t.Helper()
	f := &fakeHQ{
		t: t, root: t.TempDir(), appID: labApp, rev: 1, credential: labCredential,
		repos: map[string]bool{}, attachments: map[string][]byte{}, origins: map[string]hq.RepoOrigin{}, diverged: map[string]string{}, archived: map[string]bool{},
		handed: map[string]bool{}, described: map[string]string{}, verdicts: map[string]string{}, nexts: map[string]*hq.ChangeNext{}, corePushes: map[string]hq.CorePush{},
	}
	f.refsFile = filepath.Join(t.TempDir(), "open-refs")
	f.writeRefs()
	f.lab = labGitFor(t)
	home := t.TempDir()
	backend := f.lab.serveBackend(func() http.Handler {
		gitPath, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		return &cgi.Handler{
			Path: gitPath, Args: []string{"http-backend"}, Root: "/git/" + labOrg,
			Env: []string{
				"GIT_PROJECT_ROOT=" + f.root, "GIT_HTTP_EXPORT_ALL=1", "FAKE_HQ_REFS=" + f.refsFile,
				"HOME=" + home, "GIT_CONFIG_GLOBAL=" + filepath.Join(home, ".gitconfig"), "GIT_CONFIG_NOSYSTEM=1",
			},
			InheritEnv: []string{"PATH"},
		}
	}, f.refRules)
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.serve(w, r, backend)
	}))
	t.Cleanup(f.srv.Close)
	f.url, f.http = f.lab.serving(f.srv)
	f.caFile = filepath.Join(t.TempDir(), "hq.pem")
	if err := os.WriteFile(f.caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// link is a container of the lab's Mate linked to this HQ: its identity, and
// the file the Mate's server replaces to wake the Mate's service, which
// nothing has written yet.
func (f *fakeHQ) link(t *testing.T) *runtime.HQLink {
	t.Helper()
	dir := filepath.Join(t.TempDir(), ".zcp", "hq")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &runtime.HQLink{Origin: f.url, ProjectID: labMate, Key: labKey,
		StatePath: filepath.Join(dir, "state.json"), HTTP: f.client()}
}

// client is zcp's client of this HQ: its HTTP, and its scratch git
// answered by the lab.
func (f *fakeHQ) client() hq.Doer {
	if f.lab.mode == labGitLive {
		return f.http // the seam check: zcp's scratch git is the process production runs
	}
	return labDoer{Client: f.http, g: f.lab}
}

// refRules are the ref rules the push hook reads now.
func (f *fakeHQ) refRules() string {
	body, _ := os.ReadFile(f.refsFile)
	return string(body)
}

// answerMate sets HQ's answer to the Mate's state read: mate is the JSON of
// the Mate's state, or nil for an HQ that does not answer it.
func (f *fakeHQ) answerMate(mate []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if mate == nil {
		f.mate = nil
		return
	}
	f.mate = []byte(`{"mate":` + string(mate) + `}`)
}

// answeredMate is the Mate's state HQ answers now, as a JSON object.
func (f *fakeHQ) answeredMate(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	f.mu.Lock()
	raw := f.mate
	f.mu.Unlock()
	var doc struct {
		Mate map[string]json.RawMessage `json:"mate"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Mate
}

// snapshotMate makes HQ answer the state read with its current state for the
// lab's Mate, and wakes the Mate's service as the Mate's server does.
func (l *hqLab) snapshotMate(ctx context.Context) {
	l.t.Helper()
	l.hq.mu.Lock()
	state := l.hq.self(ctx)
	state["rev"] = l.hq.rev
	l.hq.mu.Unlock()
	if state["repos"] == nil {
		state["repos"] = []any{}
	}
	if changes, ok := state["changes"].([]hq.MateChange); ok && changes == nil {
		state["changes"] = []any{}
	}
	state["chief"] = nil
	raw, err := json.Marshal(state)
	if err != nil {
		l.t.Fatal(err)
	}
	l.hq.answerMate(raw)
	path := l.rt.HQ.StatePath
	if err := os.WriteFile(path+".tmp", []byte(`{"link":"linked","builds":[]}`), 0o600); err != nil {
		l.t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		l.t.Fatal(err)
	}
}

func (f *fakeHQ) serve(w http.ResponseWriter, r *http.Request, backend http.Handler) {
	f.mu.Lock()
	before, after := f.before, f.after
	f.mu.Unlock()
	if before != nil {
		before(r)
	}
	// recording, every git request the lab's git made is noted with HQ's
	// answer, a refused one too
	if f.lab.mode == labGitRecord && strings.HasPrefix(r.URL.Path, "/git/") {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		status := &labStatus{ResponseWriter: w}
		w = status
		defer func() { f.lab.noteCall(f.lab.index(f.url), r, body, status.status) }()
	}
	if after != nil {
		defer after(r)
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/mate/state" {
		f.answerState(w)
		return
	}
	if r.URL.Path == "/api/mate/observe" && f.unobserved {
		writeHQJSON(w, http.StatusForbidden, map[string]string{"code": "observation_refused"})
		return
	}
	if r.URL.Path == "/api/mate/observe" && f.observed != nil {
		var in hq.ObservationRequest
		_ = json.NewDecoder(r.Body).Decode(&in)
		_, _ = w.Write([]byte(f.observed(in)))
		return
	}
	if r.URL.Path == "/api/mate/observe" { // the app has no Stage and no Production yet
		writeHQJSON(w, http.StatusOK, map[string]any{"action": observeEnvironments, "appId": f.appID, "projectId": nil, "environments": []any{},
			"coverage": map[string]any{"source": "hq", "observedAt": "2026-10-29T12:00:00Z", "freshness": "fresh", "scope": "app", "truncated": false}})
		return
	}
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	if f.failing > 0 && (f.failOn == nil || f.failOn(r)) {
		f.failing--
		status, refusal := f.failStatus, map[string]string{"code": f.failCode}
		if f.failReason != "" {
			refusal["reason"] = f.failReason
		}
		f.mu.Unlock()
		if status == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "1")
		}
		writeHQJSON(w, status, refusal)
		return
	}
	credential := f.credential
	f.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/git/") {
		user, password, ok := r.BasicAuth()
		if keyed := r.Header.Get("Authorization") == "Project "+labKey; !keyed && (!ok || user != hq.GitUser || (password != credential && password != labKey)) {
			w.Header().Set("WWW-Authenticate", `Basic realm="HQ"`)
			http.Error(w, "Authentication required", http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		app := f.appID
		f.mu.Unlock()
		if !strings.HasPrefix(r.URL.Path, "/git/"+labOrg+"/"+app+"/") || app == "" {
			http.Error(w, "App read access refused", http.StatusForbidden)
			return
		}
		backend.ServeHTTP(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Project "+labKey {
		writeHQJSON(w, http.StatusUnauthorized, map[string]string{"code": "key_not_recognized"})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.losing > 0 && (f.loseOn == nil || f.loseOn(r)) {
		f.losing--
		f.api(httptest.NewRecorder(), r)
		if f.loseStatus != 0 {
			writeHQJSON(w, f.loseStatus, map[string]string{})
			return
		}
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
		return
	}
	f.api(w, r)
}

// answerState answers the Mate's state read, which the lab keeps out of its
// recorded calls: it is HQ's answer the test set, unavailable while none is.
func (f *fakeHQ) answerState(w http.ResponseWriter) {
	f.mu.Lock()
	mate := f.mate
	f.mu.Unlock()
	if mate == nil {
		w.Header().Set("Retry-After", "1")
		writeHQJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "unavailable"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(mate)
}

// committedWrite answers a change write: only one HQ commits moves the
// revision — a refusal commits nothing.
// f.mu is held.
type committedWrite struct {
	http.ResponseWriter
	f       *fakeHQ
	written bool
}

func (w *committedWrite) WriteHeader(status int) {
	if !w.written && status < http.StatusMultipleChoices {
		w.f.rev++
	}
	w.written = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *committedWrite) Write(body []byte) (int, error) {
	if !w.written {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(body)
	if err != nil {
		return n, fmt.Errorf("answer a change write: %w", err)
	}
	return n, nil
}

func writeHQJSON(w http.ResponseWriter, status int, body any) {
	raw, err := json.Marshal(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// hqProtectedBranch is a branch HQ keeps from a change: main, a full ref,
// or HQ's mate/ namespace.
var hqProtectedBranch = regexp.MustCompile(`^(?:main$|mate(?:$|/)|refs/)`)

// hqValidRef is HQ's validRef: a ref its git host takes.
func hqValidRef(ref string) bool {
	if strings.ContainsFunc(ref, func(r rune) bool { return r <= 32 || r == 127 || strings.ContainsRune("~^:?*[\\", r) }) ||
		strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.HasSuffix(ref, ".") {
		return false
	}
	parts := strings.Split(ref, "/")
	if len(parts) < 2 {
		return false
	}
	for _, part := range parts {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// api answers the Mate's side of the contract; f.mu is held.
//
//nolint:maintidx // one answer for each address, kept together.
func (f *fakeHQ) api(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, code, reason string) {
		writeHQJSON(w, status, map[string]string{"code": code, "reason": reason})
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if strings.HasPrefix(r.URL.Path, "/api/mate/changes") && (r.Method == http.MethodPost || r.Method == http.MethodPatch) {
		w = &committedWrite{ResponseWriter: w, f: f}
	}
	switch {
	case f.appID == "":
		refuse(http.StatusForbidden, "forbidden", "not_in_app")
	case r.Method == http.MethodGet && len(parts) == 4 && parts[1] == "apps" && parts[3] == "repos":
		if parts[2] != f.appID {
			refuse(http.StatusNotFound, "app_not_found", "app_not_found")
			return
		}
		writeHQJSON(w, http.StatusOK, map[string]any{"repos": f.appRepos()})
	case r.Method == http.MethodPost && r.URL.Path == "/api/mate/repos":
		var in struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.ensureRepo(r.Context(), f.appID, in.Name)
		writeHQJSON(w, http.StatusOK, hq.Repo{AppID: f.appID, Name: in.Name})
	case r.Method == http.MethodPost && r.URL.Path == "/api/mate/changes":
		var in struct {
			Repo   string `json:"repo"`
			Title  string `json:"title"`
			Branch string `json:"branch"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if !f.repos[f.appID+"/"+in.Repo] {
			refuse(http.StatusNotFound, "repo_not_found", "repo_not_found")
			return
		}
		if open := f.answeredOpen(in.Repo, in.Branch); open != nil {
			writeHQJSON(w, http.StatusOK, hq.OpenedChange{Change: f.joinedHeads(r.Context(), *open), Created: false})
			return
		}
		if code := f.codeChangeOn(in.Repo, in.Branch); code != nil {
			code.Joined = append(code.Joined, in.Repo)
			f.writeRefs()
			writeHQJSON(w, http.StatusOK, hq.OpenedChange{Change: wireChange(*code), Created: false, Joined: true})
			return
		}
		// HQ numbers changes per application, across its repositories.
		number := 1
		for _, c := range f.changes {
			if c.AppID == f.appID {
				number = max(number, c.Number+1)
			}
		}
		// HQ's own checks, in its order and with its answers: a branch is a
		// short name, never main, a full ref or one in HQ's mate/ namespace.
		branch := fmt.Sprintf("refs/heads/mate/%s/%d", labMate, number)
		if in.Branch != "" {
			branch = "refs/heads/" + in.Branch
		}
		switch {
		case in.Branch != "" && hqProtectedBranch.MatchString(in.Branch):
			refuse(http.StatusConflict, "conflict", "protected_ref")
			return
		case in.Branch != "" && !hqValidRef(branch):
			refuse(http.StatusBadRequest, "invalid", "invalid_ref")
			return
		case f.heldBranch(in.Repo, branch):
			refuse(http.StatusConflict, "conflict", "branch_taken")
			return
		case f.openCount(in.Repo) >= labOpenCap:
			refuse(http.StatusConflict, "conflict", "too_many_open")
			return
		}
		now := time.Now().UTC().Format(time.RFC3339)
		change := labChange{Change: hq.Change{AppID: f.appID, Number: number, MateProjectID: labMate, Title: in.Title, Branch: branch, State: hq.ChangeOpen, OpenedAt: now, UpdatedAt: now}, Repo: in.Repo, Mergeability: "unknown"}
		f.changes = append(f.changes, change)
		f.writeRefs()
		writeHQJSON(w, http.StatusOK, hq.OpenedChange{Change: wireChange(change), Created: true})
	case r.Method == http.MethodGet && r.URL.Path == "/api/mate/changes":
		f.openOnBranch(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/mate/recipe/services":
		var ask hq.SetupAsk
		_ = json.NewDecoder(r.Body).Decode(&ask)
		f.setupAsks = append(f.setupAsks, ask)
		answer, moved := f.setupFates(r.Context(), ask)
		if moved {
			refuse(http.StatusConflict, "conflict", "recipe_moved")
			return
		}
		writeHQJSON(w, http.StatusOK, answer)
	case r.Method == http.MethodGet && len(parts) == 4 && parts[1] == "mate" && parts[2] == "recipe":
		writeHQJSON(w, http.StatusOK, f.recipeTier(r.Context(), parts[3]))
	case len(parts) >= 4 && parts[2] == "changes":
		number, _ := strconv.Atoi(parts[3])
		change := f.numbered(f.appID, number)
		closing := r.Method == http.MethodPost && len(parts) == 5 && parts[4] == "close"
		switch {
		case change == nil:
			refuse(http.StatusNotFound, "change_not_found", "change_not_found")
		case closing && change.MateProjectID != labMate:
			refuse(http.StatusForbidden, "forbidden", "not_own_change")
		case change.State != hq.ChangeOpen:
			refuse(http.StatusConflict, "conflict", "change_not_open")
		case closing:
			now := time.Now().UTC().Format(time.RFC3339)
			change.State, change.ClosedAt, change.UpdatedAt = hq.ChangeClosed, &now, now
			change.Head = f.branchHead(r.Context(), change)
			f.writeRefs()
			writeHQJSON(w, http.StatusOK, wireChange(*change))
		case f.lands && r.Method == http.MethodPost && len(parts) == 5 && parts[4] == "land":
			f.land(w, r, change)
		case r.Method == http.MethodPatch && len(parts) == 4:
			f.editChange(w, r, change)
		case r.Method == http.MethodPost && len(parts) == 5 && parts[4] == "attachments":
			png, _ := io.ReadAll(r.Body)
			if r.Header.Get("Content-Type") != "image/png" || !strings.HasPrefix(string(png), "\x89PNG") {
				refuse(http.StatusBadRequest, "invalid", "not_raster")
				return
			}
			id := fmt.Sprintf("att-%d", len(f.attachments)+1)
			f.attachments[id] = png
			writeHQJSON(w, http.StatusOK, hq.Attachment{ID: id,
				Path: fmt.Sprintf("/api/apps/%s/changes/%d/attachments/%s", f.appID, change.Number, id)})
		default:
			refuse(http.StatusNotFound, "not_found", "not_found")
		}
	default:
		refuse(http.StatusNotFound, "not_found", "not_found")
	}
}

// openOnBranch answers the Mate's open change on a branch
// (GET /api/mate/changes?repo=&branch=). f.mu is held.
func (f *fakeHQ) openOnBranch(w http.ResponseWriter, r *http.Request) {
	var open any
	if c := f.answeredOpen(r.URL.Query().Get("repo"), r.URL.Query().Get("branch")); c != nil {
		open = wireChange(*c)
	}
	writeHQJSON(w, http.StatusOK, map[string]any{"change": open})
}

// editChange answers PATCH M on change: its title, its words, and a
// handover HQ acknowledges and keeps in f.handovers. f.mu is held.
func (f *fakeHQ) editChange(w http.ResponseWriter, r *http.Request, change *labChange) {
	var edit hq.ChangeEdit
	_ = json.NewDecoder(r.Body).Decode(&edit)
	if edit.Title != nil {
		change.Title = *edit.Title
	}
	if edit.Body != nil {
		change.Body = *edit.Body
		if head := f.branchHead(r.Context(), change); head != nil {
			f.described[fmt.Sprintf("%s#%d", change.Repo, change.Number)] = *head
		}
	}
	answer := wireChange(*change)
	if edit.Handover {
		f.handovers = append(f.handovers, labHandover{Number: change.Number, Body: change.Body, Heads: edit.ExpectedHeads, Scope: edit.Scope})
		answer.Handover = &hq.Handover{Heads: edit.ExpectedHeads, At: time.Now().UTC().Format(time.RFC3339)}
	}
	writeHQJSON(w, http.StatusOK, answer)
}

// recipeTier is tier as main of the application's recipe repository holds
// it, absent where main or the file is not there. f.mu is held.
func (f *fakeHQ) recipeTier(ctx context.Context, tier string) hq.RecipeTier {
	dir := f.repoDir(f.appID, hq.RecipeRepo)
	path, known := hq.RecipeTierPaths[tier]
	if !known || !f.repos[f.appID+"/"+hq.RecipeRepo] {
		return hq.RecipeTier{State: hq.RecipeAbsent}
	}
	body, err := f.lab.output(ctx, "git", "-C", dir, "show", "main:"+path)
	if err != nil {
		return hq.RecipeTier{State: hq.RecipeAbsent}
	}
	return hq.RecipeTier{State: hq.RecipePresent, ImportYAML: string(body), MainHead: f.git(ctx, dir, "rev-parse", "main")}
}

// setupFates is what becomes of each service on main's tiers, as HQ answers
// it where no two services share a name or a part (mate-hq holds the whole
// table), and whether main is another than the ask's. f.mu is held.
func (f *fakeHQ) setupFates(ctx context.Context, ask hq.SetupAsk) (*hq.SetupFates, bool) {
	if f.setupAnswer != nil {
		if answer := f.setupAnswer(ask); answer != nil {
			return answer, false
		}
	}
	out := &hq.SetupFates{Recipe: ask.Recipe, Services: []hq.ServiceFate{}}
	for _, tier := range []string{hq.RecipeTierMate, hq.RecipeTierStage, hq.RecipeTierProduction} {
		main := f.recipeTier(ctx, tier)
		if main.State != hq.RecipePresent {
			continue
		}
		if main.MainHead != ask.Recipe {
			return nil, true
		}
		for _, host := range bundle.TierHostnames(main.ImportYAML) {
			fate := hq.ServiceFate{Tier: tier, Hostname: host, Verdict: hq.FateStays, Why: hq.WhyNotAsked}
			switch {
			case bundle.TierListsService(ask.Tiers[tier], host):
				fate.Verdict, fate.Why = hq.FateWritten, ""
			case slices.ContainsFunc(ask.Runs, func(run hq.SetupRun) bool {
				return run.ReplacedBy == "" && (run.Hostname == host || run.Named == host) && (!run.MateOnly || tier == hq.RecipeTierMate)
			}):
				fate.Why = hq.WhyRuns
			case writtenAs(main.ImportYAML, ask.Tiers[tier], host) != "":
				fate.Verdict, fate.Why, fate.As = hq.FateWritten, "", writtenAs(main.ImportYAML, ask.Tiers[tier], host)
			case slices.ContainsFunc(ask.Runs, func(run hq.SetupRun) bool {
				return run.Hostname == host && bundle.TierListsService(ask.Tiers[tier], run.ReplacedBy)
			}):
				fate.Verdict, fate.Why = hq.FateWritten, ""
			case ask.Asked != "" && (ask.Asked == host || bundle.GroupPromotedHostname(ask.Asked) == host) || slices.Contains(f.setupParts[ask.Asked], host):
				fate.Verdict, fate.Why = hq.FateGoes, ""
			}
			out.Services = append(out.Services, fate)
		}
	}
	return out, false
}

// writtenAs is the service of next, which main lacks, built from the
// repository and the setup main builds host from; "" for none.
func writtenAs(main, next, host string) string {
	place := func(url string) string { return url }
	for _, held := range bundle.HeldRuntimes(main, place) {
		for _, other := range bundle.HeldRuntimes(next, place) {
			if held.Hostname == host && other.RepoURL == held.RepoURL && other.SetupName == held.SetupName && !bundle.TierListsService(main, other.Hostname) {
				return other.Hostname
			}
		}
	}
	return ""
}

// self is HQ's answer to the Mate's state: the Mate's latest changes per repository of the
// application it is in, newest first, with their heads as git has them.
func (f *fakeHQ) self(ctx context.Context) map[string]any {
	state := map[string]any{"projectId": labMate, "name": "Ada", "face": "face-1",
		"standupRequestedBy": nil, "appId": nil, "changes": []hq.MateChange{}}
	if f.appID == "" {
		return state
	}
	state["appId"] = f.appID
	if f.appName != "" {
		state["appName"] = f.appName
	}
	if f.frontDoor != "" {
		state["frontDoor"] = f.frontDoor
	}
	var mine []hq.MateChange
	for _, c := range f.changes {
		if c.AppID != f.appID || c.MateProjectID != labMate {
			continue
		}
		head := c.Head
		if c.State == hq.ChangeOpen {
			head = f.branchHead(ctx, &c)
		}
		key := fmt.Sprintf("%s#%d", c.Repo, c.Number)
		// HQ stores a change's branch by its short name.
		change := hq.MateChange{Number: c.Number, State: c.State, LandedWith: c.LandedWith, Branch: strings.TrimPrefix(c.Branch, "refs/heads/"), Title: c.Title, Handed: f.handed[key], Base: c.Base, Repos: []hq.ChangeRepo{{Repo: c.Repo, Head: head, MergedSha: c.MergedSha, LandedHead: c.LandedHead}}}
		for _, repo := range c.Joined {
			at := c
			at.Repo = repo
			change.Repos = append(change.Repos, hq.ChangeRepo{Repo: repo, Head: f.branchHead(ctx, &at)})
		}
		if c.AcceptedVersion != nil {
			change.AcceptedVersion = c.AcceptedVersion.Number
		}
		change.Verdict, change.Next = f.verdicts[key], f.nexts[key]
		if push, ok := f.corePushes[key]; ok {
			change.Repos[0].CorePush = &push
		}
		// HQ counts a recipe change ready without a description.
		if head != nil {
			revision, kind := "working", hq.DraftWorking
			if f.described[key] == *head || c.Repo == hq.RecipeRepo {
				revision, kind = hq.RevisionReady, hq.DraftReady
			}
			change.Revision = &hq.ChangeRevision{Heads: map[string]string{c.Repo: *head}, State: revision}
			change.Standing.Draft = &hq.StandingSide{Kind: kind}
		}
		change.Repos[0].Mergeability, change.UpdatedAt = c.Mergeability, c.UpdatedAt
		mine = append(mine, change)
	}
	slices.SortFunc(mine, func(a, b hq.MateChange) int {
		if a.Repos[0].Repo != b.Repos[0].Repo {
			return strings.Compare(a.Repos[0].Repo, b.Repos[0].Repo)
		}
		return b.Number - a.Number
	})
	state["changes"] = mateChangeWindow(mine)
	// HQ's shape: {name} for a repository HQ alone keeps, {name, origin:
	// {url, mode}} for one with an origin connected, by name.
	repos := []map[string]any{}
	for key := range f.repos {
		app, name, _ := strings.Cut(key, "/")
		if app != f.appID {
			continue
		}
		repo := map[string]any{"name": name}
		if word, ok := f.first[name]; ok {
			repo["first"] = word
		}
		if origin, ok := f.origins[name]; ok {
			repo["origin"] = map[string]string{"url": origin.URL, "mode": origin.Mode, "main": origin.Main}
		}
		repos = append(repos, repo)
	}
	slices.SortFunc(repos, func(a, b map[string]any) int { return strings.Compare(a["name"].(string), b["name"].(string)) })
	state["repos"] = repos
	return state
}

// appRepos is the application's repositories as GET /api/apps/:appId/repos
// lists them, by name, each with its remote: connected through the
// organisation's GitHub app for one kept on GitHub (with since when it
// diverged, when it has), through a person's token for a followed one, null
// for one HQ alone keeps. f.mu is held.
func (f *fakeHQ) appRepos() []map[string]any {
	repos := []map[string]any{}
	for key := range f.repos {
		app, name, _ := strings.Cut(key, "/")
		if app != f.appID {
			continue
		}
		repo := map[string]any{"name": name, "url": f.url + "/git/" + labOrg + "/" + app + "/" + name + ".git", "remote": nil}
		if origin, ok := f.origins[name]; ok {
			remote := map[string]any{"url": origin.URL, "repositoryId": "1", "keptAt": "2026-10-28T09:00:00.000Z", "keptBy": "u-1",
				"expiresAt": nil, "invalidSince": nil, "via": "token"}
			if origin.Mode == hq.OriginOnGitHub {
				remote["via"] = "app"
				if since := f.diverged[name]; since != "" {
					remote["divergedSince"] = since
				}
				if f.archived[name] {
					remote["invalidSince"], remote["githubState"] = "2026-12-13T03:00:00.000Z", hq.GitHubArchived
				}
			}
			repo["remote"] = remote
			if c := f.connections[name]; c != nil {
				repo["connection"] = c
			}
		}
		repos = append(repos, repo)
	}
	slices.SortFunc(repos, func(a, b map[string]any) int { return strings.Compare(a["name"].(string), b["name"].(string)) })
	return repos
}

// diverge has GitHub's default branch and HQ's `main` of repo diverged since
// since, as HQ's follow records it — in step again for "".
func (f *fakeHQ) diverge(repo, since string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.diverged[repo] = since
}

// refuseMirror has HQ say that GitHub refuses its push to repo, whose origin it
// still holds.
func (f *fakeHQ) refuseMirror(repo string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connections = map[string]*hq.Connection{repo: connectionSays("refused", "Push refused", "GitHub refused the push.", hq.TurnStructureWriters)}
}

// keepOn connects origin to appdev, as a person connecting it in HQ does.
func (f *fakeHQ) keepOn(origin hq.RepoOrigin) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.origins["appdev"] = origin
}

// mateChangeWindow keeps every open change and the ten most recent settled
// changes per repository, in the supplied newest-first order.
func mateChangeWindow(mine []hq.MateChange) []hq.MateChange {
	listed := []hq.MateChange{}
	counted := map[string]int{}
	for _, c := range mine {
		if c.State == hq.ChangeOpen {
			listed = append(listed, c)
			continue
		}
		if repo := c.Repos[0].Repo; counted[repo] < 10 {
			counted[repo]++
			listed = append(listed, c)
		}
	}
	return listed
}

// labChange is the fake's record of a change: the repository it was opened
// in, whose head and landing it keeps beside the change, and the
// repositories that joined it since (only the recipe repository).
// labHandover is one handover HQ took: the change, its words and the heads
// handed over.
type labHandover struct {
	Number int
	Body   string
	Heads  map[string]string
	Scope  string
}

type labChange struct {
	hq.Change
	Repo                        string
	Joined                      []string
	Head, MergedSha, LandedHead *string
	Mergeability                string
	Behind                      bool
	Base                        *hq.ChangeBase
}

// wireChange is a change as HQ answers it: the fake keeps full refs for its
// Git side, HQ names a branch by its short name.
func wireChange(c labChange) hq.Change {
	wire := c.Change
	wire.Branch = strings.TrimPrefix(c.Branch, "refs/heads/")
	wire.Repos = []hq.ChangeRepo{{Repo: c.Repo, Head: c.Head, MergedSha: c.MergedSha, LandedHead: c.LandedHead, Mergeability: c.Mergeability, Behind: c.Behind}}
	for _, repo := range c.Joined {
		wire.Repos = append(wire.Repos, hq.ChangeRepo{Repo: repo})
	}
	return wire
}

// joinedHeads is wireChange with the branch's head in each repository that
// joined the change, null where the branch holds none, as HQ answers a later
// open on that branch.
func (f *fakeHQ) joinedHeads(ctx context.Context, c labChange) hq.Change {
	wire := wireChange(c)
	for i := range c.Joined {
		at := c
		at.Repo = c.Joined[i]
		wire.Repos[i+1].Head = f.branchHead(ctx, &at)
	}
	return wire
}

// answeredOpen is the open change HQ answers an opener naming branch in repo
// with, nil when it opens one. With no branch it answers the default change.
func (f *fakeHQ) answeredOpen(repo, branch string) *labChange {
	want := "refs/heads/" + branch
	for i := range f.changes {
		c := &f.changes[i]
		if c.MateProjectID != labMate || c.AppID != f.appID || (c.Repo != repo && !slices.Contains(c.Joined, repo)) || c.State != hq.ChangeOpen {
			continue
		}
		if c.Number == f.taskChange || (branch != "" && c.Branch == want) {
			return c
		}
		if branch == "" && c.Branch == fmt.Sprintf("refs/heads/mate/%s/%d", labMate, c.Number) {
			return c
		}
	}
	return nil
}

// codeChangeOn is the lab's Mate's open code change on branch the recipe
// repository repo would join, nil for none.
func (f *fakeHQ) codeChangeOn(repo, branch string) *labChange {
	if repo != hq.RecipeRepo || branch == "" {
		return nil
	}
	for i := range f.changes {
		c := &f.changes[i]
		if c.MateProjectID == labMate && c.AppID == f.appID && c.Repo != repo && c.State == hq.ChangeOpen && c.Branch == "refs/heads/"+branch {
			return c
		}
	}
	return nil
}

// openCount is how many open changes the lab's Mate holds in repo.
func (f *fakeHQ) openCount(repo string) int {
	n := 0
	for _, c := range f.changes {
		if c.MateProjectID == labMate && c.AppID == f.appID && c.Repo == repo && c.State == hq.ChangeOpen {
			n++
		}
	}
	return n
}

// findOf is mate's open change in repo of the application, nil for none.
func (f *fakeHQ) findOf(mate, app, repo string) *labChange {
	for i := range f.changes {
		if c := &f.changes[i]; c.MateProjectID == mate && c.AppID == app && c.Repo == repo && c.State == hq.ChangeOpen {
			return c
		}
	}
	return nil
}

// heldBranch reports whether an open change in repo is bound to branch.
func (f *fakeHQ) heldBranch(repo, branch string) bool {
	for _, c := range f.changes {
		if c.AppID == f.appID && c.Repo == repo && c.State == hq.ChangeOpen && c.Branch == branch {
			return true
		}
	}
	return false
}

// openForAnotherMate is another Mate's open change in repo, on branch.
func (f *fakeHQ) openForAnotherMate(repo, branch string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	f.changes = append(f.changes, labChange{Change: hq.Change{AppID: f.appID, Number: 100 + len(f.changes), MateProjectID: "p-other", Title: "Another Mate's work", Branch: "refs/heads/" + branch, State: hq.ChangeOpen, OpenedAt: now, UpdatedAt: now}, Repo: repo})
	f.writeRefs()
}

// handOver is the open change titled title, on branch, of a Mate that is
// gone, handed to the lab's Mate by a person, as HQ's hand-over does: the
// Mate's own now, on the branch it was on — "" is the gone Mate's default.
// files, when there are any, are the gone Mate's work, pushed there before.
// It answers the change's number.
func (f *fakeHQ) handOver(repo, title, branch string, files map[string]string) int {
	f.t.Helper()
	f.seed(repo)
	f.mu.Lock()
	defer f.mu.Unlock()
	number := 1
	for _, c := range f.changes {
		if c.AppID == f.appID {
			number = max(number, c.Number+1)
		}
	}
	if branch == "" {
		branch = fmt.Sprintf("mate/p-gone/%d", number)
	}
	if files != nil {
		clone := filepath.Join(f.t.TempDir(), "gone")
		f.git(f.t.Context(), "", "clone", "-q", f.repoDir(f.appID, repo), clone)
		for name, body := range files {
			// replayed, git made no clone: the work's directories are Go's
			if err := os.MkdirAll(filepath.Dir(filepath.Join(clone, name)), 0o700); err != nil {
				f.t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(clone, name), []byte(body), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}
		f.git(f.t.Context(), clone, "add", "-A")
		f.git(f.t.Context(), clone, "-c", "user.name=gone", "-c", "user.email=gone@example.invalid", "commit", "-qm", "The gone Mate's work")
		if out, err := f.lab.combined(f.t.Context(), "", append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "FAKE_HQ_AS_HQ=1"),
			"git", "-C", clone, "push", "-q", "origin", "HEAD:refs/heads/"+branch); err != nil {
			f.t.Fatalf("the gone Mate's push: %v\n%s", err, out)
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	f.changes = append(f.changes, labChange{Change: hq.Change{AppID: f.appID, Number: number, MateProjectID: labMate, Title: title, Branch: "refs/heads/" + branch, State: hq.ChangeOpen, OpenedAt: now, UpdatedAt: now}, Repo: repo, Mergeability: "unknown"})
	f.handed[fmt.Sprintf("%s#%d", repo, number)] = true
	f.writeRefs()
	return number
}

// numbered is the application's change number, nil for none: a number
// names one change in its application.
func (f *fakeHQ) numbered(app string, number int) *labChange {
	for i := range f.changes {
		if c := &f.changes[i]; c.AppID == app && c.Number == number {
			return c
		}
	}
	return nil
}

// find is a change of the application; number 0 is any, state "" any.
func (f *fakeHQ) find(app, repo string, number int, state string) *labChange {
	for i := range f.changes {
		c := &f.changes[i]
		if c.AppID == app && c.Repo == repo && (number == 0 || c.Number == number) && (state == "" || c.State == state) {
			return c
		}
	}
	return nil
}

// ensureRepo makes the bare repository app/name, `main` born with one commit
// of the empty tree, the way HQ makes one.
func (f *fakeHQ) ensureRepo(ctx context.Context, app, name string) {
	if f.repos[app+"/"+name] {
		return
	}
	dir := f.initRepo(ctx, app, name)
	tree := f.git(ctx, dir, "hash-object", "-w", "-t", "tree", "/dev/null")
	seed := f.git(ctx, dir, "-c", "user.name=HQ", "-c", "user.email=hq@hq.invalid", "commit-tree", tree, "-m", "Initial commit")
	f.git(ctx, dir, "update-ref", "refs/heads/main", seed)
}

// initRepo makes the bare repository app/name with no branch yet, keeping
// HQ's ref rules, and answers its directory.
func (f *fakeHQ) initRepo(ctx context.Context, app, name string) string {
	dir := f.repoDir(app, name)
	f.git(ctx, "", "init", "--bare", "-q", "-b", "main", dir)
	if f.lab.replaying() {
		// A replayed init made nothing: HQ's settings and hook below are
		// written for nobody, as they were for the recording's git.
		if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o755); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config"), nil, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	// HQ's repository settings, written into the config git init made rather
	// than by three more git processes per repository.
	config, err := os.OpenFile(filepath.Join(dir, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err == nil {
		_, err = config.WriteString("[http]\n\treceivepack = true\n[receive]\n\tdenyNonFastForwards = true\n\tdenyDeletes = true\n")
		if closeErr := config.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil {
		f.t.Fatal(err)
	}
	// HQ's ref rules for a Mate's push (mate-hq spec/protocol.md
	// § Applications, repositories, Git), in every
	// repository alike, the recipe repository included: a branch, never
	// main or anything outside refs/heads/ (protected_ref); never another
	// Mate's open change's branch (not_your_ref); in HQ's mate/ namespace
	// only the branch of an open change of its own — a merged or closed
	// one's is change_closed, one no change binds unknown_change. HQ itself
	// (FAKE_HQ_AS_HQ) moves anything.
	hook := "#!/bin/sh\n[ -n \"$FAKE_HQ_AS_HQ\" ] && exit 0\nrepo=$(basename \"$(pwd)\")\nwhile read old new ref; do\n" +
		"case $ref in refs/heads/main) echo \"protected_ref: $ref is HQ's\" >&2; exit 1;; refs/heads/*) ;; *) echo \"protected_ref: $ref is HQ's\" >&2; exit 1;; esac\n" +
		"grep -qxF \"taken $repo $ref\" \"$FAKE_HQ_REFS\" && { echo \"not_your_ref: $ref is another Mate's open change\" >&2; exit 1; }\n" +
		"case $ref in refs/heads/mate|refs/heads/mate/*)\n" +
		"grep -qxF \"own $repo $ref\" \"$FAKE_HQ_REFS\" && continue\n" +
		"grep -qxF \"closed $repo $ref\" \"$FAKE_HQ_REFS\" && { echo \"change_closed: $ref is a change no longer open\" >&2; exit 1; }\n" +
		"echo \"unknown_change: no change binds $ref\" >&2; exit 1;;\nesac\ndone\nexit 0\n"
	if err := testexec.WriteFile(filepath.Join(dir, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		f.t.Fatal(err)
	}
	f.repos[app+"/"+name] = true
	return dir
}

func (f *fakeHQ) repoDir(app, name string) string { return filepath.Join(f.root, app, name+".git") }

// writeRefs writes what the push hook decides the lab's Mate's pushes by,
// per repository: other Mates' open changes' branches (taken), its own open
// changes' (own), and the mate/ branches of changes merged or closed
// (closed). f.mu is held, or the fake is not serving yet.
func (f *fakeHQ) writeRefs() {
	var refs []string
	for _, c := range f.changes {
		switch {
		case c.State == hq.ChangeOpen && c.MateProjectID != labMate:
			refs = append(refs, fmt.Sprintf("taken %s.git %s", c.Repo, c.Branch))
		case c.State == hq.ChangeOpen:
			for _, repo := range append([]string{c.Repo}, c.Joined...) {
				refs = append(refs, fmt.Sprintf("own %s.git %s", repo, c.Branch))
			}
		case strings.HasPrefix(c.Branch, "refs/heads/mate/"):
			refs = append(refs, fmt.Sprintf("closed %s.git %s", c.Repo, c.Branch))
		}
	}
	if err := os.WriteFile(f.refsFile, []byte(strings.Join(refs, "\n")+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// branchHead is where change's branch is, nil while it is not pushed.
func (f *fakeHQ) branchHead(ctx context.Context, change *labChange) *string {
	out, err := f.lab.output(ctx, "git", "-C", f.repoDir(change.AppID, change.Repo), "rev-parse", "-q", "--verify", change.Branch)
	if err != nil {
		return nil
	}
	head := strings.TrimSpace(string(out))
	return &head
}

func (f *fakeHQ) git(ctx context.Context, dir string, args ...string) string {
	f.t.Helper()
	if dir == "" {
		dir = f.root
	}
	out, err := f.lab.combined(ctx, dir, append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1"), append([]string{"git"}, args...)...)
	if err != nil {
		f.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// relink is HQ sending the Mate's server a new Git credential over the link:
// HQ takes credential from now on and revokes the one before.
func (l *hqLab) relink(credential string) {
	l.t.Helper()
	l.hq.mu.Lock()
	l.hq.credential = credential
	l.hq.mu.Unlock()
}

// merge squashes the Mate's change #1 in appdev onto `main`, the way HQ's
// merge does, and records it merged; it answers the squash.
func (f *fakeHQ) merge() string { return f.mergeChange("appdev", 1) }

// mergeChange squashes the Mate's change number in repo onto `main`: one
// commit on `main` holding the merge of `main` and the change's head.
func (f *fakeHQ) mergeChange(repo string, number int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	change := f.find(f.appID, repo, number, hq.ChangeOpen)
	if change == nil {
		f.t.Fatalf("no open change #%d in %s", number, repo)
	}
	head := f.branchHead(f.t.Context(), change)
	if head == nil {
		f.t.Fatalf("no open change #%d with a head in %s", number, repo)
	}
	dir := f.repoDir(f.appID, repo)
	// A repository with no main yet takes the change's tree as its first.
	tree, parents := *head+"^{tree}", []string{}
	if f.hasMain(dir) {
		tree, parents = f.git(f.t.Context(), dir, "merge-tree", "--write-tree", "main", *head), []string{"-p", "main"}
	}
	// Core's squash: the change's title and number as its subject, the
	// change's Mate as its author (HQ changes.ts, squashMerge).
	squash := f.git(f.t.Context(), dir, append(append([]string{"-c", "user.name=Mate", "-c", "user.email=" + hq.SquashAuthorEmail(change.MateProjectID),
		"commit-tree", tree}, parents...), "-m", fmt.Sprintf("%s (#%d)", change.Title, number))...)
	f.git(f.t.Context(), dir, "update-ref", "refs/heads/main", squash)
	change.State, change.Head, change.MergedSha, change.LandedHead = hq.ChangeMerged, head, &squash, head
	f.writeRefs()
	f.rejudge(repo)
	return squash
}

// land is Core landing the Mate's change on its own ask: only onto main
// still HQ's empty first commit, of a head with a root of its own, which
// becomes main with no merge commit (mate-hq spec/changes.md, "A Mate's ask
// to land"); every other change is refused not_first_change. f.mu is held.
func (f *fakeHQ) land(w http.ResponseWriter, r *http.Request, change *labChange) {
	switch word := f.first[change.Repo]; word {
	case "coming", "asked", "unborn", "draft":
		writeHQJSON(w, http.StatusConflict, map[string]string{"code": "conflict", "reason": word})
		return
	}
	ctx := r.Context()
	dir := f.repoDir(f.appID, change.Repo)
	head := f.branchHead(ctx, change)
	_, noMain := f.lab.output(ctx, "git", "-C", dir, "rev-parse", "-q", "--verify", "refs/heads/main")
	emptyMain := noMain == nil && f.git(ctx, dir, "rev-list", "--count", "main") == "1" &&
		f.git(ctx, dir, "rev-parse", "main^{tree}") == f.git(ctx, dir, "hash-object", "-t", "tree", "/dev/null")
	if head == nil || !emptyMain || slices.Contains(strings.Fields(f.git(ctx, dir, "rev-list", "--max-parents=0", *head)), f.git(ctx, dir, "rev-parse", "main")) {
		writeHQJSON(w, http.StatusConflict, map[string]string{"code": "conflict", "reason": "not_first_change"})
		return
	}
	// Core keeps the change's history: one commit of the head's tree whose
	// parents are main's empty first commit and the head (mate-hq
	// box/server/writes.go, KeepsHistory).
	landed := f.git(ctx, dir, "-c", "user.name=Mate", "-c", "user.email=mate@hq.invalid", "commit-tree", *head+"^{tree}",
		"-p", f.git(ctx, dir, "rev-parse", "main"), "-p", *head, "-m", fmt.Sprintf("Land #%d", change.Number))
	f.git(ctx, dir, "update-ref", "refs/heads/main", landed)
	change.State, change.Head, change.MergedSha, change.LandedHead = hq.ChangeMerged, head, &landed, head
	f.writeRefs()
	writeHQJSON(w, http.StatusOK, wireChange(*change))
}

// bringMainIn is HQ bringing main into the Mate's open change number in repo
// once change landed was squashed onto main as squash (protocol.md, "A
// stacked change after a squash"): one merge commit on the change's branch,
// its parents the change's head and then the squash, authored Core, moving
// the branch to it — a fast-forward — and carried as the change's corePush.
// A change described at its head stays described (protocol.md, "A
// description across a push"). It answers the merge commit.
func (f *fakeHQ) bringMainIn(repo string, number, landed int, squash string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ctx := f.t.Context()
	change := f.find(f.appID, repo, number, hq.ChangeOpen)
	if change == nil {
		f.t.Fatalf("no open change #%d in %s", number, repo)
	}
	head := f.branchHead(ctx, change)
	if head == nil {
		f.t.Fatalf("no open change #%d with a head in %s", number, repo)
	}
	dir := f.repoDir(f.appID, repo)
	tree := f.git(ctx, dir, "merge-tree", "--write-tree", *head, squash)
	merge := f.git(ctx, dir, "-c", "user.name=Core", "-c", "user.email=core@hq.invalid", "commit-tree", tree,
		"-p", *head, "-p", squash, "-m", fmt.Sprintf("Merge main into #%d after #%d", number, landed))
	f.git(ctx, dir, "update-ref", change.Branch, merge, *head)
	key := fmt.Sprintf("%s#%d", repo, number)
	if f.described[key] == *head {
		f.described[key] = merge
	}
	f.corePushes[key] = hq.CorePush{At: time.Now().UTC().Format(time.RFC3339), From: *head, Head: merge, Landed: landed, Squash: squash}
	f.rejudge(repo)
	return merge
}

// rejudge is HQ judging repo's open changes again once its main moved: each
// one with a head is behind when main is no longer its merge base, and
// merges cleanly or conflicts as git's merge-tree says. f.mu is held.
func (f *fakeHQ) rejudge(repo string) {
	dir := f.repoDir(f.appID, repo)
	main := f.git(f.t.Context(), dir, "rev-parse", "main")
	for i := range f.changes {
		c := &f.changes[i]
		if c.AppID != f.appID || c.Repo != repo || c.State != hq.ChangeOpen {
			continue
		}
		head := f.branchHead(f.t.Context(), c)
		if head == nil {
			continue
		}
		base := f.git(f.t.Context(), dir, "merge-base", "main", *head)
		c.Behind = base != main
		c.Mergeability = hq.MergeClean
		if _, err := f.lab.output(f.t.Context(), "git", "-C", dir, "merge-tree", "--write-tree", "main", *head); err != nil {
			c.Mergeability = hq.MergeConflict
		}
		c.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	}
}

// unbornRecipe makes the recipe repository in the Mate's application with
// no main, as an application HQ made holds it until its first recipe lands.
func (f *fakeHQ) unbornRecipe() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initRepo(f.t.Context(), f.appID, hq.RecipeRepo)
}

// hasMain reports whether the repository at dir has a main.
func (f *fakeHQ) hasMain(dir string) bool {
	_, err := f.lab.output(f.t.Context(), "git", "-C", dir, "rev-parse", "-q", "--verify", "refs/heads/main")
	return err == nil
}

// seed makes repo in the Mate's application, the way HQ makes one asked for.
func (f *fakeHQ) seed(repo string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureRepo(f.t.Context(), f.appID, repo)
}

// close closes the Mate's change number in appdev without merging it.
func (f *fakeHQ) close(number int) { f.closeChange("appdev", number) }

// closeChange closes the Mate's change number in repo without merging it;
// HQ keeps the head it was closed at.
func (f *fakeHQ) closeChange(repo string, number int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change := f.find(f.appID, repo, number, hq.ChangeOpen)
	change.State, change.Head = hq.ChangeClosed, f.branchHead(f.t.Context(), change)
	f.writeRefs()
}

// moveMate is HQ now holding the Mate in another application.
func (f *fakeHQ) moveMate(app string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appID = app
}

// callCount is how many times HQ was called as call, "METHOD /path".
func (f *fakeHQ) callCount(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == call {
			n++
		}
	}
	return n
}

// answerWith makes HQ answer the next n requests on matches status with code
// rather than serve them — any request, API or git, when on is nil.
func (f *fakeHQ) answerWith(status int, code string, n int, on func(*http.Request) bool) {
	f.refuseWith(status, code, "", n, on)
}

// refuseWith makes HQ refuse the next n requests on matches with status,
// code and reason, as HQ's {code, reason} refusals read.
func (f *fakeHQ) refuseWith(status int, code, reason string, n int, on func(*http.Request) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failing, f.failStatus, f.failCode, f.failReason, f.failOn = n, status, code, reason, on
}

// loseAnswers makes HQ serve the next n API requests on matches and lose
// their answers: the connection dropped when status is 0, else answered
// status with no body of HQ's (a balancer's 502 or 504).
func (f *fakeHQ) loseAnswers(n, status int, on func(*http.Request) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.losing, f.loseStatus, f.loseOn = n, status, on
}

// around runs before as each request arrives and after once it is served,
// either nil for none.
func (f *fakeHQ) around(before, after func(*http.Request)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.before, f.after = before, after
}

// change is the Mate's change number in appdev of the application it was
// first in.
func (f *fakeHQ) change(number int) *labChange { return f.changeIn("appdev", number) }

// changeIn is the Mate's change number in repo of the application it was
// first in.
func (f *fakeHQ) changeIn(repo string, number int) *labChange {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.find(labApp, repo, number, ""); c != nil {
		copied := *c
		return &copied
	}
	return nil
}

// labSSH runs every command a host is sent in that host's checkout, standing
// in for an SSH session on its container: `/var/www` is the checkout, and
// the session's environment carries the GIT_TOKEN the platform holds for the
// service now — what a fresh session reads.
type labSSH struct {
	t      *testing.T
	mock   *platform.Mock
	dirs   map[string]string
	home   string
	caFile string
	lab    *labGit
	// mu guards commands: status reads a checkout concurrently.
	mu       sync.Mutex
	commands []string
	// pause, when set, is called before each command runs: a test holds a
	// command mid-way with it.
	pause func(command string)
	// sessionToken, when set, is the GIT_TOKEN a session running command
	// sees, given the platform's current one: a test makes a written secret
	// reach sessions late with it.
	sessionToken func(command, current string) string
}

func (s *labSSH) ExecSSH(ctx context.Context, hostname, command string) ([]byte, error) {
	return s.run(ctx, hostname, command, nil)
}

// run runs command in hostname's checkout, stdin on its input.
// git is the case's lab git, a labSSH made without its fake HQ's too.
func (s *labSSH) git() *labGit {
	if s.lab == nil {
		s.lab = labGitFor(s.t)
	}
	return s.lab
}

func (s *labSSH) run(ctx context.Context, hostname, command string, stdin []byte) ([]byte, error) {
	s.mu.Lock()
	s.commands = append(s.commands, command)
	s.mu.Unlock()
	if s.pause != nil {
		s.pause(command)
	}
	dir, ok := s.dirs[hostname]
	if !ok {
		return nil, fmt.Errorf("no host %s in the lab", hostname)
	}
	out, _, err := s.git().run(ctx, labRun{kind: "ssh", dir: dir, argv: []string{"sh", "-c", strings.ReplaceAll(command, "/var/www", dir)},
		env: s.env(ctx, hostname, command), stdin: stdin, combined: true})
	if err != nil {
		return out, &platform.SSHExecError{Hostname: hostname, Output: string(out), Err: err}
	}
	return out, nil
}

// fakeRelayedSession is a relayed session (ops.RelayedSSH) a fake answers
// from its ExecSSH: out on stdout, the exit status its error carries.
func fakeRelayedSession(out []byte, err error, stdout io.Writer) (int, error) {
	if _, werr := stdout.Write(out); werr != nil {
		return -1, werr
	}
	if err == nil {
		return 0, nil
	}
	var code int
	if _, after, ok := strings.Cut(err.Error(), "exit status "); ok {
		if _, scanErr := fmt.Sscanf(after, "%d", &code); scanErr == nil {
			return code, nil
		}
	}
	return 1, nil
}

// ExecSSHStdio runs command in hostname's checkout as ExecSSH does, with
// the caller's own stdio: a relayed session (ops.RelayedSSH).
func (s *labSSH) ExecSSHStdio(ctx context.Context, hostname, command string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	s.mu.Lock()
	s.commands = append(s.commands, command)
	s.mu.Unlock()
	if s.pause != nil {
		s.pause(command)
	}
	dir, ok := s.dirs[hostname]
	if !ok {
		return -1, fmt.Errorf("no host %s in the lab", hostname)
	}
	_, _, err := s.git().run(ctx, labRun{kind: "relayed", dir: dir, argv: []string{"sh", "-c", strings.ReplaceAll(command, "/var/www", dir)},
		env: s.env(ctx, hostname, command), stdio: &labStdio{in: stdin, out: stdout, err: stderr}})
	var exited interface{ ExitCode() int }
	if errors.As(err, &exited) {
		return exited.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

func (s *labSSH) ExecSSHStdin(ctx context.Context, hostname, command string, stdin []byte) ([]byte, error) {
	return s.run(ctx, hostname, command, stdin)
}

// env is a session's environment on hostname: the GIT_TOKEN the platform
// holds for the service now among it.
func (s *labSSH) env(ctx context.Context, hostname, command string) []string {
	token := s.gitToken(ctx, "svc-"+hostname)
	if s.sessionToken != nil {
		token = s.sessionToken(command, token)
	}
	return []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + s.home, "GIT_CONFIG_GLOBAL=" + filepath.Join(s.home, ".gitconfig"), "GIT_CONFIG_NOSYSTEM=1", "GIT_SSL_CAINFO=" + s.caFile,
		"GIT_TOKEN=" + token,
	}
}

func (s *labSSH) gitToken(ctx context.Context, serviceID string) string {
	envs, _ := s.mock.GetServiceEnv(ctx, serviceID)
	for _, env := range envs {
		if env.Key == "GIT_TOKEN" {
			return env.Content
		}
	}
	return ""
}

// hqLab is a Mate enrolled with the fake HQ, holding one bootstrapped
// appdev/appstage pair whose dev half's checkout is fresh from `zcp init`.
type hqLab struct {
	schemas  *schema.Cache
	t        *testing.T
	hq       *fakeHQ
	stateDir string
	pair     string
	mock     *platform.Mock
	ssh      *labSSH
	rt       runtime.Info
}

// mayObserve gives the test's HOME, which every lab of the package shares, the
// observe credential a Mate's server keeps there. Labs start side by side, so
// the file appears whole.
func mayObserve(t *testing.T) {
	t.Helper()
	path := hq.ObserveCredentialPath()
	if _, err := os.Stat(path); err == nil {
		return
	}
	next := fmt.Sprintf("%s.%p", path, t) // the lab's recordings count its TempDirs
	hqtest.GitCredential(t, next, observeTestToken)
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
}

func newHQLab(t *testing.T) *hqLab {
	t.Helper()
	return newHQLabWithHQ(t, newFakeHQ(t))
}

func newHQLabWithHQ(t *testing.T, fake *fakeHQ) *hqLab {
	t.Helper()
	schemas := newRecipeSchemaCache(t, true)
	link := fake.link(t)
	mayObserve(t)
	lab := &hqLab{t: t, hq: fake, schemas: schemas, stateDir: t.TempDir(), pair: t.TempDir(),
		rt: runtime.Info{InContainer: true, MateEnabled: true, ProjectID: labMate, OrgID: labOrg, HQ: link}}
	lab.git("init", "-q", "-b", "main")
	tree := lab.git("mktree")
	lab.git("update-ref", "HEAD", lab.git("-c", "user.name=zcp", "-c", "user.email=zcp@example.invalid", "commit-tree", tree, "-m", "zcp init"))
	lab.mock = platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-appdev", Name: "appdev"}, {ID: "svc-appstage", Name: "appstage"}})
	lab.ssh = &labSSH{t: t, mock: lab.mock, dirs: map[string]string{"appdev": lab.pair}, home: t.TempDir(), caFile: fake.caFile, lab: fake.lab}
	// A relayed session clears git's TLS variables, so the lab's CA reaches
	// its git from the global configuration, as a container's own CA store would.
	if err := os.WriteFile(filepath.Join(lab.ssh.home, ".gitconfig"), []byte("[http]\n\tsslCAInfo = "+fake.caFile+"\n"), 0o600); err != nil {
		t.Fatalf("lab CA: %v", err)
	}
	if err := workflow.WriteServiceMeta(lab.stateDir, &workflow.ServiceMeta{
		Hostname: "appdev", Mode: topology.PlanModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}},
		BootstrapSession: "test", BootstrappedAt: "2026-10-02",
	}); err != nil {
		t.Fatal(err)
	}
	lab.snapshotMate(t.Context())
	return lab
}

// newRecipeSchemaCache serves the real schema documents through the publication
// cache. Existing recipe tests are compatibility controls with legacy bare types;
// preserveLegacyTypes widens only service-type membership for those fixtures.
// Schema-regression tests use false and the exact published type constraints.
func newRecipeSchemaCache(t *testing.T, preserveLegacyTypes bool) *schema.Cache {
	t.Helper()
	zeropsBody, err := os.ReadFile("../schema/testdata/zerops_yml_schema.json")
	if err != nil {
		t.Fatal(err)
	}
	importBody, err := os.ReadFile("../schema/testdata/import_yml_schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if preserveLegacyTypes {
		var doc map[string]any
		if err := json.Unmarshal(importBody, &doc); err != nil {
			t.Fatal(err)
		}
		typeNode := doc["properties"].(map[string]any)["services"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)["type"].(map[string]any)
		publishedTypes := typeNode["enum"]
		delete(typeNode, "enum")
		// Keep the catalog's enum extraction populated for its poison guard while
		// admitting the legacy strings used by compatibility controls. These two
		// disjoint branches only widen membership; type:string remains in force.
		typeNode["oneOf"] = []any{map[string]any{"enum": publishedTypes}, map[string]any{"not": map[string]any{"enum": publishedTypes}}}
		importBody, err = json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
	}
	schemaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := zeropsBody
		if strings.Contains(r.URL.Path, "import-project") {
			body = importBody
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(schemaServer.Close)
	return schema.NewCache(time.Hour, schemaServer.URL, nil)
}

// git runs git in the pair's checkout.
func (l *hqLab) git(args ...string) string {
	l.t.Helper()
	out, err := l.hq.lab.combined(l.t.Context(), "", append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1"), append([]string{"git", "-C", l.pair}, args...)...)
	if err != nil {
		l.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// write puts files into the pair's working tree.
func (l *hqLab) write(files map[string]string) {
	l.t.Helper()
	for name, body := range files {
		path := filepath.Join(l.pair, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			l.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			l.t.Fatal(err)
		}
	}
}

// wire runs a repository pass, which gives the pair its repository in HQ.
// devGit runs git in the pair's dev service as `zcp git appdev` does, through
// the relay: the only way a dev service's git reaches HQ.
func (l *hqLab) devGit() ops.RelayedSSH {
	return ops.RelayedSSH{SSH: l.ssh, Relay: ops.BrokeredGitRelay{Identity: hqIdentity(l.rt), HTTPClient: l.hq.client()}}
}

// gitRelay is the git relay (ops.GitRelay) as `zcp git <alias>` is: git in
// the alias's checkout, through the relay to HQ.
func (l *hqLab) gitRelay(ctx context.Context, alias string, args ...string) ([]byte, error) {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = ops.ShellQuote(arg)
	}
	return l.devGit().ExecSSH(ctx, alias, "cd /var/www && git "+strings.Join(quoted, " "))
}

func (l *hqLab) wire() []string {
	l.t.Helper()
	l.snapshotMate(l.t.Context())
	report := reconcileHQRepositories(l.t.Context(), l.mock, l.hq.client(), l.ssh, l.rt, l.stateDir, hqPassBackedOff, withRecipeSchemas(l.schemas))
	l.snapshotMate(l.t.Context())
	return report
}

// openChange puts the pair's work up as the Mate's change, "Build the app",
// the way plain git
// and HQ's API do, with nothing of zcp's: the working tree committed, the
// change opened in HQ, the checkout on the change's branch and that branch
// pushed. It answers the
// change as HQ opened it — or the open one HQ answered with.
func (l *hqLab) openChange() hq.Change {
	l.t.Helper()
	const title = "Build the app"
	if l.git("status", "--porcelain") != "" {
		l.commit(title)
	}
	hqc, ok := openHQ(l.hq.client(), l.rt)
	if !ok {
		l.t.Fatal("the lab's Mate is not enrolled")
	}
	opened, err := hqc.OpenChange(l.t.Context(), "appdev", title, "")
	if err != nil {
		l.t.Fatalf("opening the change: %v", err)
	}
	// The Mate's work sits on its own branch: its checkout holds that branch.
	l.git("checkout", "-q", "-B", strings.TrimPrefix(opened.Change.Branch, "refs/heads/"))
	push := "cd /var/www && git push -q origin HEAD:refs/heads/" + opened.Change.Branch
	if out, err := l.devGit().ExecSSH(l.t.Context(), "appdev", push); err != nil {
		l.t.Fatalf("pushing the change's branch: %v\n%s", err, out)
	}
	l.snapshotMate(l.t.Context())
	return opened.Change
}

// meta is the pair's record as it is on disk.
func (l *hqLab) meta() *workflow.ServiceMeta {
	l.t.Helper()
	m, err := workflow.FindServiceMeta(l.stateDir, "appdev")
	if err != nil || m == nil {
		l.t.Fatalf("the pair's record: %v", err)
	}
	return m
}

// remoteHead is the commit a branch of the pair's repository in the
// application it was first in is at, "" when it is not there.
func (l *hqLab) remoteHead(branch string) string {
	out, err := l.hq.lab.output(l.t.Context(), "git", "-C", l.hq.repoDir(labApp, "appdev"), "rev-parse", "-q", "--verify", "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func requireGitForLab(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("runs real git against a fake HQ")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
}

// nameFrontDoor is HQ's main-facts read naming name as the application's
// front door, "" for none: the fake reads no file, as zcp reads none.
func (f *fakeHQ) nameFrontDoor(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frontDoor = name
}

// landOnMain puts another Mate's merged work on the repository's main, the
// way an earlier merge of HQ's would have.
func (f *fakeHQ) landOnMain(repo string, files map[string]string) {
	f.t.Helper()
	f.landAs(repo, "other", "other@example.invalid", "Another Mate's work", files)
}

// landRecipeAsSquash puts files on the recipe repository's main as Core's
// squash of a change titled title, number number, that mate's — the commit a
// landed change leaves on main.
func (f *fakeHQ) landRecipeAsSquash(mate, title string, number int, files map[string]string) {
	f.t.Helper()
	f.landAs(hq.RecipeRepo, "Mate", hq.SquashAuthorEmail(mate), fmt.Sprintf("%s (#%d)", title, number), files)
}

// landAs puts files on repo's main as one commit by name <email> with
// subject.
func (f *fakeHQ) landAs(repo, name, email, subject string, files map[string]string) {
	f.t.Helper()
	f.seed(repo)
	clone := filepath.Join(f.t.TempDir(), "other")
	f.git(f.t.Context(), "", "clone", "-q", f.repoDir(f.appID, repo), clone)
	for file, body := range files {
		path := filepath.Join(clone, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	f.git(f.t.Context(), clone, "add", "-A")
	f.git(f.t.Context(), clone, "-c", "user.name="+name, "-c", "user.email="+email, "commit", "-qm", subject)
	if out, err := f.lab.combined(f.t.Context(), "", append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "FAKE_HQ_AS_HQ=1"),
		"git", "-C", clone, "push", "-q", "origin", "main"); err != nil {
		f.t.Fatalf("land on main: %v\n%s", err, out)
	}
}

// ledger is every change zcp keeps for the lab's Mate, as on disk.
func (l *hqLab) ledger() []workflow.HQChange {
	l.t.Helper()
	changes, err := workflow.ListHQChanges(l.stateDir)
	if err != nil {
		l.t.Fatalf("the change ledger: %v", err)
	}
	return changes
}

// kept is the ledger's change number of appdev, nil for none.
func (l *hqLab) kept(number int) *workflow.HQChange {
	l.t.Helper()
	c, found, err := workflow.ReadHQChange(l.stateDir, labApp, number)
	if err != nil {
		l.t.Fatalf("change #%d in the ledger: %v", number, err)
	}
	if !found {
		return nil
	}
	return &c
}

// record keeps change number of appdev on branch in the ledger, as an
// open-change leaves it.
func (l *hqLab) record(number int, branch string) {
	l.t.Helper()
	if err := workflow.RecordHQChange(l.stateDir, workflow.HQChange{AppID: labApp, Repos: []string{"appdev"}, Number: number, Branch: branch, Source: workflow.HQChangeFromOpen}); err != nil {
		l.t.Fatal(err)
	}
}

// forget drops change number of appdev from the ledger, as a record never
// written leaves it.
func (l *hqLab) forget(number int) {
	l.t.Helper()
	if _, err := workflow.ForgetHQChange(l.stateDir, labApp, number); err != nil {
		l.t.Fatal(err)
	}
}

// openRecorded opens the pair's work as the Mate's change (openChange) and
// keeps it in the ledger on the branch HQ bound it to.
func (l *hqLab) openRecorded() {
	l.t.Helper()
	c := l.openChange()
	l.record(c.Number, strings.TrimPrefix(c.Branch, "refs/heads/"))
}
