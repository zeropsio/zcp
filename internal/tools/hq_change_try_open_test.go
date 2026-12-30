package tools

import (
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/zeropsio/zcp/internal/hq/hqtest"
)

// HC-TRY-OPENABLE — a Try item naming a page its service's .zcp/links.jsonl
// declares goes to HQ as that page's path, captioned with the words given or
// the page's label, so the Preview, whose run carries no pages, opens it too,
// with the page's port where a dev server of the copy has it.
// A key the file does not give, another repository's page, and a copy at
// another commit than the described one leave the item by its key.
// witness: internal/tools/hq_change_try.go | 		out[i].Page, out[i].Path = "", page.Path → 		_ = page.Path
// witness: internal/tools/hq_change_try.go | 			out[i].Port = page.Port → 			_ = page.Port
// witness: internal/tools/hq_change_try.go | page.Port != 0 && slices.Contains(ports(), page.Port) { → page.Port != 0 && ports() != nil {
// witness: internal/tools/hq_change_try.go | checkout.Commit != c.head { → false {
// witness: internal/tools/hq_change_try.go | == "" && !home { → == "" || !home {
func TestDescribe_HCTryOpenable_ADeclaredPageGoesByItsPath(t *testing.T) {
	t.Parallel()
	file := `{"service":"api","page":"docs","label":"API docs","purpose":"app","path":"/docs"}
{"service":"api","page":"queue","label":"Queue","purpose":"admin","path":"/queue","port":9000}
{"service":"api","page":"stats","label":"Stats","purpose":"admin","path":"/stats","port":9100}
{"service":"api","usual":"docs"}
{"service":"web","page":"home","label":"Shop","purpose":"app","path":"/"}
{"service":"web","usual":"home"}
`
	ssh := &stubSSHDeployer{responses: map[string][]byte{"zcp-devsup ctl status": []byte("{}\n@@zcp-devsup version 0\n" +
		`{"format":1,"servers":{"queue":{"status":"running"}}}` + "\n@@zcp-devsup status 0\n@@zcp-devsup listen 0\n" +
		`{"version":1,"servers":[{"name":"queue","port":9000,"command":"npm run queue"}]}` + "\n@@zcp-devsup declaration 0\n"), "links.jsonl": fmt.Appendf(nil,
		"checkout-head:%s\ncheckout-branch:feature\ncheckout-clean\nlinks-size:%d\n%s\n",
		hqtest.PreviewHead, len(file), base64.StdEncoding.EncodeToString([]byte(file)))}}
	workcopy := descriptionCopy{name: "apipool-1", root: "/var/www", branch: "feature", head: hqtest.PreviewHead}
	try := []TryPage{
		{Setup: "api", Page: "docs"}, {Setup: "api", Page: "docs", Caption: "Short links"}, {Setup: "web", Page: "home"},
		{Setup: "api", Page: "gone"}, {Repo: "shop", Setup: "api", Page: "docs"}, {Setup: "api", Path: "/health"},
		{Setup: "api", Page: "queue"}, {Setup: "api", Page: "stats"},
	}
	want := []TryPage{
		{Setup: "api", Path: "/docs", Caption: "API docs"}, {Setup: "api", Path: "/docs", Caption: "Short links"}, {Setup: "web", Path: "/"},
		{Setup: "api", Page: "gone"}, {Repo: "shop", Setup: "api", Page: "docs"}, {Setup: "api", Path: "/health"},
		{Setup: "api", Path: "/queue", Port: 9000, Caption: "Queue"}, {Setup: "api", Path: "/stats", Caption: "Stats"},
	}
	if got := openableTry(t.Context(), ssh, workcopy, try, "code"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("openable try = %+v\nwant %+v", got, want)
	}
	workcopy.head = "ffffffffffffffffffffffffffffffffffffffff"
	if got := openableTry(t.Context(), ssh, workcopy, try, "code"); fmt.Sprint(got) != fmt.Sprint(try) {
		t.Errorf("a copy at another commit gave %+v, want the Try as given", got)
	}
}
