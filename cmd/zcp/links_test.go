package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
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
	}
	want := ""
	for _, s := range steps {
		code, out := run(s.args...)
		if s.code == 0 {
			want = s.want
		}
		if code != s.code || read() != want {
			t.Fatalf("%v: exit %d (%s), file:\n%s\nwant exit %d, file:\n%s", s.args, code, out, read(), s.code, want)
		}
	}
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
