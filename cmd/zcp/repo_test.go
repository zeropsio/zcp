package main

import (
	"context"
	"strings"
	"testing"
)

// fakeMain is a main of fixed files.
type fakeMain map[string]string

func (m fakeMain) Paths(context.Context) ([]string, error) {
	paths := make([]string, 0, len(m))
	for p := range m {
		paths = append(paths, p)
	}
	return paths, nil
}

func (m fakeMain) File(_ context.Context, path string) (string, bool, error) {
	body, ok := m[path]
	return body, ok, nil
}

// witness: cmd/zcp/repo.go | 				if path == "" || strings.HasPrefix(p, path+"/") { → 				if path == "" {
// witness: cmd/zcp/repo.go | 		case found && strings.IndexByte(body, 0) >= 0: → 		case false:
func TestRepoRead_RPRead_ListsMainAndPrintsFilesAndFolders(t *testing.T) {
	t.Parallel()
	main := fakeMain{"package.json": "{\"name\":\"bro\"}", "src/index.ts": "export {}\n", "logo.png": "\x89PNG\x00\x01"}
	head := "5fd3e752aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		name  string
		asked []string
		want  string
	}{
		{"files", nil, "Repository app, main at 5fd3e75: 3 files.\nlogo.png\npackage.json\nsrc/index.ts\nRead a file or a folder with zcp repo app <path>...\n"},
		{"a file", []string{"package.json"}, "== package.json (main at 5fd3e75)\n{\"name\":\"bro\"}\n"},
		{"a folder", []string{"src/"}, "== src/ (main at 5fd3e75): 1 files\nsrc/index.ts\n"},
		{"a binary", []string{"logo.png"}, "== logo.png (main at 5fd3e75): a binary file of 6 bytes, not printed\n"},
		{"missing", []string{"go.mod"}, "== go.mod: main at 5fd3e75 holds no such file or folder\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := repoReadText(context.Background(), "app", head, main, tc.asked)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("read:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
	if got, _ := repoReadText(context.Background(), "app", head, main, []string{"src/index.ts"}); !strings.HasSuffix(got, "export {}\n") {
		t.Errorf("a file read changed its body: %q", got)
	}
}
