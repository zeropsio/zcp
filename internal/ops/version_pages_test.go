package ops

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zeropsio/zcp/internal/links"
)

// witness: internal/ops/deploy_source.go | DevServersJSON: devServers, PageFile: pageFile, Tree: tree} → DevServersJSON: devServers, PageFile: pageFile[:0], Tree: tree}
// witness: internal/ops/deploy_source.go | DevServersJSON: devServers, PageFile: pageFile}, nil → DevServersJSON: devServers, PageFile: pageFile[:0]}, nil
func TestDeploySource_PWPageFile_ACommitAndAMergedCandidateCarryTheirTreesPages(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	git := func(args ...string) string {
		return runGit(t, source, append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	}
	put := func(name, body string) {
		path := filepath.Join(source, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", name)
	}
	menu := `{"service":"app","page":"menu","label":"Lunch menu","purpose":"app","path":"/"}` + "\n"
	git("init", "-q", "-b", "main")
	git("config", "uploadpack.allowAnySHA1InWant", "true")
	put("zerops.yaml", "zerops: []\n")
	git("commit", "-q", "-m", "No pages yet")
	bare := git("rev-parse", "HEAD")
	git("checkout", "-q", "-b", "change")
	put(links.Path, menu)
	put(".deployignore", ".zcp\n")
	git("commit", "-q", "-m", "The menu")
	head := git("rev-parse", "HEAD")
	git("checkout", "-q", "main")
	put("main.txt", "moved on\n")
	git("commit", "-q", "-m", "Main moved")
	main := git("rev-parse", "HEAD")

	for _, tc := range []struct {
		name string
		open func(sourceGit) (CommitSource, error)
		want string
	}{
		{"a commit with a file its deploy leaves out", func(g sourceGit) (CommitSource, error) { return g.open(t.Context(), source, head) }, menu},
		{"a commit with none", func(g sourceGit) (CommitSource, error) { return g.open(t.Context(), source, bare) }, ""},
		{"a change merged onto main", func(g sourceGit) (CommitSource, error) { return g.openMerge(t.Context(), source, main, head) }, menu},
	} {
		opened, err := tc.open(sourceGit{dir: t.TempDir(), env: append(os.Environ(), "LC_ALL=C")})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		_ = opened.Archive.Close()
		if opened.PageFile != tc.want {
			t.Errorf("%s: page file %q, want %q", tc.name, opened.PageFile, tc.want)
		}
	}
}
