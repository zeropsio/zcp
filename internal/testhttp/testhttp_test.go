package testhttp

import (
	"bufio"
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/testrace"
)

// TestScan_THOwner_NoShortTestTalksToATestServerOnTheSharedTransport refuses
// every way onto the shared transport in a short test of internal/, cmd/ and
// scripts/, and only those.
// witness: internal/testhttp/scan.go | (DefaultClient|DefaultTransport) → (DefaultTransport)
// witness: internal/testhttp/scan.go | if !strings.Contains(literal, "Transport:") { → if strings.Contains(literal, "never") {
func TestScan_THOwner_NoShortTestTalksToATestServerOnTheSharedTransport(t *testing.T) {
	t.Parallel()
	for line, want := range map[string]bool{
		"resp, err := http.DefaultClient.Do(req)":                                 true,
		"c := NewSwarmClient(url, token, http.DefaultClient)":                     true,
		"response, err := http.Get(proxy.URL())":                                  true,
		"z, err := NewZeropsClient(\"fake\", srv.URL)":                            true,
		"client, err := platform.NewProjectClient(ctx, \"t\", srv.URL, \"p\")":    true,
		"hc := &http.Client{Timeout: 10 * time.Second}":                           true,
		"return addr, &http.Client{}":                                             true,
		"z := NewZeropsClientOn(\"fake\", srv.URL, Client(srv))":                  false,
		"hc := &http.Client{Timeout: Timeout, Transport: srv.Client().Transport}": false,
		"// http.DefaultClient is swapped for the test server's":                  false,
		"old := http.DefaultTransport // " + Shared + " the subject":              false,
	} {
		if got := refused(line); got != want {
			t.Errorf("refused(%q) = %v, want %v", line, got, want)
		}
	}
	if testrace.Enabled {
		t.Skip("a repository scan: T1 runs it without -race, which checks nothing here (testrace)")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	var refusals []string
	for _, top := range []string{"internal", "cmd", "scripts"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if name := d.Name(); name == "node_modules" || name == "testdata" || strings.HasPrefix(name, ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, "_test.go") || filepath.Dir(path) == filepath.Join(root, "internal", "testhttp") || filepath.Dir(path) == filepath.Join(root, "internal", "httpc") {
				return nil
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if bytes.Contains(body[:min(len(body), 512)], []byte("//go:build")) {
				return nil // a live test, on the real API: not run in CI's short tests
			}
			rel, _ := filepath.Rel(root, path)
			scanner := bufio.NewScanner(bytes.NewReader(body))
			scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
			for n := 1; scanner.Scan(); n++ {
				if refused(scanner.Text()) {
					refusals = append(refusals, rel+":"+strconv.Itoa(n)+": "+strings.TrimSpace(scanner.Text()))
				}
			}
			return scanner.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(refusals) > 0 {
		t.Errorf("a test on the shared HTTP transport; use testhttp.Client(srv) or testhttp.Own(t), or mark the line %s with its reason:\n  %s", Shared, strings.Join(refusals, "\n  "))
	}
}
