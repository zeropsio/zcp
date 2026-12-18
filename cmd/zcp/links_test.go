package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/links"
)

// witness: cmd/zcp/links.go | if !linksHas(lines, links.Slot{Service: service, Kind: links.KindPage, Key: pos[3]}) { → if false {
func TestLinksCmd_LCWrite_WritesOnlyTheCheckoutsFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "apps", "web")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 23, 30, 0, 0, time.FixedZone("CET", 3600))
	run := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		code := runLinksCmd(args, &out, &errOut, sub, now)
		return code, out.String() + errOut.String()
	}
	file := filepath.Join(root, ".zcp", "links.jsonl")
	read := func() string {
		data, _ := os.ReadFile(file)
		return string(data)
	}
	steps := []struct {
		args []string
		code int
		want string
	}{
		{[]string{"set", "page", "shop", "store", "--label", "Store"}, 0,
			`{"service":"shop","page":"store","label":"Store","purpose":"app","path":"/"}
`},
		{[]string{"set", "page", "shop", "admin", "--path=/app", "--purpose", "admin"}, 0,
			`{"service":"shop","page":"admin","purpose":"admin","path":"/app"}
{"service":"shop","page":"store","label":"Store","purpose":"app","path":"/"}
`},
		{[]string{"set", "usual", "shop", "orders"}, 2, ""},
		{[]string{"set", "usual", "shop", "admin", "--stated", "Admin first"}, 0,
			`{"service":"shop","page":"admin","purpose":"admin","path":"/app"}
{"service":"shop","page":"store","label":"Store","purpose":"app","path":"/"}
{"service":"shop","usual":"admin","stated":{"on":"2026-12-16","say":"Admin first"}}
`},
		{[]string{"set", "page", "shop", "admin", "--label", "Admin"}, 0,
			`{"service":"shop","page":"admin","label":"Admin","purpose":"admin","path":"/app"}
{"service":"shop","page":"store","label":"Store","purpose":"app","path":"/"}
{"service":"shop","usual":"admin","stated":{"on":"2026-12-16","say":"Admin first"}}
`},
		{[]string{"set", "name", "shop", "Obchod"}, 0,
			`{"service":"shop","name":"Obchod"}
{"service":"shop","page":"admin","label":"Admin","purpose":"admin","path":"/app"}
{"service":"shop","page":"store","label":"Store","purpose":"app","path":"/"}
{"service":"shop","usual":"admin","stated":{"on":"2026-12-16","say":"Admin first"}}
`},
		{[]string{"set", "page", "web", "none"}, 0, ""},
		{[]string{"set", "usual", "web", "none"}, 0, ""},
		{[]string{"set", "usual", "web", "--nowhere"}, 0,
			`{"service":"shop","name":"Obchod"}
{"service":"shop","page":"admin","label":"Admin","purpose":"admin","path":"/app"}
{"service":"shop","page":"store","label":"Store","purpose":"app","path":"/"}
{"service":"shop","usual":"admin","stated":{"on":"2026-12-16","say":"Admin first"}}
{"service":"web","page":"none","purpose":"app","path":"/"}
{"service":"web","usual":null}
`},
		{[]string{"set", "usual", "web", "none", "--nowhere"}, 2, ""},
	}
	want := ""
	for _, s := range steps {
		code, out := run(s.args...)
		if s.code == 0 && s.want != "" {
			want = s.want
		}
		if s.want == "" && s.code == 0 {
			want = read()
		}
		if code != s.code || read() != want {
			t.Fatalf("%v: exit %d (%s), file:\n%s\nwant exit %d, file:\n%s", s.args, code, out, read(), s.code, want)
		}
	}
	// A page set without --stated leaves the person's statement behind and says so.
	if code, out := run("set", "page", "shop", "store", "--label", "Shop", "--stated", "Call it Shop"); code != 0 {
		t.Fatalf("stated set: exit %d (%s)", code, out)
	}
	if code, out := run("set", "page", "shop", "store", "--path", "/shop"); code != 0 || !strings.Contains(out, "STATED") || strings.Contains(read(), "Call it Shop") {
		t.Errorf("set without --stated on a stated page: exit %d (%s), file:\n%s", code, out, read())
	}
	want = read()

	// A slot written twice by hand is one line again after set, even with the values it held.
	twice := want + `{"service":"web","usual":"none"}
`
	if err := os.WriteFile(file, []byte(twice), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := run("set", "usual", "web", "none"); code != 0 || strings.Count(read(), `"service":"web","usual"`) != 1 || !strings.Contains(read(), `{"service":"web","usual":"none"}`) {
		t.Errorf("set on a slot held twice: exit %d (%s), file:\n%s", code, out, read())
	}
	want = read()
	broken := want + "{not json\n"
	if err := os.WriteFile(file, []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := run("drop", "name", "shop"); code != 1 || read() != broken {
		t.Errorf("a file with an unreadable line: exit %d (%s), file:\n%s", code, out, read())
	}
	entries, _ := os.ReadDir(filepath.Join(root, ".zcp"))
	if len(entries) != 1 {
		t.Errorf("the checkout's .zcp holds %d entries, want only the page file", len(entries))
	}
}

// witness: cmd/zcp/links.go | 		if ok { → 		if ok || true {
func TestLockLinks_LCLock_OneWriterAtATime(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	unlock, err := lockLinks(root, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockLinks(root, 100*time.Millisecond); err == nil || !strings.Contains(err.Error(), "run it again") {
		t.Errorf("a second writer while the first holds the checkout: %v, want a refusal to run again", err)
	}
	unlock()
	again, err := lockLinks(root, 0)
	if err != nil {
		t.Errorf("after the first writer ended: %v", err)
	} else {
		again()
	}
}

// witness: cmd/zcp/links.go | 			return func() { unlockLinksDir(f); f.Close() }, nil → 			return func() { f.Close() }, nil
func TestLockLinks_LCUnlock_ReleasedWhileACopyOfItsDescriptorLives(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, filepath.Dir(links.Path))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := holdLinksDir(f, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A process started while the write holds the lock keeps a copy of the folder's descriptor:
	// here one that inherits it on purpose and outlives the write.
	child := exec.CommandContext(t.Context(), "sleep", "30")
	child.ExtraFiles = []*os.File{f}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	unlock()
	again, err := lockLinks(root, 0)
	if err != nil {
		t.Fatalf("the next write while a process holds a copy of the ended one's descriptor: %v", err)
	}
	again()
}

// witness: cmd/zcp/links.go | 			fmt.Fprintln(stdout, "no Git conflict in "+links.Path+", but the merged file has the problems above: ask the person, then fix them with zcp links set or drop") → 			return 0
func TestLinksCmd_LCMerge_NamesAUsualPageACleanGitMergeRemoved(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, ".zcp", "links.jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	merged := `{"service":"app","page":"guestbook","purpose":"app","path":"/"}
{"service":"app","usual":"api","stated":{"on":"2026-12-16","say":"API first"}}
`
	if err := os.WriteFile(file, []byte(merged), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := runLinksCmd([]string{"merge"}, &out, &errOut, root, time.Now())
	if code != 1 || !strings.Contains(out.String(), "names no page api") {
		t.Errorf("merge after a clean Git merge left a usual page removed: exit %d, %s%s", code, out.String(), errOut.String())
	}

	// Git applied the page's removal on its own and conflicts only on the name: the result is asked too.
	mixed := `<<<<<<< ours
{"service":"app","name":"Obchod"}
||||||| base
{"service":"app","name":"Shop"}
=======
{"service":"app","name":"Store"}
>>>>>>> theirs
` + merged
	if err := os.WriteFile(file, []byte(mixed), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	code = runLinksCmd([]string{"merge"}, &out, &errOut, root, time.Now())
	if code != 1 || !strings.Contains(out.String(), "names no page api") {
		t.Errorf("merge of a conflict beside a usual page Git removed: exit %d, %s%s", code, out.String(), errOut.String())
	}
}
