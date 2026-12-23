package ops

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func putFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(filepath.Base(path)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// witness: internal/ops/artifact.go | if strings.HasPrefix(entry.Name(), ".") { → if strings.HasPrefix(entry.Name(), ".g") {
func TestArtifactFiles_AFHidden_AFolderGoesWholeWithoutItsHiddenFilesAndLinks(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	for _, file := range []string{"index.html", "img/chart.png", ".env", ".git/config"} {
		putFile(t, filepath.Join(cwd, "dist", file))
	}
	if err := os.Symlink(filepath.Join(cwd, "dist", ".env"), filepath.Join(cwd, "dist", "settings.txt")); err != nil {
		t.Fatal(err)
	}
	files, leftOut, err := ArtifactFiles(cwd, "dist")
	if err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, file.Path+"="+string(file.Bytes))
	}
	if want := []string{"img/chart.png=chart.png", "index.html=index.html"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("published %v, want %v", paths, want)
	}
	if want := []string{".env", ".git", "settings.txt"}; !reflect.DeepEqual(leftOut, want) {
		t.Errorf("left out %v, want %v", leftOut, want)
	}
}

// witness: internal/ops/artifact.go | reader := &projectReader{root: cwd, → reader := &projectReader{root: "/",
func TestArtifactFiles_AFInside_NothingOutsideTheProjectIsPublished(t *testing.T) {
	t.Parallel()
	outside, cwd := t.TempDir(), t.TempDir()
	putFile(t, filepath.Join(outside, "login.json"))
	if err := os.Symlink(outside, filepath.Join(cwd, "linked")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{outside, filepath.Join(outside, "login.json"), "linked/login.json"} {
		if files, _, err := ArtifactFiles(cwd, path); err == nil {
			t.Errorf("%s: published %d files, want a refusal", path, len(files))
		}
	}
}

// witness: internal/ops/artifact.go | if keptPage.MatchString(filepath.ToSlash(root)) { → if keptPage.MatchString(path) && path == "" {
func TestArtifactFiles_AFColours_AKeptPageCarriesTheConversationsColours(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	html := `<style>h1{color:var(--primary)}</style><h1>Plan</h1>`
	page, err := PublishPage(filepath.Join(cwd, ".zcp", "state"), cwd, PageInput{Title: "Plan", HTML: html})
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := ArtifactFiles(cwd, page.File)
	if err != nil {
		t.Fatal(err)
	}
	sent := string(files[0].Bytes)
	if len(files) != 1 || files[0].Path != "index.html" || !strings.HasSuffix(sent, html) {
		t.Fatalf("published %d files, %s: %s", len(files), files[0].Path, sent)
	}
	// What agents_pages.md tells an agent a page takes from the conversation.
	for _, name := range []string{"--background", "--foreground", "--muted-foreground", "--border", "--primary", "--accent"} {
		if !strings.Contains(sent, name+":") {
			t.Errorf("%s has no value at the link", name)
		}
	}
	if err := os.WriteFile(filepath.Join(cwd, "own.html"), []byte(html), 0o600); err != nil {
		t.Fatal(err)
	}
	if own, _, err := ArtifactFiles(cwd, "own.html"); err != nil || string(own[0].Bytes) != html || own[0].Path != "own.html" {
		t.Errorf("a person's own page: %+v, %v", own, err)
	}
}
