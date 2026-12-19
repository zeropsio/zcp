// Tests for: ops/hq_base_branch.go — the git zcp runs against HQ ends within
// its bound, even against an HQ that never accepts it (spec-mate
// §10.10): git has no setting for its connect, so a black-holed HQ would hold
// it for curl's 300 s.
package ops

import (
	"strings"
	"testing"
)

// TestHQGit_EveryCommandCarriesTheStallBound: git's own low-speed bound, per
// command and never global config, ends a transfer HQ stops feeding.
//
// witness: internal/ops/hq_base_branch.go | bound="timeout %d" → bound="nice %d"
func TestHQGit_EveryCommandCarriesTheStallBound(t *testing.T) {
	t.Parallel()
	if command := hqGit("fetch"); !strings.Contains(command, "bound=\"timeout ") {
		t.Errorf("git against HQ runs without its deadline (HQGitBound):\n%s", command)
	}
	if command := BuildBaseBranchCommand("/var/www"); !strings.Contains(command, "-c http.lowSpeedLimit=1 -c http.lowSpeedTime=30") {
		t.Errorf("the base branch step runs git against HQ without the stall bound:\n%s", command)
	}
}
