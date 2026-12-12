// Tests for: the git commands zcp's texts give a Mate's agent, as rendered —
// each runs in the dev service through `zcp git <host>`, or over ssh in a
// lease; a substitution of zcp git fails closed (docs/spec-mate.md §6.8,
// content.AgentGitViolations).
package tools

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/content"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// TestAgentGitTexts_RenderedCommandsRunInTheService: every text that gives a
// Mate's agent git commands for its dev repositories — taking an origin's
// code, the GitHub realignment, a change's branch, its standing and HQ's
// push into it, a branch refusal's remedy, the git-push refusal, a
// pool-migrate's work branch, the AGENTS.md git host — runs each in the dev
// service through `zcp git <host>` (a lease's over ssh), never on the mount,
// in the agent's own shell or a zcp-side worktree, and decides nothing on a
// substitution that fails open. A project without a Mate keeps `zcp hq git`
// on its mounted checkout (owner decision Q1): its texts are not checked
// here — TestBaseBranchRefusalRemedy_PlainProject_Unchanged,
// TestGitPushToHQ_PlainProject_KeepsTheCheckoutPushWords and
// TestPoolMigrate_WorkBranch_FromChangeCurrentOrUpstream pin them.
func TestAgentGitTexts_RenderedCommandsRunInTheService(t *testing.T) {
	t.Parallel()
	hqc, err := hq.Open(http.DefaultClient, hq.Identity{Origin: "https://hq.example", Key: "key", ProjectID: labMate, OrgID: labOrg})
	if err != nil {
		t.Fatalf("hq.Open: %v", err)
	}
	stateDir := t.TempDir()
	writeWiredPair(t, stateDir, "appdev", "appdev")
	plain, pool, none := repoDevHost(stateDir, labApp, "appdev"), repoRoute{pool: "webpool"}, repoRoute{}
	leased := pool.inLease("webpool-3")
	yes := true
	behind := workflow.HQChangeTold{State: hq.ChangeOpen, Ready: &yes, Change: "behind"}
	conflict := workflow.HQChangeTold{State: hq.ChangeOpen, Ready: &yes, Change: "conflict"}
	diverged := workflow.HQChangeTold{State: hq.ChangeOpen, Ready: &yes, Change: "diverged"}
	notReady := false
	pushed := workflow.HQChangeTold{State: hq.ChangeOpen, Ready: &notReady, Draft: hq.DraftPushedByPerson}
	onGitHub := gitHubBranch{url: "https://github.com/acme/app", branch: "mate/6-badge"}
	head := "0123456789abcdef0123456789abcdef01234567"
	app := labApp
	realignment, _ := divergedWords(hqc, labApp, "appdev", plain, "https://github.com/acme/app", "2026-10-28T10:00:00.000Z", mergeGuidance{known: true})

	texts := map[string]string{
		"originFromHQ":                        originFromHQ(plain),
		"originTake, from GitHub by address":  originTake(plain, "fetch https://github.com/acme/app main"),
		"originOnGitHub":                      originOnGitHub(plain, mergeGuidance{known: true}),
		"originFollowed, GitHub":              originFollowed(ops.OriginRequest{URL: "https://github.com/acme/app", Repo: "appdev"}, plain),
		"originFollowed, elsewhere":           originFollowed(ops.OriginRequest{URL: "https://gitlab.com/acme/app", Repo: "appdev"}, plain),
		"originAsItsOwnBranch":                originAsItsOwnBranch(plain, "fetch https://github.com/acme/app HEAD:<branch>"),
		"originFromHolder, a service here":    originFromHolder(plain, "appdev", app, "https://hq.example", labOrg, stateDir),
		"originFromHolder, a sibling's in HQ": originFromHolder(plain, "web", app, "https://hq.example", labOrg, stateDir),
		"divergedWords":                       realignment,
		"hqGitPushRefusal":                    hqGitPushRefusal("appdev", true).Suggestion,
		"AGENTS.md":                           agentsMDForAMate(t),
	}
	for name, route := range map[string]repoRoute{"its dev service": plain, "a dev pool": pool, "a lease": leased, "no pair here": none} {
		texts["corePushWords, "+name] = corePushWords(6, 5, "badge", route, nil, true)
		texts["handedWork, pushed, "+name] = handedWork(route, "appdev", hq.MateChange{Number: 2, Branch: "fix-login", Repos: []hq.ChangeRepo{{Repo: "appdev", Head: &head}}})
		texts["handedWork, unpushed, "+name] = handedWork(route, "appdev", hq.MateChange{Number: 2, Branch: "fix-login", Repos: []hq.ChangeRepo{{Repo: "appdev"}}})
		texts["openChangesWords, "+name] = openChangesWords([]workflow.HQChange{{Number: 1, Branch: "fix-login"}}, route, time.Time{}, nil)
		texts["standingWords behind, "+name] = standingWords("draft #6", "badge", behind, workflow.HQChangeTold{}, route, nil, mergeGuidance{known: true}, gitHubBranch{})
		texts["standingWords conflict, "+name] = standingWords("draft #6", "badge", conflict, workflow.HQChangeTold{}, route, nil, mergeGuidance{known: true}, gitHubBranch{})
		texts["standingWords pushed, "+name] = standingWords("change #6", "badge", pushed, workflow.HQChangeTold{}, route, nil, mergeGuidance{known: true}, gitHubBranch{})
		texts["standingWords diverged, "+name] = standingWords("change #6", "badge", diverged, workflow.HQChangeTold{}, route, nil, mergeGuidance{known: true}, onGitHub)
		texts["mainTakesTheMerge, "+name] = mainTakesTheMerge(route)
		opened := hq.OpenedChange{Change: hq.Change{Number: 1, Branch: "fix-login", Repos: []hq.ChangeRepo{{Repo: "appdev"}}}}
		texts["openChangeWords, existing, "+name] = openChangeWords(changeTarget{Repo: "appdev", Branch: "fix-login"}, "", route, nil, opened, "", hq.HeardMateRead(hq.MateFacts{}), false)
	}
	texts["corePushWords, its leases"] = corePushWords(6, 5, "badge", plain, []string{"webpool-3", "boxpool-6"}, false)
	texts["standingWords behind, its leases"] = standingWords("draft #6", "badge", behind, workflow.HQChangeTold{}, plain, []string{"webpool-3"}, mergeGuidance{known: true}, gitHubBranch{})
	texts["standingWords diverged, its leases"] = standingWords("change #6", "badge", diverged, workflow.HQChangeTold{}, plain, []string{"webpool-3"}, mergeGuidance{known: true}, onGitHub)
	for _, refusal := range []string{"ZCP_BASE_NOT_SEED 0123456789ab", "ZCP_BASE_NOT_SEED", "ZCP_BRANCH_ELSEWHERE", "ZCP_STAGED_CHANGES", "ZCP_UNTRACKED_COLLISION app.js"} {
		texts["BaseBranchRefusalRemedy "+refusal] = ops.BaseBranchRefusalRemedy(refusal, ops.RemedyRunner{DevHost: "appdev"})
	}
	meta := &workflow.ServiceMeta{Hostname: "appdev"}
	for _, branch := range []string{"", hqBase, "feat"} {
		census := &ops.PoolMigrateCensus{Trees: []ops.PoolMigrateTree{{Path: "/var/www", Branch: branch}}}
		texts["poolMigrateWorkBranchOf in a Mate, on "+branch] = poolMigrateWorkBranchOf(meta, census, runtime.Info{MateEnabled: true}, nil).Missing
	}

	for name, text := range texts {
		for _, v := range content.AgentGitViolations(text) {
			t.Errorf("%s: %s\n%s", name, v, text)
		}
	}
	// The take's reads are assignments chained with &&, so a failed zcp git
	// stops it before anything is decided.
	if take := texts["originFromHQ"]; !strings.Contains(take, "n=$(zcp git appdev rev-list --count HEAD) && t=$(zcp git appdev ls-tree HEAD) && ") {
		t.Errorf("the take does not read the checkout into variables chained with &&: %s", take)
	}
}

// agentsMDForAMate is a Mate's AGENTS.md: its git-host block names the
// commands its agent runs for every repository.
func agentsMDForAMate(t *testing.T) string {
	t.Helper()
	out, err := content.BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, false)
	if err != nil {
		t.Fatalf("BuildAgentsMD: %v", err)
	}
	if !strings.Contains(out, "**Your git host.**") {
		t.Fatal("a Mate's AGENTS.md has no git-host block")
	}
	return out
}
