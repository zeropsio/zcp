package httpc

import (
	"bufio"
	"bytes"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/testrace"
)

// TestScan_HCOwner_ProductionTalksHTTPOnlyThroughHttpc refuses every way to
// the shared default client or transport, and every client built beside
// httpc, in the production code of internal/ and cmd/, and only those; the
// clients httpc builds are on its own transport and carry their bound.
// witness: internal/httpc/scan.go | (DefaultClient|DefaultTransport) → (DefaultTransport)
// witness: internal/httpc/scan.go | strings.Contains(line, Own) → strings.Contains(line, "never")
// witness: internal/httpc/scan.go | !strings.Contains(line, "Transport:") → true
func TestScan_HCOwner_ProductionTalksHTTPOnlyThroughHttpc(t *testing.T) {
	t.Parallel()
	for line, want := range map[string]bool{
		"resp, err := http.DefaultClient.Do(req)":                       true,
		"base = http.DefaultTransport":                                  true,
		"response, err := http.Get(url)":                                true,
		"hc := &http.Client{Timeout: 10 * time.Second}":                 true,
		"return &http.Client{}":                                         true,
		"c := new(http.Client)":                                         true,
		"hc := httpc.Within(10 * time.Second)":                          false,
		"client := &http.Client{Transport: keyTransport{base: z.base}}": false,
		"// http.DefaultClient has no bound":                            false,
		"client: &http.Client{ // " + Own + " a recording proxy's own":  false,
	} {
		if got := refused(line); got != want {
			t.Errorf("refused(%q) = %v, want %v", line, got, want)
		}
	}
	if within := Within(time.Second); within.Timeout != time.Second || within.Transport != transport || own == http.DefaultTransport {
		t.Errorf("Within(1s) = timeout %v on its own transport %v, want 1s on httpc's", within.Timeout, within.Transport == transport)
	}
	if by := ByContext(); by.Timeout != 0 || by.Transport != transport {
		t.Errorf("ByContext() = timeout %v, httpc's transport %v; want no timeout on httpc's", by.Timeout, by.Transport == transport)
	}
	if testrace.Enabled {
		t.Skip("a repository scan: T1 runs it without -race, which checks nothing here (testrace)")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	skip := map[string]bool{
		filepath.Join(root, "internal", "httpc"):    true, // the owner
		filepath.Join(root, "internal", "testhttp"): true, // tests' own owner (TH-OWNER)
	}
	var refusals []string
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if name := d.Name(); name == "node_modules" || name == "testdata" || strings.HasPrefix(name, ".") || skip[path] {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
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
		t.Errorf("production code talks HTTP beside httpc (HC-OWNER): use httpc.Within or httpc.ByContext, or mark a client of its own with %q and why:\n%s", Own, strings.Join(refusals, "\n"))
	}
}
