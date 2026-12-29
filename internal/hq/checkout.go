package hq

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
// commit past main that holds such a file is replaced, with the commits after
// it, by this one.
func (w *Checkout) Save(ctx context.Context, message string) (head string, ahead bool, err error) {
	paths := append([]string{topology.InstalledPathspec("glob")}, topology.SecretPathspecs("glob")...)
	keyFiles := strings.Fields(topology.PrivateKeyFiles)
	keys, err := w.git.git(ctx, nil, append([]string{"log", "--format=%H", "-m", "--text", "--no-ext-diff", "--no-textconv", "--diff-filter=AM", "-M100%", "-G" + topology.PrivateKeyHead, "HEAD", "--not", "refs/remotes/origin/main", "--"}, keyFiles...)...)
	if err != nil {
		return "", false, err
	}
	if keys != "" {
		// A file can be committed first and get its key later. Once a commit holds it, git
		// counts it as tracked, so the commit that added it is replaced too.
		paths = append(paths, keyFiles...)
	}
	holding, err := w.git.git(ctx, nil, append([]string{"rev-list", "--topo-order", "--full-history", "HEAD", "--not", "refs/remotes/origin/main", "--"}, paths...)...)
	if err != nil {
		return "", false, err
	}
	base := "HEAD"
	if holding != "" {
		base = holding[strings.LastIndex(holding, "\n")+1:] + "^"
	}
	if _, err := w.git.git(ctx, nil, "reset", "-q", base); err != nil {
		return "", false, err
	}
	if _, err := w.git.git(ctx, nil, "add", "-A", "--", ".", topology.InstalledPathspec("exclude,glob")); err != nil {
		// git takes no repository without a commit in, and says so of its path.
		if before, _, unborn := strings.Cut(err.Error(), "/' does not have a commit checked out"); unborn {
			return "", false, &NestedRepositoryError{Path: before[strings.LastIndex(before, "'")+1:]}
		}
		return "", false, err
	}
	if err := topology.UnstageNewSecrets(func(stdin string, args ...string) (string, error) {
		return w.git.gitRaw(ctx, w.git.env, strings.NewReader(stdin), args...)
	}); err != nil {
		return "", false, err
	}
	staged, err := w.git.git(ctx, nil, "ls-files", "-s")
	if err != nil {
		return "", false, err
	}
	for line := range strings.Lines(staged) {
		if mode, path, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && strings.HasPrefix(mode, "160000 ") {
			return "", false, errors.Join(&NestedRepositoryError{Path: path}, w.unstage(ctx, path))
		}
	}
	if _, err := w.git.git(ctx, nil, "diff", "--cached", "--quiet"); err != nil {
		if code, exited := GitExitCode(err); !exited || code != 1 {
			return "", false, err
		}
		if _, err := w.git.git(ctx, nil, "commit", "-q", "--no-verify", "-m", message); err != nil {
			return "", false, err
		}
	}
	if head, err = w.git.git(ctx, nil, "rev-parse", "HEAD"); err != nil {
		return "", false, err
	}
	main, err := w.git.git(ctx, nil, "rev-parse", "refs/remotes/origin/main")
	return head, head != main, err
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
	out, err := w.git.gitRaw(ctx, w.git.env, nil, "status", "--porcelain", "--untracked-files=normal", "--ignored", "--no-renames", "-z")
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
