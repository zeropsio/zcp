package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
)

// endingRunner answers a walk's steps, and ends the copy while they run.
type endingRunner struct {
	fullPageRunner

	end   func()
	walks int
}

func (r *endingRunner) Run(ctx context.Context, stdin string, timeout time.Duration, tolerated []bool) (string, string, bool, error) {
	r.walks++
	r.end()
	return r.fullPageRunner.Run(ctx, stdin, timeout, tolerated)
}

// non-parallel: overrides the ops browser runner.
// witness: internal/tools/browser.go | 			return convertError(ended), nil, nil → 			_ = convertError(ended)
// witness: internal/tools/browser.go | 			result.Message = strings.TrimSpace(fmt.Sprintf("%s The copy → 			_ = strings.TrimSpace(fmt.Sprintf("%s The copy
func TestBrowserTool_LREndedPage_SaysTheCopyEnded(t *testing.T) {
	srv, _, _, stateDir := twoLeaseSessions(t)
	RegisterBrowser(srv, stateDir, false)
	if text, failed := leaseCall(t, srv, map[string]any{"action": "acquire", "pool": "devpool", "repo": leaseTestRepo, "branch": "mine"}); failed {
		t.Fatal(text)
	}
	lease, ok, err := ops.LeaseTarget(stateDir, "devpool-3")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	runner := &endingRunner{end: func() {
		if text, failed := leaseCall(t, srv, map[string]any{"action": "release", "lease": "devpool-3", "force": true}); failed {
			t.Error(text)
		}
	}}
	defer ops.OverrideBrowserRunnerForTest(runner)()
	open := map[string]any{"url": "http://" + lease.ContainerHostname + ":3000/"}

	during := callTool(t, srv, "zerops_browser", open)
	var result struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(getTextContent(t, during)), &result); err != nil || during.IsError {
		t.Fatalf("the call the copy ended in: %v, %v", err, getTextContent(t, during))
	}
	after := callTool(t, srv, "zerops_browser", open)
	if !after.IsError || runner.walks != 1 {
		t.Errorf("the call after it opened the page (%d walks): %s", runner.walks, getTextContent(t, after))
	}
	for name, said := range map[string]string{"during": result.Message, "after": getTextContent(t, after)} {
		if !strings.Contains(said, "devpool-3 (branch mine) is released already") || !strings.Contains(said, "zerops_lease action=acquire pool=devpool branch=mine") {
			t.Errorf("%s = %q, want the copy's end and how to take one again", name, said)
		}
	}
}
