package hq

import (
	"archive/zip"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// zipDir writes dir's files to a zip under prefix, with extra beside them.
func zipDir(t *testing.T, dir, prefix string, extra map[string]string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "app.zip")
	out, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	archive := zip.NewWriter(out)
	put := func(name string, data []byte) {
		w, err := archive.Create(name)
		if err == nil {
			_, err = w.Write(data)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if dir != "" {
		err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			rel, _ := filepath.Rel(dir, path)
			put(prefix+filepath.ToSlash(rel), data)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range extra {
		put(name, []byte(body))
	}
	if err := errors.Join(archive.Close(), out.Close()); err != nil {
		t.Fatal(err)
	}
	return name
}

// witness: internal/hq/history_file.go | want := []string{"HEAD"} → want := []string{"refs/heads/main"}
// witness: internal/hq/history_file.go | if strings.Contains(err.Error(), "prerequisite") { → if false {
// witness: internal/hq/history_file.go | if rel == "shallow" && f.UncompressedSize64 > 0 { → if false {
// witness: internal/hq/history_file.go | !strings.HasPrefix(rel, "objects/info/")) → true)
// witness: internal/hq/history_file.go | if at > 2 || (at == 2 && !strings.HasSuffix(dir, "/.git/")) { → if false {
// witness: internal/hq/history_file.go | case backslashed(archive.File): → case false:
// witness: internal/hq/history_file.go | if strings.HasPrefix(rel, "reftable/") { → if false {
func TestFetchFile_SCFetchFile_ABundleOrAZipGivesItsWholeHistory(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	env := []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			env = append(env, entry)
		}
	}
	work := filepath.Join(dir, "work")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", work, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...) //nolint:gosec // G204: a test's own git
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	run("init", "-q", "-b", "pages")
	run("commit", "-q", "--allow-empty", "-m", "one")
	first := run("rev-parse", "HEAD")
	run("branch", "old")
	run("commit", "-q", "--allow-empty", "-m", "two")
	tip := run("rev-parse", "HEAD")
	bundle := func(name string, args ...string) string {
		path := filepath.Join(dir, name)
		run(append([]string{"bundle", "create", "-q", path}, args...)...)
		return path
	}
	gitDir := filepath.Join(work, ".git")
	text := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(text, []byte("notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	const ran = "a config of the file ran"
	hostile := map[string]string{
		"shop/.git/objects/info/alternates": "/nowhere\n", "shop/.git/../../out": ran,
		"shop/node_modules/dep/.git/HEAD": "ref: refs/heads/main\n",
	}

	for _, rel := range []string{"config", "hooks/post-checkout", "objects/info/alternates", "refs/../config"} {
		if gitDirKeeps(rel) {
			t.Errorf("%s of a zip is taken", rel)
		}
	}

	c := Client{id: Identity{Origin: "https://hq.example.com", Key: "the-key", OrgID: "org-1"}}
	tests := []struct {
		name, file, ref, want string
		says                  string
		noHistory             bool
	}{
		{name: "bundle's HEAD", file: bundle("all.bundle", "--all", "HEAD"), want: tip},
		{name: "asked branch", file: bundle("ask.bundle", "--all"), ref: "old", want: first},
		{name: "only branch", file: bundle("one.bundle", "pages"), want: tip},
		{name: "several branches", file: bundle("many.bundle", "pages", "old"), says: "pages"},
		{name: "a branch it lacks", file: bundle("lacks.bundle", "--all"), ref: "gone", says: "gone"},
		{name: "part of a history", file: bundle("part.bundle", "old..pages"), says: "part of the history"},
		{name: "zip of a project", file: zipDir(t, gitDir, "shop/.git/", hostile), want: tip},
		{name: "zip of a shallow clone", file: zipDir(t, gitDir, ".git/", map[string]string{".git/shallow": tip}), says: "shallow"},
		{name: "zip without .git", file: zipDir(t, "", "", map[string]string{"index.html": "<p>"}), says: "no history", noHistory: true},
		{name: "zip of a new repository", file: zipDir(t, "", "", map[string]string{".git/HEAD": "ref: refs/heads/main\n"}), says: "without a commit", noHistory: true},
		{name: "zip whose tests hold a repository", file: zipDir(t, "", "", map[string]string{"shop/index.html": "<p>", "shop/testdata/repo.git/HEAD": "ref: refs/heads/main\n"}), says: "deep inside it"},
		{name: "zip with backslashes", file: zipDir(t, "", "", map[string]string{`shop\.git\HEAD`: "ref: refs/heads/main\n"}), says: "backslashes"},
		{name: "zip of a reftable", file: zipDir(t, "", "", map[string]string{".git/HEAD": "ref: refs/heads/.invalid\n", ".git/reftable/tables.list": "x"}), says: "reftable"},
		{name: "zip of two repositories", file: zipDir(t, "", "", map[string]string{"a/.git/HEAD": "x", "b/.git/HEAD": "x"}), says: "b/.git/"},
		{name: "a text", file: text, says: "neither a git bundle nor a zip"},
		{name: "a folder", file: work, says: "is a folder"},
		{name: "no file", file: filepath.Join(dir, "gone.bundle"), says: "is not there"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			scratch, err := c.OpenScratch(t.Context(), "app-1", "docs")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(scratch.Close)
			got, err := scratch.FetchFile(t.Context(), tt.file, tt.ref)
			if tt.says == "" {
				if err != nil || got != tt.want {
					t.Errorf("read %q: %v, want %s", got, err, tt.want)
				}
				return
			}
			var refused *HistoryFileError
			if !errors.As(err, &refused) || refused.NoHistory != tt.noHistory || !strings.Contains(refused.Why, tt.says) {
				t.Errorf("read %q: %v, want a refusal that says %q (no history %v)", got, err, tt.says, tt.noHistory)
			}
		})
	}
}
