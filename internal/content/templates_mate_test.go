package content

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/runtime"
)

// witness: internal/content/templates/agents_shared.md | @in-mate - **The Preview** is what accepting a Draft builds, its one check; Merge takes the change into `main`; Stage and your merged app follow it unless held; a release takes `main` to Production. The card reads Draft, Pull request, main, Production. → @outside-mate - **The Preview** is what accepting a Draft builds, its one check; Merge takes the change into `main`; Stage and your merged app follow it unless held; a release takes `main` to Production. The card reads Draft, Pull request, main, Production.
func TestTemplates_TPPreview_ChatGuidanceNamesThePreviewInMate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		mate bool
	}{
		{name: "Mate", mate: true},
		{name: "standalone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body, err := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: tc.mate}, true)
			if err != nil {
				t.Fatal(err)
			}
			_, words, found := strings.Cut(body, "\n## Words for the person\n")
			if !found {
				t.Fatal("missing chat vocabulary")
			}
			words, _, _ = strings.Cut(words, "\n## ")
			if preview := strings.Contains(words, "\n- **The Preview** "); preview != tc.mate {
				t.Errorf("chat vocabulary uses the Mate Preview label = %t, want %t", preview, tc.mate)
			}
		})
	}
}

// witness: internal/content/templates/agents_git_host.md | one Draft for all, a Draft for each, or separate tasks on the board → a Draft for each
// witness: internal/knowledge/playbooks/board.md | one task holding all of them, or a task for each → a task for each
func TestTemplates_TPSplit_AsksOnceHowToSplitSeveralPieces(t *testing.T) {
	t.Parallel()
	agents, err := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, false)
	if err != nil {
		t.Fatalf("render Mate guidance: %v", err)
	}
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("load embedded knowledge: %v", err)
	}
	board, err := store.Get("zerops://playbooks/board")
	if err != nil {
		t.Fatalf("read the board playbook: %v", err)
	}
	for _, tc := range []struct{ name, body, choices string }{
		{"rendered Mate AGENTS.md", agents, "ask once before starting, naming the pieces, with your question tool where you have one (else one short question in your reply): one Draft for all, a Draft for each, or separate tasks on the board"},
		{"board playbook", board.Content, "ask once first, with your question tool where you have one (else one short question in your reply): one task holding all of them, or a task for each"},
	} {
		if !strings.Contains(strings.Join(strings.Fields(tc.body), " "), tc.choices) {
			t.Errorf("%s does not ask once how to split several pieces: want %q", tc.name, tc.choices)
		}
	}
}

// witness: internal/knowledge/playbooks/board.md | use `zerops_list_mates` only if available → use `zerops_list_mates`
func TestTemplates_TPBoard_OnlyLooksUpAnotherMateWhenAvailable(t *testing.T) {
	t.Parallel()
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("load embedded knowledge: %v", err)
	}
	board, err := store.Get("zerops://playbooks/board")
	if err != nil {
		t.Fatalf("read the board playbook: %v", err)
	}
	for _, tc := range []struct{ name, want string }{
		{"lookup", "use `zerops_list_mates` only if available"},
		{"missing tool", "cannot propose work for another Mate"},
		{"local board", "propose a local task or plan without `mate`"},
	} {
		if !strings.Contains(board.Content, tc.want) {
			t.Errorf("%s: board playbook lacks %q", tc.name, tc.want)
		}
	}
}

// witness: internal/content/templates/agents_shared.md | Share a Preview only knowing its version and access. → Share a Preview as soon as the draft is described.
// witness: internal/content/templates/agents_shared.md | work in progress anyone with it can open → the app
// witness: internal/content/templates/agents_application.md | zerops://atoms/develop-mate-accept → zerops://playbooks/mate-application
func TestTemplates_TP1_MateDraftAndApp(t *testing.T) {
	t.Parallel()

	agents, err := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, true)
	if err != nil {
		t.Fatalf("render Mate guidance: %v", err)
	}
	standalone, err := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp"}, true)
	if err != nil {
		t.Fatalf("render standalone guidance: %v", err)
	}
	skill, err := ReadGuidedSkillTree()
	if err != nil {
		t.Fatalf("read guided skill: %v", err)
	}
	atoms, err := ReadAllAtoms()
	if err != nil {
		t.Fatalf("read atoms: %v", err)
	}

	texts := make([]struct{ name, body string }, 0, 1+len(skill)+len(atoms))
	texts = append(texts, struct{ name, body string }{"rendered Mate AGENTS.md", agents})
	var prd, review string
	for _, file := range skill {
		texts = append(texts, struct{ name, body string }{file.RelPath, file.Content})
		switch file.RelPath {
		case "phases/prd.md":
			prd = file.Content
		case "phases/review-deploy.md":
			review = file.Content
		}
	}
	for _, atom := range atoms {
		texts = append(texts, struct{ name, body string }{atom.Name, atom.Content})
	}
	const acceptReference = `zerops_knowledge uri="zerops://atoms/develop-mate-accept"`
	for _, tc := range []struct{ name, body string }{
		{"rendered Mate AGENTS.md", agents},
		{"guided PRD", prd},
	} {
		if !strings.Contains(tc.body, acceptReference) {
			t.Errorf("%s lacks the Draft and Preview reference", tc.name)
		}
	}

	// Scan knowledge authored here. Synced recipes, guides and decisions are
	// owned upstream; mailpit is the one recipe authored in this checkout.
	err = filepath.WalkDir("../knowledge", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || (filepath.Ext(path) != ".md" && filepath.Ext(path) != ".yml" && filepath.Ext(path) != ".yaml") {
			return nil
		}
		if strings.HasPrefix(path, filepath.Join("..", "knowledge", "docs")+string(filepath.Separator)) {
			return nil
		}
		if filepath.Dir(path) == filepath.Join("..", "knowledge", "recipes") &&
			filepath.Base(path) != "mailpit.md" && filepath.Base(path) != "mailpit.import.yml" {
			return nil
		}
		body, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		texts = append(texts, struct{ name, body string }{path, string(body)})
		return nil
	})
	if err != nil {
		t.Fatalf("read knowledge corpus: %v", err)
	}
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("load embedded knowledge: %v", err)
	}
	for _, docCase := range []struct {
		uri   string
		wants []string
	}{
		{"zerops://playbooks/hq-git", []string{acceptReference}},
		{"zerops://playbooks/mate-application", []string{acceptReference}},
		{"zerops://playbooks/preview-pane", []string{"stage setup for its part", "Keep an existing setup's name"}},
	} {
		doc, getErr := store.Get(docCase.uri)
		if getErr != nil {
			t.Fatalf("read embedded %s: %v", docCase.uri, getErr)
		}
		body := doc.Description + "\n" + doc.Content
		for _, want := range docCase.wants {
			if !strings.Contains(body, want) {
				t.Errorf("embedded %s lacks %q", docCase.uri, want)
			}
		}
		texts = append(texts, struct{ name, body string }{docCase.uri, body})
	}

	// The standalone AGENTS.md is rendered separately. Shared skill and atom
	// instructions name that environment explicitly when its stage is a preview.
	forbidden := []string{
		"stage service is this mate's preview",
		"stage service is their preview",
		"stage is this mate's preview",
		"stage is their preview",
		"stage is your preview",
		"stage is a preview",
		"this mate's preview of it",
		"stage half is their preview",
		"stage half is your preview",
		"stage half is this mate's preview",
		"stage half is a preview",
		"their preview (the stage half)",
		"preview is the stage",
		"stage half's url instead — still their preview",
		"until a part's stage stands never tell the person that part's preview is up",
		"give the person this mate's preview, with its address",
		"stage's preview variant",
		"give the stage mate's preview variant",
	}
	for _, text := range texts {
		body := strings.ToLower(strings.Join(strings.Fields(text.body), " "))
		for _, phrase := range forbidden {
			if strings.Contains(body, phrase) {
				t.Errorf("%s calls the stage a preview: %q", text.name, phrase)
			}
		}
	}

	for _, want := range []string{"Mate shows preparation", "do not narrate it in chat before a draft is ready"} {
		if !strings.Contains(agents, want) {
			t.Errorf("Mate standup guidance lacks %q", want)
		}
	}
	if !strings.Contains(standalone, "The stage half is **your preview**") {
		t.Error("standalone guidance does not call the stage the person's preview")
	}
	assertMateAddressGuidance(t, agents, standalone)
	_, afterMate, found := strings.Cut(review, "### In a Mate\n")
	if !found {
		t.Fatal("guided review lacks the Mate path")
	}
	mate, outside, found := strings.Cut(afterMate, "### Outside a Mate\n")
	if !found {
		t.Fatal("guided review lacks the standalone path")
	}
	for _, want := range []string{"Commit and push", "describe", "Draft handover"} {
		if !strings.Contains(mate, want) {
			t.Errorf("guided Mate handover lacks %q", want)
		}
	}
	if strings.Contains(mate, "zerops_deploy") {
		t.Error("guided Mate handover names zerops_deploy")
	}
	if !strings.Contains(review, `In a Mate, follow the Draft handover and "Words for the person".`) {
		t.Error("guided narration does not use the Draft handover")
	}
	for _, want := range []string{"checkpoint", "zerops_deploy", "zerops_verify"} {
		if !strings.Contains(outside, want) {
			t.Errorf("standalone guided review lacks %q", want)
		}
	}
}

func assertMateAddressGuidance(t *testing.T, agents, standalone string) {
	t.Helper()
	for _, want := range []string{
		"Call work in progress a **Draft** and name it by its number, \"#N\".",
		"Every reply on a ready Draft, a small change's included, comes in three short parts in the person's words: what you made, what to try, what you chose for them.",
		"Files, configuration, ports and checks go in its description, never in the reply.",
		"Unasked, write no host; build none.",
		"Asked for a link before Merge, give the Draft's `draftUrl` (`zerops_dev_server` status), work in progress anyone with it can open; without one \"#N\", its card.",
		"Share a Preview only knowing its version and access.",
		"After Merge link your merged app in words, at its stage service's address from `zerops_discover`.",
		"\"stage\" means only Stage.",
		"**The Preview** is what accepting a Draft builds, its one check; Merge takes the change into `main`; Stage and your merged app follow it unless held; a release takes `main` to Production.",
		"The card reads Draft, Pull request, main, Production.",
		"Other addresses: Mate’s **Addresses**.",
	} {
		if !strings.Contains(agents, want) {
			t.Errorf("Mate address guidance lacks %q", want)
		}
	}
	for _, unwanted := range []string{"Mate’s **Addresses**", "link your merged app"} {
		if strings.Contains(standalone, unwanted) {
			t.Errorf("standalone guidance contains Mate address instruction %q", unwanted)
		}
	}
}

// A person's branch GitHub holds and origin does not is continued, never
// started anew from main (maintainer 12-12): the Mate's AGENTS.md says it where
// a Mate reads it, beside the hq-git playbook's fuller words.
// witness: internal/content/templates/agents_git_host.md | take that branch from GitHub, never start it anew from `main` → acquire it from `main`
func TestTemplates_TPBranch_ContinueInThePersonsBranchTakesItFromGitHub(t *testing.T) {
	t.Parallel()
	agents, err := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, false)
	if err != nil {
		t.Fatalf("render Mate guidance: %v", err)
	}
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("load embedded knowledge: %v", err)
	}
	git, err := store.Get("zerops://playbooks/hq-git")
	if err != nil {
		t.Fatalf("read the hq-git playbook: %v", err)
	}
	for _, tc := range []struct {
		name, body string
		wants      []string
	}{
		{"rendered Mate AGENTS.md", agents, []string{"Asked to continue in a branch of the person's", "never start it anew from `main`", "fetch <GitHub address> <branch> && zcp git <host> merge FETCH_HEAD"}},
		{"hq-git playbook", git.Content, []string{"is continued, never copied into a new branch", "open-change branch=\"X\"", "no change's branch"}},
	} {
		body := strings.Join(strings.Fields(tc.body), " ")
		for _, want := range append(tc.wants, "only with `origin.mode=github`", "Never fetch from `historicalOrigin`") {
			if !strings.Contains(body, want) {
				t.Errorf("%s: want %q", tc.name, want)
			}
		}
	}
}

// witness: internal/content/templates/agents_git_host.md | never the repository's gate, a test suite, a build or a deploy → or the repository's gate when you think it needed
// witness: internal/content/templates/agents_git_host.md | a save shows and offers nothing → a save offers the change
func TestTemplates_TPDraftCopy_AgentsKeepsTheDraftAsTheRunningCopy(t *testing.T) {
	t.Parallel()
	flat := mateAgentsFlat(t)
	for _, want := range []string{
		"A Draft is you editing your own running copy",
		"a save shows and offers nothing",
		"one run of at most about 30 s",
		"never the repository's gate, a test suite, a build or a deploy",
		"its suite or gate is its CI on the pull request",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("Mate AGENTS.md lacks %q", want)
		}
	}
	for _, gone := range []string{"checks.json", "check=true", "stage check", "Describe each pushed revision", "The built app, not the dev server"} {
		if strings.Contains(flat, gone) {
			t.Errorf("Mate AGENTS.md still says %q", gone)
		}
	}
}

// witness: internal/content/templates/agents_git_host.md | only after your next handover → on a retry
// witness: internal/content/templates/agents_git_host.md | handover=true parts="<part>,…" → handover=true
// witness: internal/content/templates/agents_git_host.md | Acceptance ends the Draft's dev copies → Acceptance keeps the Draft's dev copies
// witness: internal/content/templates/agents_git_host.md | one to three of your screenshots → a line about it
// witness: internal/content/templates/agents_git_host.md | screenshot the page you reached → record the page you reached
// witness: internal/content/templates/agents_git_host.md | try=[{setup, path, caption} of each page to open] → try=<the pages>
func TestTemplates_TPHandover_AgentsEndsADraftWithAHandover(t *testing.T) {
	t.Parallel()
	flat := mateAgentsFlat(t)
	for _, want := range []string{
		"A Draft ends with a commit and your handover",
		"handover=true parts=\"<part>,…\" try=[{setup, path, caption} of each page to open]",
		"`parts` are the parts your commits change",
		"A passing Acceptance ends the Draft's dev copies: work after it acquires the branch again",
		"What a merge of `main` brought is main's",
		"read `zerops_check_log` for that revision",
		"a failed build runs again only after your next handover",
		"Never a bare dev copy address",
		"screenshot the page you reached (`screenshot: true`)",
		"where a page shows it, one to three of your screenshots",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("Mate AGENTS.md lacks %q", want)
		}
	}
}

// witness: internal/content/templates/agents_git_host.md | ask which one by its title → pick the newest
func TestTemplates_TPWhichDraft_AgentsAsksWhichDraftByTitle(t *testing.T) {
	t.Parallel()
	flat := mateAgentsFlat(t)
	for _, want := range []string{
		"With several open Drafts and no target named, ask which one by its title.",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("Mate AGENTS.md lacks %q", want)
		}
	}
}

// mateAgentsFlat is a Mate's AGENTS.md with its whitespace folded.
func mateAgentsFlat(t *testing.T) string {
	t.Helper()
	agents, err := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, false)
	if err != nil {
		t.Fatalf("render Mate guidance: %v", err)
	}
	return strings.Join(strings.Fields(agents), " ")
}

// A repository's own rules bind its code, and in a Mate its workflow steps are
// carried out by what the Mate runs (Karel 12-17).
// witness: internal/content/templates/agents_container.md | read them before your first edit there → read them when it helps
// witness: internal/content/templates/agents_git_host.md | a step the person wants their way is done their way → a step is always done Mate's way
// witness: internal/content/templates/agents_git_host.md | its suite or gate is its CI on the pull request → its suite or gate runs in the lease
func TestTemplates_TPRepoRules_ReposRulesAreFollowedByMatesMeans(t *testing.T) {
	t.Parallel()
	mate, err := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp", MateEnabled: true}, false)
	if err != nil {
		t.Fatalf("render Mate guidance: %v", err)
	}
	standalone, err := BuildAgentsMD(runtime.Info{InContainer: true, ServiceName: "zcp"}, false)
	if err != nil {
		t.Fatalf("render standalone guidance: %v", err)
	}
	read := "a checkout's own `AGENTS.md`, `CLAUDE.md` and `CONTRIBUTING` bind its code: read them before your first edit there"
	ways := []string{
		"read for what they ask and why, by the Mate's means: its local dev server is the Draft's,",
		"Say once what Mate does differently; a step the person wants their way is done their way.",
		"its suite or gate is its CI on the pull request",
	}
	for _, tc := range []struct {
		name, body string
		wantWays   bool
	}{
		{"Mate", mate, true},
		{"standalone container", standalone, false},
	} {
		body := strings.Join(strings.Fields(tc.body), " ")
		if !strings.Contains(body, read) {
			t.Errorf("%s: lacks %q", tc.name, read)
		}
		for _, w := range ways {
			if strings.Contains(body, w) != tc.wantWays {
				t.Errorf("%s: contains %q = %v, want %v", tc.name, w, !tc.wantWays, tc.wantWays)
			}
		}
	}
}

// witness: internal/content/templates/agents_git_host.md | gone from the merged app at once → gone from that copy
func TestTemplates_TPOneDatabase_AgentsSaysACopysMigrationReachesTheMergedApp(t *testing.T) {
	t.Parallel()
	if want := "gone from the merged app at once, before anyone accepts"; !strings.Contains(mateAgentsFlat(t), want) {
		t.Errorf("Mate AGENTS.md lacks %q", want)
	}
}
