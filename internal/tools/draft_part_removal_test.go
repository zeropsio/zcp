package tools

import (
	"cmp"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// takeOutZeropsYAML is the app's zerops file holding the parts site and
// press, each with its pool setup and its stage setup; without press, its
// two setups gone.
const (
	takeOutZeropsYAML = "zerops:\n  - setup: sitepool\n    run:\n      start: zcp-devsup run\n  - setup: site\n    run:\n      start: zsc noop --silent\n" +
		"  - setup: presspool\n    run:\n      start: zcp-devsup run\n  - setup: press\n    run:\n      start: zsc noop --silent\n"
	takenOutZeropsYAML = "zerops:\n  - setup: sitepool\n    run:\n      start: zcp-devsup run\n  - setup: site\n    run:\n      start: zsc noop --silent\n"
)

// takeOutTier is a tier holding the app's parts site and press as the AI
// Agent tier holds them — each part's dev pool beside its stage — or as
// Stage and Small Production hold them, by the part's name; built from
// appURL.
func takeOutTier(appURL string, agent bool) string {
	var body strings.Builder
	body.WriteString(newPartTier)
	for _, part := range []string{"site", "press"} {
		host := part
		if agent {
			body.WriteString("  - hostname: " + part + "pool\n    type: swarm@1\n")
			host = part + "stage"
		}
		body.WriteString("  - hostname: " + host + "\n    type: nodejs@22\n    buildFromGit: " + appURL + "\n    zeropsSetup: " + part + "\n")
	}
	return body.String()
}

// zcpsTier reports whether body, as fileAt reads it without its last line's
// end, is as zcp of this Mate wrote it.
func zcpsTier(body string) bool {
	return slices.ContainsFunc([]string{"", "\n"}, func(end string) bool {
		mate, intact, _ := bundle.TierStamp(body + end)
		return intact && mate == labMate
	})
}

// takeOutLab is a lab whose app declares the parts site and press on main,
// both in every tier of the recipe's main, and whose Draft "take-press"
// drops press's setups and was handed its tiers' removal; with its HQ
// client and the tiers main held.
func takeOutLab(t *testing.T) (lab *newPartLab, hqc hq.Client, draft hq.OpenedChange, head string, bodies map[string]string) {
	t.Helper()
	lab = newNewPartLab(t, true)
	hqc, err := hq.Open(lab.hq.client(), lab.birth.d.identity())
	if err != nil {
		t.Fatal(err)
	}
	appURL, err := hqc.RepoURL(labApp, "app")
	if err != nil {
		t.Fatal(err)
	}
	lab.hq.landOnMain("app", map[string]string{"zerops.yaml": takeOutZeropsYAML})
	bodies = map[string]string{}
	for tier, path := range hq.RecipeTierPaths {
		bodies[path] = bundle.StampTier(takeOutTier(appURL, tier == hq.RecipeTierMate), labMate)
	}
	lab.hq.landOnMain(hq.RecipeRepo, bodies)
	if err := workflow.WriteServiceMeta(lab.stateDir, &workflow.ServiceMeta{Hostname: "presspool", HQ: &workflow.HQRepoRef{AppID: labApp, Repo: "app"},
		DevPool: &workflow.DevPoolRef{ServiceID: "svc-presspool"}, Stages: []topology.StageRef{{Hostname: "pressstage", SetupName: "press"}}}); err != nil {
		t.Fatal(err)
	}
	if draft, err = hqc.OpenChange(t.Context(), "app", "Take press out", "take-press"); err != nil {
		t.Fatal(err)
	}
	head = lab.hq.pushAppBranch("take-press", map[string]string{"zerops.yaml": takenOutZeropsYAML})
	return lab, hqc, draft, head, bodies
}

// witness: internal/tools/draft_part_removal.go | if slices.Contains(d.dropped, r.SetupName) { → if !slices.Contains(d.dropped, r.SetupName) {
// witness: internal/tools/draft_part_removal.go | bundle.KeepStamp(edited, body) → edited
func TestCarryDroppedParts_NPTakeOut_ADraftThatDropsAPartsSetupRemovesItsTierEntries(t *testing.T) {
	t.Parallel()
	lab, hqc, draft, head, bodies := takeOutLab(t)

	removal, err := carryDroppedParts(t.Context(), hqc, lab.stateDir, labApp, draft.Change.Number, "Take press out", "take-press", hq.ChangeBase{}, map[string]string{"app": head})
	if err != nil {
		t.Fatalf("carry: %v", err)
	}

	if removal.head == "" || removal.head != lab.refHead(hq.RecipeRepo, "refs/heads/take-press") {
		t.Fatalf("removal = %+v, want its commit the Draft's head in the recipe repository", removal)
	}
	if code := lab.hq.codeChangeOn(hq.RecipeRepo, "take-press"); code == nil || !slices.Contains(code.Joined, hq.RecipeRepo) {
		t.Errorf("the recipe repository did not join the Draft: %+v", code)
	}
	for tier, path := range hq.RecipeTierPaths {
		body := lab.fileAt(hq.RecipeRepo, "refs/heads/take-press", path)
		gone, kept := []string{"press"}, []string{"db", "apistage", "site"}
		if tier == hq.RecipeTierMate {
			gone, kept = []string{"pressstage", "presspool"}, []string{"db", "apistage", "sitestage", "sitepool"}
		}
		for _, host := range gone {
			if strings.Contains(body, "hostname: "+host+"\n") {
				t.Errorf("%s on the Draft's branch still holds %s, whose setup the Draft drops:\n%s", path, host, body)
			}
		}
		for _, host := range kept {
			if !strings.Contains(body, "hostname: "+host+"\n") {
				t.Errorf("%s on the Draft's branch lost %s:\n%s", path, host, body)
			}
		}
		if !zcpsTier(body) {
			t.Errorf("%s on the Draft's branch lost zcp's mark:\n%s", path, body)
		}
	}
	if !strings.Contains(removal.line, "press") || !strings.Contains(removal.line, "one Merge lands both") {
		t.Errorf("line = %q, want the parts taken out and how they land named", removal.line)
	}
	if stage := hq.RecipeTierPaths[hq.RecipeTierStage]; strings.TrimSpace(lab.fileAt(hq.RecipeRepo, "refs/heads/main", stage)) != strings.TrimSpace(bodies[stage]) {
		t.Error("the recipe's main was written")
	}

	again, err := carryDroppedParts(t.Context(), hqc, lab.stateDir, labApp, draft.Change.Number, "Take press out", "take-press", hq.ChangeBase{}, map[string]string{"app": head, hq.RecipeRepo: removal.head})
	if err != nil || again.head != "" {
		t.Errorf("the hand-over again = %+v, %v; want nothing written over a branch that holds the removal", again, err)
	}
}

// witness: internal/tools/draft_part_removal.go | return kept.FindEntry(setup) != nil }) → return kept.FindEntry(setup) == nil })
func TestCarryDroppedParts_NPKeepsParts_ADraftDroppingNoSetupWritesNothing(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	hqc, err := hq.Open(lab.hq.client(), lab.birth.d.identity())
	if err != nil {
		t.Fatal(err)
	}
	appURL, err := hqc.RepoURL(labApp, "app")
	if err != nil {
		t.Fatal(err)
	}
	lab.hq.landOnMain("app", map[string]string{"zerops.yaml": takeOutZeropsYAML})
	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{hq.RecipeTierPaths[hq.RecipeTierStage]: takeOutTier(appURL, false)})
	draft, err := hqc.OpenChange(t.Context(), "app", "Polish the site", "polish")
	if err != nil {
		t.Fatal(err)
	}
	head := lab.hq.pushAppBranch("polish", map[string]string{"index.js": "console.log('polished')\n"})

	removal, err := carryDroppedParts(t.Context(), hqc, lab.stateDir, labApp, draft.Change.Number, "Polish the site", "polish", hq.ChangeBase{}, map[string]string{"app": head})

	if err != nil || removal.head != "" || removal.line != "" {
		t.Errorf("removal = %+v, %v; want nothing for a Draft that keeps every setup", removal, err)
	}
	if lab.refHead(hq.RecipeRepo, "refs/heads/polish") != "" {
		t.Error("the recipe repository gained the Draft's branch")
	}
	if code := lab.hq.codeChangeOn(hq.RecipeRepo, "polish"); code != nil && slices.Contains(code.Joined, hq.RecipeRepo) {
		t.Error("the recipe repository joined a Draft that takes nothing out")
	}
}

// The Draft added the part shop itself and took its setup out again, while
// main's tiers name press, whose setup main's own code no longer declares.
//
// witness: internal/tools/draft_part_removal.go | return !held && d.declares != nil → return d.declares != nil
// witness: internal/tools/draft_part_removal.go | len(named) == 0 && !entries { → len(named) == 0 && (entries || !entries) {
func TestCarryDroppedParts_NPUndone_APartTheDraftAddedAndRemovedLeavesItsTiers(t *testing.T) {
	t.Parallel()
	lab, hqc, draft, head, bodies := takeOutLab(t)
	appURL, err := hqc.RepoURL(labApp, "app")
	if err != nil {
		t.Fatal(err)
	}
	lab.hq.landOnMain("app", map[string]string{"zerops.yaml": takenOutZeropsYAML})
	added := map[string]string{}
	for path, body := range bodies {
		added[path] = bundle.StampTier(body+"  - hostname: shop\n    type: nodejs@22\n    buildFromGit: "+appURL+"\n    zeropsSetup: shop\n", labMate)
	}
	entries := lab.hq.pushBranch(hq.RecipeRepo, hqBase, "take-press", added)

	removal, err := carryDroppedParts(t.Context(), hqc, lab.stateDir, labApp, draft.Change.Number, "Take press out", "take-press", hq.ChangeBase{}, map[string]string{"app": head, hq.RecipeRepo: entries})

	if err != nil || removal.head == "" || !strings.Contains(removal.line, "shop") || strings.Contains(removal.line, "press,") || strings.Contains(removal.line, "production") {
		t.Fatalf("removal = %+v, %v; want shop taken out, and nothing said of production", removal, err)
	}
	for _, path := range hq.RecipeTierPaths {
		body := lab.fileAt(hq.RecipeRepo, "refs/heads/take-press", path)
		if strings.Contains(body, "hostname: shop\n") || !strings.Contains(body, "zeropsSetup: press") {
			t.Errorf("%s on the Draft's branch =\n%s\nwant press as main holds it, and no shop", path, body)
		}
	}
}

// witness: internal/ops/bundle/group_parts.go | vaultOnly || reflect.DeepEqual(kept, stood) { → vaultOnly && false {
func TestDraftTierRepair_NPTakeOutClash_TheRepairKeepsWhatTheDraftTookOut(t *testing.T) {
	t.Parallel()
	lab, hqc, draft, head, bodies := takeOutLab(t)
	if _, err := carryDroppedParts(t.Context(), hqc, lab.stateDir, labApp, draft.Change.Number, "Take press out", "take-press", hq.ChangeBase{}, map[string]string{"app": head}); err != nil {
		t.Fatalf("carry: %v", err)
	}
	// A sibling's change lands a cache on the recipe's main after the
	// Draft's removal: the Draft's branch there no longer merges.
	cached := map[string]string{}
	for path, body := range bodies {
		cached[path] = body + "  - hostname: cache\n    type: valkey@7.2\n    mode: NON_HA\n"
	}
	lab.hq.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "Add the cache", cached)
	app := labApp
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{{
		Number: draft.Change.Number, State: hq.ChangeOpen, Branch: "take-press", Standing: toldWhileWorking(),
		Repos: []hq.ChangeRepo{{Repo: "app"}, {Repo: hq.RecipeRepo, Mergeability: hq.MergeConflict}},
	}}})

	lines := draftTierRepairTurn(t.Context(), hqc, state, "")

	if len(lines) != 1 || !strings.Contains(lines[0], "zcp merged main in") {
		t.Fatalf("lines = %q, want the repair said", lines)
	}
	for tier, path := range hq.RecipeTierPaths {
		body := lab.fileAt(hq.RecipeRepo, "refs/heads/take-press", path)
		gone, kept := []string{"press"}, []string{"cache", "site"}
		if tier == hq.RecipeTierMate {
			gone, kept = []string{"pressstage", "presspool"}, []string{"cache", "sitestage", "sitepool"}
		}
		for _, host := range gone {
			if strings.Contains(body, "hostname: "+host+"\n") {
				t.Errorf("%s on the Draft's branch holds %s again after the repair:\n%s", path, host, body)
			}
		}
		for _, host := range kept {
			if !strings.Contains(body, "hostname: "+host+"\n") {
				t.Errorf("%s on the Draft's branch lacks %s after the repair:\n%s", path, host, body)
			}
		}
	}
}

// witness: internal/tools/draft_tier_repair.go | slices.Contains(setups, r.SetupName) { → !slices.Contains(setups, r.SetupName) {
func TestDraftTierRepair_NPDropAsked_KeepingAPartWhoseSetupTheCodeDropsSaysWhatItCosts(t *testing.T) {
	t.Parallel()
	lab, hqc, draft, head, bodies := takeOutLab(t)
	removal, err := carryDroppedParts(t.Context(), hqc, lab.stateDir, labApp, draft.Change.Number, "Take press out", "take-press", hq.ChangeBase{}, map[string]string{"app": head})
	if err != nil {
		t.Fatalf("carry: %v", err)
	}
	path := hq.RecipeTierPaths[hq.RecipeTierStage]
	lab.hq.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "A newer press", map[string]string{path: strings.Replace(bodies[path], "  - hostname: press\n    type: nodejs@22", "  - hostname: press\n    type: nodejs@24", 1)})
	app := labApp
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{{
		Number: draft.Change.Number, State: hq.ChangeOpen, Branch: "take-press", Standing: toldWhileWorking(),
		Repos: []hq.ChangeRepo{{Repo: "app", Head: &head}, {Repo: hq.RecipeRepo, Head: &removal.head, Mergeability: hq.MergeConflict}},
	}}})

	lines := draftTierRepairTurn(t.Context(), hqc, state, "")

	if len(lines) != 1 || !strings.Contains(lines[0], `the branch: removed it, as this change's code drops the setup "press" it builds: with main's, every release is refused`) {
		t.Errorf("lines = %q, want what keeping main's press costs said with the question", lines)
	}
}

// Another Draft landed the part shop, its setup and its tier entries, after
// this one left main.
//
// witness: internal/tools/draft_part_removal.go | return left != nil && left.FindEntry(setup) == nil → return left != nil && false
func TestCarryDroppedParts_NPLandedSince_APartAnotherDraftLandedMeanwhileStays(t *testing.T) {
	t.Parallel()
	lab, hqc, draft, head, bodies := takeOutLab(t)
	appURL, err := hqc.RepoURL(labApp, "app")
	if err != nil {
		t.Fatal(err)
	}
	lab.hq.landOnMain("app", map[string]string{"zerops.yaml": takeOutZeropsYAML + "  - setup: shop\n    run:\n      start: zsc noop --silent\n"})
	landed := map[string]string{}
	for path, body := range bodies {
		landed[path] = body + "  - hostname: shop\n    type: nodejs@22\n    buildFromGit: " + appURL + "\n    zeropsSetup: shop\n"
	}
	lab.hq.landOnMain(hq.RecipeRepo, landed)

	removal, err := carryDroppedParts(t.Context(), hqc, lab.stateDir, labApp, draft.Change.Number, "Take press out", "take-press", hq.ChangeBase{}, map[string]string{"app": head})

	if err != nil || removal.head == "" {
		t.Fatalf("removal = %+v, %v; want press taken out", removal, err)
	}
	for _, path := range hq.RecipeTierPaths {
		if body := lab.fileAt(hq.RecipeRepo, "refs/heads/take-press", path); !strings.Contains(body, "hostname: shop\n") || strings.Contains(body, "zeropsSetup: press\n") {
			t.Errorf("%s on the Draft's branch =\n%s\nwant shop as main holds it, and no press", path, body)
		}
	}
}

// witness: internal/tools/draft_part_removal.go | !strings.HasPrefix(commit.Message, takeOutTitle) || → !strings.HasPrefix(commit.Message, takeOutTitle) && false ||
// witness: internal/tools/draft_part_removal.go | back[pools.of(was, r.Hostname)] = true → back[pools.of(now, r.Hostname)] = true
func TestCarryDroppedParts_NPGivenBack_APartWhoseSetupsComeBackIsInTheTiersAgain(t *testing.T) {
	t.Parallel()
	lab, hqc, draft, head, bodies := takeOutLab(t)
	entries := ""
	handOver := func(what string) draftRemoval {
		heads := map[string]string{"app": head}
		if entries != "" {
			heads[hq.RecipeRepo] = entries
		}
		removal, err := carryDroppedParts(t.Context(), hqc, lab.stateDir, labApp, draft.Change.Number, "Take press out", "take-press", hq.ChangeBase{}, heads)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		entries = cmp.Or(removal.head, entries)
		return removal
	}
	handOver("the removal")

	head = lab.hq.pushBranch("app", "take-press", "take-press", map[string]string{"zerops.yaml": takeOutZeropsYAML})
	back := handOver("the setups back")

	for path, held := range bodies {
		body := lab.fileAt(hq.RecipeRepo, "refs/heads/take-press", path)
		for _, host := range bundle.TierHostnames(held) {
			if !bundle.TierListsService(body, host) {
				t.Errorf("%s on the Draft's branch lacks %s, whose setup its code declares again (said %q):\n%s", path, host, back.line, body)
			}
		}
		if !zcpsTier(body) {
			t.Errorf("%s on the Draft's branch lost zcp's mark:\n%s", path, body)
		}
	}
	if !strings.Contains(back.line, "press") || strings.Contains(back.line, "production") {
		t.Errorf("line = %q, want press said given back", back.line)
	}

	// A person takes it out of Stage by hand: that stands.
	stage := hq.RecipeTierPaths[hq.RecipeTierStage]
	byHand, err := bundle.RemoveTierService(lab.fileAt(hq.RecipeRepo, "refs/heads/take-press", stage), "press")
	if err != nil {
		t.Fatal(err)
	}
	entries = lab.hq.pushBranch(hq.RecipeRepo, "take-press", "take-press", map[string]string{stage: byHand})
	if again := handOver("a person's own edit"); again.head != "" {
		t.Errorf("the hand-over wrote %+v over what a person took out", again)
	}
}

// witness: internal/tools/draft_part_removal.go | return below != nil && below.FindEntry(setup) == nil → return below != nil && below.FindEntry(setup) == nil && false
func TestCarryDroppedParts_NPTakeOutUnder_APartTheDraftUnderItTakesOutIsNotTakenOutTwice(t *testing.T) {
	t.Parallel()
	lab, hqc, draft, head, _ := takeOutLab(t)
	lab.hq.git(t.Context(), lab.hq.repoDir(labApp, "app"), "update-ref", "refs/changes/9/versions/2/head", head)

	removal, err := carryDroppedParts(t.Context(), hqc, lab.stateDir, labApp, draft.Change.Number, "Polish the site", "take-press", hq.ChangeBase{Number: 9, Version: 2}, map[string]string{"app": head})

	if err != nil || removal.head != "" || removal.line != "" {
		t.Fatalf("removal = %+v, %v; want none: the Draft under it takes press out", removal, err)
	}
}

// The agent deleted the part's dev pool, and zcp its pair's record with it,
// before the Draft was handed over.
//
// witness: internal/tools/draft_part_removal.go | if pool, _, ok := workflow.PoolOfStage(stage); ok && → if pool, _, ok := workflow.PoolOfStage(stage); ok && false &&
func TestCarryDroppedParts_NPPoolGone_APartWhosePoolWasDeletedFirstLeavesWithItsPool(t *testing.T) {
	t.Parallel()
	lab, hqc, draft, head, _ := takeOutLab(t)
	if err := workflow.DeleteServiceMeta(lab.stateDir, "presspool"); err != nil {
		t.Fatal(err)
	}
	mateTier := func() string {
		return lab.fileAt(hq.RecipeRepo, "refs/heads/take-press", hq.RecipeTierPaths[hq.RecipeTierMate])
	}

	removal, err := carryDroppedParts(t.Context(), hqc, lab.stateDir, labApp, draft.Change.Number, "Take press out", "take-press", hq.ChangeBase{}, map[string]string{"app": head})

	if err != nil || removal.head == "" {
		t.Fatalf("removal = %+v, %v; want press taken out", removal, err)
	}
	if got, want := bundle.TierHostnames(mateTier()), []string{"db", "apistage", "sitepool", "sitestage"}; !slices.Equal(got, want) {
		t.Errorf("the AI Agent tier on the Draft's branch lists %q, want %q: every new Mate would create press's pool", got, want)
	}

	head = lab.hq.pushBranch("app", "take-press", "take-press", map[string]string{"zerops.yaml": takeOutZeropsYAML})
	if _, err := carryDroppedParts(t.Context(), hqc, lab.stateDir, labApp, draft.Change.Number, "Take press out", "take-press", hq.ChangeBase{}, map[string]string{"app": head, hq.RecipeRepo: removal.head}); err != nil {
		t.Fatal(err)
	}
	if tier := mateTier(); !bundle.TierListsService(tier, "presspool") || !bundle.TierListsService(tier, "pressstage") {
		t.Errorf("the AI Agent tier lists %q once the Draft declares press again, want its pool and its stage back", bundle.TierHostnames(tier))
	}
}
