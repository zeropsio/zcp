package hq

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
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
	// run runs its git: the client's Doer when that is a ScratchGit, else git
	// as a process.
	run ScratchGit

	// files holds what File read at an object id: what an id names never
	// changes, and one pass reads the same tier file at the same commit from
	// each of its checks (two git processes a read).
	mu    sync.Mutex
	files map[[2]string]scratchFile
	// trees holds the tree each commit Tree read names, and empty the empty
	// tree treeish wrote: what an id names never changes either.
	trees map[string]string
	empty string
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
	if run, ok := c.call.http.(ScratchGit); ok {
		s.run = run
	}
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
	return s.fetchRef(ctx, "refs/heads/"+branch, "--depth=2147483647")
}

// FetchVersion is FetchTip of the Accepted version a change starts on: HQ
// keeps its head in each repository that version holds, whichever Mate's it is
// and after its branch moved on or went.
func (s *Scratch) FetchVersion(ctx context.Context, version ChangeBase) (head string, found bool, err error) {
	return s.fetchRef(ctx, fmt.Sprintf("refs/changes/%d/versions/%d/head", version.Number, version.Version), "--depth=1")
}

func (s *Scratch) fetchRef(ctx context.Context, ref, depth string) (head string, found bool, err error) {
	if _, err := s.git(ctx, nil, "fetch", "-q", "--no-tags", depth, s.url, "+"+ref+":"+ref); err != nil {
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
	return s.fetchRef(ctx, "refs/heads/"+branch, "--depth=1")
}

// FetchAddress takes the whole history of ref (its HEAD for "") from
// address, a repository outside HQ, into the scratch and answers its head.
// The Mate's credential is scoped to HQ's address alone, so address is
// asked with none: only a repository anyone may read answers.
// A server serving the repository only at its path with .git, which the
// address as kept drops, is asked there too. An address that answers and
// holds no commit is ErrAddressEmpty.
func (s *Scratch) FetchAddress(ctx context.Context, address, ref string) (string, error) {
	var err error
	for _, at := range fetchAddresses(address) {
		if _, err = s.git(ctx, nil, "fetch", "-q", "--no-tags", at, cmp.Or(ref, "HEAD")); err == nil {
			return s.git(ctx, nil, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
		}
		if ref != "" {
			continue
		}
		if refs, lsErr := s.git(ctx, nil, "ls-remote", at); lsErr == nil && refs == "" {
			return "", ErrAddressEmpty
		}
	}
	return "", err
}

// fetchAddresses is where an address outside HQ is asked: as kept, then,
// for a server serving it only so, at its path with .git.
func fetchAddresses(address string) []string {
	if strings.HasSuffix(address, ".git") {
		return []string{address}
	}
	return []string{address, address + ".git"}
}

// ErrAddressEmpty is an address outside HQ that answers and holds no commit.
var ErrAddressEmpty = errors.New("the address holds no commit")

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

// BranchCommit is one commit of a branch: its name, its parents' and its whole
// message.
type BranchCommit struct {
	SHA     string
	Parents []string
	Message string
}

// CommitsSince is each commit of rev's history that main's does not hold,
// newest first; main is "" for a main with no history. Both are whole
// histories (Fetch).
func (s *Scratch) CommitsSince(ctx context.Context, main, rev string) ([]BranchCommit, error) {
	if main != "" {
		rev = main + ".." + rev
	}
	out, err := s.git(ctx, nil, "log", "-z", "--topo-order", "--format=%H %P%n%B", rev)
	if err != nil || out == "" {
		return nil, err
	}
	var commits []BranchCommit
	for entry := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		names, message, _ := strings.Cut(entry, "\n")
		sha, parents, _ := strings.Cut(names, " ")
		commits = append(commits, BranchCommit{SHA: sha, Parents: strings.Fields(parents), Message: message})
	}
	return commits, nil
}

// CameOrWent is each file a commit of rev's history that main's does not hold
// put in or took out; a merge's are those none of its parents gives it.
func (s *Scratch) CameOrWent(ctx context.Context, main, rev string) ([]string, error) {
	args := []string{"log", "-z", "--format=", "--name-only", "--no-renames", "-c", "--diff-filter=AD", rev}
	if main != unborn {
		args = append(args, "^"+main)
	}
	out, err := s.gitRaw(ctx, s.env, nil, args...)
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 || r == '\n' }), nil
}

// Line is a line of a file, without the space around it.
type Line struct{ File, Text string }

// Naming is which of words the files rev holds name as a whole word: each
// word's lines, a binary file's left out.
func (s *Scratch) Naming(ctx context.Context, rev string, words []string) (map[string]map[Line]bool, error) {
	naming := map[string]map[Line]bool{}
	err := s.grepped(ctx, rev, words, []string{"-w"}, nil, func(file, line string) {
		for _, word := range words {
			if !namesWord(line, word) {
				continue
			}
			if naming[word] == nil {
				naming[word] = map[Line]bool{}
			}
			naming[word][Line{file, strings.TrimSpace(line)}] = true
		}
	})
	return naming, err
}

// namesWord reports whether line holds word as git grep -w finds one: with no
// letter, digit or underscore beside it.
func namesWord(line, word string) bool {
	beside := func(b byte) bool {
		return b == '_' || '0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
	}
	for from := 0; ; {
		at := strings.Index(line[from:], word)
		if at < 0 || word == "" {
			return false
		}
		start, end := from+at, from+at+len(word)
		if (start == 0 || !beside(line[start-1])) && (end == len(line) || !beside(line[end])) {
			return true
		}
		from = start + 1
	}
}

// SetupFiles is the zerops.yaml files rev holds, at any depth, by path.
func (s *Scratch) SetupFiles(ctx context.Context, rev string) (map[string]string, error) {
	files := map[string]string{}
	err := s.grepped(ctx, rev, []string{""}, nil, []string{":(glob)**/zerops.yaml", ":(glob)**/zerops.yml"}, func(file, line string) {
		files[file] += line + "\n"
	})
	return files, err
}

// grepped gives found each match of texts in the files rev holds under paths,
// all when none is given, as flags say to match and print it.
func (s *Scratch) grepped(ctx context.Context, rev string, texts, flags, paths []string, found func(file, match string)) error {
	if len(texts) == 0 {
		return nil
	}
	rev, err := s.treeish(ctx, rev)
	if err != nil {
		return err
	}
	args := append([]string{"grep"}, flags...)
	args = append(args, "-F", "-I", "-z")
	for _, text := range texts {
		args = append(args, "-e", text)
	}
	args = append(args, rev)
	if len(paths) > 0 {
		args = append(append(args, "--"), paths...)
	}
	out, err := s.gitRaw(ctx, s.env, nil, args...)
	if code, exited := GitExitCode(err); exited && code == 1 {
		return nil
	}
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if at, match, ok := strings.Cut(line, "\x00"); ok {
			found(strings.TrimPrefix(at, rev+":"), match)
		}
	}
	return nil
}

// unborn is the rev of a branch HQ has no commit on yet: Fetch's head for a
// branch it did not find. Every read of it reads the empty tree.
const unborn = ""

// treeish is rev as git reads it: the empty tree for unborn.
func (s *Scratch) treeish(ctx context.Context, rev string) (string, error) {
	if rev != unborn {
		return rev, nil
	}
	s.mu.Lock()
	empty := s.empty
	s.mu.Unlock()
	if empty != "" {
		return empty, nil
	}
	empty, err := s.git(ctx, strings.NewReader(""), "hash-object", "-w", "-t", "tree", "--stdin")
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.empty = empty
	s.mu.Unlock()
	return empty, nil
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

// Blob is a file as a tree holds it: its mode and its object id.
type Blob struct {
	Mode string
	ID   string
}

// Blobs is every entry rev holds below its directories, by path, from one git
// process: a caller comparing two trees file by file compares ids, not
// bodies. A submodule's entry is there too, its mode 160000.
func (s *Scratch) Blobs(ctx context.Context, rev string) (map[string]Blob, error) {
	rev, err := s.treeish(ctx, rev)
	if err != nil {
		return nil, err
	}
	out, err := s.git(ctx, nil, "ls-tree", "-r", "-z", rev)
	if err != nil {
		return nil, err
	}
	blobs := map[string]Blob{}
	for entry := range strings.SplitSeq(out, "\x00") {
		meta, path, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		if fields := strings.Fields(meta); len(fields) == 3 {
			blobs[path] = Blob{Mode: fields[0], ID: fields[2]}
		}
	}
	return blobs, nil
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
	if strings.ContainsAny(rev+path, "\n") {
		return "", false, fmt.Errorf("read %q: a line break in a path or rev", path)
	}
	// One git process reads both: rev's tree, which fails a rev the scratch
	// does not hold, and the object rev holds at path.
	out, err := s.gitRaw(ctx, s.env, strings.NewReader(rev+"^{tree}\n"+rev+":"+path+"\n"), "cat-file", "--batch")
	if err != nil {
		return "", false, err
	}
	body, found, err = scratchBatchFile(out)
	if err != nil {
		return "", false, fmt.Errorf("read %q at %s: %w", path, rev, err)
	}
	if isObjectID(rev) {
		s.mu.Lock()
		if s.files == nil {
			s.files = map[[2]string]scratchFile{}
		}
		s.files[key] = scratchFile{body: body, found: found}
		s.mu.Unlock()
	}
	return body, found, nil
}

// scratchBatchFile reads File's answer from git cat-file --batch: first the
// rev's tree, which must be there, then the file, a blob or missing.
func scratchBatchFile(out string) (body string, found bool, err error) {
	next := func() (kind, content string, err error) {
		header, rest, ok := strings.Cut(out, "\n")
		if !ok {
			return "", "", errors.New("the scratch's object reader answered no header")
		}
		// A missing object is named back as it was asked, spaces and all.
		if strings.HasSuffix(header, " missing") {
			out = rest
			return "missing", "", nil
		}
		fields := strings.Fields(header)
		if len(fields) != 3 {
			return "", "", fmt.Errorf("the scratch's object reader answered %q", header)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 || len(rest) < size+1 {
			return "", "", fmt.Errorf("the scratch's object reader answered %q and %d bytes", header, len(rest))
		}
		out = rest[size+1:]
		return fields[1], rest[:size], nil
	}
	kind, _, err := next()
	if err != nil {
		return "", false, err
	}
	if kind != "tree" {
		return "", false, errors.New("the scratch holds no such commit or tree")
	}
	kind, content, err := next()
	switch {
	case err != nil:
		return "", false, err
	case kind == "missing":
		return "", false, nil
	case kind != "blob":
		return "", false, fmt.Errorf("a %s, not a file", kind)
	}
	return content, true, nil
}

// Tree is rev's tree.
func (s *Scratch) Tree(ctx context.Context, rev string) (string, error) {
	rev, err := s.treeish(ctx, rev)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	tree, ok := s.trees[rev]
	s.mu.Unlock()
	if ok {
		return tree, nil
	}
	if tree, err = s.git(ctx, nil, "rev-parse", "--verify", rev+"^{tree}"); err != nil {
		return "", err
	}
	if isObjectID(rev) {
		s.mu.Lock()
		if s.trees == nil {
			s.trees = map[string]string{}
		}
		s.trees[rev] = tree
		s.mu.Unlock()
	}
	return tree, nil
}

// TreeWith is base's tree with files, path to body, written over it and
// without the files gone names.
func (s *Scratch) TreeWith(ctx context.Context, base string, files map[string]string, gone ...string) (string, error) {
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
	if len(paths) > 0 {
		// Every file is hashed by one git process and entered by another,
		// however many there are.
		blobs, err := s.hashBlobs(ctx, paths, files)
		if err != nil {
			return "", err
		}
		var entries strings.Builder
		for i, path := range paths {
			entries.WriteString("100644 " + blobs[i] + "\t" + path + "\x00")
		}
		if _, err := s.gitEnv(ctx, withIndex, strings.NewReader(entries.String()), "update-index", "-z", "--index-info"); err != nil {
			return "", err
		}
	}
	if len(gone) > 0 {
		var entries strings.Builder
		for _, path := range gone {
			entries.WriteString("0 " + strings.Repeat("0", 40) + "\t" + path + "\x00")
		}
		if _, err := s.gitEnv(ctx, withIndex, strings.NewReader(entries.String()), "update-index", "-z", "--index-info"); err != nil {
			return "", err
		}
	}
	return s.gitEnv(ctx, withIndex, nil, "write-tree")
}

// hashBlobs writes each file of paths as a blob, byte for byte, and answers
// their ids in the same order.
func (s *Scratch) hashBlobs(ctx context.Context, paths []string, files map[string]string) ([]string, error) {
	dir, err := os.MkdirTemp(s.dir, "blobs-")
	if err != nil {
		return nil, fmt.Errorf("scratch blobs: %w", err)
	}
	defer os.RemoveAll(dir)
	var list strings.Builder
	for i, path := range paths {
		name := filepath.Join(dir, strconv.Itoa(i))
		if err := os.WriteFile(name, []byte(files[path]), 0o600); err != nil {
			return nil, fmt.Errorf("scratch blobs: %w", err)
		}
		list.WriteString(name + "\n")
	}
	out, err := s.git(ctx, strings.NewReader(list.String()), "hash-object", "-w", "--no-filters", "--stdin-paths")
	if err != nil {
		return nil, err
	}
	blobs := strings.Split(out, "\n")
	if len(blobs) != len(paths) {
		return nil, fmt.Errorf("the scratch's blob writer answered %d ids for %d files", len(blobs), len(paths))
	}
	return blobs, nil
}

// IsAncestor reports whether ancestor is rev or one of its ancestors.
func (s *Scratch) IsAncestor(ctx context.Context, ancestor, rev string) (bool, error) {
	_, err := s.git(ctx, nil, "merge-base", "--is-ancestor", ancestor, rev)
	code, exited := GitExitCode(err)
	switch {
	case err == nil:
		return true, nil
	case exited && code == 1:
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
	if code, exited := GitExitCode(err); exited && code == 1 {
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
	run := s.run
	if run == nil {
		run = ProcessGit{}
	}
	var in io.Reader
	if stdin != nil {
		in = stdin
	}
	stdout, stderr, err := run.RunGit(ctx, s.dir, env, in, args)
	if err != nil {
		said := strings.TrimSpace(string(stderr))
		if strings.Contains(said, "couldn't find remote ref") {
			return "", errNoSuchRef
		}
		return "", &gitError{args: args[0], said: said, err: err}
	}
	return string(stdout), nil
}

// ScratchGit runs git with args in dir under env, stdin its input, and
// answers what it wrote; a non-zero exit is an error with ExitCode. A Doer
// that is one runs a scratch's git: a test answers it from a recording.
type ScratchGit interface {
	RunGit(ctx context.Context, dir string, env []string, stdin io.Reader, args []string) (stdout, stderr []byte, err error)
}

// GitWaitDelay bounds how long a git zcp stopped may hold its pipes: a
// process git started that keeps its output open no longer holds the caller
// past it. Every git zcp runs as a process takes it.
const GitWaitDelay = 5 * time.Second

// ProcessGit runs git as a process, bounded after the caller's stop by
// GitWaitDelay.
type ProcessGit struct {
	bin  string        // the git binary, "" for git on PATH
	wait time.Duration // the bound after a stop, 0 for GitWaitDelay
}

func (p ProcessGit) RunGit(ctx context.Context, dir string, env []string, stdin io.Reader, args []string) (stdout, stderr []byte, err error) {
	cmd := exec.CommandContext(ctx, cmp.Or(p.bin, "git"), args...) //nolint:gosec // git, or a unit's stand-in for it, with zcp's own arguments
	cmd.Dir, cmd.Env, cmd.Stdin = dir, env, stdin
	cmd.WaitDelay = cmp.Or(p.wait, GitWaitDelay)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return out.Bytes(), errOut.Bytes(), err //nolint:wrapcheck // the caller says which git failed
}

// GitExitCode is the status git exited with, and whether err is one: an
// *exec.ExitError or a test's recorded exit.
func GitExitCode(err error) (int, bool) {
	var exit interface{ ExitCode() int }
	if errors.As(err, &exit) {
		return exit.ExitCode(), true
	}
	return 0, false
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
// no connection, a cut or stalled transfer (gitLowSpeed).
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
// unreachable, HQ's 4xx and a push it refuses for good refused, anything else
// git failing.
func (e *gitError) Class() platform.ErrorClass {
	switch status := gitHTTPStatus(e.said); {
	case status >= 500 || status == http.StatusTooManyRequests:
		return platform.ClassUnreachable
	case status >= 400:
		return platform.ClassRefused
	}
	if _, stopped := topology.HQPushStopped(e.said); stopped {
		return platform.ClassRefused
	}
	if topology.HQNotNow(e.said) {
		return platform.ClassUnreachable
	}
	for _, words := range gitUnreachableWords {
		if strings.Contains(e.said, words) {
			return platform.ClassUnreachable
		}
	}
	return platform.ClassFailed
}
