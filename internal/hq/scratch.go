package hq

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/zeropsio/zcp/internal/platform"
)

// Git on this container against HQ, for what zcp writes to HQ itself rather
// than through a pair's checkout — the group's recipe: a bare repository in
// a temporary directory, fetched from and pushed to by URL. The Mate
// credential reaches git through its environment only, as an Authorization
// header scoped to HQ's address — never in argv, a URL or a file.

// Scratch is a bare repository holding what it fetched of one repository of
// HQ.
type Scratch struct {
	dir string
	url string
	env []string

	// files holds what File read at an object id: what an id names never
	// changes, and one pass reads the same tier file at the same commit from
	// each of its checks (two git processes a read).
	mu    sync.Mutex
	files map[[2]string]scratchFile
}

type scratchFile struct {
	body  string
	found bool
}

// isObjectID is rev written as a full object id, which names one object for good.
func isObjectID(rev string) bool {
	if len(rev) != 40 && len(rev) != 64 {
		return false
	}
	for _, c := range rev {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// CommitSpec is a commit a scratch makes: its tree, its parents in order,
// its message and whose it is.
type CommitSpec struct {
	Tree        string
	Parents     []string
	Message     string
	Name, Email string
}

// gitEnv is the environment of git against this HQ: project authorization
// for HQ's address alone, no prompt, and no inherited tracing that could
// print the authorization header or its environment value.
func (c Client) gitEnv() []string {
	header := "Authorization: " + c.authorization()
	env := make([]string, 0, len(os.Environ())+4)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "GIT_TRACE") || name == "GIT_CURL_VERBOSE" {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http."+c.Address()+"/.extraHeader",
		"GIT_CONFIG_VALUE_0="+header,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_HTTP_LOW_SPEED_LIMIT=1",
		"GIT_HTTP_LOW_SPEED_TIME="+strconv.Itoa(GitStallSeconds),
	)
}

// GitStallSeconds bounds every git zcp runs against HQ: a transfer under
// 1 byte/s for this long ends ("Operation too slow"), so a dead connection
// never holds its caller. The rate is curl's lowest on purpose: while it
// counts a large repository's objects, upload-pack sends nothing but 5-byte
// keepalives, and any higher rate cuts a working answer. Curl reads the rate
// over its last 5 s, so keepalives keep the answer alive only when they come
// at least every 2 s; git's default of every 5 s reads as 0 bytes/s.
const GitStallSeconds = 30

// OpenScratch is an empty scratch repository for the repository repo of the
// application appID. Close removes it.
func (c Client) OpenScratch(ctx context.Context, appID, repo string) (*Scratch, error) {
	repoURL, err := c.RepoURL(appID, repo)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "zcp-hq-")
	if err != nil {
		return nil, fmt.Errorf("scratch repository: %w", err)
	}
	s := &Scratch{dir: dir, url: repoURL, env: c.gitEnv()}
	if _, err := s.git(ctx, nil, "init", "--bare", "-q"); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Close removes the scratch repository.
func (s *Scratch) Close() { _ = os.RemoveAll(s.dir) }

// errNoSuchRef is git finding no branch of the name at HQ.
var errNoSuchRef = errors.New("no such branch")

// Fetch takes HQ's branch with its whole history into the scratch under the
// same name and answers its head; found is false when HQ has no such branch,
// its head then unborn. The infinite depth deepens a branch FetchTip took
// before (a plain fetch keeps git's shallow mark at the tip, so an ancestry
// read past it fails) and is git's own unshallow on a scratch that is not
// shallow, where --unshallow is refused.
func (s *Scratch) Fetch(ctx context.Context, branch string) (head string, found bool, err error) {
	ref := "refs/heads/" + branch
	if _, err := s.git(ctx, nil, "fetch", "-q", "--no-tags", "--depth=2147483647", s.url, "+"+ref+":"+ref); err != nil {
		if errors.Is(err, errNoSuchRef) {
			return "", false, nil
		}
		return "", false, err
	}
	head, err = s.git(ctx, nil, "rev-parse", "--verify", ref+"^{commit}")
	return head, err == nil, err
}

// RemoteHead is the commit HQ's branch is at, asked without fetching
// anything; found is false when HQ has no such branch.
func (s *Scratch) RemoteHead(ctx context.Context, branch string) (head string, found bool, err error) {
	out, err := s.git(ctx, nil, "ls-remote", s.url, "refs/heads/"+branch)
	if err != nil {
		return "", false, err
	}
	head, _, _ = strings.Cut(out, "\t")
	return head, head != "", nil
}

// FetchTip takes only the tip commit of HQ's branch into the scratch under
// the same name — its tree, none of its history — and answers its head;
// found is false when HQ has no such branch. Fetch's twin for a read of a
// file at the tip of a repository whose history is large.
func (s *Scratch) FetchTip(ctx context.Context, branch string) (head string, found bool, err error) {
	ref := "refs/heads/" + branch
	if _, err := s.git(ctx, nil, "fetch", "-q", "--no-tags", "--depth=1", s.url, "+"+ref+":"+ref); err != nil {
		if errors.Is(err, errNoSuchRef) {
			return "", false, nil
		}
		return "", false, err
	}
	head, err = s.git(ctx, nil, "rev-parse", "--verify", ref+"^{commit}")
	return head, err == nil, err
}

// FetchCommits takes only commits, named by their ids, into the scratch —
// each one's tree, none of its history — for a read of files at commits a
// build names rather than at a branch's tip.
func (s *Scratch) FetchCommits(ctx context.Context, commits ...string) error {
	_, err := s.git(ctx, nil, append([]string{"fetch", "-q", "--no-tags", "--depth=1", s.url}, commits...)...)
	return err
}

// Commit is one commit of a scratch's history as a reader of who wrote a
// file needs it: its author's address and its subject.
type Commit struct {
	AuthorEmail string
	Subject     string
}

// SquashAuthorEmail is the author address of Core's squash of a change of
// the Mate mateProjectID onto main (HQ changes.ts: every landing is a squash
// authored by the change's Mate): what tells, on main, which Mate's change
// wrote a commit.
func SquashAuthorEmail(mateProjectID string) string {
	return mateProjectID + "@mate.hq.invalid"
}

// History is every commit of rev's history that changed path, newest first;
// none for a path no commit touched.
func (s *Scratch) History(ctx context.Context, rev, path string) ([]Commit, error) {
	out, err := s.gitRaw(ctx, s.env, nil, "log", "--format=%ae%x00%s%x00", rev, "--", path)
	if err != nil {
		return nil, err
	}
	fields := strings.Split(strings.TrimSpace(out), "\x00")
	var commits []Commit
	for i := 0; i+1 < len(fields); i += 2 {
		commits = append(commits, Commit{AuthorEmail: strings.TrimSpace(fields[i]), Subject: strings.TrimSpace(fields[i+1])})
	}
	return commits, nil
}

// unborn is the rev of a branch HQ has no commit on yet: Fetch's head for a
// branch it did not find. Every read of it reads the empty tree.
const unborn = ""

// treeish is rev as git reads it: the empty tree for unborn.
func (s *Scratch) treeish(ctx context.Context, rev string) (string, error) {
	if rev != unborn {
		return rev, nil
	}
	return s.git(ctx, strings.NewReader(""), "hash-object", "-w", "-t", "tree", "--stdin")
}

// Paths are the files rev holds, relative to its root.
func (s *Scratch) Paths(ctx context.Context, rev string) ([]string, error) {
	rev, err := s.treeish(ctx, rev)
	if err != nil {
		return nil, err
	}
	out, err := s.git(ctx, nil, "ls-tree", "-r", "--name-only", "-z", rev)
	if err != nil {
		return nil, err
	}
	var paths []string
	for path := range strings.SplitSeq(out, "\x00") {
		if path != "" {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// File is path as rev holds it, byte for byte; found is false when rev holds
// no such file.
func (s *Scratch) File(ctx context.Context, rev, path string) (body string, found bool, err error) {
	if rev, err = s.treeish(ctx, rev); err != nil {
		return "", false, err
	}
	key := [2]string{rev, path}
	if isObjectID(rev) {
		s.mu.Lock()
		held, ok := s.files[key]
		s.mu.Unlock()
		if ok {
			return held.body, held.found, nil
		}
	}
	entry, err := s.git(ctx, nil, "ls-tree", "-z", rev, "--", path)
	if err != nil {
		return "", false, err
	}
	if entry != "" {
		if body, err = s.gitRaw(ctx, s.env, nil, "cat-file", "blob", rev+":"+path); err != nil {
			return "", false, err
		}
	}
	if isObjectID(rev) {
		s.mu.Lock()
		if s.files == nil {
			s.files = map[[2]string]scratchFile{}
		}
		s.files[key] = scratchFile{body: body, found: entry != ""}
		s.mu.Unlock()
	}
	return body, entry != "", nil
}

// Tree is rev's tree.
func (s *Scratch) Tree(ctx context.Context, rev string) (string, error) {
	rev, err := s.treeish(ctx, rev)
	if err != nil {
		return "", err
	}
	return s.git(ctx, nil, "rev-parse", "--verify", rev+"^{tree}")
}

// TreeWith is base's tree with files, path to body, written over it.
func (s *Scratch) TreeWith(ctx context.Context, base string, files map[string]string) (string, error) {
	base, err := s.treeish(ctx, base)
	if err != nil {
		return "", err
	}
	index := filepath.Join(s.dir, "scratch-index")
	defer os.Remove(index)
	withIndex := append(append([]string(nil), s.env...), "GIT_INDEX_FILE="+index)
	if _, err := s.gitEnv(ctx, withIndex, nil, "read-tree", base); err != nil {
		return "", err
	}
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		blob, err := s.git(ctx, strings.NewReader(files[path]), "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		if _, err := s.gitEnv(ctx, withIndex, nil, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+path); err != nil {
			return "", err
		}
	}
	return s.gitEnv(ctx, withIndex, nil, "write-tree")
}

// IsAncestor reports whether ancestor is rev or one of its ancestors.
func (s *Scratch) IsAncestor(ctx context.Context, ancestor, rev string) (bool, error) {
	_, err := s.git(ctx, nil, "merge-base", "--is-ancestor", ancestor, rev)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return false, nil
	}
	return false, err
}

// MergeBase is the best common ancestor of a and b: "" when either is unborn
// or their histories share no commit.
func (s *Scratch) MergeBase(ctx context.Context, a, b string) (string, error) {
	if a == unborn || b == unborn {
		return unborn, nil
	}
	base, err := s.git(ctx, nil, "merge-base", a, b)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return unborn, nil
	}
	return base, err
}

// Commit makes the commit spec describes and answers it.
func (s *Scratch) Commit(ctx context.Context, spec CommitSpec) (string, error) {
	args := make([]string, 0, 8+2*len(spec.Parents))
	args = append(args, "-c", "user.name="+spec.Name, "-c", "user.email="+spec.Email, "commit-tree", spec.Tree)
	for _, parent := range spec.Parents {
		args = append(args, "-p", parent)
	}
	args = append(args, "-F", "-")
	return s.git(ctx, strings.NewReader(spec.Message), args...)
}

// Push sends commit to HQ as branch, from the scratch's whole history: HQ's
// git box refuses a sender whose history stops at a tip FetchTip took
// ("shallow update not allowed"), so a shallow scratch first deepens every
// branch it holds. git's own words come back on a refusal: HQ's ref rules, a
// branch moved on by another push.
func (s *Scratch) Push(ctx context.Context, commit, branch string) error {
	if err := s.deepen(ctx); err != nil {
		return err
	}
	_, err := s.git(ctx, nil, "push", "-q", s.url, commit+":refs/heads/"+branch)
	return err
}

// deepen gives a shallow scratch the whole history of every branch it holds,
// as Fetch does for one; a scratch that is not shallow is left as it is.
func (s *Scratch) deepen(ctx context.Context) error {
	shallow, err := s.git(ctx, nil, "rev-parse", "--is-shallow-repository")
	if err != nil || shallow != "true" {
		return err
	}
	refs, err := s.git(ctx, nil, "for-each-ref", "--format=%(refname)", "refs/heads/")
	if err != nil {
		return err
	}
	args := []string{"fetch", "-q", "--no-tags", "--depth=2147483647", s.url}
	for ref := range strings.SplitSeq(refs, "\n") {
		if ref != "" {
			args = append(args, "+"+ref+":"+ref)
		}
	}
	_, err = s.git(ctx, nil, args...)
	return err
}

func (s *Scratch) git(ctx context.Context, stdin *strings.Reader, args ...string) (string, error) {
	return s.gitEnv(ctx, s.env, stdin, args...)
}

func (s *Scratch) gitEnv(ctx context.Context, env []string, stdin *strings.Reader, args ...string) (string, error) {
	out, err := s.gitRaw(ctx, env, stdin, args...)
	return strings.TrimSpace(out), err
}

// gitRaw is gitEnv answering git's output as it wrote it.
func (s *Scratch) gitRaw(ctx context.Context, env []string, stdin *strings.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = s.dir
	cmd.Env = env
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		said := strings.TrimSpace(stderr.String())
		if strings.Contains(said, "couldn't find remote ref") {
			return "", errNoSuchRef
		}
		return "", &gitError{args: args[0], said: said, err: err}
	}
	return stdout.String(), nil
}

// gitError is git refusing or failing, in its own words.
type gitError struct {
	args string
	said string
	err  error
}

func (e *gitError) Error() string {
	if e.said == "" {
		return fmt.Sprintf("git %s: %v", e.args, e.err)
	}
	return fmt.Sprintf("git %s: %s", e.args, e.said)
}

func (e *gitError) Unwrap() error { return e.err }

// gitUnreachableWords are what git says when HQ did not answer it: no host,
// no connection, a cut or stalled transfer (gitLowSpeed), an HTTP 5xx or 429.
var gitUnreachableWords = []string{
	"Could not resolve host", "Connection refused", "Connection timed out", "Operation timed out",
	"Failed to connect", "Recv failure", "transfer closed", "RPC failed", "Empty reply",
	"Operation too slow", "Connection reset",
}

// gitHTTPStatus finds the status git names in "The requested URL returned
// error: <status>"; 0 when it names none.
func gitHTTPStatus(said string) int {
	_, rest, found := strings.Cut(said, "returned error: ")
	if !found {
		return 0
	}
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	status, _ := strconv.Atoi(rest[:end])
	return status
}

// Class is git's failure as an error class: HQ not answering is
// unreachable, HQ's 4xx refused, anything else git failing.
func (e *gitError) Class() platform.ErrorClass {
	switch status := gitHTTPStatus(e.said); {
	case status >= 500 || status == http.StatusTooManyRequests:
		return platform.ClassUnreachable
	case status >= 400:
		return platform.ClassRefused
	}
	for _, words := range gitUnreachableWords {
		if strings.Contains(e.said, words) {
			return platform.ClassUnreachable
		}
	}
	return platform.ClassFailed
}
