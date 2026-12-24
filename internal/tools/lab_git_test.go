package tools

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The lab's git, recorded once. Every process the lab starts — the fake HQ's
// own git, the dev checkout's shell, the test's git, zcp's scratch git — and
// every answer git's http-backend gives the fake HQ comes from a recording
// of a real run, in testdata/labgit/<test>.json.gz: a case asserts zcp's own
// logic against the git answers it needs, and T1 starts no git. The fake HQ's
// own logic stays live: the git requests a recorded process made are sent to
// it again, so its authentication, ref rules, injected failures and hooks
// meet them as they met git.
//
// ZCP_LAB_GIT=record runs real git and writes the recordings of the cases it
// runs; ZCP_LAB_GIT=live runs real git and writes nothing — the seam check
// that zcp's cases still hold against real git, run outside CI, zcp's own
// scratch git as the process it is in production. Unset, or replay as T1 sets
// it, a case replays its recording and one with none fails: run live, it would
// pass where nobody sees that its recording is missing. A command the
// recording does not hold fails the case naming it: re-record.

const labGitEnv = "ZCP_LAB_GIT"

type labGitMode int

const (
	labGitLive labGitMode = iota
	labGitRecord
	labGitReplay
)

// labCallHeader names the recorded process a git request to the fake HQ came
// from: each process's own global configuration sends it.
const labCallHeader = "X-Lab-Call"

// labDate is every commit's date in a recorded run, so a recording made
// again holds the same commits.
const labDate = "2026-10-02T09:00:00Z"

type labRecording struct {
	// Origins are the addresses the case's fake HQs served at when
	// recorded: what a replayed case names them by, whatever port it serves
	// on, so what zcp writes about HQ (a recipe's buildFromGit) is the same.
	Origins []string       `json:"origins"`
	Procs   []*labProc     `json:"procs"`
	Backend []*labExchange `json:"backend"`
}

// labProc is one process and its answer.
type labProc struct {
	Key  string `json:"key"`
	Out  []byte `json:"out,omitempty"`
	Err  []byte `json:"err,omitempty"`
	Exit int    `json:"exit"`
	// Talk is a relayed session's exchange in order: what it wrote on its
	// stdout ("out") and stderr ("err") and what it read from stdin ("in").
	Talk []labTalk `json:"talk,omitempty"`
	// Calls are the git requests the process made to the fake HQ, in order.
	Calls []*labCall `json:"calls,omitempty"`
	// Of is the repository the process's scratch was fetched from, as its URL
	// says it: scratches read side by side ask the same of git, each of its own.
	Of string `json:"of,omitempty"`
	id int
}

type labTalk struct {
	Dir  string `json:"dir"`
	Data []byte `json:"data"`
}

// labCall is a git request a process sent the fake HQ and the status it got.
type labCall struct {
	Method string              `json:"method"`
	URL    string              `json:"url"`
	Header map[string][]string `json:"header"`
	Body   []byte              `json:"body,omitempty"`
	Status int                 `json:"status"`
}

// labExchange is one answer of git's http-backend.
type labExchange struct {
	Key    string              `json:"key"`
	Status int                 `json:"status"`
	Header map[string][]string `json:"header"`
	Body   []byte              `json:"body,omitempty"`
}

// labGit is one case's git: recording, replaying or live.
type labGit struct {
	t    *testing.T
	mode labGitMode
	path string
	// srvs are the case's fake HQs, serving, each at its origin and reached
	// by its client.
	srvs    []*httptest.Server
	origins []string
	clients []*http.Client
	// seen is what each directory a process ran in held after it, by
	// file: what changed since is what the case wrote there itself.
	seen map[string]map[string]labFileStamp

	mu      sync.Mutex
	rec     labRecording
	procs   map[string][]*labProc
	backend map[string][]*labExchange
	live    map[int]*labProc
	// scratches is the repository each scratch was fetched from.
	scratches map[string]string
	// paths are the real paths behind each normalised one this run met.
	paths map[string]string
	homes string
}

var labTempDir = regexp.MustCompile(regexp.QuoteMeta(strings.TrimSuffix(os.TempDir(), "/")) + `/([^/\s'"]+?)\d+/(\d{3})`)

var labScratchDir = regexp.MustCompile(`zcp-hq-\d+`)

var labBlobsDir = regexp.MustCompile(`blobs-\d+`)

// labDeployDir is a deploy source's scratch, named by zcp's pid.
var labDeployDir = regexp.MustCompile(`zcp-deploy-\d+-\d+`)

// labLocalScratches name the scratch directories zcp makes under this
// machine's temporary directory, which a recording names as @TMP@: only
// those, so a remote path such as the relay's /tmp/zcp-relay- stays as it is.
var labLocalScratches = []string{"zcp-hq-", "zcp-deploy-"}

var labNonce = regexp.MustCompile(`ZCPCRED-([0-9a-f]{16}) `)

func newLabGit(t *testing.T) *labGit {
	t.Helper()
	g := &labGit{t: t, path: filepath.Join("testdata", "labgit", labGitFile(t.Name())), procs: map[string][]*labProc{},
		backend: map[string][]*labExchange{}, live: map[int]*labProc{}, paths: map[string]string{},
		seen: map[string]map[string]labFileStamp{}, scratches: map[string]string{}}
	switch os.Getenv(labGitEnv) {
	case "record":
		g.mode = labGitRecord
	case "live":
		g.mode = labGitLive
	case "", "replay":
		// a case without its recording fails, never runs git
		g.mode = labGitReplay
	default:
		t.Fatalf("%s=%q: record, live, replay or unset", labGitEnv, os.Getenv(labGitEnv))
	}
	switch g.mode {
	case labGitReplay:
		g.load()
		t.Cleanup(g.unused)
	case labGitRecord:
		// not t.TempDir: the case's own temporary directories keep the
		// numbers they have in a replayed run.
		homes, err := os.MkdirTemp("", "zcp-lab-homes-") //nolint:usetesting // a t.TempDir would shift the case's own directory numbers
		if err != nil {
			t.Fatal(err)
		}
		g.homes = homes
		t.Cleanup(func() { _ = os.RemoveAll(homes) })
		t.Cleanup(g.save)
	case labGitLive:
	}
	return g
}

// labGitFile is the recording file of the case named name.
func labGitFile(name string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, name) + ".json.gz"
}

func (g *labGit) replaying() bool { return g.mode == labGitReplay }

func (g *labGit) load() {
	g.t.Helper()
	raw, err := os.ReadFile(g.path)
	if err != nil {
		g.t.Fatalf("lab git recording: %v (record it with %s=record go test ./internal/tools -run '^%s$')", err, labGitEnv, g.t.Name())
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		g.t.Fatalf("lab git recording %s: %v", g.path, err)
	}
	if err := json.NewDecoder(zr).Decode(&g.rec); err != nil {
		g.t.Fatalf("lab git recording %s: %v", g.path, err)
	}
	for _, p := range g.rec.Procs {
		g.procs[p.Key] = append(g.procs[p.Key], p)
	}
	for _, e := range g.rec.Backend {
		g.backend[e.Key] = append(g.backend[e.Key], e)
	}
}

func (g *labGit) save() {
	if g.t.Failed() || g.t.Skipped() {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err == nil {
		enc := json.NewEncoder(zw)
		enc.SetIndent("", " ")
		err = enc.Encode(g.rec)
	}
	if err == nil {
		err = zw.Close()
	}
	if err == nil {
		err = os.MkdirAll(filepath.Dir(g.path), 0o755)
	}
	if err == nil {
		err = os.WriteFile(g.path, buf.Bytes(), 0o600)
	}
	if err != nil {
		g.t.Errorf("write lab git recording %s: %v", g.path, err)
	}
}

// unused fails a replayed case that left recorded answers unasked: the case
// no longer does what was recorded.
func (g *labGit) unused() {
	g.mu.Lock()
	defer g.mu.Unlock()
	var left []string
	for key, ps := range g.procs {
		if len(ps) > 0 {
			left = append(left, fmt.Sprintf("%d× %s", len(ps), labShow(key)))
		}
	}
	for key, es := range g.backend {
		if len(es) > 0 {
			left = append(left, fmt.Sprintf("%d× backend %s", len(es), labShow(key)))
		}
	}
	if len(left) > 0 {
		slices.Sort(left)
		g.t.Errorf("lab git: %d recorded answers never asked (re-record with %s=record):\n%s", len(left), labGitEnv, strings.Join(left, "\n"))
	}
}

func labShow(key string) string {
	if len(key) > 600 {
		key = key[:600] + "…"
	}
	return strings.ReplaceAll(key, "\x1f", " ")
}

// norm is s with what differs between runs replaced: temporary
// directories, scratch repositories, the fake HQ's address and a relayed
// session's nonce.
func (g *labGit) norm(s string, nonce string) string {
	if nonce != "" {
		s = strings.ReplaceAll(s, nonce, "@NONCE@")
	}
	for i, origin := range g.servers() {
		s = strings.ReplaceAll(s, origin, fmt.Sprintf("@HQ%d@", i))
		s = strings.ReplaceAll(s, strings.TrimPrefix(origin, "https://"), fmt.Sprintf("@HQHOST%d@", i))
	}
	s = strings.ReplaceAll(s, "/private"+strings.TrimSuffix(os.TempDir(), "/")+"/", strings.TrimSuffix(os.TempDir(), "/")+"/")
	s = labTempDir.ReplaceAllStringFunc(s, func(found string) string {
		m := labTempDir.FindStringSubmatch(found)
		n := "@T@/" + m[1] + "/" + m[2]
		g.mu.Lock()
		g.paths[n] = found
		g.mu.Unlock()
		return n
	})
	for _, local := range labLocalScratches {
		s = strings.ReplaceAll(s, strings.TrimSuffix(os.TempDir(), "/")+"/"+local, "@TMP@/"+local)
	}
	s = labScratchDir.ReplaceAllString(s, "zcp-hq-@")
	s = labDeployDir.ReplaceAllString(s, "zcp-deploy-@")
	return labBlobsDir.ReplaceAllString(s, "blobs-@")
}

// servers are the origins of the case's fake HQs.
func (g *labGit) servers() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.origins)
}

// serving adds a fake HQ of the case and answers the origin it is named by
// and the client that reaches it there: its own address, or replayed, the
// address it was recorded at.
func (g *labGit) serving(srv *httptest.Server) (string, *http.Client) {
	g.mu.Lock()
	defer g.mu.Unlock()
	origin := srv.URL
	if g.mode == labGitReplay && len(g.srvs) < len(g.rec.Origins) {
		origin = g.rec.Origins[len(g.srvs)]
	}
	if g.mode == labGitRecord {
		g.rec.Origins = append(g.rec.Origins, origin)
	}
	client := srv.Client()
	if origin != srv.URL {
		transport := client.Transport.(*http.Transport).Clone()
		addr := srv.Listener.Addr().String()
		transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		client = &http.Client{Transport: transport}
	}
	g.srvs, g.origins, g.clients = append(g.srvs, srv), append(g.origins, origin), append(g.clients, client)
	return origin, client
}

func (g *labGit) normBytes(b []byte, nonce string) []byte { return []byte(g.norm(string(b), nonce)) }

// denorm is norm undone for this run.
func (g *labGit) denorm(b []byte, nonce string) []byte {
	s := string(b)
	if nonce != "" {
		s = strings.ReplaceAll(s, "@NONCE@", nonce)
	}
	for i, origin := range g.servers() {
		s = strings.ReplaceAll(s, fmt.Sprintf("@HQHOST%d@", i), strings.TrimPrefix(origin, "https://"))
		s = strings.ReplaceAll(s, fmt.Sprintf("@HQ%d@", i), origin)
	}
	if strings.Contains(s, "@T@/") {
		g.mu.Lock()
		for n, real := range g.paths {
			s = strings.ReplaceAll(s, n, real)
		}
		g.mu.Unlock()
	}
	for _, local := range labLocalScratches {
		s = strings.ReplaceAll(s, "@TMP@/"+local, strings.TrimSuffix(os.TempDir(), "/")+"/"+local)
	}
	return []byte(s)
}

// labKeyEnv are the environment entries a process's answer may depend on.
// What the process inherited from the test binary's own environment is
// left out: the same in every run of the package, and a shell's GIT_* never
// reaches a recording's key.
func labKeyEnv(env []string) []string {
	inherited := map[string]bool{}
	for _, e := range os.Environ() {
		inherited[e] = true
	}
	var kept []string
	for _, e := range env {
		name, _, _ := strings.Cut(e, "=")
		switch {
		case inherited[e]:
		case name == "GIT_CONFIG_GLOBAL" || name == "GIT_SSL_CAINFO" || name == "GIT_CONFIG_SYSTEM" || strings.HasSuffix(name, "_DATE"):
		case strings.HasPrefix(name, "GIT_") || strings.HasPrefix(name, "FAKE_HQ_"):
			kept = append(kept, e)
		}
	}
	slices.Sort(kept)
	return slices.Compact(kept)
}

func (g *labGit) key(kind, dir string, argv, env []string, stdin []byte, nonce string) string {
	sum := sha256.Sum256(g.normBytes(stdin, nonce))
	return g.norm(strings.Join([]string{kind, dir, strings.Join(argv, "\x1f"), strings.Join(labKeyEnv(env), "\x1f"), hex.EncodeToString(sum[:8]),
		g.written(labDirs(dir, argv))}, "\x1e"), nonce)
}

// labFileStamp is a file as a directory listing shows it, and its content's
// digest when the listing could not tell a later write of the same size
// from it: one within labRacy of the listing carries the same mtime on a
// filesystem whose clock ticks coarser than the case writes (git's racy
// index).
type labFileStamp struct {
	size int64
	mod  time.Time
	sum  string
}

// labRacy is how close to a listing a file's mtime leaves its content unsure.
const labRacy = 2 * time.Second

// labSum is a file's content digest, "" when it cannot be read.
func labSum(path string) string {
	body, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// labDirs are the directories a process works in: its own, and those its
// argv names.
func labDirs(dir string, argv []string) []string {
	dirs := []string{dir}
	for _, arg := range argv {
		if filepath.IsAbs(arg) && !strings.ContainsAny(arg, " \n") {
			dirs = append(dirs, arg)
		}
	}
	return dirs
}

// gitInternal are the entries of a git directory that git itself keeps.
var gitInternal = map[string]bool{"objects": true, "refs": true, "logs": true, "hooks": true, "info": true, "worktrees": true,
	"HEAD": true, "config": true, "description": true, "packed-refs": true, "FETCH_HEAD": true, "ORIG_HEAD": true, "shallow": true,
	"index": true, "COMMIT_EDITMSG": true, "lfs": true, "modules": true, "MERGE_HEAD": true, "AUTO_MERGE": true}

// listing is what dir holds outside git's own files.
func labListing(dir string) map[string]labFileStamp {
	files := map[string]labFileStamp{}
	if dir == "" {
		return files
	}
	var walk func(string, int)
	walk = func(d string, depth int) {
		entries, err := os.ReadDir(d)
		if err != nil || depth > 6 {
			return
		}
		_, objErr := os.Stat(filepath.Join(d, "objects"))
		_, headErr := os.Stat(filepath.Join(d, "HEAD"))
		bare := strings.HasSuffix(d, ".git") || objErr == nil && headErr == nil
		for _, e := range entries {
			name := e.Name()
			if name == ".git" || (bare && (gitInternal[name] || strings.HasSuffix(name, ".lock"))) {
				continue
			}
			path := filepath.Join(d, name)
			if e.IsDir() {
				walk(path, depth+1)
				continue
			}
			if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
				files[path] = labFileStamp{size: info.Size(), mod: info.ModTime()}
			}
		}
	}
	walk(dir, 0)
	return files
}

// seenIn is what dir held after a process last ran there, or in the directory
// beside it that was renamed to dir since.
func (g *labGit) seenIn(dir string) map[string]labFileStamp {
	g.mu.Lock()
	defer g.mu.Unlock()
	if seen, ok := g.seen[dir]; ok {
		return seen
	}
	for was, seen := range g.seen {
		if _, err := os.Stat(was); !errors.Is(err, fs.ErrNotExist) || !strings.HasPrefix(dir, was+".") {
			continue
		}
		moved := map[string]labFileStamp{}
		for path, stamp := range seen {
			moved[dir+strings.TrimPrefix(path, was)] = stamp
		}
		return moved
	}
	return nil
}

// written names, with their content's digest, the files the case wrote
// in dirs since a process last ran there: git's answer may depend on them,
// and git's own files are no part of a replayed run.
func (g *labGit) written(dirs []string) string {
	var out []string
	for _, dir := range dirs {
		seen := g.seenIn(dir)
		for path, stamp := range labListing(dir) {
			if was, ok := seen[path]; ok && was.size == stamp.size && was.mod.Equal(stamp.mod) &&
				(was.sum == "" || was.sum == labSum(path)) {
				continue
			}
			body, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			sum := sha256.Sum256(g.normBytes(body, ""))
			out = append(out, path+"="+hex.EncodeToString(sum[:8]))
		}
	}
	slices.Sort(out)
	return strings.Join(slices.Compact(out), "\x1f")
}

// scratchOf is the repository of HQ the scratch at dir was fetched from, ""
// before its first request to HQ and for a directory that is no scratch.
func (g *labGit) scratchOf(dir string, argv []string) string {
	if !labScratchDir.MatchString(dir) {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, arg := range argv {
		for _, origin := range g.origins {
			if repo, ok := strings.CutPrefix(arg, origin); ok {
				g.scratches[dir] = repo
			}
		}
	}
	return g.scratches[dir]
}

// ran keeps what dirs hold after a process.
func (g *labGit) ran(dirs []string) {
	for _, dir := range dirs {
		listing := labListing(dir)
		racy := time.Now().Add(-labRacy)
		for path, stamp := range listing {
			if !stamp.mod.Before(racy) {
				stamp.sum = labSum(path)
				listing[path] = stamp
			}
		}
		g.mu.Lock()
		g.seen[dir] = listing
		g.mu.Unlock()
	}
}

// labExitError is a recorded process's non-zero exit.
type labExitError struct{ code int }

func (e *labExitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

// ExitCode is the status the process exited with.
func (e *labExitError) ExitCode() int { return e.code }

// labRun is one process the lab starts.
type labRun struct {
	kind string
	dir  string
	argv []string
	env  []string
	// stdin is the process's whole input; stdio, when set, replaces it with
	// a relayed session's streams.
	stdin    []byte
	combined bool
	stdio    *labStdio
}

type labStdio struct {
	in       io.Reader
	out, err io.Writer
}

// run answers r from the recording, or runs it and records it.
func (g *labGit) run(ctx context.Context, r labRun) (stdout, stderr []byte, err error) {
	g.t.Helper()
	nonce := ""
	if m := labNonce.FindStringSubmatch(strings.Join(r.argv, " ")); m != nil {
		nonce = m[1]
	}
	key := g.key(r.kind, r.dir, r.argv, r.env, r.stdin, nonce)
	of := g.scratchOf(r.dir, r.argv)
	defer g.ran(labDirs(r.dir, r.argv))
	if g.mode == labGitReplay {
		return g.replay(ctx, key, of, r, nonce)
	}
	p := &labProc{Key: key, Of: of}
	env := r.env
	if g.mode == labGitRecord {
		g.mu.Lock()
		p.id = len(g.rec.Procs) + 1
		g.rec.Procs = append(g.rec.Procs, p)
		g.live[p.id] = p
		g.mu.Unlock()
		env = g.recordEnv(p.id, env)
	}
	cmd := exec.CommandContext(ctx, r.argv[0], r.argv[1:]...) //nolint:gosec // G204: the lab's own processes, in temp checkouts
	cmd.Dir, cmd.Env = r.dir, env
	var out, errOut bytes.Buffer
	var talk *labTalker
	switch {
	case r.stdio != nil:
		talk = &labTalker{g: g, nonce: nonce}
		cmd.Stdin = talk.reader(r.stdio.in)
		cmd.Stdout, cmd.Stderr = talk.writer("out", r.stdio.out), talk.writer("err", r.stdio.err)
	case r.combined:
		cmd.Stdout, cmd.Stderr = &out, &out
	default:
		cmd.Stdout, cmd.Stderr = &out, &errOut
	}
	if r.stdin != nil && r.stdio == nil {
		cmd.Stdin = bytes.NewReader(r.stdin)
	}
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		p.Exit = exit.ExitCode()
	default:
		g.t.Errorf("lab git: %s: %v", labShow(key), err)
		p.Exit = -1
	}
	if g.mode == labGitRecord {
		pOut, pErr := g.normBytes(out.Bytes(), nonce), g.normBytes(errOut.Bytes(), nonce)
		g.mu.Lock()
		p.Out, p.Err = pOut, pErr
		if talk != nil {
			p.Talk = talk.talk
		}
		delete(g.live, p.id)
		g.mu.Unlock()
	}
	return out.Bytes(), errOut.Bytes(), err
}

// recordEnv is env with a home of the process's own whose configuration
// names it on every request to the fake HQ.
// globalConfig is the git config file at path, none when path is "".
func (g *labGit) globalConfig(path string) []byte {
	if path == "" {
		return nil
	}
	config, _ := os.ReadFile(path)
	return config
}

func (g *labGit) recordEnv(id int, env []string) []string {
	g.t.Helper()
	global := ""
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "GIT_CONFIG_GLOBAL="); ok {
			global = v
		}
	}
	config := g.globalConfig(global)
	home := filepath.Join(g.homes, fmt.Sprint(id))
	if err := os.MkdirAll(home, 0o700); err != nil {
		g.t.Fatal(err)
	}
	config = append(config, fmt.Sprintf("\n[http]\n\textraHeader = %s: %d\n", labCallHeader, id)...)
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), config, 0o600); err != nil {
		g.t.Fatal(err)
	}
	return append(slices.Clone(env), "HOME="+home, "GIT_CONFIG_GLOBAL="+filepath.Join(home, ".gitconfig"),
		"GIT_AUTHOR_DATE="+labDate, "GIT_COMMITTER_DATE="+labDate)
}

func (g *labGit) replay(ctx context.Context, key, of string, r labRun, nonce string) (stdout, stderr []byte, err error) {
	g.mu.Lock()
	queue := g.procs[key]
	var p *labProc
	if i := slices.IndexFunc(queue, func(p *labProc) bool { return p.Of == "" || p.Of == of }); i >= 0 {
		p, g.procs[key] = queue[i], slices.Delete(slices.Clone(queue), i, i+1)
	}
	g.mu.Unlock()
	if p == nil {
		g.t.Errorf("lab git: no recorded answer for %s (re-record with %s=record)", labShow(key), labGitEnv)
		return nil, []byte("lab git: no recorded answer\n"), &labExitError{code: 127}
	}
	for _, c := range p.Calls {
		g.resend(ctx, c)
	}
	if r.stdio != nil {
		if err := g.talkBack(ctx, p, r.stdio, nonce); err != nil {
			g.t.Errorf("lab git: %s: %v", labShow(key), err)
			return nil, nil, &labExitError{code: 1}
		}
	}
	out, errOut := g.denorm(p.Out, nonce), g.denorm(p.Err, nonce)
	if p.Exit != 0 {
		return out, errOut, &labExitError{code: p.Exit}
	}
	return out, errOut, nil
}

// resend sends the fake HQ a git request a recorded process made, and checks
// it answers as it answered git.
func (g *labGit) resend(ctx context.Context, c *labCall) {
	g.t.Helper()
	req, err := http.NewRequestWithContext(ctx, c.Method, string(g.denorm([]byte(c.URL), "")), bytes.NewReader(c.Body))
	if err != nil {
		g.t.Errorf("lab git: resend %s %s: %v", c.Method, c.URL, err)
		return
	}
	for name, values := range c.Header {
		for _, v := range values {
			req.Header.Add(name, string(g.denorm([]byte(v), "")))
		}
	}
	g.mu.Lock()
	client := g.clients[0]
	for i, origin := range g.origins {
		if strings.HasPrefix(req.URL.String(), origin+"/") {
			client = g.clients[i]
		}
	}
	g.mu.Unlock()
	resp, err := client.Do(req)
	if err != nil {
		g.t.Errorf("lab git: resend %s %s: %v", c.Method, c.URL, err)
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != c.Status {
		g.t.Errorf("lab git: the fake HQ answered %s %s %d where git got %d (re-record with %s=record)", c.Method, c.URL, resp.StatusCode, c.Status, labGitEnv)
	}
}

// talkBack plays a relayed session's recorded exchange to the caller's
// streams: what it wrote, and what it read checked against what zcp sends.
func (g *labGit) talkBack(ctx context.Context, p *labProc, stdio *labStdio, nonce string) error {
	for _, step := range p.Talk {
		data := g.denorm(step.Data, nonce)
		switch step.Dir {
		case "out":
			if _, err := stdio.out.Write(data); err != nil {
				return fmt.Errorf("write stdout: %w", err)
			}
		case "err":
			if _, err := stdio.err.Write(data); err != nil {
				return fmt.Errorf("write stderr: %w", err)
			}
		case "in":
			got := make([]byte, len(data))
			read := make(chan error, 1)
			go func() {
				_, err := io.ReadFull(stdio.in, got)
				read <- err
			}()
			select {
			case err := <-read:
				if err != nil {
					return fmt.Errorf("read stdin: %w", err)
				}
			case <-ctx.Done():
				return fmt.Errorf("read stdin: %w", ctx.Err())
			case <-time.After(10 * time.Second):
				return fmt.Errorf("zcp sent no %q", data)
			}
			if !bytes.Equal(got, data) {
				return fmt.Errorf("zcp sent %q where the recording read %q", got, data)
			}
		}
	}
	return nil
}

// labTalker records a relayed session's exchange in the order it happens.
type labTalker struct {
	g     *labGit
	nonce string
	mu    sync.Mutex
	talk  []labTalk
}

func (l *labTalker) add(dir string, b []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	data := l.g.normBytes(b, l.nonce)
	if n := len(l.talk); n > 0 && l.talk[n-1].Dir == dir {
		l.talk[n-1].Data = append(l.talk[n-1].Data, data...)
		return
	}
	l.talk = append(l.talk, labTalk{Dir: dir, Data: data})
}

type labTalkWriter struct {
	l   *labTalker
	dir string
	w   io.Writer
}

func (w labTalkWriter) Write(b []byte) (int, error) {
	w.l.add(w.dir, b)
	n, err := w.w.Write(b)
	if err != nil {
		return n, fmt.Errorf("relayed session %s: %w", w.dir, err)
	}
	return n, nil
}

type labTalkReader struct {
	l *labTalker
	r io.Reader
}

func (r labTalkReader) Read(b []byte) (int, error) {
	n, err := r.r.Read(b)
	if n > 0 {
		r.l.add("in", b[:n])
	}
	return n, err //nolint:wrapcheck // io.EOF passes through as it is
}

func (l *labTalker) writer(dir string, w io.Writer) io.Writer {
	return labTalkWriter{l: l, dir: dir, w: w}
}

func (l *labTalker) reader(r io.Reader) io.Reader {
	if r == nil {
		return nil
	}
	return labTalkReader{l: l, r: r}
}

// noteCall keeps a git request the fake HQ answered status as made by the
// recorded process its header names.
func (g *labGit) noteCall(srvIndex int, r *http.Request, body []byte, status int) {
	if g.mode != labGitRecord {
		return
	}
	id := r.Header.Get(labCallHeader)
	uri := g.norm(r.URL.RequestURI(), "")
	g.mu.Lock()
	defer g.mu.Unlock()
	var p *labProc
	var n int
	if _, err := fmt.Sscan(id, &n); err == nil {
		p = g.live[n]
	}
	if p == nil {
		// zcp's own request, made again by a replayed run.
		return
	}
	header := map[string][]string{}
	for name, values := range r.Header {
		switch http.CanonicalHeaderKey(name) {
		case labCallHeader, "User-Agent", "Content-Length", "Accept-Encoding":
		default:
			header[name] = values
		}
	}
	p.Calls = append(p.Calls, &labCall{Method: r.Method, URL: "@HQ" + fmt.Sprint(srvIndex) + "@" + uri, Header: header, Body: body, Status: status})
}

// backendKey names one request to git's http-backend.
func (g *labGit) backendKey(r *http.Request, body []byte, state string) string {
	sum := sha256.Sum256(body)
	return g.norm(strings.Join([]string{r.Method, r.Host, r.URL.RequestURI(), r.Header.Get("Git-Protocol"), r.Header.Get("Content-Type"),
		r.Header.Get("Content-Encoding"), hex.EncodeToString(sum[:8]), state}, "\x1f"), "")
}

// serveBackend is git's http-backend as the fake HQ serves it: recorded, or
// answered from the recording. state is what else its answer depends on:
// the ref rules the fake HQ wrote for its push hook.
func (g *labGit) serveBackend(liveBackend func() http.Handler, state func() string) http.Handler {
	if g.mode == labGitLive {
		return liveBackend()
	}
	var live http.Handler
	if g.mode == labGitRecord {
		live = liveBackend()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		key := g.backendKey(r, body, state())
		if g.mode == labGitReplay {
			g.mu.Lock()
			queue := g.backend[key]
			var e *labExchange
			if len(queue) > 0 {
				e, g.backend[key] = queue[0], queue[1:]
			}
			g.mu.Unlock()
			if e == nil {
				g.t.Errorf("lab git: no recorded backend answer for %s (re-record with %s=record)", labShow(key), labGitEnv)
				http.Error(w, "no recorded answer", http.StatusInternalServerError)
				return
			}
			maps.Copy(w.Header(), e.Header)
			w.WriteHeader(e.Status)
			_, _ = w.Write(e.Body)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := httptest.NewRecorder()
		live.ServeHTTP(rec, r)
		res := rec.Result()
		answer, _ := io.ReadAll(res.Body)
		g.mu.Lock()
		g.rec.Backend = append(g.rec.Backend, &labExchange{Key: key, Status: res.StatusCode, Header: res.Header, Body: answer})
		g.mu.Unlock()
		maps.Copy(w.Header(), res.Header)
		w.WriteHeader(res.StatusCode)
		_, _ = w.Write(answer)
	})
}

// labStatus is a response writer keeping the status it was answered with.
type labStatus struct {
	http.ResponseWriter
	status int
}

func (w *labStatus) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *labStatus) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	if err != nil {
		return n, fmt.Errorf("lab answer: %w", err)
	}
	return n, nil
}

func (w *labStatus) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// labDoer is the fake HQ's client as zcp holds it: HTTP to the fake, and
// zcp's scratch git answered by the lab (hq.ScratchGit).
type labDoer struct {
	*http.Client
	g *labGit
}

// RunGit runs zcp's scratch git through the lab.
func (d labDoer) RunGit(ctx context.Context, dir string, env []string, stdin io.Reader, args []string) (stdout, stderr []byte, err error) {
	var in []byte
	if stdin != nil {
		if in, err = io.ReadAll(stdin); err != nil {
			return nil, nil, fmt.Errorf("scratch git stdin: %w", err)
		}
	}
	return d.g.run(ctx, labRun{kind: "scratch", dir: dir, argv: append([]string{"git"}, args...), env: env, stdin: in})
}

// labGits are the cases' labs, one a case however many fake HQs it serves.
var labGits sync.Map

// labGitFor is t's lab.
func labGitFor(t *testing.T) *labGit {
	t.Helper()
	if g, ok := labGits.Load(t); ok {
		return g.(*labGit)
	}
	g := newLabGit(t)
	labGits.Store(t, g)
	t.Cleanup(func() { labGits.Delete(t) })
	return g
}

// index is srv's place among the case's fake HQs.
func (g *labGit) index(origin string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Index(g.origins, origin)
}

// output runs argv with the process's environment and answers its stdout.
func (g *labGit) output(ctx context.Context, argv ...string) ([]byte, error) {
	out, _, err := g.run(ctx, labRun{kind: "test", argv: argv, env: os.Environ()})
	return out, err
}

// combined runs argv in dir under env and answers what it wrote.
func (g *labGit) combined(ctx context.Context, dir string, env []string, argv ...string) ([]byte, error) {
	out, _, err := g.run(ctx, labRun{kind: "test", dir: dir, argv: argv, env: env, combined: true})
	return out, err
}
