package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

// TreePath is a file, a link or a folder of a working tree, by its slash path in it.
type TreePath struct {
	Path    string
	Dir     bool
	Tracked bool
}

// WorkTree is what a folder on this machine holds, less every .git.
type WorkTree struct {
	Paths []TreePath
	// Ignored are the paths that git ignores, a wholly ignored folder as one path ending in a slash.
	Ignored []string
	// History is whether a .git was left out.
	History bool
}

// ReadWorkTree lists dir: where git answers, what it does not ignore, elsewhere everything.
// A repository in a subfolder answers for its own files.
// A git that is there and does not answer is an error, since nothing else can tell what is ignored.
func ReadWorkTree(ctx context.Context, dir string) (WorkTree, error) {
	at, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return WorkTree{}, err
	}
	var tree WorkTree
	err = tree.read(ctx, at, "")
	return tree, err
}

func (t *WorkTree) read(ctx context.Context, root, sub string) error {
	dir := filepath.Join(root, filepath.FromSlash(sub))
	if exists(filepath.Join(dir, ".git")) {
		t.History = true
	}
	inGit, err := gitAnswersFor(ctx, dir)
	if err != nil {
		return err
	}
	if !inGit {
		return t.walk(ctx, root, sub)
	}
	tracked, err := listFiles(ctx, dir, "--cached")
	if err != nil {
		return err
	}
	untracked, err := listFiles(ctx, dir, "--others", "--exclude-standard")
	if err != nil {
		return err
	}
	ignored, err := listFiles(ctx, dir, "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return err
	}
	for _, name := range ignored {
		if sub != "" {
			name = sub + "/" + name
		}
		t.Ignored = append(t.Ignored, name)
	}
	folders := map[string]bool{".": true}
	last := ""
	for i, name := range append(tracked, untracked...) {
		name = strings.TrimSuffix(name, "/")
		// An unmerged path is listed once for each of its versions.
		if name == last {
			continue
		}
		last = name
		info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil || !isFolder(dir, path.Dir(name), folders) {
			continue // a tracked file that the working tree no longer has
		}
		full := path.Join(sub, name)
		if info.IsDir() && exists(filepath.Join(dir, filepath.FromSlash(name), ".git")) {
			if err := t.read(ctx, root, full); err != nil {
				return err
			}
			continue
		}
		t.Paths = append(t.Paths, TreePath{Path: full, Dir: info.IsDir(), Tracked: i < len(tracked)})
	}
	return nil
}

// walk lists sub as it is on the disk.
func (t *WorkTree) walk(ctx context.Context, root, sub string) error {
	start := filepath.Join(root, filepath.FromSlash(sub))
	return filepath.WalkDir(start, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == start {
			return ctx.Err()
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if entry.Name() == ".git" {
			t.History = true
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() && exists(filepath.Join(name, ".git")) {
			if err := t.read(ctx, root, rel); err != nil {
				return err
			}
			return fs.SkipDir
		}
		t.Paths = append(t.Paths, TreePath{Path: rel, Dir: entry.IsDir()})
		return nil
	})
}

// gitAnswersFor is whether git decides which files of dir are ignored.
// A folder that an outer repository ignores as a whole has no git of its own.
func gitAnswersFor(ctx context.Context, dir string) (bool, error) {
	prefix, err := runLocal(ctx, dir, "rev-parse", "--show-prefix")
	if err != nil {
		noRepository := strings.Contains(err.Error(), "not a git repository") && !exists(filepath.Join(dir, ".git"))
		if noRepository || !inRepository(dir) {
			return false, nil
		}
		return false, fmt.Errorf("git does not say which files of %s are ignored: %w", dir, err)
	}
	prefix = strings.TrimSuffix(prefix, "\n")
	if prefix == "" {
		return true, nil
	}
	tracked, err := listFiles(ctx, dir, "--cached")
	if err != nil || len(tracked) > 0 {
		return true, err
	}
	top, err := runLocal(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return false, err
	}
	_, err = runLocal(ctx, strings.TrimSuffix(top, "\n"), "check-ignore", "-q", "--", prefix)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return true, nil
	}
	return false, err
}

// inRepository is whether dir or a folder above it has a .git.
func inRepository(dir string) bool {
	for !exists(filepath.Join(dir, ".git")) {
		up := filepath.Dir(dir)
		if up == dir {
			return false
		}
		dir = up
	}
	return true
}

func listFiles(ctx context.Context, dir string, which ...string) ([]string, error) {
	out, err := runLocal(ctx, dir, append([]string{"ls-files", "-z"}, which...)...)
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 }), nil
}

// runLocal is what git printed in dir. Its error carries git's own words.
func runLocal(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0")
	var out, words bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &words
	if err := cmd.Run(); err != nil {
		return "", wrapErr("git "+args[0], err, words.String())
	}
	return out.String(), nil
}

// isFolder is whether sub is a real folder in dir, through no link. known holds the answers so far.
func isFolder(dir, sub string, known map[string]bool) bool {
	is, seen := known[sub]
	if !seen {
		info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(sub)))
		is = err == nil && info.IsDir() && isFolder(dir, path.Dir(sub), known)
		known[sub] = is
	}
	return is
}

func exists(name string) bool {
	_, err := os.Lstat(name)
	return err == nil
}
