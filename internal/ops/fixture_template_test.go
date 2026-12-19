package ops

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fixtureTemplates holds each git fixture built once for the package: a case
// copies its directory instead of starting the dozens of git processes that
// built it (TestPoolMigrateBundle's fixture alone is about 60).
var fixtureTemplates struct {
	mu   sync.Mutex
	byID map[string]*fixtureTemplate
}

type fixtureTemplate struct {
	once  sync.Once
	base  string
	extra []string
	built bool
}

// templateBase answers a fresh base directory holding what build makes under
// one, built for the package once per id, and what build answered. build gets
// the first caller's t but a base of the package's own, so a case ending
// cannot remove the template under another; the copy has the template's base
// written as its own in every git file naming it (worktree links, remotes) and
// in every symlink.
func templateBase(t *testing.T, id string, build func(t *testing.T, base string) []string) (base string, extra []string) {
	t.Helper()
	fixtureTemplates.mu.Lock()
	if fixtureTemplates.byID == nil {
		fixtureTemplates.byID = map[string]*fixtureTemplate{}
	}
	tmpl := fixtureTemplates.byID[id]
	if tmpl == nil {
		tmpl = &fixtureTemplate{}
		fixtureTemplates.byID[id] = tmpl
	}
	fixtureTemplates.mu.Unlock()
	tmpl.once.Do(func() {
		dir, err := os.MkdirTemp(opsTestDir, "template-") //nolint:usetesting // the package's template outlives the case that builds it
		if err == nil {
			dir, err = filepath.EvalSymlinks(dir)
		}
		if err != nil {
			t.Fatal(err)
		}
		tmpl.extra = build(t, dir)
		tmpl.base, tmpl.built = dir, true
	})
	if !tmpl.built {
		t.Fatalf("the %s fixture template failed to build (in the case that built it)", id)
	}
	base = censusBase(t)
	if err := copyTreeAs(tmpl.base, base, tmpl.base, base); err != nil {
		t.Fatal(err)
	}
	refreshIndexes(t, base)
	return base, tmpl.extra
}

// refreshIndexes refreshes the stat data of every checkout's index under
// base: a copied file has a new inode and ctime, and an index left stale
// makes plumbing (diff-files) see a change no checkout made.
func refreshIndexes(t *testing.T, base string) {
	t.Helper()
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() != ".git" {
			return err
		}
		cmd := exec.CommandContext(t.Context(), "git", "update-index", "-q", "--refresh")
		cmd.Dir = filepath.Dir(path)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		_ = cmd.Run() // an unmerged entry answers 1; the rest is refreshed
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// copyTree copies the directory src to dst: its directories, regular files,
// symlinks and their modes.
func copyTree(src, dst string) error { return copyTreeAs(src, dst, "", "") }

// copyTreeAs copies src to dst as copyTree does and, when from is set, writes
// to for from in each symlink's target and in each text file outside git's
// object store (a NUL byte marks a binary file, an index among them, which
// holds no absolute path).
func copyTreeAs(src, dst, from, to string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(target, info.Mode().Perm())
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if from != "" {
				link = strings.ReplaceAll(link, from, to)
			}
			return os.Symlink(link, target)
		case !info.Mode().IsRegular():
			return fmt.Errorf("%s is no regular file, directory or symlink", path)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		inObjects := strings.Contains(filepath.ToSlash(rel), "/objects/") || strings.HasPrefix(filepath.ToSlash(rel), "objects/")
		if from != "" && !inObjects && !bytes.Contains(body, []byte{0}) {
			body = bytes.ReplaceAll(body, []byte(from), []byte(to))
		}
		return os.WriteFile(target, body, info.Mode().Perm())
	})
}
