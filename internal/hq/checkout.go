package hq

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/topology"
)

// Checkout is a working copy of one repository of HQ on this container: a
// start gives the agent one to write in while the containers are made. Its
// git runs as a Scratch's does, so the Mate's credential is in no file of it.
type Checkout struct {
	dir string
	git *Scratch
}

// OpenCheckout is the working copy of the repository repo of the application
// appID at dir. It reads and makes nothing.
func (c Client) OpenCheckout(appID, repo, dir string) (*Checkout, error) {
	url, err := c.RepoURL(appID, repo)
	if err != nil {
		return nil, err
	}
	s := &Scratch{dir: dir, url: url, env: c.gitEnv()}
	if run, ok := c.call.http.(ScratchGit); ok {
		s.run = run
	}
	return &Checkout{dir: dir, git: s}, nil
}

// Clone makes the working copy, at main, whose commits are name's. A
// directory that is there already is left as it is and refused; one it cannot
// finish is removed.
func (w *Checkout) Clone(ctx context.Context, name, email string) error {
	if err := os.Mkdir(w.dir, 0o755); err != nil {
		return fmt.Errorf("checkout: %w", err)
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.name", name},
		{"config", "user.email", email},
		{"remote", "add", "origin", w.git.url},
		{"fetch", "-q", "--no-tags", "origin", "main"},
		{"checkout", "-q", "-B", "main", "--track", "origin/main"},
	} {
		if _, err := w.git.git(ctx, nil, args...); err != nil {
			_ = os.RemoveAll(w.dir)
			return err
		}
	}
	return nil
}

// Ignores is what no commit of a lease's copy takes, as lines of its git
// exclude file.
func Ignores() []string {
	return append([]string{topology.InstalledIgnore}, topology.EnvFiles...)
}

// NestedRepositoryError is a directory of the working copy that is a
// repository of its own, whose files no commit of the copy can hold.
type NestedRepositoryError struct{ Path string }

func (e *NestedRepositoryError) Error() string {
	return e.Path + " is a repository of its own (it holds a .git)"
}

// Save commits everything written in the working copy but what an install makes
// and new secret files (topology.NewSecretFiles), and answers its head and
// whether that is past main. What is staged is staged anew, and the oldest
// commit past main that touches such a file is replaced, with the commits after
// it, by this one. The branch moves once, at the end: a save that fails leaves
// it on made, whose tree alone says which ignored files the agent committed.
// A file only the index holds is kept (keepStaged).
func (w *Checkout) Save(ctx context.Context, message string) (head string, ahead bool, err error) {
	paths := append([]string{topology.InstalledPathspec("glob")}, topology.SecretPathspecs("glob")...)
	keys, tracked, err := w.newKeys(ctx)
	if err != nil {
		return "", false, err
	}
	paths = append(paths, keys...)
	holding, err := w.git.git(ctx, nil, append([]string{"rev-list", "--topo-order", "--full-history", "HEAD", "--not", "refs/remotes/origin/main", "--"}, paths...)...)
	if err != nil {
		return "", false, err
	}
	made, err := w.git.git(ctx, nil, "rev-parse", "HEAD")
	if err != nil {
		return "", false, err
	}
	base := made
	if holding != "" {
		base = holding[strings.LastIndex(holding, "\n")+1:] + "^"
	}
	if base, err = w.git.git(ctx, nil, "rev-parse", base); err != nil {
		return "", false, err
	}
	if err := w.keepStaged(ctx); err != nil {
		return "", false, err
	}
	if _, err := w.git.git(ctx, nil, "reset", "-q", made); err != nil {
		return "", false, err
	}
	if err := w.unlink(ctx); err != nil {
		return "", false, err
	}
	if _, err := w.git.git(ctx, nil, "add", "-A", "--", ".", topology.InstalledPathspec("exclude,glob")); err != nil {
		// git takes no repository without a commit in, and says so of its path.
		if before, _, unborn := strings.Cut(err.Error(), "/' does not have a commit checked out"); unborn {
			return "", false, &NestedRepositoryError{Path: before[strings.LastIndex(before, "'")+1:]}
		}
		return "", false, err
	}
	if _, err := w.git.git(ctx, nil, "reset", "-q", base, "--", topology.InstalledPathspec("glob")); err != nil {
		return "", false, err
	}
	if err := topology.UnstageNewSecrets(base, func(stdin string, args ...string) (string, error) {
		return w.git.gitRaw(ctx, w.git.env, strings.NewReader(stdin), args...)
	}); err != nil {
		return "", false, err
	}
	for _, spec := range tracked {
		hasKey, err := w.hasPrivateKey(ctx, "--cached", spec)
		if err != nil {
			return "", false, err
		}
		if hasKey {
			if _, err := w.git.git(ctx, nil, "reset", "-q", base, "--", spec); err != nil {
				return "", false, err
			}
		}
	}
	links, err := w.links(ctx)
	if err != nil {
		return "", false, err
	}
	if len(links) > 0 {
		return "", false, errors.Join(&NestedRepositoryError{Path: links[0]}, w.unstage(ctx, links[0]))
	}
	head = base
	if _, err := w.git.git(ctx, nil, "diff", "--cached", "--quiet", base); err != nil {
		if code, exited := GitExitCode(err); !exited || code != 1 {
			return "", false, err
		}
		tree, err := w.git.git(ctx, nil, "write-tree")
		if err != nil {
			return "", false, err
		}
		if head, err = w.git.git(ctx, nil, "commit-tree", tree, "-p", base, "-m", message); err != nil {
			return "", false, err
		}
	}
	if head != made {
		if _, err := w.git.git(ctx, nil, "reset", "-q", "--soft", head); err != nil {
			return "", false, err
		}
	}
	main, err := w.git.git(ctx, nil, "rev-parse", "refs/remotes/origin/main")
	return head, head != main, err
}

// newKeys also returns the tracked certificates that need an index check.
// UnstageNewSecrets handles only added files.
func (w *Checkout) newKeys(ctx context.Context) ([]string, []string, error) {
	files := strings.Fields(topology.PrivateKeyFiles)
	held := []string{"--name-only", "-z", "--text", "--no-ext-diff", "--no-textconv", "--diff-filter=AMT", "-M100%", "-G" + topology.PrivateKeyHead, "HEAD"}
	committed, err := w.names(ctx, slices.Concat([]string{"log", "--format=", "-m", "--full-history"}, held, []string{"--not", "refs/remotes/origin/main", "--"}, files)...)
	if err != nil {
		return nil, nil, err
	}
	written, err := w.names(ctx, slices.Concat([]string{"diff"}, held, []string{"--"}, files)...)
	if err != nil {
		return nil, nil, err
	}
	keys := slices.Concat(committed, written)
	if len(keys) == 0 {
		return nil, nil, nil
	}
	main, err := w.names(ctx, "ls-tree", "-r", "--name-only", "-z", "refs/remotes/origin/main")
	if err != nil {
		return nil, nil, err
	}
	slices.Sort(keys)
	var tracked []string
	fresh := keys[:0]
	for _, key := range slices.Compact(keys) {
		if slices.Contains(main, key) {
			spec := ":(literal)" + key
			hasKey, err := w.hasPrivateKey(ctx, "refs/remotes/origin/main", spec)
			if err != nil {
				return nil, nil, err
			}
			if hasKey {
				continue
			}
			tracked = append(tracked, spec)
		}
		fresh = append(fresh, key)
	}
	keys = fresh
	if len(keys) == 0 {
		return nil, nil, nil
	}
	gone, err := w.names(ctx, append([]string{"diff", "--name-only", "-z", "--no-ext-diff", "--no-renames", "--diff-filter=D", "refs/remotes/origin/main...HEAD", "--"}, files...)...)
	if err != nil {
		return nil, nil, err
	}
	specs := slices.Concat(keys, gone)
	slices.Sort(specs)
	specs = slices.Compact(specs)
	for i, path := range specs {
		specs[i] = ":(literal)" + path
	}
	return specs, tracked, nil
}

func (w *Checkout) hasPrivateKey(ctx context.Context, source, spec string) (bool, error) {
	_, err := w.git.git(ctx, nil, "grep", "-q", "-a", "-E", "-e", topology.PrivateKeyHead, source, "--", spec)
	if code, exited := GitExitCode(err); exited && code == 1 {
		return false, nil
	}
	return err == nil, err
}

// keepStaged commits the index under refs/zcp/staged when it alone holds a
// file: one staged and gone from the disk. No branch has the commit and nothing
// pushes it; Left counts it.
func (w *Checkout) keepStaged(ctx context.Context) error {
	gone, err := w.names(ctx, "ls-files", "--deleted", "-z")
	if err != nil || len(gone) == 0 {
		return err
	}
	staged, err := w.names(ctx, "diff", "--cached", "--name-only", "-z", "--no-ext-diff", "--no-renames", "--diff-filter=AMT", "HEAD")
	if err != nil || !slices.ContainsFunc(gone, func(path string) bool { return slices.Contains(staged, path) }) {
		return err
	}
	tree, err := w.git.git(ctx, nil, "write-tree")
	if err != nil {
		return err
	}
	commit, err := w.git.git(ctx, nil, "commit-tree", tree, "-p", "HEAD", "-m", "Staged, and gone from the disk")
	if err != nil {
		return err
	}
	_, err = w.git.git(ctx, nil, "update-ref", "--create-reflog", "refs/zcp/staged", commit)
	return err
}

// names runs a git command that ends each path it prints with a NUL.
func (w *Checkout) names(ctx context.Context, args ...string) ([]string, error) {
	out, err := w.git.gitRaw(ctx, w.git.env, nil, args...)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(strings.Split(out, "\x00"), func(path string) bool { return path == "" }), nil
}

// links are the staged paths that are a repository of their own.
func (w *Checkout) links(ctx context.Context) ([]string, error) {
	staged, err := w.names(ctx, "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	var links []string
	for _, entry := range staged {
		if mode, path, ok := strings.Cut(entry, "\t"); ok && strings.HasPrefix(mode, "160000 ") {
			links = append(links, path)
		}
	}
	return links, nil
}

// unlink unstages each link whose directory holds files and no .git any more:
// git would keep the link and never see the files.
func (w *Checkout) unlink(ctx context.Context) error {
	links, err := w.links(ctx)
	if err != nil {
		return err
	}
	for _, path := range links {
		// git judges a folder that is gone or cannot be read, and names it.
		files, err := os.ReadDir(filepath.Join(w.dir, path))
		if err != nil || len(files) == 0 || slices.ContainsFunc(files, func(f os.DirEntry) bool { return f.Name() == ".git" }) {
			continue
		}
		if err := w.unstage(ctx, path); err != nil {
			return err
		}
	}
	return nil
}

func (w *Checkout) unstage(ctx context.Context, path string) error {
	_, err := w.git.git(ctx, nil, "rm", "-q", "--cached", "--", path)
	return err
}

// ErrBranchMoved is a branch of HQ that holds commits the pushed one does not.
var ErrBranchMoved = errors.New("the branch holds other commits in HQ")

// Push sends head to HQ as branch; ErrBranchMoved when that branch holds
// commits head does not.
func (w *Checkout) Push(ctx context.Context, head, branch string) error {
	err := w.git.Push(ctx, head, branch)
	if err != nil && (strings.Contains(err.Error(), "(fetch first)") || strings.Contains(err.Error(), "(non-fast-forward)")) {
		return ErrBranchMoved
	}
	return err
}

// unhide drops the marks that keep an edited file out of git's status
// (assume-unchanged, skip-worktree).
func (w *Checkout) unhide(ctx context.Context) error {
	tracked, err := w.git.gitRaw(ctx, w.git.env, nil, "ls-files", "-z")
	if err != nil {
		return err
	}
	for _, mark := range []string{"--no-assume-unchanged", "--no-skip-worktree"} {
		if _, err := w.git.git(ctx, strings.NewReader(tracked), "update-index", "-z", mark, "--stdin"); err != nil {
			return err
		}
	}
	return nil
}

// Left moves the working copy to dir and answers what in it no commit holds,
// but what an install makes, and whether it holds a commit or a stash that is
// neither in head, which HQ took, nor in main.
func (w *Checkout) Left(ctx context.Context, dir, head string) (left []string, commits bool, err error) {
	if err := os.Rename(w.dir, dir); err != nil {
		return nil, false, fmt.Errorf("checkout: %w", err)
	}
	w.dir, w.git.dir = dir, dir
	if err := w.unhide(ctx); err != nil {
		return nil, false, err
	}
	out, err := w.git.gitRaw(ctx, w.git.env, nil, "status", "--porcelain", "--untracked-files=all", "--ignored=matching", "--no-renames", "-z", "--", ".", topology.InstalledPathspec("exclude,glob"))
	if err != nil {
		return nil, false, err
	}
	for entry := range strings.SplitSeq(out, "\x00") {
		if len(entry) < 4 {
			continue
		}
		if path := entry[3:]; filepath.Base(path) != "node_modules" {
			left = append(left, path)
		}
	}
	kept, err := w.git.git(ctx, nil, "rev-list", "-n", "1", "HEAD", "--all", "--reflog", "--not", head, "refs/remotes/origin/main")
	return left, kept != "", err
}
