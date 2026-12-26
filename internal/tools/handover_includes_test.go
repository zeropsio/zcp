package tools

import (
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// includesLab is a lab whose Draft #1 on add-site adds the part site, its
// setups in the repository app and its tier entries in the recipe
// repository, and whose Draft #2 on page is cut from base of app and says
// it includes #1; with its HQ client, the Mate's state and the heads #2 is
// handed over at.
func includesLab(t *testing.T, base string) (lab *newPartLab, hqc hq.Client, state hq.MateState, heads map[string]string) {
	t.Helper()
	lab = newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	if err := lab.plan(); err != nil {
		t.Fatal(err)
	}
	hqc, err := hq.Open(lab.hq.client(), lab.birth.d.identity())
	if err != nil {
		t.Fatal(err)
	}
	draft, err := hqc.OpenChange(t.Context(), "app", "The page", "page")
	if err != nil {
		t.Fatal(err)
	}
	head := lab.hq.pushBranch("app", base, "page", map[string]string{"page.html": "<p>The page</p>\n"})
	site, entries, title := lab.refHead("app", "refs/heads/add-site"), lab.refHead(hq.RecipeRepo, "refs/heads/add-site"), "The page"
	state = hq.NewMateState(hq.MateFacts{Changes: []hq.MateChange{
		{Number: draft.Change.Number, State: hq.ChangeOpen, Branch: "page", Title: &title, Repos: []hq.ChangeRepo{{Repo: "app", Head: &head}}, Combines: []int{1}},
		{Number: 1, State: hq.ChangeOpen, Branch: "add-site", Repos: []hq.ChangeRepo{{Repo: "app", Head: &site}, {Repo: hq.RecipeRepo, Head: &entries}}},
	}})
	return lab, hqc, state, map[string]string{"app": head}
}

// sentence: HC-INCLUDES
//
// witness: internal/tools/hq_change_description.go | included, err := handoverIncludes(ctx, hqc, target, state, number, branch, ask) → included, err := draftIncludes{}, error(nil)
// witness: internal/tools/draft_includes.go | if merge.files == nil { → if false {
// witness: internal/tools/draft_includes.go | numbers = own.Combines → numbers = nil
func TestHandoverTiers_HCIncludes_OneMergeLandsAnIncludedPartsEntries(t *testing.T) {
	t.Parallel()
	lab, hqc, state, heads := includesLab(t, "add-site")
	handOver := func(heads map[string]string) (draftCarry, *handoverAsk) {
		ask := &handoverAsk{Handover: true, Heads: maps.Clone(heads)}
		carry, err := handoverTiers(t.Context(), hqc, ops.LeaseDeps{StateDir: lab.stateDir}, lab.hq.client(), runtime.Info{}, serverWork{},
			changeTarget{AppID: labApp, Repo: "app"}, state, 2, "page", ask, nil)
		if err != nil {
			t.Fatalf("hand-over: %v", err)
		}
		return carry, ask
	}

	carry, ask := handOver(heads)

	head := lab.refHead(hq.RecipeRepo, "refs/heads/page")
	if head == "" || ask.Heads[hq.RecipeRepo] != head {
		t.Fatalf("handed over at %v, want the recipe repository at the Draft's branch %q", ask.Heads, head)
	}
	if code := lab.hq.codeChangeOn(hq.RecipeRepo, "page"); code == nil || code.Number != 2 || len(code.Joined) == 0 {
		t.Errorf("the recipe repository did not join the Draft: %+v", code)
	}
	for _, path := range hq.RecipeTierPaths {
		if body := lab.fileAt(hq.RecipeRepo, head, path); !strings.Contains(body, "hostname: sitestage\n") || !strings.Contains(body, "hostname: apistage\n") {
			t.Errorf("%s on the Draft's branch lacks the included part or main's own:\n%s", path, body)
		}
	}
	if parents := lab.refHead(hq.RecipeRepo, head+"^2"); parents != lab.refHead(hq.RecipeRepo, "refs/heads/add-site") {
		t.Errorf("second parent = %q, want #1's head, which HQ then finds landed", parents)
	}
	if !strings.Contains(carry.line, "#1") || !strings.Contains(carry.line, "one Merge lands them") {
		t.Errorf("line = %q, want #1's entries and how they land named", carry.line)
	}

	again, _ := handOver(ask.Heads)
	if now := lab.refHead(hq.RecipeRepo, "refs/heads/page"); now != head || strings.Contains(again.line, "#1") {
		t.Errorf("handed over again: branch at %q, line %q; want nothing written over %q", now, again.line, head)
	}
}

// The included Draft adds the part site; this one, on top of it, takes it out,
// and then takes it back in.
//
// sentence: HC-INCLUDEOUT
//
// witness: internal/tools/draft_part_removal.go | len(named) == 0 && !entries { → len(named) == 0 && (entries || !entries) {
func TestHandoverTiers_HCIncludeOut_AnIncludedPartTheDraftTakesOutIsInNoTier(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, tc := range []struct{ name, zeropsYAML string }{
		{"its setups gone", "zerops:\n  - setup: api\n    run:\n      start: node index.js\n"},
		{"the whole file gone", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lab, hqc, state, heads := includesLab(t, "add-site")
			if err := workflow.WriteServiceMeta(lab.stateDir, &workflow.ServiceMeta{Hostname: "sitepool", HQ: &workflow.HQRepoRef{AppID: labApp, Repo: "app"},
				DevPool: &workflow.DevPoolRef{ServiceID: "svc-sitepool"}, Stages: []topology.StageRef{{Hostname: "sitestage", SetupName: "site"}}}); err != nil {
				t.Fatal(err)
			}
			handOver := func(zeropsYAML string) (carry draftCarry, tiers map[string]string) {
				t.Helper()
				heads["app"] = lab.hq.pushBranch("app", "page", "page", map[string]string{"zerops.yaml": zeropsYAML})
				ask := &handoverAsk{Handover: true, Heads: heads}
				carry, err := handoverTiers(t.Context(), hqc, ops.LeaseDeps{StateDir: lab.stateDir}, lab.hq.client(), runtime.Info{}, serverWork{},
					changeTarget{AppID: labApp, Repo: "app"}, state, 2, "page", ask, nil)
				if err != nil {
					t.Fatalf("hand-over: %v", err)
				}
				tiers = map[string]string{}
				for _, path := range hq.RecipeTierPaths {
					tiers[path] = lab.fileAt(hq.RecipeRepo, ask.Heads[hq.RecipeRepo], path)
				}
				return carry, tiers
			}
			declared := lab.fileAt("app", "refs/heads/page", "zerops.yaml")
			agent := hq.RecipeTierPaths[hq.RecipeTierMate]

			_, tiers := handOver(tc.zeropsYAML)

			for path, body := range tiers {
				if strings.Contains(body, "hostname: sitestage\n") || path == agent && strings.Contains(body, "hostname: sitepool\n") {
					t.Errorf("%s names the part the Draft's code does not declare:\n%s", path, body)
				}
				if tc.zeropsYAML != "" && !strings.Contains(body, "hostname: apistage\n") {
					t.Errorf("%s lost main's own part:\n%s", path, body)
				}
			}

			carry, tiers := handOver(declared)

			for path, body := range tiers {
				if !strings.Contains(body, "hostname: sitestage\n") || !strings.Contains(body, "hostname: apistage\n") || path == agent && !strings.Contains(body, "hostname: sitepool\n") {
					t.Errorf("%s lacks a part the Draft's code declares again (said %q):\n%s", path, carry.line, body)
				}
			}
		})
	}
}

// sentence: HC-INCLUDEAPART
//
// witness: internal/tools/draft_includes.go | if len(lacks) > 0 { → if false {
// witness: internal/tools/draft_includes.go | if !ask.Handover { → if false {
// witness: internal/tools/draft_includes.go | numbers = *combine → numbers = []int{1}
// witness: internal/tools/draft_includes.go | c.State == hq.ChangeOpen && → c.State != "" &&
func TestHandoverIncludes_HCIncludeApart_EntriesStayWithAChangeTheDraftDoesNotBring(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	cases := []struct {
		name string
		// base is the branch of app the Draft was cut from.
		base  string
		ask   handoverAsk
		state string
		line  string
	}{
		{name: "the Draft does not hold its code", base: hqBase, ask: handoverAsk{Handover: true}, state: hq.ChangeOpen, line: "does not hold the whole #1: its work in app"},
		{name: "a working note", base: "add-site", state: hq.ChangeOpen},
		{name: "declared to include nothing", base: "add-site", ask: handoverAsk{Handover: true, Combine: &[]int{}}, state: hq.ChangeOpen},
		{name: "closed meanwhile", base: "add-site", ask: handoverAsk{Handover: true}, state: hq.ChangeClosed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lab, hqc, state, heads := includesLab(t, tc.base)
			own, err := state.Change(2)
			if err != nil {
				t.Fatal(err)
			}
			included, err := state.Change(1)
			if err != nil {
				t.Fatal(err)
			}
			included.State = tc.state
			state = hq.NewMateState(hq.MateFacts{Changes: []hq.MateChange{*own, *included}})
			tc.ask.Heads = heads

			brought, err := handoverIncludes(t.Context(), hqc, changeTarget{AppID: labApp, Repo: "app"}, state, 2, "page", &tc.ask)

			if err != nil || brought.head != "" || tc.ask.Heads[hq.RecipeRepo] != "" || lab.refHead(hq.RecipeRepo, "refs/heads/page") != "" {
				t.Fatalf("brought = %+v, %v; want nothing written", brought, err)
			}
			if tc.line == "" && brought.line != "" || !strings.Contains(brought.line, tc.line) {
				t.Errorf("line = %q, want %q", brought.line, tc.line)
			}
		})
	}
}

// sentence: HC-INCLUDEOWN
//
// witness: internal/tools/draft_tier_repair.go | chosen = branchKept(mainBody, baseBody, body) → chosen = nil
// witness: internal/tools/draft_includes.go | said = append(said, includeDisputeWords(c.Number, merge.disputes)...) → _ = includeDisputeWords
func TestHandoverIncludes_HCIncludeOwn_TheDraftsOwnEntryStaysAndIsNamed(t *testing.T) {
	t.Parallel()
	lab, hqc, state, heads := includesLab(t, "add-site")
	stage := hq.RecipeTierPaths[hq.RecipeTierStage]
	own := newPartTier + "  - hostname: sitestage\n    type: nodejs@24\n    zeropsSetup: site\n"
	heads[hq.RecipeRepo] = lab.hq.pushBranch(hq.RecipeRepo, hqBase, "page", map[string]string{stage: own})

	brought, err := handoverIncludes(t.Context(), hqc, changeTarget{AppID: labApp, Repo: "app"}, state, 2, "page", &handoverAsk{Handover: true, Heads: heads})
	if err != nil {
		t.Fatal(err)
	}

	if body := lab.fileAt(hq.RecipeRepo, "refs/heads/page", stage); !strings.Contains(body, "type: nodejs@24\n") || strings.Count(body, "hostname: sitestage\n") != 1 {
		t.Errorf("the stage tier = \n%s\nwant the Draft's own entry, once", body)
	}
	if body := lab.fileAt(hq.RecipeRepo, "refs/heads/page", hq.RecipeTierPaths[hq.RecipeTierProduction]); !strings.Contains(body, "hostname: sitestage\n") {
		t.Errorf("the production tier lacks the included part:\n%s", body)
	}
	if !strings.Contains(brought.line, "sitestage") || !strings.Contains(brought.line, "the Draft's own stays") {
		t.Errorf("line = %q, want the entry both wrote named, and whose stayed", brought.line)
	}
}

// sentence: HC-INCLUDEREFUSED
//
// witness: internal/tools/draft_includes.go | "Include "+strings.Join(names, ", ")), branch); err != nil { → "Include "+strings.Join(names, ", ")), branch); false && err != nil {
func TestHandoverIncludes_HCIncludeRefused_ARefusedJoinHandsOverNothing(t *testing.T) {
	t.Parallel()
	lab, hqc, state, heads := includesLab(t, "add-site")
	lab.hq.answerWith(http.StatusForbidden, "forbidden", 1, func(r *http.Request) bool {
		return r.Method == http.MethodPost && !strings.Contains(r.URL.Path, "git-upload-pack")
	})

	_, err := handoverIncludes(t.Context(), hqc, changeTarget{AppID: labApp, Repo: "app"}, state, 2, "page", &handoverAsk{Handover: true, Heads: heads})

	if err == nil || heads[hq.RecipeRepo] != "" || lab.refHead(hq.RecipeRepo, "refs/heads/page") != "" {
		t.Fatalf("err = %v, heads %v; want a refusal with nothing pinned or pushed", err, heads)
	}
}
