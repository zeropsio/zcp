package tools

import (
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/zeropsio/zcp/internal/hq/hqtest"
)

// HC-TRY-OPENABLE — a Try item naming a page its service's .zcp/links.jsonl
// declares goes to HQ as that page's path, captioned with the words given or
// the page's label, so the Preview, whose run carries no pages, opens it too.
// A key the file does not give, another repository's page, and a copy at
// another commit than the described one leave the item by its key.
// witness: internal/tools/hq_change_try.go | 		out[i].Page, out[i].Path = "", page.Path → 		_ = page.Path
// witness: internal/tools/hq_change_try.go | checkout.Commit != c.head { → false {
// witness: internal/tools/hq_change_try.go | == "" && !home { → == "" || !home {
func TestDescribe_HCTryOpenable_ADeclaredPageGoesByItsPath(t *testing.T) {
	t.Parallel()
	file := `{"service":"api","page":"docs","label":"API docs","purpose":"app","path":"/docs"}
{"service":"api","usual":"docs"}
{"service":"web","page":"home","label":"Shop","purpose":"app","path":"/"}
{"service":"web","usual":"home"}
`
	ssh := &stubSSHDeployer{responses: map[string][]byte{"links.jsonl": fmt.Appendf(nil,
		"checkout-head:%s\ncheckout-branch:feature\ncheckout-clean\nlinks-size:%d\n%s\n",
		hqtest.PreviewHead, len(file), base64.StdEncoding.EncodeToString([]byte(file)))}}
	workcopy := descriptionCopy{name: "apipool-1", root: "/var/www", branch: "feature", head: hqtest.PreviewHead}
	try := []TryPage{
		{Setup: "api", Page: "docs"}, {Setup: "api", Page: "docs", Caption: "Short links"}, {Setup: "web", Page: "home"},
		{Setup: "api", Page: "gone"}, {Repo: "shop", Setup: "api", Page: "docs"}, {Setup: "api", Path: "/health"},
	}
	want := []TryPage{
		{Setup: "api", Path: "/docs", Caption: "API docs"}, {Setup: "api", Path: "/docs", Caption: "Short links"}, {Setup: "web", Path: "/"},
		{Setup: "api", Page: "gone"}, {Repo: "shop", Setup: "api", Page: "docs"}, {Setup: "api", Path: "/health"},
	}
	if got := openableTry(t.Context(), ssh, workcopy, try, "code"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("openable try = %+v\nwant %+v", got, want)
	}
	workcopy.head = "ffffffffffffffffffffffffffffffffffffffff"
	if got := openableTry(t.Context(), ssh, workcopy, try, "code"); fmt.Sprint(got) != fmt.Sprint(try) {
		t.Errorf("a copy at another commit gave %+v, want the Try as given", got)
	}
}
