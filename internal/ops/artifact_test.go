package ops

import (
	"crypto/sha256"
	"encoding/hex"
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
	content, err := ArtifactFiles(cwd, "dist")
	if err != nil {
		t.Fatal(err)
	}
	files, leftOut := content.Files, content.LeftOut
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
		if content, err := ArtifactFiles(cwd, path); err == nil {
			t.Errorf("%s: published %d files, want a refusal", path, len(content.Files))
		}
	}
}

// witness: internal/ops/artifact.go | hex.EncodeToString(digest[:8])} → hex.EncodeToString(digest[:4])}
func TestArtifactFiles_AFColours_AKeptPageCarriesTheConversationsColours(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	html := `<style>h1{color:var(--primary)}</style><h1>Plan</h1>`
	page, err := PublishPage(filepath.Join(cwd, ".zcp", "state"), cwd, PageInput{Title: "Plan", HTML: html})
	if err != nil {
		t.Fatal(err)
	}
	content, err := ArtifactFiles(cwd, page.File)
	if err != nil {
		t.Fatal(err)
	}
	files := content.Files
	// The version is the first 16 digits of the page's SHA-256, which the web computes from what it shows.
	if digest := sha256.Sum256([]byte(html)); content.Page == nil || *content.Page != (ArtifactPage{Title: "Plan", Version: hex.EncodeToString(digest[:])[:16]}) {
		t.Errorf("named %+v", content.Page)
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
	if own, err := ArtifactFiles(cwd, "own.html"); err != nil || own.Page != nil || string(own.Files[0].Bytes) != html || own.Files[0].Path != "own.html" {
		t.Errorf("a person's own page: %+v, %v", own, err)
	}
}

// witness: internal/ops/page.go | title + "\x00" + inlined → inlined
func TestArtifactFiles_AFOwnLink_TwoTitlesOfOneContentKeepTheirOwnLinks(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	titles := []string{"Monday", "Tuesday"}
	files := make([]string, 0, len(titles))
	for _, title := range titles {
		page, err := PublishPage(filepath.Join(cwd, ".zcp", "state"), cwd, PageInput{Title: title, HTML: "<p>Nothing sold</p>"})
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, page.File)
	}
	digest := sha256.Sum256([]byte("<p>Nothing sold</p>"))
	for i, title := range titles {
		content, err := ArtifactFiles(cwd, files[i])
		if err != nil {
			t.Fatal(err)
		}
		if want := (ArtifactPage{Title: title, Version: hex.EncodeToString(digest[:8])}); content.Page == nil || *content.Page != want {
			t.Errorf("the page published as %s is named %+v, want %+v", title, content.Page, want)
		}
	}
}

// witness: internal/ops/artifact.go | if isGitDir(files) { → if false {
// witness: internal/ops/artifact.go | 			return codeRefusal(rel) → 			return nil
func TestArtifactFiles_AFCode_ARepositoryIsNeverPublished(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	for path, body := range map[string]string{
		"app.bundle":               "# v2 git bundle\n0000 HEAD\n",
		"site/index.html":          "<p>",
		"site/down/app.bundle":     "# v3 git bundle\n@object-format=sha1\n",
		"app.git/HEAD":             "ref: refs/heads/main\n",
		"app.git/objects/pack/one": "PACK",
	} {
		putFile(t, filepath.Join(cwd, path))
		if err := os.WriteFile(filepath.Join(cwd, path), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"app.bundle", "site", "app.git"} {
		if content, err := ArtifactFiles(cwd, path); err == nil || !strings.Contains(err.Error(), "repository") {
			t.Errorf("%s: published %+v: %v, want a refusal", path, content, err)
		}
	}
}
