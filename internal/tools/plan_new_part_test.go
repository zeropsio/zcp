package tools

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// newPartTier is a tier of the recipe on main: a database and one part, api,
// built from another repository.
const newPartTier = "services:\n  - hostname: db\n    type: postgresql@18\n  - hostname: apistage\n    type: nodejs@22\n    buildFromGit: https://example.invalid/acme/api\n    zeropsSetup: api\n"

// newPartLab is a Mate whose repository "app" holds code on main without a
// dev pool's setups, beside the application's recipe repository, and the
// birth of a plan adding the part "site" to it.
type newPartLab struct {
	*hqLab
	birth *pooledBirth
	parts []pooledPlanPart
}

// newNewPartLab is the lab with the recipe repository's main holding the
// tiers when tiers is set, else unborn.
func newNewPartLab(t *testing.T, tiers bool) *newPartLab {
	t.Helper()
	return newNewPartLabOn(t, tiers, map[string]string{"index.js": "console.log('app')\n"})
}

// newNewPartLabOn is the lab with app's main holding files, or HQ's empty
// first commit for none.
func newNewPartLabOn(t *testing.T, tiers bool, files map[string]string) *newPartLab {
	t.Helper()
	f := newFakeHQ(t)
	lab := newHQLabWithHQ(t, f)
	if files == nil {
		f.seed("app")
	} else {
		f.landAs("app", "Ada", "ada@example.invalid", "The app", files)
	}
	if tiers {
		bodies := map[string]string{}
		for _, path := range hq.RecipeTierPaths {
			bodies[path] = newPartTier
		}
		f.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "The recipe", bodies)
	} else {
		f.unbornRecipe()
	}
	lab.snapshotMate(t.Context())
	rt := lab.rt
	rt.ServiceName = "zcp"
	birth := &pooledBirth{d: standupDeps{
		batch:    batchDeployer{client: lab.mock, httpClient: f.client(), projectID: labMate, rtInfo: rt, stateDir: lab.stateDir},
		identity: func() hq.Identity { return hqIdentity(rt) },
	}, progress: newStandupProgress(nil), composeDraft: composeNewPartTiers}
	return &newPartLab{hqLab: lab, birth: birth, parts: pooledPartsFromPlan(pooledParts("site"))}
}

// composeNewPartTiers is the recipe composed with the Draft's parts: every
// tier holds main's services and, for each part, its dev pool and its stage
// built from the part's repository for the part's setup.
func composeNewPartTiers(_ context.Context, draft []bundle.GroupRuntime) (draftComposition, error) {
	var body strings.Builder
	body.WriteString(newPartTier)
	for _, r := range draft {
		body.WriteString("  - hostname: " + r.DevHostname + "\n    type: nodejs@22\n    zeropsSetup: " + r.SetupName + "\n")
		for _, s := range r.Stages {
			body.WriteString("  - hostname: " + s.Hostname + "\n    type: nodejs@22\n    buildFromGit: " + r.RepoURL + "\n    zeropsSetup: " + s.SetupName + "\n")
		}
	}
	files := make([]recipe.File, 0, len(hq.RecipeTierPaths))
	for _, path := range hq.RecipeTierPaths {
		files = append(files, recipe.File{Path: path, Body: body.String()})
	}
	return draftComposition{files: files, runtimes: draft}, nil
}

// leaseBranch makes this process's conversation hold a lease of the pool
// "apipool" on branch, as an acquire records it.
func (l *newPartLab) leaseBranch(branch string) {
	l.t.Helper()
	writeLeaseRecordFile(l.t, l.stateDir, "apipool", "svc-pool", "c-abc", 1, branch)
	recordLeaseSessions(l.stateDir, []ops.LeaseView{{Alias: "apipool-1", AcquiredAt: "2026-10-23T18:00:00Z"}})
}

// plan runs the birth's step that seeds or checks main for the plan.
func (l *newPartLab) plan() error {
	l.t.Helper()
	hqc, err := hq.Open(l.hq.client(), l.birth.d.identity())
	if err != nil {
		l.t.Fatal(err)
	}
	if err := l.birth.seedOrCheckMain(l.t.Context(), hqc, labApp, "app", l.parts, nil); err != nil {
		return err
	}
	l.birth.main.readListed(l.t.Context(), hqc, labApp, "app")
	return nil
}

// refHead is where ref is in the application's repository repo, "" when
// it is not there.
func (l *newPartLab) refHead(repo, ref string) string {
	l.t.Helper()
	out, err := l.hq.lab.output(l.t.Context(), "git", "-C", l.hq.repoDir(labApp, repo), "rev-parse", "-q", "--verify", ref)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// fileAt is path at ref in the application's repository repo.
func (l *newPartLab) fileAt(repo, ref, path string) string {
	l.t.Helper()
	return l.hq.git(l.t.Context(), l.hq.repoDir(labApp, repo), "show", ref+":"+path)
}

// NP-DRAFT — On a main holding code without a new part's setups, the plan
// writes them on the branch of the Draft the calling conversation's lease
// holds, opened there as the Mate's change; main is written nothing.
// witness: internal/tools/pooled_draft.go | opened, err = repos.Once().OpenChange(ctx, repository, title, branch) → opened, err = repos.Once().OpenChange(ctx, repository, title, "")
func TestPlanNewPart_NPDraft_TheSetupsGoOnTheDraftsBranch(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, false)
	lab.leaseBranch("add-site")
	mainBefore := lab.refHead("app", "refs/heads/main")

	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}

	if got := lab.refHead("app", "refs/heads/main"); got != mainBefore {
		t.Errorf("main moved from %s to %s: the setups went on main, not on the Draft", mainBefore, got)
	}
	if lab.refHead("app", "refs/heads/add-site") == "" {
		t.Fatal("the lease's branch add-site holds nothing: the setups are not on the conversation's Draft")
	}
	zerops := lab.fileAt("app", "refs/heads/add-site", "zerops.yaml")
	for _, setup := range []string{"setup: sitepool", "setup: site"} {
		if !strings.Contains(zerops, setup) {
			t.Errorf("the Draft's zerops.yaml lacks %q:\n%s", setup, zerops)
		}
	}
	if change := lab.hq.answeredOpen("app", "add-site"); change == nil {
		t.Error("no change of the Mate is open on add-site in app")
	}
	if d := lab.birth.draft; d == nil || d.branch != "add-site" || d.byDefault {
		t.Errorf("draft = %+v, want the lease's branch add-site", d)
	}
}

// NP-NO-LEASE — A conversation holding no lease while no Draft is
// open in the repository gets the Mate's default change: the setups go on the
// branch HQ names for it.
// witness: internal/tools/pooled_draft.go | byDefault: leased == "", apart → byDefault: false, apart
func TestPlanNewPart_NPNoLease_APlanWithNoLeaseGoesOnTheMatesDefaultChange(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, false)

	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}

	d := lab.birth.draft
	if d == nil || !d.byDefault || d.branch != "mate/"+labMate+"/1" {
		t.Fatalf("draft = %+v, want the Mate's default change on mate/%s/1", d, labMate)
	}
	if !strings.Contains(lab.fileAt("app", "refs/heads/"+d.branch, "zerops.yaml"), "setup: sitepool") {
		t.Errorf("the default change's branch %s lacks the pool's setup", d.branch)
	}
}

// NP-OWN-DRAFT — A plan of a conversation holding no lease never joins an
// open Draft of other work: its parts get a Draft of their own, cut from
// main, on a branch named after the first of them and this Mate's project that
// nothing stands on, and the same plan sent again, by any conversation, finds
// that Draft; a part the same conversation plans next goes onto the Draft it
// opened.
// witness: internal/tools/pooled_draft.go | own := base + "-" + shortProject(b.d.batch.projectID) → own := base
// witness: internal/tools/pooled_draft.go | 	if len(open) == 0 { → 	if true {
// witness: internal/tools/pooled_draft.go | 		if !left { → 		if !left || n > 0 {
// witness: internal/tools/pooled_draft.go | c.Title == title → false
// witness: internal/tools/pooled_draft.go | if c.Branch == born { → if c.Branch == born && false {
func TestPlanNewPart_NPOwnDraft_ANewConversationsPartNeverJoinsAnUnrelatedDraft(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.birth.d.born = &bornDrafts{}
	// Another conversation's work: the Mate's default change, open and pushed.
	unrelated := lab.hq.openUnrelated(t)
	lab.snapshotMate(t.Context())
	before := lab.refHead("app", "refs/heads/"+unrelated)
	// A closed Draft of an earlier try left its branch.
	lab.hq.git(t.Context(), lab.hq.repoDir(labApp, "app"), "update-ref", "refs/heads/add-site-pmate", lab.refHead("app", "refs/heads/main"))

	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}

	d := lab.birth.draft
	if d == nil || d.branch != "add-site-pmate-2" || !strings.Contains(d.words(), "apart from #1") {
		t.Fatalf("draft = %+v, want one of its own on add-site-pmate-2, said apart from #1", d)
	}
	if got := lab.refHead("app", "refs/heads/"+unrelated); got != before {
		t.Errorf("the unrelated Draft moved from %s to %s", before, got)
	}
	number := d.number

	// The same conversation's next part, no lease taken yet.
	lab.snapshotMate(t.Context())
	site := lab.parts
	lab.parts = pooledPartsFromPlan(pooledParts("docs"))
	if err := lab.plan(); err != nil {
		t.Fatalf("the conversation's next part: %v", err)
	}
	if d := lab.birth.draft; d.number != number {
		t.Errorf("the conversation's next part went on #%d, want its own Draft #%d", d.number, number)
	}

	// The first plan again, from another conversation.
	lab.parts, lab.birth.d.born = site, &bornDrafts{}
	if err := lab.plan(); err != nil {
		t.Fatalf("the plan sent again: %v", err)
	}
	if d := lab.birth.draft; d.number != number || lab.hq.openCount("app") != 2 {
		t.Errorf("the plan sent again went on #%d with %d open, want #%d and 2", d.number, lab.hq.openCount("app"), number)
	}

	// A plan whose setups never reached the Draft it opened, sent again by
	// another conversation.
	lab.parts, lab.birth.d.born = pooledPartsFromPlan(pooledParts("blog")), &bornDrafts{}
	lab.hq.refuseWith(http.StatusServiceUnavailable, "unavailable", "", 1, func(r *http.Request) bool {
		return strings.Contains(r.URL.Path, "/app.git") && strings.Contains(r.URL.Path, "git-receive-pack")
	})
	if err := lab.plan(); err == nil {
		t.Fatal("the plan passed though the push of its setups failed")
	}
	lab.snapshotMate(t.Context())
	lab.birth.d.born = &bornDrafts{}
	if err := lab.plan(); err != nil {
		t.Fatalf("the plan sent again after its push failed: %v", err)
	}
	if open := lab.hq.openCount("app"); open != 3 {
		t.Errorf("%d Drafts are open after the plan was sent again, want the 3 it left", open)
	}
}

// NP-OWN-DRAFT-FULL — With as many Drafts open as HQ keeps a Mate, a plan of
// a conversation holding no lease is refused with nothing written, naming the
// open Drafts of every repository and the two ways on: a lease of the Draft the part belongs
// with, or one Draft merged or closed.
// witness: internal/tools/pooled_draft.go | refused.Reason == reasonTooManyOpen → false
func TestPlanNewPart_NPOwnDraftFull_NoRoomForADraftNamesTheWays(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, false)
	lab.hq.openUnrelated(t)
	lab.hq.openElsewhere("web", "fix-docs")
	lab.snapshotMate(t.Context())
	lab.hq.refuseWith(http.StatusConflict, "conflict", reasonTooManyOpen, 1, func(r *http.Request) bool {
		return r.Method == http.MethodPost && r.URL.Path == "/api/mate/changes"
	})

	err := lab.plan()

	var refusal *platform.PlatformError
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "#1") || !strings.Contains(refusal.Message, "#2") || !strings.Contains(refusal.Suggestion, "Acquire a lease") {
		t.Fatalf("plan = %+v, want a refusal naming #1 and web's #2, and the lease of a Draft", err)
	}
}

// NP-OWN-DRAFT-NAME — A branch names one open change in the whole
// application, so the parts' Draft passes a name an open change holds: the
// Mate's own in another repository, which HQ would join, and another Mate's,
// which HQ refuses.
// witness: internal/tools/pooled_draft.go | hq.ChangeIsOpen(c.State) && c.Branch == branch }) { → false }) {
// witness: internal/tools/pooled_draft.go | refused.Reason != reasonBranchTaken { → true {
func TestPlanNewPart_NPOwnDraftName_ANameHeldElsewhereIsPassed(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, false)
	lab.hq.openUnrelated(t)
	lab.hq.openElsewhere("web", "add-site-pmate")
	lab.hq.openForAnotherMate("app", "add-site-pmate-2")
	lab.snapshotMate(t.Context())

	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}

	if d := lab.birth.draft; d == nil || d.branch != "add-site-pmate-3" || d.number == 2 {
		t.Fatalf("draft = %+v, want one of its own on add-site-pmate-3", d)
	}
}

// NP-OWN-DRAFT-REPAIR — A plan whose part's broken pool main holds asks for
// the fix on a Draft of its own, never on an open Draft of other work, whose
// branch holds that pool only as main does.
// witness: internal/tools/pooled_draft.go | full, c.Branch, drafted) → full, c.Branch, named)
func TestPlanNewPart_NPOwnDraftRepair_MainsBrokenPoolIsNotFixedOnOtherWork(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, false)
	lab.birth.d.born = &bornDrafts{}
	lab.hq.landAs("app", "Ada", "ada@example.invalid", "Ada's pool", map[string]string{"zerops.yaml": sitePoolYAML(t, lab.parts, true)})
	lab.hq.openUnrelated(t)
	lab.snapshotMate(t.Context())

	// Sent twice: the second finds the Draft the first opened.
	for range 2 {
		err := lab.plan()
		var refusal *platform.PlatformError
		if !errors.As(err, &refusal) || !strings.Contains(refusal.Suggestion, "git push origin add-site-pmate") {
			t.Fatalf("plan = %+v, want the fix named on the parts' own branch add-site-pmate", err)
		}
		lab.snapshotMate(t.Context())
	}
	if n := lab.hq.openCount("app"); n != 2 {
		t.Errorf("%d changes are open, want the other work's and the repair's", n)
	}
}

// openElsewhere is the Mate's own change #2, open in repo on branch.
func (f *fakeHQ) openElsewhere(repo, branch string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := "2026-10-23T18:00:00Z"
	f.changes = append(f.changes, labChange{Change: hq.Change{AppID: f.appID, Number: 2, MateProjectID: labMate, Title: "Another repository's work",
		Branch: "refs/heads/" + branch, State: hq.ChangeOpen, OpenedAt: now, UpdatedAt: now}, Repo: repo, Mergeability: "unknown"})
	f.writeRefs()
}

// openUnrelated opens the Mate's default change in app with work pushed on
// it, and answers its branch.
func (f *fakeHQ) openUnrelated(t *testing.T) string {
	t.Helper()
	const title = "Fix the login"
	f.mu.Lock()
	defer f.mu.Unlock()
	branch := "mate/" + labMate + "/1"
	now := "2026-10-23T18:00:00Z"
	f.changes = append(f.changes, labChange{Change: hq.Change{AppID: f.appID, Number: 1, MateProjectID: labMate, Title: title,
		Branch: "refs/heads/" + branch, State: hq.ChangeOpen, OpenedAt: now, UpdatedAt: now}, Repo: "app", Mergeability: "unknown"})
	dir := f.repoDir(labApp, "app")
	f.git(t.Context(), dir, "update-ref", "refs/heads/"+branch, strings.TrimSpace(f.git(t.Context(), dir, "commit-tree", "-p", "refs/heads/main", "-m", title, "refs/heads/main^{tree}")))
	f.writeRefs()
	return branch
}

// NP-EMPTY-KEPT — A repository kept on GitHub whose main is still HQ's
// empty first commit gets no seed, which HQ's Core never lands into a
// repository GitHub mirrors: the parts ride on the Draft, its branch cut
// from that first commit, and main is written nothing. A first push from
// outside that lands on main meanwhile leaves the same Draft carrying them,
// written nothing again.
// witness: internal/tools/pooled_part.go | case github != nil: → case false:
func TestPlanNewPart_NPEmptyKept_AnEmptyRepositoryKeptOnGitHubCarriesThePartsOnTheDraft(t *testing.T) {
	t.Parallel()
	lab := newNewPartLabOn(t, false, nil)
	lab.hq.mu.Lock()
	lab.hq.origins["app"] = hq.RepoOrigin{URL: "https://github.com/acme/app", Mode: hq.OriginOnGitHub}
	lab.hq.mu.Unlock()
	lab.snapshotMate(t.Context())
	root := lab.refHead("app", "refs/heads/main")

	if err := lab.plan(); err != nil {
		t.Fatalf("plan onto an empty repository kept on GitHub: %v", err)
	}

	d := lab.birth.draft
	if d == nil || !d.byDefault || d.branch != "mate/"+labMate+"/1" {
		t.Fatalf("draft = %+v, want the Mate's default change on mate/%s/1", d, labMate)
	}
	zerops := lab.fileAt("app", "refs/heads/"+d.branch, "zerops.yaml")
	for _, want := range []string{"setup: sitepool", "setup: site\n"} {
		if !strings.Contains(zerops, want) {
			t.Errorf("the Draft's zerops.yaml lacks %q:\n%s", want, zerops)
		}
	}
	head := lab.refHead("app", "refs/heads/"+d.branch)
	if parent := lab.refHead("app", head+"^"); parent != root {
		t.Errorf("the Draft's setups sit on %s, want HQ's empty first commit %s", parent, root)
	}
	if got := lab.refHead("app", "refs/heads/main"); got != root {
		t.Errorf("main moved from %s to %s", root, got)
	}
	lab.hq.mu.Lock()
	for _, c := range lab.hq.changes {
		if c.Title == ops.SeedTitle {
			t.Errorf("the seed was opened as #%d, which HQ never lands into a repository GitHub mirrors", c.Number)
		}
	}
	lab.hq.mu.Unlock()

	lab.hq.landAs("app", "Ada", "ada@example.invalid", "First push on GitHub", map[string]string{"index.js": "console.log('app')\n"})
	outside := lab.refHead("app", "refs/heads/main")
	lab.snapshotMate(t.Context())
	if err := lab.plan(); err != nil {
		t.Fatalf("plan again after a first push from outside: %v", err)
	}
	if again := lab.birth.draft; again == nil || again.branch != d.branch {
		t.Fatalf("draft = %+v, want the same change on %s", again, d.branch)
	}
	if got := lab.refHead("app", "refs/heads/"+d.branch); got != head {
		t.Errorf("the Draft's branch moved from %s to %s: its setups were written twice", head, got)
	}
	if got := lab.refHead("app", "refs/heads/main"); got != outside {
		t.Errorf("main moved from the outside push %s to %s", outside, got)
	}
}

// NP-EMPTY-APP — A new empty repository of an app whose recipe stands gets no
// seed: the parts ride on the Draft, whose recipe branch carries their tier
// entries, and neither main moves.
// witness: internal/tools/pooled_part.go | 		if stands { → 		if stands && false {
func TestPlanNewPart_NPEmptyApp_ANewRepositoryOfAStandingAppRidesOnTheDraft(t *testing.T) {
	t.Parallel()
	lab := newNewPartLabOn(t, true, nil)
	root, recipeMain := lab.refHead("app", "refs/heads/main"), lab.refHead(hq.RecipeRepo, "refs/heads/main")

	if err := lab.plan(); err != nil {
		t.Fatalf("plan onto a new repository of an app that stands: %v", err)
	}

	d := lab.birth.draft
	if d == nil {
		t.Fatal("no Draft carries the parts")
	}
	if zerops := lab.fileAt("app", "refs/heads/"+d.branch, "zerops.yaml"); !strings.Contains(zerops, "setup: sitepool") {
		t.Errorf("the Draft's zerops.yaml lacks the part's pool:\n%s", zerops)
	}
	stage := hq.RecipeTierPaths[hq.RecipeTierStage]
	if tier := lab.fileAt(hq.RecipeRepo, "refs/heads/"+d.branch, stage); !strings.Contains(tier, "hostname: sitestage") {
		t.Errorf("the Draft's Stage tier lacks the part:\n%s", tier)
	}
	if got := lab.refHead("app", "refs/heads/main"); got != root {
		t.Errorf("the repository's main moved from %s to %s", root, got)
	}
	if got := lab.refHead(hq.RecipeRepo, "refs/heads/main"); got != recipeMain {
		t.Errorf("the recipe's main moved from %s to %s", recipeMain, got)
	}
}

// personsRepository is a repository outside GitHub with two commits on its
// branch pages, and its head.
func personsRepository(t *testing.T, lab *newPartLab) (dir, head string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lab.hq.git(t.Context(), "", "init", "-q", "-b", "pages", dir)
	for i := range 2 {
		head = personCommits(t, lab, dir, fmt.Sprintf("Page %d", i+1))
	}
	return dir, head
}

// personCommits commits a page in dir and answers the commit.
func personCommits(t *testing.T, lab *newPartLab, dir, page string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<p>"+page+"</p>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lab.hq.git(t.Context(), dir, "add", "-A")
	lab.hq.git(t.Context(), dir, "-c", "user.name=Ada", "-c", "user.email=ada@example.invalid", "commit", "-qm", page)
	return lab.hq.git(t.Context(), dir, "rev-parse", "HEAD")
}

// witness: internal/tools/pooled_part.go | if err := b.addressHistoryIn(ctx, scratch, full, repository); err != nil { → if err := error(nil); err != nil {
// witness: internal/tools/pooled_part.go | base != "", true, nil → base == head, true, nil
// witness: internal/tools/pooled_part.go | if err := letGoOfUnasked(b.d.batch.stateDir, repository, ""); err != nil { → if err := error(nil); err != nil {
func TestPlanNewPart_PPAddressOther_AMainWithOtherCodeRefusesTheAddress(t *testing.T) {
	t.Parallel()
	named := func(lab *newPartLab, url string) {
		t.Helper()
		if err := workflow.RecordHQOriginKept(lab.stateDir, workflow.HQOriginAsk{URL: url, Repo: "app", Ref: "pages"}); err != nil {
			t.Fatal(err)
		}
	}
	refuses := func(lab *newPartLab, want string) {
		t.Helper()
		main := lab.refHead("app", "refs/heads/main")
		var refused *platform.PlatformError
		if err := lab.plan(); !errors.As(err, &refused) || !strings.Contains(refused.Message, want) {
			t.Errorf("an address over other code: %v, want %q", err, want)
		}
		if after := lab.refHead("app", "refs/heads/main"); after != main || lab.birth.draft != nil {
			t.Errorf("the refused plan moved main from %s to %s, draft %+v", main, after, lab.birth.draft)
		}
	}
	keeps := func(lab *newPartLab) bool {
		t.Helper()
		kept, err := keptOutsideGitHub(lab.stateDir, "acme/app", "app")
		if err != nil {
			t.Fatal(err)
		}
		return kept != nil
	}

	other := newNewPartLabOn(t, false, map[string]string{"index.html": "<p>ours</p>\n"})
	outside, _ := personsRepository(t, other)
	named(other, outside)
	refuses(other, "already holds code of its own")
	if keeps(other) {
		t.Error("the refused address stays recorded as the source of the repository's code")
	}
	// An address that does not answer refuses the call that names it, and no
	// other: a repository born from it takes its next parts.
	gone := filepath.Join(t.TempDir(), "gone")
	named(other, gone)
	other.birth.code = gone
	refuses(other, "could not be read")
	other.birth.code = ""
	if err := other.plan(); err != nil {
		t.Errorf("parts of a repository whose address no longer answers: %v", err)
	}

	// The address moved on after its history became main.
	born := newNewPartLabOn(t, false, nil)
	born.hq.mu.Lock()
	born.hq.lands = true
	born.hq.mu.Unlock()
	outside, _ = personsRepository(t, born)
	named(born, outside)
	if err := born.plan(); err != nil {
		t.Fatal(err)
	}
	personCommits(t, born, outside, "Page 3")
	if err := born.plan(); err != nil {
		t.Errorf("a repository born from an address that moved on: %v", err)
	}
	if !keeps(born) {
		t.Error("the address the repository was born from is forgotten")
	}
}

// witness: internal/tools/pooled_part.go | 		case b.file != nil || kept != nil: → 		case b.file != nil:
// witness: internal/tools/pooled_part.go | 	_, landErr := repos.SeedChange(ctx, change.Number) → 	landErr := error(nil)
// witness: internal/tools/pooled_part.go | 	if source == "" { → 	if true {
func TestPlanNewPart_PPOutsideHistory_TheKeptAddressesHistoryLandsAsMainBeforeTheDraft(t *testing.T) {
	t.Parallel()
	lab := newNewPartLabOn(t, false, nil)
	lab.hq.mu.Lock()
	lab.hq.lands = true
	lab.hq.mu.Unlock()
	root := lab.refHead("app", "refs/heads/main")
	outside, history := personsRepository(t, lab)
	if err := workflow.RecordHQOriginAnswered(lab.stateDir, workflow.HQOriginAsk{URL: outside, Repo: "app", Ref: "pages"}, true); err != nil {
		t.Fatal(err)
	}

	if err := lab.plan(); err != nil {
		t.Fatalf("plan into the repository kept in Mate: %v", err)
	}

	// Core lands the history as one commit over HQ's first commit that keeps
	// the address's history as its second parent.
	main := lab.refHead("app", "refs/heads/main")
	if first, kept := lab.refHead("app", main+"^1"), lab.refHead("app", main+"^2"); first != root || kept != history {
		t.Errorf("main %s has parents %s and %s, want HQ's first commit %s and the address's history %s", main, first, kept, root, history)
	}
	lab.hq.mu.Lock()
	for _, c := range lab.hq.changes {
		if c.Title == ops.SeedTitle {
			t.Errorf("a seed #%d was opened beside the history", c.Number)
		}
	}
	lab.hq.mu.Unlock()
	d := lab.birth.draft
	if d == nil {
		t.Fatal("the parts ride on no Draft")
	}
	head := lab.refHead("app", "refs/heads/"+d.branch)
	if parent := lab.refHead("app", head+"^"); parent != main {
		t.Errorf("the Draft's setups sit on %s, want main %s", parent, main)
	}
	if said := historyLandedLine("app", lab.birth.history, nil); !strings.Contains(said, outside) || !strings.Contains(said, "never bring it in again") {
		t.Errorf("the plan's answer says %q of the history, want that %s is main's and never brought in again", said, outside)
	}
}

// witness: internal/tools/pooled_part.go | if err := b.fileHistoryIn(ctx, scratch, full); err != nil { → if err := error(nil); err != nil {
// witness: internal/tools/pooled_part.go | 	if in { → 	if in && false {
func TestPlanNewPart_PPFileHistory_TheAttachedBundleLandsAsMainOnce(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("testdata", "history.bundle"))
	if err != nil {
		t.Fatal(err)
	}
	const history = "8e63e52814bcc93a68b819df7fdb60ecf1ef5439" // the bundle's HEAD, its second commit
	bundle := filepath.Join(t.TempDir(), "app.bundle")
	if err := os.WriteFile(bundle, data, 0o600); err != nil {
		t.Fatal(err)
	}
	lab := newNewPartLabOn(t, false, nil)
	lab.hq.mu.Lock()
	lab.hq.lands = true
	lab.hq.mu.Unlock()
	lab.birth.file = &historyFile{path: bundle, kind: hq.HistoryBundle}
	if err := lab.plan(); err != nil {
		t.Fatalf("plan with the attached history: %v", err)
	}
	main := lab.refHead("app", "refs/heads/main")
	if kept := lab.refHead("app", main+"^2"); kept != history {
		t.Errorf("main %s holds %s, want the file's history %s", main, kept, history)
	}
	if said := historyLandedLine("app", lab.birth.history, lab.birth.file); !strings.Contains(said, "the file app.bundle") {
		t.Errorf("the answer says %q of the history", said)
	}
	// The same call again, its answer lost: main holds the history already.
	lab.birth.history = ""
	if err := lab.plan(); err != nil {
		t.Errorf("the same plan again: %v", err)
	}
	if said := historyLandedLine("app", lab.birth.history, lab.birth.file); !strings.Contains(said, "the file app.bundle") {
		t.Errorf("the answer of the same plan again says %q of the history", said)
	}
	if again := lab.refHead("app", "refs/heads/main"); again != main {
		t.Errorf("main moved from %s to %s", main, again)
	}
}

// witness: internal/tools/pooled_part.go | 	if in { → 	if in || true {
func TestPlanNewPart_PPFileOther_AMainWithOtherCodeRefusesTheFile(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("testdata", "history.bundle"))
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "app.bundle")
	if err := os.WriteFile(bundle, data, 0o600); err != nil {
		t.Fatal(err)
	}
	lab := newNewPartLabOn(t, false, map[string]string{"index.html": "<p>ours</p>\n"})
	lab.birth.file = &historyFile{path: bundle, kind: hq.HistoryBundle}
	var refused *platform.PlatformError
	if err := lab.plan(); !errors.As(err, &refused) || !strings.Contains(refused.Message, "already holds code of its own") {
		t.Errorf("a file over other code: %v", err)
	}
}

// witness: internal/tools/pooled_part.go | if holds != ops.SeedMainWritten { → if holds != ops.SeedMainWritten && false {
// witness: internal/tools/pooled_part.go | 	case in: → 	case !in:
// witness: internal/tools/pooled_part.go | It is unknown whether main of %q holds the history of %s: → main of %q lacks the history of %s:
func TestPlanNewPart_PPFileBeside_TheAnswerSaysWhatBecameOfTheFile(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("testdata", "history.bundle"))
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "app.bundle")
	if err := os.WriteFile(bundle, data, 0o600); err != nil {
		t.Fatal(err)
	}
	plan := &workflow.ServicePlan{Repository: "app", Targets: pooledPlanTargets(pooledParts("site"))}
	says := func(lab *newPartLab, want string) {
		t.Helper()
		if said, empty := lab.birth.codeBesideParts(t.Context(), plan, bundle); empty || !strings.Contains(said, want) {
			t.Errorf("the answer lacks %q (main empty: %v): %s", want, empty, said)
		}
	}

	other := newNewPartLabOn(t, false, map[string]string{"index.html": "<p>ours</p>\n"})
	says(other, "part names that are not used yet")

	lab := newNewPartLabOn(t, false, nil)
	if said, empty := lab.birth.codeBesideParts(t.Context(), plan, bundle); !empty || said != "" {
		t.Errorf("an empty main takes the file, and the answer is %v: %s", empty, said)
	}
	lab.hq.mu.Lock()
	lab.hq.lands = true
	lab.hq.mu.Unlock()
	lab.birth.file = &historyFile{path: bundle, kind: hq.HistoryBundle}
	if err := lab.plan(); err != nil {
		t.Fatal(err)
	}
	says(lab, "never bring it in again")

	lab.hq.refuseWith(http.StatusForbidden, "forbidden", "", 1, func(*http.Request) bool { return true })
	says(lab, "It is unknown whether main")
}

// witness: internal/tools/pooled_part.go | 		case taken: → 		case !taken:
// witness: internal/tools/pooled_part.go | 		if len(named) != 1 { → 		if len(named) > 1 {
// witness: internal/tools/pooled_part.go | repo.Origin == nil || !topology.SameRepoURL(repo.Origin.URL, url) → repo.Origin == nil
// witness: internal/tools/pooled_part.go | case errors.As(err, &stopped): → case errors.As(err, &stopped) && stopped.origin == nil:
// witness: internal/tools/pooled_part.go | in, _, err := sharesHistory(ctx, scratch, full, kept) → _, _, err := sharesHistory(ctx, scratch, full, kept); in := true
func TestPlanNewPart_PPAddressBeside_TheAnswerSaysWhatBecameOfTheAddress(t *testing.T) { //nolint:paralleltest // t.Setenv
	const own, other = "https://gitlab.com/acme/shop", "https://gitlab.com/acme/old-shop"
	plan := &workflow.ServicePlan{Repository: "app", Targets: pooledPlanTargets(pooledParts("site"))}
	says := func(lab *newPartLab, code, want string) {
		t.Helper()
		if said, empty := lab.birth.codeBesideParts(t.Context(), plan, code); empty || !strings.Contains(said, want) {
			t.Errorf("%s: the answer lacks %q (main empty: %v): %s", code, want, empty, said)
		}
	}
	lab := newNewPartLabOn(t, false, map[string]string{"index.html": "<p>ours</p>\n"})
	says(lab, other, other+" is not in: main of \"app\" already holds other code")
	says(lab, "the old shop", "is no repository's address")
	if err := workflow.RecordHQOriginKept(lab.stateDir, workflow.HQOriginAsk{URL: own, Repo: "app"}); err != nil {
		t.Fatal(err)
	}
	outside, _ := personsRepository(t, lab)
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, []byte("[url \""+outside+"\"]\n\tinsteadOf = "+own+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	says(lab, own, own+" is not in: main of \"app\" already holds other code")
	says(lab, other, "is not in")
	const stopped = "https://github.com/acme/stopped-shop"
	lab.hq.mu.Lock()
	lab.hq.origins["app"] = hq.RepoOrigin{URL: stopped, Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}
	lab.hq.mu.Unlock()
	lab.snapshotMate(t.Context())
	says(lab, stopped, "a person restores it in Mate. Tell the person that, and send the same call again once HQ reaches it")
	born := newNewPartLabOn(t, false, nil)
	born.hq.mu.Lock()
	born.hq.lands = true
	born.hq.mu.Unlock()
	if err := workflow.RecordHQOriginKept(born.stateDir, workflow.HQOriginAsk{URL: own, Repo: "app"}); err != nil {
		t.Fatal(err)
	}
	if err := born.plan(); err != nil {
		t.Fatal(err)
	}
	says(born, own+"/-/tree/develop", "already comes from")
	for _, code := range []string{"", codeNew} {
		if said, empty := lab.birth.codeBesideParts(t.Context(), plan, code); said != "" || empty {
			t.Errorf("code %q is spoken of: %s", code, said)
		}
	}
	lab.hq.refuseWith(http.StatusForbidden, "forbidden", "", 1, func(*http.Request) bool { return true })
	says(lab, other, "It is unknown whether main")

	bare := newNewPartLabOn(t, false, nil)
	if said, empty := bare.birth.codeBesideParts(t.Context(), plan, other); !empty || said != "" {
		t.Errorf("an empty main takes the address, and the answer is %v: %s", empty, said)
	}

	facts := func(origin *hq.RepoOrigin) partRepositories {
		return stateReadRepos{read: hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "app", Origin: origin}}})}
	}
	for url, want := range map[string]bool{own: true, other: false} {
		if taken, err := addressTaken(t.Context(), t.TempDir(), facts(&hq.RepoOrigin{URL: own}), nil, "acme/app", "app", url); err != nil || taken != want {
			t.Errorf("HQ names %s, and %s reads taken %v: %v", own, url, taken, err)
		}
	}
}

// NP-EMPTY-LEFT — A seed change an earlier release opened in an empty
// repository kept on GitHub, which HQ refused to land, is closed when the
// plan is sent again, and the parts ride on a new Draft cut from HQ's empty
// first commit.
// witness: internal/tools/pooled_part.go | err = b.closeSeedsLeftOpen(ctx, repos, scratch, full, repository) → err = nil
func TestPlanNewPart_NPEmptyLeft_ASeedAnEarlierReleaseLeftOpenIsClosedBeforeTheDraft(t *testing.T) {
	t.Parallel()
	lab := newNewPartLabOn(t, false, nil)
	root := lab.refHead("app", "refs/heads/main")
	// The earlier release seeded the repository, which HQ's Core refused.
	lab.hq.refuseWith(http.StatusConflict, "repo_mirrored", "", 1, func(r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, "/land")
	})
	if err := lab.plan(); err == nil {
		t.Fatal("the earlier release's seed landed though HQ refused it")
	}
	seed := 0
	lab.hq.mu.Lock()
	for _, c := range lab.hq.changes {
		if c.Title == ops.SeedTitle {
			seed = c.Number
		}
	}
	lab.hq.origins["app"] = hq.RepoOrigin{URL: "https://github.com/acme/app", Mode: hq.OriginOnGitHub}
	lab.hq.mu.Unlock()
	if seed == 0 {
		t.Fatal("the earlier release opened no seed")
	}
	lab.snapshotMate(t.Context())

	if err := lab.plan(); err != nil {
		t.Fatalf("plan sent again onto the repository kept on GitHub: %v", err)
	}

	lab.hq.mu.Lock()
	for _, c := range lab.hq.changes {
		if c.Number == seed && c.State == hq.ChangeOpen {
			t.Errorf("seed #%d is still open", seed)
		}
	}
	lab.hq.mu.Unlock()
	d := lab.birth.draft
	if d == nil || d.number == seed {
		t.Fatalf("draft = %+v, want a change other than seed #%d", d, seed)
	}
	head := lab.refHead("app", "refs/heads/"+d.branch)
	if parent := lab.refHead("app", head+"^"); parent != root {
		t.Errorf("the Draft's setups sit on %s, want HQ's empty first commit %s", parent, root)
	}
}

// witness: internal/tools/pooled_part.go | strings.TrimSpace(c.Message) != seedMessage → false
// witness: internal/tools/pooled_part.go | return whole.Body != "" || → return false ||
// witness: internal/tools/pooled_part.go | whole.Revision.HeldBody != "" → false
// witness: internal/tools/pooled_part.go | worked := !untouched || head → worked := head
// witness: internal/tools/pooled_draft.go | (c.Title != ops.SeedTitle || b.worked[c.Number]) → c.Title != ops.SeedTitle
// witness: internal/tools/pooled_draft.go | if b.worked[c.Number] { → if false {
// witness: internal/tools/pooled_draft.go | return base != "", err → return base == "", err
func TestPlanNewPart_NPWorkedLeft_ASeedHoldingWorkStaysOpen(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("runs real git against a fake HQ")
	}
	for _, work := range []string{"a commit of its own", "described", "named anew", "a person's words", "a person's words beside a newer head", "main taken into it"} {
		for _, onto := range []string{"GitHub's empty main", "another history"} {
			t.Run(work+" on "+onto, func(t *testing.T) {
				t.Parallel()
				l := newNewPartLabOn(t, false, nil)
				f := l.hq
				f.refuseWith(http.StatusConflict, "repo_mirrored", "", 1, func(r *http.Request) bool {
					return strings.HasSuffix(r.URL.Path, "/land")
				})
				if err := l.plan(); err == nil || len(f.changes) != 1 || f.changes[0].State != hq.ChangeOpen {
					t.Fatalf("no seed was left open: %v", err)
				}
				seed := &f.changes[0]
				dir := f.repoDir(f.appID, seed.Repo)
				commit := func(args ...string) string {
					return f.git(t.Context(), dir, append([]string{"-c", "user.name=Ada", "-c", "user.email=ada@example.invalid", "commit-tree"}, args...)...)
				}
				switch work {
				case "described":
					f.described["app#1"] = *f.branchHead(t.Context(), seed)
				case "named anew":
					seed.Title = "The shop"
				case "a person's words":
					seed.Body = "Keep this one, I build on it."
				case "a person's words beside a newer head":
					seed.Revision = &hq.ChangeRevision{HeldBody: "Keep this one, I build on it."}
				case "main taken into it": // below, once main stands
				default:
					head := *f.branchHead(t.Context(), seed)
					f.git(t.Context(), dir, "update-ref", seed.Branch, commit(head+"^{tree}", "-p", head, "-m", "Keep this work"))
				}
				if onto == "another history" {
					f.landAs("app", "Ada", "ada@example.invalid", "The app", map[string]string{"index.js": "console.log('app')\n"})
				} else {
					f.origins["app"] = hq.RepoOrigin{URL: "https://github.com/acme/app", Mode: hq.OriginOnGitHub}
				}
				if work == "main taken into it" {
					head := *f.branchHead(t.Context(), seed)
					f.git(t.Context(), dir, "update-ref", seed.Branch, commit(head+"^{tree}", "-p", head, "-p", "refs/heads/main", "-m", "Take main in"))
				}
				kept := *f.branchHead(t.Context(), seed)
				l.snapshotMate(t.Context())

				err := l.plan()

				if f.changes[0].State != hq.ChangeOpen || *f.branchHead(t.Context(), &f.changes[0]) != kept {
					t.Fatalf("the seed holding work is %s at %s, want it open at %s", f.changes[0].State, *f.branchHead(t.Context(), &f.changes[0]), kept)
				}
				if d := l.birth.draft; err != nil || d == nil || d.number == f.changes[0].Number || len(d.apart) != 1 {
					t.Fatalf("the parts ride on %+v (%v), want a Draft of their own that names the seed", d, err)
				}
			})
		}
	}
}

// witness: internal/tools/pooled_draft.go | 	lands := opened.Created → 	lands := true
func TestPlanNewPart_NPTaskApart_ATasksChangeThatSharesNoHistoryWithMainTakesNoParts(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("runs real git against a fake HQ")
	}
	l := newNewPartLabOn(t, false, nil)
	f := l.hq
	f.refuseWith(http.StatusConflict, "repo_mirrored", "", 1, func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/land") })
	if err := l.plan(); err == nil || len(f.changes) != 1 || f.changes[0].State != hq.ChangeOpen {
		t.Fatalf("no seed was left open: %v", err)
	}
	task := &f.changes[0]
	task.Title, f.taskChange = "The shop", task.Number
	kept := *f.branchHead(t.Context(), task)
	f.landAs("app", "Ada", "ada@example.invalid", "The app", map[string]string{"index.js": "console.log('app')\n"})
	l.snapshotMate(t.Context())

	err := l.plan()

	var refusal *platform.PlatformError
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "no commit in common") || !strings.Contains(refusal.Suggestion, "Nothing was written or imported") {
		t.Errorf("the plan answered %v, want it refused for the task's change of another history", err)
	}
	if len(f.changes) != 1 || f.changes[0].State != hq.ChangeOpen || *f.branchHead(t.Context(), &f.changes[0]) != kept {
		t.Errorf("the refused plan left %d changes, the task's %s at %s, want it alone and open at %s", len(f.changes), f.changes[0].State, *f.branchHead(t.Context(), &f.changes[0]), kept)
	}
}

// witness: internal/tools/pooled_part.go | Worked: worked, → Worked: false,
// witness: internal/ops/pool_template.go | case c.Worked: → case false:
func TestPlanNewPart_NPWorkedKept_ASeedSomebodyEditedIsNotWrittenOver(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("runs real git against a fake HQ")
	}
	l := newNewPartLabOn(t, false, nil)
	f := l.hq
	f.refuseWith(http.StatusServiceUnavailable, "unavailable", "", 1, func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/land") })
	if err := l.plan(); err == nil || len(f.changes) != 1 || f.changes[0].State != hq.ChangeOpen {
		t.Fatalf("no seed was left open: %v", err)
	}
	seed := &f.changes[0]
	dir := f.repoDir(f.appID, seed.Repo)
	head := *f.branchHead(t.Context(), seed)
	// Her edit: the seed's files, zerops.yaml with other content.
	f.git(t.Context(), dir, "read-tree", head)
	f.git(t.Context(), dir, "update-index", "--cacheinfo", "100644,"+f.git(t.Context(), dir, "rev-parse", head+":"+devsup.DeclarationPath)+",zerops.yaml")
	kept := f.git(t.Context(), dir, "-c", "user.name=Ada", "-c", "user.email=ada@example.invalid", "commit-tree", f.git(t.Context(), dir, "write-tree"), "-p", head, "-m", "Our own run command")
	f.git(t.Context(), dir, "update-ref", seed.Branch, kept)
	l.snapshotMate(t.Context())

	err := l.plan()

	if got := *f.branchHead(t.Context(), &f.changes[0]); err == nil || !strings.Contains(err.Error(), "somebody") || got != kept || f.changes[0].State != hq.ChangeOpen {
		t.Errorf("the edited seed is %s at %s (%v), want it open at %s and the plan to say somebody worked on it", f.changes[0].State, got, err, kept)
	}
}

// witness: internal/tools/pooled_part.go | untouched = untouched && c.Title == ops.SeedTitle → untouched = true
func TestPlanNewPart_NPWorkedRefused_ADescribedSeedStaysOpenWhenMainFillsMeanwhile(t *testing.T) {
	t.Parallel()
	for _, described := range []bool{false, true} {
		l := newNewPartLabOn(t, false, nil)
		f := l.hq
		land := func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/land") }
		f.refuseWith(http.StatusServiceUnavailable, "unavailable", "", 1, land)
		if err := l.plan(); err == nil || len(f.changes) != 1 || f.changes[0].State != hq.ChangeOpen {
			t.Fatalf("no seed was left open: %v", err)
		}
		if described {
			f.described["app#1"] = *f.branchHead(t.Context(), &f.changes[0])
		}
		l.snapshotMate(t.Context())
		f.refuseWith(http.StatusConflict, "conflict", "not_first_change", 1, land)
		f.around(nil, func(r *http.Request) {
			if land(r) {
				f.landAs("app", "Ada", "ada@example.invalid", "The app", map[string]string{"index.js": "console.log('app')\n"})
			}
		})

		_ = l.plan()

		want := hq.ChangeClosed
		if described {
			want = hq.ChangeOpen
		}
		if got := f.changes[0].State; got != want {
			t.Errorf("described %v: the seed is %s, want %s", described, got, want)
		}
	}
}

// NP-OLD-MATE — A plan adding a part on a Mate below the version HQ serves is
// refused naming the Mate's update, with nothing opened or written.
// witness: internal/tools/pooled_part.go | if refused.Reason == reasonMateNeedsUpdate { → if false {
func TestPlanNewPart_NPOldMate_BelowHQsVersionFloorIsRefusedNamingTheUpdate(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	lab.hq.refuseWith(http.StatusConflict, "conflict", "mate_needs_update", 1, func(r *http.Request) bool {
		return r.Method == http.MethodPost && r.URL.Path == "/api/mate/changes"
	})

	err := lab.plan()

	var refusal *platform.PlatformError
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Suggestion, "the Mate needs an update") {
		t.Fatalf("plan = %v, want a refusal naming the Mate's update", err)
	}
	for _, repo := range []string{"app", hq.RecipeRepo} {
		if head := lab.refHead(repo, "refs/heads/add-site"); head != "" {
			t.Errorf("%s's add-site was written (%s)", repo, head)
		}
	}
	if change := lab.hq.answeredOpen("app", "add-site"); change != nil {
		t.Errorf("the refused plan left change %+v open", change)
	}
}

// witness: internal/tools/pooled_draft.go | if !opened.Created || !errors.As(refusal, &said) || (said.Code != platform.ErrPrerequisiteMissing && said.Code != platform.ErrInvalidParameter) { → if true || !opened.Created || !errors.As(refusal, &said) || (said.Code != platform.ErrPrerequisiteMissing && said.Code != platform.ErrInvalidParameter) {
// witness: internal/tools/pooled_draft.go | if err := b.ridingElsewhere(ctx, repos, scratch, full, held, draft, parts); err != nil { → if err := b.ridingElsewhere(ctx, repos, scratch, full, held, draft, parts); false && err != nil {
func TestPlanNewPart_NPElsewhere_APartAnotherDraftCarriesIsRefused(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	if err := lab.plan(); err != nil {
		t.Fatalf("the first plan: %v", err)
	}
	lab.snapshotMate(t.Context())
	lab.leaseBranch("other-work")

	err := lab.plan()

	var refusal *platform.PlatformError
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "rides on this Mate's change #1") {
		t.Fatalf("plan = %v, want a refusal naming the Draft that carries the part", err)
	}
	for _, repo := range []string{"app", hq.RecipeRepo} {
		if head := lab.refHead(repo, "refs/heads/other-work"); head != "" {
			t.Errorf("%s's other-work was written (%s)", repo, head)
		}
	}
	if change := lab.hq.answeredOpen("app", "other-work"); change != nil || !strings.Contains(refusal.Message, "closed it again") {
		t.Errorf("the change the second plan opened = %+v, refusal %q: want it closed again, and said", change, refusal.Message)
	}
}

// witness: internal/tools/pooled_draft.go | if b.main.empty && b.main.github == nil { → if false {
func TestPlanNewPart_NPBrought_AHistoryBroughtOntoAnEmptyMainKeepsItsPart(t *testing.T) {
	t.Parallel()
	lab := newNewPartLabOn(t, true, nil)
	lab.leaseBranch("bring-the-shop")
	if err := lab.plan(); err != nil {
		t.Fatalf("the first plan: %v", err)
	}
	dir, ref := lab.hq.repoDir(lab.hq.appID, "app"), "refs/heads/bring-the-shop"
	root := lab.hq.git(t.Context(), dir, "-c", "user.name=Ada", "-c", "user.email=ada@example.invalid", "commit-tree", ref+"^{tree}", "-m", "The shop")
	lab.hq.git(t.Context(), dir, "update-ref", ref, root)
	lab.snapshotMate(t.Context())
	lab.leaseBranch("other-work")

	err := lab.plan()

	var refusal *platform.PlatformError
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "rides on this Mate's change #1") {
		t.Fatalf("plan = %v, want a refusal naming the change that brings the history", err)
	}
}

// witness: internal/tools/pooled_draft.go | tiered := group.scratch != nil → tiered := group.scratch != nil && len(files) > 0
func TestPlanNewPart_NPHealed_APlanSentAgainWritesTheHalfItLacked(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	// The first send's tier push never reached HQ.
	lab.hq.refuseWith(http.StatusServiceUnavailable, "unavailable", "", 1, func(r *http.Request) bool {
		return strings.Contains(r.URL.Path, "/"+hq.RecipeRepo) && strings.Contains(r.URL.Path, "git-receive-pack")
	})
	if err := lab.plan(); err == nil {
		t.Fatal("the first plan passed though its tier push failed")
	}
	if lab.refHead(hq.RecipeRepo, "refs/heads/add-site") != "" {
		t.Fatal("the tier push the lab refused reached the recipe repository")
	}

	if err := lab.plan(); err != nil {
		t.Fatalf("the plan sent again: %v", err)
	}

	if body := lab.fileAt(hq.RecipeRepo, "refs/heads/add-site", hq.RecipeTierPaths[hq.RecipeTierMate]); !strings.Contains(body, "hostname: sitestage") {
		t.Errorf("the tier entries are still missing after the plan was sent again:\n%s", body)
	}
	if n := lab.hq.openCount("app"); n != 1 {
		t.Errorf("%d changes are open in app, want the one Draft", n)
	}
}

// NP-POOL-ONLY — A Draft's new part has its pool alone: the birth imports
// no stage for it, and provision passes the stage the Draft's merge brings.
// witness: internal/tools/pooled_part.go | if live[p.stage] == nil && b.draft == nil { → if live[p.stage] == nil {
// witness: internal/tools/workflow_checks.go | typeCheckStages, devIsPool && plan.Draft != "")...) → typeCheckStages, false)...)
func TestPlanNewPart_NPPoolOnly_ADraftsNewPartHasItsPoolAndNoStage(t *testing.T) {
	t.Parallel()
	plan := pooledParts("site")
	parts := pooledPartsFromPlan(plan)
	client := platform.NewMock().WithImportResult(&platform.ImportResult{})
	birth := pooledBirth{d: standupDeps{batch: batchDeployer{client: client, projectID: "p1",
		rtInfo: runtime.Info{ServiceName: "zcp"},
	}}, draft: &planDraft{repository: "app", branch: "add-site", number: 1}}
	if err := birth.importParts(t.Context(), parts, nil); err != nil {
		t.Fatalf("import: %v", err)
	}
	var imported struct {
		Services []struct {
			Hostname string `yaml:"hostname"`
			Type     string `yaml:"type"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(client.CapturedImportYAML), &imported); err != nil {
		t.Fatalf("decode the import: %v", err)
	}
	live := make([]platform.ServiceStack, 0, len(imported.Services))
	for _, svc := range imported.Services {
		if svc.Hostname == "sitestage" {
			t.Errorf("the import holds sitestage: a Draft's new part got its stage before the Draft merged")
		}
		live = append(live, platform.ServiceStack{Name: svc.Hostname, Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: svc.Type}})
	}
	if len(live) == 0 {
		t.Fatal("nothing imported: the Draft's new part has no pool")
	}
	got, err := checkProvision(client.WithServices(live), nil, "p1", nil)(t.Context(),
		&workflow.ServicePlan{Targets: pooledPlanTargets(plan), Draft: "add-site"}, nil)
	if err != nil {
		t.Fatalf("check provision: %v", err)
	}
	if !got.Passed {
		t.Errorf("provision failed on the Draft's new part without its stage: %+v", got.Checks)
	}
}

// NP-TIER — The new part's tier entries go on the Draft's branch in the
// recipe repository, which joins the Draft; the recipe's main is written
// nothing and no recipe change of its own is opened.
// witness: internal/tools/pooled_draft.go | if _, err := pushDraftCommit(ctx, group.scratch, group.base, draft.branch, recipeTierFileBodies(group.tiers), → if _, err := pushDraftCommit(ctx, group.scratch, group.base, draft.branch, nil,
func TestPlanNewPart_NPTier_TheTierEntriesJoinTheDraftInGroup(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	groupMain := lab.refHead(hq.RecipeRepo, "refs/heads/main")

	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}

	for _, path := range hq.RecipeTierPaths {
		body := lab.fileAt(hq.RecipeRepo, "refs/heads/add-site", path)
		for _, host := range []string{"hostname: sitepool", "hostname: sitestage", "hostname: apistage"} {
			if !strings.Contains(body, host) {
				t.Errorf("%s on the Draft's branch lacks %q:\n%s", path, host, body)
			}
		}
	}
	if got := lab.refHead(hq.RecipeRepo, "refs/heads/main"); got != groupMain {
		t.Error("the recipe repository's main moved")
	}
	change := lab.hq.answeredOpen("app", "add-site")
	if change == nil || len(change.Joined) != 1 || change.Joined[0] != hq.RecipeRepo {
		t.Fatalf("the Draft = %+v, want it joined by %s", change, hq.RecipeRepo)
	}
	if n := lab.hq.openCount(hq.RecipeRepo); n != 0 {
		t.Errorf("%d recipe changes of their own were opened, want none", n)
	}
	if d := lab.birth.draft; d == nil || len(d.tiers) == 0 {
		t.Errorf("draft = %+v, want the tier edits it wrote", d)
	}
}

// NP-ONLY-NEW — A plan naming a part whose setups main holds beside new
// ones has the Draft add the new parts alone: its title names them, and the
// tiers gain none of the standing part's entries.
// witness: internal/tools/pooled_draft.go | drafted := draftParts(held, parts) → drafted := parts
func TestPlanNewPart_NPOnlyNew_APartMainHoldsNeverRidesOnTheDraft(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	app := pooledPartsFromPlan(pooledParts("app"))[0]
	files, err := ops.SeedFiles([]ops.PoolPart{app.poolPart()}, schema.Embedded())
	if err != nil {
		t.Fatal(err)
	}
	lab.hq.landAs("app", "Ada", "ada@example.invalid", "The app's setups", files)
	lab.snapshotMate(t.Context())
	lab.parts = pooledPartsFromPlan(pooledParts("app", "site"))
	lab.leaseBranch("add-site")

	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}

	change := lab.hq.answeredOpen("app", "add-site")
	if change == nil || change.Title != "Add site" {
		t.Fatalf("the Draft = %+v, want it titled \"Add site\"", change)
	}
	for _, path := range hq.RecipeTierPaths {
		body := lab.fileAt(hq.RecipeRepo, "refs/heads/add-site", path)
		if !strings.Contains(body, "hostname: sitestage") {
			t.Errorf("%s on the Draft's branch lacks the new part:\n%s", path, body)
		}
		if strings.Contains(body, "hostname: appstage") || strings.Contains(body, "hostname: apppool") {
			t.Errorf("%s on the Draft's branch gained the part main holds:\n%s", path, body)
		}
	}
}

// witness: internal/tools/pooled_draft.go | 			d.branch, hq.RecipeRepo, strings.Join(d.tiers, "; "), hq.RecipeRepo, hq.RecipeBranchRead(d.tiersURL, d.branch)) → 			d.branch, hq.RecipeRepo, strings.Join(d.tiers, "; "), hq.RecipeRepo, "")
func TestPlanNewPart_NPTierRead_ThePlanSaysHowToReadTheTierEntries(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.leaseBranch("add-site")

	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}
	words := lab.birth.draft.words()
	for _, want := range []string{"origin/main...origin/add-site", "describe-change hands them over", "no copy or lease"} {
		if !strings.Contains(words, want) {
			t.Errorf("the plan's Draft words lack %q:\n%s", want, words)
		}
	}
}

// draftPartZeropsYAML is a repository's zerops.yaml holding a new part's
// setups: site, its stage's, and sitepool, its dev pool's.
const draftPartZeropsYAML = "zerops:\n  - setup: site\n    build:\n      base: nodejs@22\n      deployFiles: ./\n    run:\n      base: nodejs@22\n      ports:\n        - port: 3000\n          httpSupport: true\n      start: node index.js\n  - setup: sitepool\n    run:\n      base: nodejs@22\n      start: zsc noop\n"

// witness: internal/tools/pooled_draft.go | Stages:      []bundle.GroupStage{{Hostname: p.stage, SetupName: p.part, ServiceType: p.stageType, SubdomainEnabled: public, SubdomainClosed: closed}}, → Stages:      []bundle.GroupStage{{Hostname: p.stage, SetupName: p.part, SubdomainClosed: closed}},
func TestPlanNewPart_NPAccess_AStageOpensAsThePlanOpensThePart(t *testing.T) {
	t.Parallel()
	planOpensPart(t, topology.PublicAccessSubdomain, draftPartZeropsYAML, true)
}

// TestPlanNewPart_NPKeptClosed_APartPlannedPrivateIsWrittenClosed: a new part
// planned with access none is written closed into every tier of its Draft; one
// whose setup serves no HTTP leaves the field out.
// witness: internal/tools/pooled_draft.go | closed := !public && (takesAddress || !declared) → closed := false && (takesAddress || !declared)
// witness: internal/tools/pooled_draft.go | closed := !public && (takesAddress || !declared) → closed := !public || (takesAddress && !declared)
// witness: internal/tools/pooled_draft.go | SubdomainClosed:  !public, → SubdomainClosed:  false,
func TestPlanNewPart_NPKeptClosed_APartPlannedPrivateIsWrittenClosed(t *testing.T) {
	t.Parallel()
	planOpensPart(t, topology.PublicAccessNone, draftPartZeropsYAML, false)
	worker := strings.Replace(draftPartZeropsYAML, "      ports:\n        - port: 3000\n          httpSupport: true\n", "", 1)
	planOpensPart(t, topology.PublicAccessNone, worker, nil)
}

// planOpensPart holds the access every tier of a new part's Draft writes for
// it, planned with intent over zeropsYAML, against want: nil where the field
// is left out.
func planOpensPart(t *testing.T, intent topology.PublicAccessIntent, zeropsYAML string, want any) {
	t.Helper()
	plan := pooledParts("site")
	plan[0].Runtime.PublicAccess = string(intent)
	part := pooledPartsFromPlan(plan)[0]
	layout, _, err := bundle.BuildGroupRecipe(bundle.GroupRecipeInputs{
		Name:     "app",
		Runtimes: []bundle.GroupRuntime{part.draftRuntime("https://example.invalid/acme/app", zeropsYAML, "zcp")},
	})
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	checked := 0
	for _, tier := range layout.Tiers {
		var doc struct {
			Services []map[string]any `yaml:"services"`
		}
		if err := yaml.Unmarshal([]byte(tier.ImportYAML), &doc); err != nil {
			t.Fatal(err)
		}
		for _, s := range doc.Services {
			if _, closed := s["enableSubdomainAccess"]; s["hostname"] == "sitepool" && closed != (intent == topology.PublicAccessNone) {
				t.Errorf("%s: the dev pool of a part planned %s is written %v", tier.Title, intent, s["enableSubdomainAccess"])
			}
			if host, _ := s["hostname"].(string); host == "sitestage" || host == "site" {
				checked++
				if s["enableSubdomainAccess"] != want {
					t.Errorf("%s: %s planned %s is written %v, want %v:\n%s", tier.Title, host, intent, s["enableSubdomainAccess"], want, tier.ImportYAML)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatalf("no tier carries the part: %+v", layout.Tiers)
	}
}

// witness: internal/tools/pooled_draft.go | draft.tierNote = group.note → draft.tierNote = ""
func TestPlanNewPart_NPUntiered_ARecipeWithNoTierLeavesTheSetupsAloneAndSaysSo(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, false)
	lab.leaseBranch("add-site")

	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}

	if head := lab.refHead(hq.RecipeRepo, "refs/heads/add-site"); head != "" {
		t.Errorf("the recipe repository's add-site was written (%s) though it has no tier", head)
	}
	if change := lab.hq.answeredOpen("app", "add-site"); change == nil || len(change.Joined) != 0 {
		t.Errorf("the Draft = %+v, want it in app alone", change)
	}
	d := lab.birth.draft
	if d == nil || !strings.Contains(d.words(), "has no tier yet") {
		t.Fatalf("the answer does not say the recipe carries no tier entry:\n%v", d)
	}
}

// witness: internal/tools/pooled_draft.go | return tier.path == hq.RecipeTierPaths[hq.RecipeTierMate] && tier.refused != "" → return false
func TestPlanNewPart_NPAgentRefused_AnAgentTierThatRefusesThePartsRefusesThePlan(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	agent := hq.RecipeTierPaths[hq.RecipeTierMate]
	// A person wrote the AI Agent tier's services as a flow sequence, which
	// zcp's edit never rewrites.
	lab.hq.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "Inline the agent tier", map[string]string{
		agent: "services: [{hostname: db, type: postgresql@18}, {hostname: apistage, type: nodejs@22, buildFromGit: https://example.invalid/acme/api, zeropsSetup: api}]\n",
	})
	lab.snapshotMate(t.Context())
	lab.leaseBranch("add-site")

	err := lab.plan()

	var refusal *platform.PlatformError
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "would never get a stage") || !strings.Contains(refusal.Suggestion, "needs sitestage added") {
		t.Fatalf("plan = %v, want the AI Agent tier's refusal named with what the person adds", err)
	}
	for _, repo := range []string{"app", hq.RecipeRepo} {
		if head := lab.refHead(repo, "refs/heads/add-site"); head != "" {
			t.Errorf("%s's add-site was written (%s) though the plan was refused", repo, head)
		}
	}
	if change := lab.hq.answeredOpen("app", "add-site"); change != nil {
		t.Errorf("the change opened for the parts stays open: %+v", change)
	}
}

// witness: internal/tools/pooled_draft.go | if err == nil && joined.Change.Number != draft.number { → if false && err == nil && joined.Change.Number != draft.number {
func TestPlanNewPart_NPJoined_AJoinHQAnswersWithAnotherChangeIsRefused(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	// A person closes the Draft between its open and the recipe
	// repository's join: HQ answers the join with a recipe change of its own.
	var opens atomic.Int32
	lab.hq.around(func(r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/mate/changes" && opens.Add(1) == 2 {
			lab.hq.closeChange("app", 1)
		}
	}, nil)

	err := lab.plan()

	var refusal *platform.PlatformError
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "no longer open") {
		t.Fatalf("plan = %v, want a refusal saying the Draft is no longer open", err)
	}
	if head := lab.refHead(hq.RecipeRepo, "refs/heads/add-site"); head != "" {
		t.Errorf("the tier entries went on a recipe change of their own (%s)", head)
	}
	if n := lab.hq.openCount(hq.RecipeRepo); n != 0 {
		t.Errorf("%d recipe changes are open, want the one HQ opened closed again", n)
	}
}

// witness: internal/tools/draft_tier_repair.go | Parents: []string{head, main}, → Parents: []string{head},
// witness: internal/tools/draft_tier_repair.go | files[path] = bundle.KeepStamp(edited, mainBody, body) → files[path] = mainBody
// witness: internal/tools/draft_tier_repair.go | r.Repo == hq.RecipeRepo && r.Mergeability == hq.MergeConflict }) && → r.Repo == hq.RecipeRepo && r.Mergeability != hq.MergeConflict }) &&
func TestDraftTierRepair_NPClash_ZcpMergesTheRecipesMainIntoTheDraft(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}
	// A sibling's change lands a service on the recipe's main where the
	// Draft's entries went: the Draft's branch there no longer merges.
	bodies := map[string]string{}
	for _, path := range hq.RecipeTierPaths {
		bodies[path] = newPartTier + "  - hostname: cache\n    type: valkey@7.2\n    mode: NON_HA\n"
	}
	lab.hq.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "Add the cache", bodies)
	app := labApp
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{{
		Number: 1, State: hq.ChangeOpen, Branch: "add-site", Standing: toldWhileWorking(),
		Repos: []hq.ChangeRepo{{Repo: "app"}, {Repo: hq.RecipeRepo, Mergeability: hq.MergeConflict}},
	}}})
	hqc, err := hq.Open(lab.hq.client(), lab.birth.d.identity())
	if err != nil {
		t.Fatal(err)
	}

	lines := draftTierRepairTurn(t.Context(), hqc, state, "")

	if len(lines) != 1 || !strings.Contains(lines[0], "zcp merged main in") {
		t.Fatalf("lines = %q, want the repair said", lines)
	}
	main := lab.refHead(hq.RecipeRepo, "refs/heads/main")
	if out := lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "merge-base", "main", "add-site"); out != main {
		t.Errorf("main %s is not in the Draft's branch (merge base %s)", main, out)
	}
	for _, path := range hq.RecipeTierPaths {
		body := lab.fileAt(hq.RecipeRepo, "refs/heads/add-site", path)
		for _, host := range []string{"hostname: cache", "hostname: sitepool", "hostname: sitestage", "hostname: apistage"} {
			if !strings.Contains(body, host) {
				t.Errorf("%s on the Draft's branch lacks %q after the repair:\n%s", path, host, body)
			}
		}
	}
	if again := draftTierRepairTurn(t.Context(), hqc, hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{{
		Number: 1, State: hq.ChangeOpen, Branch: "add-site", Standing: draftStanding(hq.DraftWorking), Repos: []hq.ChangeRepo{{Repo: "app"}, {Repo: hq.RecipeRepo}},
	}}}), ""); len(again) != 0 {
		t.Errorf("a Draft in step with main was touched: %q", again)
	}
}

// clashedDraftLab is a lab whose Draft "add-site" carries its tier entries
// in the recipe repository, described as words, while a sibling's landing
// on the recipe's main leaves that branch in conflict with it; with the
// Draft's head in the app and in the recipe repository.
func clashedDraftLab(t *testing.T, words string) (lab *newPartLab, hqc hq.Client, app, recipe string) {
	t.Helper()
	lab = newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}
	bodies := map[string]string{}
	for _, path := range hq.RecipeTierPaths {
		bodies[path] = newPartTier + "  - hostname: cache\n    type: valkey@7.2\n    mode: NON_HA\n"
	}
	lab.hq.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "Add the cache", bodies)
	lab.hq.mu.Lock()
	lab.hq.numbered(labApp, 1).Body = words
	lab.hq.mu.Unlock()
	hqc, err := hq.Open(lab.hq.client(), lab.birth.d.identity())
	if err != nil {
		t.Fatal(err)
	}
	return lab, hqc, lab.refHead("app", "refs/heads/add-site"), lab.refHead(hq.RecipeRepo, "refs/heads/add-site")
}

// editDraftTier pushes an edit of the Agent tier onto the Draft's branch, as
// the agent does from its clone of the recipe repository.
func editDraftTier(t *testing.T, lab *newPartLab, hqc hq.Client, next string) (path, head string) {
	t.Helper()
	path = hq.RecipeTierPaths[hq.RecipeTierMate]
	scratch, err := hqc.OpenScratch(t.Context(), labApp, hq.RecipeRepo)
	if err != nil {
		t.Fatal(err)
	}
	defer scratch.Close()
	at, _, err := scratch.Fetch(t.Context(), "add-site")
	if err != nil {
		t.Fatal(err)
	}
	body := lab.fileAt(hq.RecipeRepo, "refs/heads/add-site", path)
	head, err = pushDraftCommit(t.Context(), scratch, at, "add-site", map[string]string{path: strings.Replace(body, draftDB, next, 1)}, "Edit the tier\n")
	if err != nil {
		t.Fatal(err)
	}
	return path, head
}

const draftDB, draftDBInHA = "    type: postgresql@18\n", "    type: postgresql@18\n    mode: HA\n"

// Two Drafts of one Mate write the same tiers, each with zcp's mark.
//
// witness: internal/tools/draft_tier_repair.go | bundle.KeepStamp(edited, mainBody, body) → edited
// witness: internal/ops/bundle/group_shape.go | if !intact || (i > 0 && id != mate) { → if !intact && i < 0 {
func TestDraftTierRepair_NPClashMark_ATierZcpWroteOnBothSidesStaysZcps(t *testing.T) {
	t.Parallel()
	lab, hqc, app, _ := clashedDraftLab(t, "Adds the site.")
	scratch, err := hqc.OpenScratch(t.Context(), labApp, hq.RecipeRepo)
	if err != nil {
		t.Fatal(err)
	}
	defer scratch.Close()
	at, _, err := scratch.Fetch(t.Context(), "add-site")
	if err != nil {
		t.Fatal(err)
	}
	const other = "another-mate"
	wrote := map[string]string{hq.RecipeTierStage: labMate, hq.RecipeTierMate: labMate, hq.RecipeTierProduction: other}
	mains, drafts := map[string]string{}, map[string]string{}
	for tier, path := range hq.RecipeTierPaths {
		mains[path] = bundle.StampTier(lab.fileAt(hq.RecipeRepo, "refs/heads/main", path)+"\n", wrote[tier])
		drafts[path] = bundle.StampTier(lab.fileAt(hq.RecipeRepo, "refs/heads/add-site", path)+"\n", labMate)
	}
	handEdited := hq.RecipeTierPaths[hq.RecipeTierStage]
	mains[handEdited] += "# a person's note\n"
	lab.hq.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "Mark the tiers", mains)
	recipe, err := pushDraftCommit(t.Context(), scratch, at, "add-site", drafts, "Mark the tiers\n")
	if err != nil {
		t.Fatal(err)
	}

	lines := draftTierRepairTurn(t.Context(), hqc, clashedDraft(hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}, app, recipe, false), "")

	if len(lines) != 1 || !strings.Contains(lines[0], "zcp merged main in") {
		t.Fatalf("lines = %q, want the repair said", lines)
	}
	for tier, path := range hq.RecipeTierPaths {
		body := lab.fileAt(hq.RecipeRepo, "refs/heads/add-site", path)
		if !bundle.TierListsService(body, "cache") || !bundle.TierListsService(body, "sitestage") {
			t.Errorf("%s lost a side's service:\n%s", path, body)
		}
		if zcps := zcpsTier(body); zcps != (tier == hq.RecipeTierMate) {
			t.Errorf("%s is zcp's: %v, want it only where this Mate's zcp wrote both sides", path, zcps)
		}
	}
}

// witness: internal/tools/draft_tier_repair.go | bundle.KeepTierEdits(mainBody, baseBody, body, chosen) → bundle.KeepTierEdits(mainBody, baseBody, mainBody, chosen)
func TestDraftTierRepair_NPOwnEdit_TheAgentsTierEditIsKept(t *testing.T) {
	t.Parallel()
	lab, hqc, app, _ := clashedDraftLab(t, "Adds the site.")
	path, head := editDraftTier(t, lab, hqc, draftDBInHA)

	lines := draftTierRepairTurn(t.Context(), hqc, clashedDraft(hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}, app, head, false), "")

	body := lab.fileAt(hq.RecipeRepo, "refs/heads/add-site", path)
	if len(lines) != 1 || !strings.Contains(body, draftDBInHA) || !bundle.TierListsService(body, "cache") || !bundle.TierListsService(body, "sitestage") {
		t.Errorf("the repair said %q and left the tier\n%s\nwant db in HA beside main's cache and the Draft's part", lines, body)
	}
}

// witness: internal/tools/draft_tier_choice.go | 	if len(said) == 0 { → 	if len(said) >= 0 {
// witness: internal/tools/draft_tier_choice.go | 	return fmt.Sprintf("zerops_workflow action=\"group-recipe\" branch=%q keep={%s}", branch, → 	return fmt.Sprintf("%q {%s}", branch,
func TestDraftTierRepair_NPBothEdit_AnEntryBothChangedIsAPersonsChoice(t *testing.T) {
	t.Parallel()
	lab, hqc, app, _ := clashedDraftLab(t, "Adds the site.")
	const cache = "  - hostname: cache\n    type: valkey@7.2\n"
	path, head := editDraftTier(t, lab, hqc, draftDBInHA+cache+"    mode: HA\n")
	lab.hq.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "A bigger database", map[string]string{
		path: strings.Replace(newPartTier, draftDB, draftDB+"    mode: NON_HA\n", 1) + cache + "    mode: NON_HA\n"})

	lines := draftTierRepairTurn(t.Context(), hqc, clashedDraft(hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}, app, head, false), "")

	if at := lab.refHead(hq.RecipeRepo, "refs/heads/add-site"); at != head {
		t.Errorf("the branch moved from %s to %s", head, at)
	}
	key := func(part string) string { return strconv.Quote(tierTitle(path) + ": " + part) }
	stamp := askedStamp(t, strings.Join(lines, "\n"))
	for _, want := range []string{key("db") + " (main: mode NON_HA; the branch: mode HA)", key("cache") + " (main: mode NON_HA; the branch: mode HA)", "Tell the person now",
		`zerops_workflow action="group-recipe" branch="add-site" keep={` + key("cache") + `: "<main or branch> ` + stamp + `", ` + key("db") + `: "<main or branch> ` + stamp + `"}`} {
		if len(lines) != 1 || !strings.Contains(lines[0], want) {
			t.Errorf("the turn says %q, want %q", lines, want)
		}
	}
}

// askedStamp is the code of the two versions the call in said puts after
// each side.
func askedStamp(t *testing.T, said string) string {
	t.Helper()
	_, rest, asked := strings.Cut(said, "<main or branch> ")
	stamp, _, ended := strings.Cut(rest, "\"")
	if !asked || !ended || stamp == "" {
		t.Fatalf("%q asks for no side with its code", said)
	}
	return stamp
}

// dropRecipeFile lands on the recipe repository's main a commit without path.
func (f *fakeHQ) dropRecipeFile(path string) {
	f.t.Helper()
	clone := filepath.Join(f.t.TempDir(), "other")
	f.git(f.t.Context(), "", "clone", "-q", f.repoDir(f.appID, hq.RecipeRepo), clone)
	f.git(f.t.Context(), clone, "rm", "-q", "--", path)
	f.git(f.t.Context(), clone, "-c", "user.name=Ada", "-c", "user.email=ada@example.invalid", "commit", "-qm", "Drop a tier")
	if out, err := f.lab.combined(f.t.Context(), "", append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "FAKE_HQ_AS_HQ=1"),
		"git", "-C", clone, "push", "-q", "origin", "main"); err != nil {
		f.t.Fatalf("land on main: %v\n%s", err, out)
	}
}

// tierClash carries keep out on the add-site change, which HQ told this Mate
// clashes with main in the recipe repository.
func tierClash(t *testing.T, hqc hq.Client, app, head string, keep map[string]string) (line string, err error) {
	t.Helper()
	told := hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}
	return settleTierChoice(t.Context(), hqc, clashedDraft(told, app, head, false), t.TempDir(), "add-site", keep)
}

// The person's choice is written with the merge and handed over again; a
// choice that leaves an entry open, or names none, writes nothing.
// witness: internal/tools/draft_tier_choice.go | 			chosen[part] = side → 			chosen[part] = side[:0] + bundle.KeepMain
// witness: internal/tools/draft_tier_choice.go | 		if stamp, known := asked[key]; !known { → 		if stamp, known := asked[key]; !known && false {
// witness: internal/tools/draft_tier_choice.go | ours && at == stamp { → ours && at != "" {
// witness: internal/tools/draft_tier_choice.go | 			values[answered] = keep[answered] → 			values[answered] = "<main or branch> " + d.stamp
func TestDraftTierChoice_NPChosen_ThePersonsChoiceIsMergedAndHandedOver(t *testing.T) {
	t.Parallel()
	const words = "Adds the site."
	lab, hqc, app, _ := clashedDraftLab(t, words)
	const cache = "  - hostname: cache\n    type: valkey@7.2\n"
	path, head := editDraftTier(t, lab, hqc, draftDBInHA+cache+"    mode: HA\n")
	lab.hq.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "A bigger database", map[string]string{
		path: strings.Replace(newPartTier, draftDB, draftDB+"    mode: NON_HA\n", 1) + cache + "    mode: NON_HA\n"})
	db, both := tierTitle(path)+": db", tierTitle(path)+": cache"

	asked, _ := tierClash(t, hqc, app, head, nil)
	stale := askedStamp(t, asked)
	// main's own db moves on between the question and the answer.
	lab.hq.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "An older database", map[string]string{
		path: strings.Replace(newPartTier, draftDB, "    type: postgresql@17\n", 1) + cache + "    mode: NON_HA\n"})
	asked, _ = tierClash(t, hqc, app, head, nil)
	mine, main := bundle.KeepBranch+" "+askedStamp(t, asked), bundle.KeepMain+" "+askedStamp(t, asked)
	for _, tc := range []struct {
		keep  map[string]string
		wants []string
	}{
		{map[string]string{db: mine}, []string{strconv.Quote(both) + " (main:", strconv.Quote(db) + ": " + strconv.Quote(mine)}},
		{map[string]string{db: mine, both: main, "nowhere: db": main}, []string{`keep names "nowhere: db"`}},
		{map[string]string{db: bundle.KeepBranch + " " + stale, both: bundle.KeepMain + " " + stale}, []string{"names no version that stands now", "type postgresql@17"}},
	} {
		line, err := tierClash(t, hqc, app, head, tc.keep)
		for _, want := range tc.wants {
			if err == nil || !strings.Contains(line, want) {
				t.Errorf("keep %v answers %q, %v; want %q", tc.keep, line, err, want)
			}
		}
	}
	if at := lab.refHead(hq.RecipeRepo, "refs/heads/add-site"); at != head {
		t.Fatalf("a choice not carried out moved the branch from %s to %s", head, at)
	}

	line, err := tierClash(t, hqc, app, head, map[string]string{db: mine, both: main})

	merged := lab.refHead(hq.RecipeRepo, "refs/heads/add-site")
	body := lab.fileAt(hq.RecipeRepo, merged, path)
	if err != nil || !strings.Contains(line, "with what the person chose") || !strings.Contains(line, strconv.Quote(db)+" as the branch's (main: no mode, type postgresql@17; the branch: mode HA") ||
		!strings.Contains(body, draftDBInHA) || !strings.Contains(body, cache+"    mode: NON_HA\n") || strings.Count(body, "hostname: cache") != 1 || !bundle.TierListsService(body, "sitestage") {
		t.Errorf("the choice answered %q, %v and left the tier\n%s\nwant db in HA, main's cache and the Draft's part", line, err, body)
	}
	want := []labHandover{{Number: 1, Body: words, Heads: map[string]string{"app": app, hq.RecipeRepo: merged}, Scope: hq.ScopeRepair}}
	if !reflect.DeepEqual(lab.hq.handovers, want) {
		t.Errorf("handovers = %+v, want %+v", lab.hq.handovers, want)
	}
}

// A choice of neither side, or on no branch, is refused with nothing written.
// witness: internal/tools/draft_tier_choice.go | 		if side, _, _ := strings.Cut(keep[key], " "); side != bundle.KeepMain && side != bundle.KeepBranch { → 		if side, _, _ := strings.Cut(keep[key], " "); side == "" {
func TestGroupRecipeKeep_NPNoSide_ANeitherSideChoiceIsRefused(t *testing.T) {
	t.Parallel()
	rt := runtime.Info{InContainer: true, MateEnabled: true}
	for _, tc := range []struct{ branch, side, want string }{
		{"add-site", "mine", "is neither side"},
		{"", bundle.KeepMain, "the call names none"},
	} {
		result, _, err := handleGroupRecipeKeep(t.Context(), nil, rt, t.TempDir(), tc.branch, map[string]string{"3 — Stage: db": tc.side})
		if err != nil || !result.IsError || !strings.Contains(getTextContent(t, result), tc.want) {
			t.Errorf("branch %q, side %q answers %+v, %v; want %q", tc.branch, tc.side, result, err, tc.want)
		}
	}
}

// A tier main removed while the branch edited it is named, never dropped,
// and either answer is carried out.
// witness: internal/tools/draft_tier_repair.go | 			disputes = append(disputes, whole) → 			_ = whole
// witness: internal/tools/draft_tier_repair.go | 			case bundle.KeepBranch: → 			case "":
func TestDraftTierRepair_NPTierGone_ATierMainRemovedAndTheBranchEditedIsAPersonsChoice(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, side := range []string{bundle.KeepMain, bundle.KeepBranch} {
		t.Run(side, func(t *testing.T) {
			t.Parallel()
			lab, hqc, app, _ := clashedDraftLab(t, "Adds the site.")
			path, head := editDraftTier(t, lab, hqc, draftDBInHA)
			mine := lab.hq.recipeFiles(head)[path]
			lab.hq.dropRecipeFile(path)
			key := tierTitle(path) + ": " + bundle.TierWhole

			lines := draftTierRepairTurn(t.Context(), hqc, clashedDraft(hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}, app, head, false), "")
			if len(lines) != 1 || !strings.Contains(lines[0], strconv.Quote(key)+" (main: removed it; the branch: changed it)") || lab.refHead(hq.RecipeRepo, "refs/heads/add-site") != head {
				t.Fatalf("the turn says %q, want the tier named and the branch where it stood", lines)
			}

			if line, err := tierClash(t, hqc, app, head, map[string]string{key: side + " " + askedStamp(t, lines[0])}); err != nil {
				t.Fatalf("the choice was not carried out: %q", line)
			}
			body, held := lab.hq.recipeFiles("refs/heads/add-site")[path]
			if want := map[string]string{bundle.KeepMain: "", bundle.KeepBranch: mine}[side]; body != want || held != (side == bundle.KeepBranch) {
				t.Errorf("%s chosen leaves %q, want %q", side, body, want)
			}
		})
	}
}

// clashedDraft is the Draft of clashedDraftLab as the Mate's state reads it,
// standing as standing and clashing with main in the recipe repository and,
// with appClash, in the app.
func clashedDraft(standing hq.ChangeStanding, app, recipe string, appClash bool) hq.MateState {
	return clashedDraftNext(standing, nil, app, recipe, appClash)
}

// clashedDraftNext is clashedDraft with HQ's next move.
func clashedDraftNext(standing hq.ChangeStanding, next *hq.ChangeNext, app, recipe string, appClash bool) hq.MateState {
	appMerge := hq.MergeClean
	if appClash {
		appMerge = hq.MergeConflict
	}
	id := labApp
	return hq.NewMateState(hq.MateFacts{AppID: &id, Changes: []hq.MateChange{{
		Number: 1, State: hq.ChangeOpen, Branch: "add-site", Standing: standing, Next: next,
		Repos: []hq.ChangeRepo{{Repo: "app", Head: &app, Mergeability: appMerge}, {Repo: hq.RecipeRepo, Head: &recipe, Mergeability: hq.MergeConflict}},
	}}})
}

// witness: internal/tools/draft_tier_repair.go | 	case !change.ClashTold() && !draft.ClashTold(): → 	case change == nil && false:
// witness: internal/hq/changes.go | 	return s != nil && s.Notice != "" && (s.Kind == StandingConflict || s.Kind == StandingNotMerged || s.Kind == StandingSending || s.Kind == DraftReady) → 	return s != nil && s.Notice != ""
// witness: internal/tools/draft_tier_repair.go | 		!slices.ContainsFunc(repos, func(r hq.ChangeRepo) bool { return r.Repo != hq.RecipeRepo && r.Mergeability == hq.MergeConflict }) → 		true
// witness: internal/tools/draft_tier_repair.go | 	case draft.Kind == hq.DraftWorking: → 	case draft.Kind != "":
func TestDraftTierRepair_NPClashFrozen_AHandedOverDraftIsLeftAsHandedOver(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, tc := range []struct {
		name     string
		standing hq.ChangeStanding
		appClash bool
	}{
		{name: "an open Acceptance", standing: draftStanding(hq.DraftAccepting)},
		{name: "a code repository clashing too", standing: draftStanding(hq.DraftReady), appClash: true},
		{name: "a told clash, a code repository clashing too", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}, appClash: true},
		{name: "a blocked Draft", standing: draftStanding(hq.DraftBlocked)},
		{name: "a ready Draft whose clash HQ did not tell", standing: draftStanding(hq.DraftReady)},
		{name: "a Draft whose Accept build failed", standing: draftStanding(hq.DraftFailed)},
		{name: "an Accepted version in conflict HQ did not tell", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict}}},
		{name: "a Merge stopped on the conflict, not told", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingNotMerged, Reason: hq.StandingConflict}}},
		{name: "a failed Preview's notice", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: "failed", Notice: "taken"}}},
		{name: "a told change with an open Acceptance", standing: hq.ChangeStanding{Draft: &hq.StandingSide{Kind: hq.DraftAccepting}, Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lab, hqc, app, recipe := clashedDraftLab(t, "Adds the site.")

			lines := draftTierRepairTurn(t.Context(), hqc, clashedDraft(tc.standing, app, recipe, tc.appClash), "")

			if len(lines) != 0 {
				t.Errorf("lines = %q, want none", lines)
			}
			if head := lab.refHead(hq.RecipeRepo, "refs/heads/add-site"); head != recipe {
				t.Errorf("the handed-over branch moved %s → %s", recipe, head)
			}
			if len(lab.hq.handovers) != 0 {
				t.Errorf("handovers = %+v, want none", lab.hq.handovers)
			}
		})
	}
}

// witness: internal/tools/draft_tier_repair.go | 		return true, true → 		return false, false
// witness: internal/hq/changes.go | (s.Kind == StandingConflict || s.Kind == StandingNotMerged || s.Kind == StandingSending || s.Kind == DraftReady) → s.Kind == StandingConflict
// witness: internal/tools/draft_tier_repair.go | 	case draft == nil, draft.ClashTold(): → 	case draft == nil:
// witness: internal/tools/draft_tier_repair.go | 	if c.Standing.Draft != nil { → 	if c.Standing.Draft != nil && false {
// witness: internal/tools/draft_tier_repair.go | 	heads[hq.RecipeRepo] = merged → 	heads[hq.RecipeRepo] = c.Heads()[hq.RecipeRepo]
// witness: internal/tools/draft_tier_repair.go | Handover: true, Scope: scope}) → Handover: true, Scope: scope[:0]})
func TestDraftTierRepair_NPClashHandBack_AGroupOnlyClashIsRepairedAndHandedOverAgain(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, tc := range []struct {
		name     string
		standing hq.ChangeStanding
		scope    string
	}{
		{name: "a ready Draft, its notice waiting", standing: hq.ChangeStanding{Draft: &hq.StandingSide{Kind: hq.DraftReady, Notice: "waiting"}}},
		{name: "a ready Draft newer than the Accepted version, its notice taken", standing: hq.ChangeStanding{Draft: &hq.StandingSide{Kind: hq.DraftReady, Notice: "taken"},
			Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}},
		{name: "an Accepted version in conflict, its notice waiting", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "waiting"}}, scope: hq.ScopeRepair},
		{name: "an Accepted version in conflict, its notice taken", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}, scope: hq.ScopeRepair},
		{name: "a Merge stopped on the conflict, told", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingNotMerged, Reason: hq.StandingConflict, Notice: "taken"}}, scope: hq.ScopeRepair},
		{name: "an Accepted version GitHub's branch has commits beside, told", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingSending, Reason: hq.StandingDiverged, Notice: "waiting"}}, scope: hq.ScopeRepair},
		{name: "a Merge ended by Not now, its conflict notice kept", standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingNotMerged, Reason: "not now", Notice: "taken"}}, scope: hq.ScopeRepair},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const words = "Adds the site.\n\nIts stage serves the landing page."
			lab, hqc, app, recipe := clashedDraftLab(t, words)

			lines := draftTierRepairTurn(t.Context(), hqc, clashedDraft(tc.standing, app, recipe, false), "")

			if len(lines) != 1 || !strings.Contains(lines[0], "over again with its description as it stood") || !strings.Contains(lines[0], "nothing is yours to do") {
				t.Fatalf("lines = %q, want the repair and the handover said", lines)
			}
			repaired := lab.refHead(hq.RecipeRepo, "refs/heads/add-site")
			if repaired == recipe {
				t.Fatal("the recipe branch was not repaired")
			}
			want := []labHandover{{Number: 1, Body: words, Heads: map[string]string{"app": app, hq.RecipeRepo: repaired}, Scope: tc.scope}}
			if !reflect.DeepEqual(lab.hq.handovers, want) {
				t.Errorf("handovers = %+v, want the repaired heads handed over with the words HQ held", lab.hq.handovers)
			}
		})
	}
}

// witness: internal/tools/draft_tier_repair.go | gained = append(gained, tierTitle(path)) → gained = nil
func TestDraftTierRepair_NPGained_ATierMainGainedIsNamed(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, false)
	agent := hq.RecipeTierPaths[hq.RecipeTierMate]
	early := map[string]string{}
	for tier, path := range hq.RecipeTierPaths {
		if tier != hq.RecipeTierMate {
			early[path] = newPartTier
		}
	}
	lab.hq.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "The recipe", early)
	lab.snapshotMate(t.Context())
	lab.leaseBranch("add-site")
	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}
	// Main gains the AI Agent tier after the Draft began, and a sibling's
	// service where the Draft's entries went.
	later := map[string]string{agent: newPartTier}
	for path := range early {
		later[path] = newPartTier + "  - hostname: cache\n    type: valkey@7.2\n    mode: NON_HA\n"
	}
	lab.hq.landAs(hq.RecipeRepo, "Ada", "ada@example.invalid", "Add the cache and the agent tier", later)
	app := labApp
	hqc, err := hq.Open(lab.hq.client(), lab.birth.d.identity())
	if err != nil {
		t.Fatal(err)
	}

	lines := draftTierRepairTurn(t.Context(), hqc, hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{{
		Number: 1, State: hq.ChangeOpen, Branch: "add-site", Standing: toldWhileWorking(),
		Repos: []hq.ChangeRepo{{Repo: "app"}, {Repo: hq.RecipeRepo, Mergeability: hq.MergeConflict}},
	}}}), "")

	if len(lines) != 1 || !strings.Contains(lines[0], "("+tierTitle(agent)+") carry none of its new parts") {
		t.Fatalf("lines = %q, want the tier main gained named", lines)
	}
	if body := lab.fileAt(hq.RecipeRepo, "refs/heads/add-site", agent); strings.TrimSpace(body) != strings.TrimSpace(newPartTier) {
		t.Errorf("the tier main gained reached the Draft's branch other than main holds it:\n%s", body)
	}
	if body := lab.fileAt(hq.RecipeRepo, "refs/heads/add-site", hq.RecipeTierPaths[hq.RecipeTierStage]); !strings.Contains(body, "hostname: sitestage") {
		t.Errorf("the Draft's entries left the tier the plan saw:\n%s", body)
	}
}

// witness: internal/tools/pooled_draft.go | commit, err := scratch.Commit(ctx, hq.CommitSpec{Tree: tree, Parents: []string{base}, Message: message, → commit, err := scratch.Commit(ctx, hq.CommitSpec{Tree: tree, Parents: nil, Message: message,
func TestPlanNewPart_NPOnHead_TheSetupsMoveTheDraftsBranchForward(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	work := lab.hq.pushAppBranch("add-site", map[string]string{"site.js": "console.log('site')\n"})

	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}

	head := lab.refHead("app", "refs/heads/add-site")
	if parent := lab.refHead("app", head+"^"); parent != work {
		t.Errorf("the setups' commit sits on %s, want the branch's head %s", parent, work)
	}
	if body := lab.fileAt("app", head, "site.js"); !strings.Contains(body, "site") {
		t.Errorf("the agent's work on the branch is gone: %q", body)
	}
	if !strings.Contains(lab.fileAt("app", head, "zerops.yaml"), "setup: sitepool") {
		t.Error("the setups' commit lacks the pool's setup")
	}
}

// witness: internal/tools/pooled_draft.go | said.WriteString(draftPersonWords) → said.WriteString("")
func TestPlanNewPart_NPWords_ThePersonIsNeverHandedAFileOrACommand(t *testing.T) {
	t.Parallel()
	d := &planDraft{repository: "app", branch: "add-site", number: 3, setups: "1111111111111111111111111111111111111111"}
	line := pooledPlanStoodLine(mate.HeadlineReady, nil, d)
	for _, want := range []string{`change #3 on branch "add-site"`, "never hand them a file in this container or a command to run"} {
		if !strings.Contains(line, want) {
			t.Errorf("the plan's answer lacks %q:\n%s", want, line)
		}
	}
}

// witness: internal/tools/draft_dropped_pool.go | bool { return doc.FindEntry(m.Hostname) != nil }) → bool { return doc == nil })
// witness: internal/tools/draft_dropped_pool.go | if err := workflow.DeleteServiceMeta(stateDir, m.Hostname); err != nil { → if err := error(nil); err != nil {
// witness: internal/tools/draft_dropped_pool.go | fresh, err := hqc.ReadMate(hq.MatePartChanges).Changes(repo) → fresh, err := changes, error(nil)
// witness: internal/tools/draft_dropped_pool.go | return nil, err → return nil, nil
// witness: internal/tools/draft_dropped_pool.go | if live[i].ID != m.DevPool.ServiceID { → if false {
// witness: internal/tools/draft_dropped_pool.go | if c.State != hq.ChangeClosed || c.Branch == "" || len(closed) == len(dropped) { → if c.State != hq.ChangeClosed || c.Branch == "" {
func TestDroppedDraftPools_NPDropped_AClosedDraftsNewPoolIsDeleted(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}
	if err := workflow.WriteServiceMeta(lab.stateDir, &workflow.ServiceMeta{Hostname: "sitepool", HQ: &workflow.HQRepoRef{AppID: labApp, Repo: "app"},
		DevPool: &workflow.DevPoolRef{ServiceID: "svc-sitepool"}, Stages: []topology.StageRef{{Hostname: "sitestage", SetupName: "site"}}}); err != nil {
		t.Fatal(err)
	}
	hqc, err := hq.Open(lab.hq.client(), lab.birth.d.identity())
	if err != nil {
		t.Fatal(err)
	}
	app := labApp
	stateOf := func(changes ...hq.MateChange) hq.MateState {
		return hq.NewMateState(hq.MateFacts{AppID: &app, Changes: changes})
	}
	dropped := hq.MateChange{Number: 1, State: hq.ChangeClosed, Branch: "add-site", Repos: []hq.ChangeRepo{{Repo: "app"}}}
	again := func(state string) hq.MateChange {
		return hq.MateChange{Number: 2, State: state, Branch: "again", Repos: []hq.ChangeRepo{{Repo: "app"}}}
	}
	clientOf := func() *platform.Mock {
		return platform.NewMock().WithProject(&platform.Project{ID: labMate}).WithServices([]platform.ServiceStack{liveRuntime("svc-sitepool", "sitepool", "swarm@1")})
	}
	var fetches atomic.Int32
	lab.hq.around(func(r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/git-upload-pack") {
			fetches.Add(1)
		}
	}, nil)

	// What one branch's read costs HQ.
	scratch, err := hqc.OpenScratch(t.Context(), labApp, "app")
	if err != nil {
		t.Fatal(err)
	}
	defer scratch.Close()
	if _, _, err := scratch.FetchTip(t.Context(), hqBase); err != nil {
		t.Fatal(err)
	}
	perRead := fetches.Swap(0)

	// The person drops the Draft, and the part is planned again on another,
	// which carries it too.
	lab.hq.closeChange("app", 1)
	lab.hq.handOver("app", "Add the site", "again", map[string]string{"zerops.yaml": lab.fileAt("app", "refs/heads/add-site", "zerops.yaml")})
	lab.snapshotMate(t.Context())

	open := clientOf()
	if lines := droppedDraftPoolsTurn(t.Context(), open, labMate, lab.stateDir, hqc, stateOf(dropped, again(hq.ChangeOpen))); len(lines) != 0 || open.CallCount("DeleteService") != 0 {
		t.Fatalf("the pool of a part an open Draft carries was touched: %q", lines)
	}
	if n := fetches.Load(); n != 2*perRead {
		t.Errorf("the pass made %d fetches, want %d: main and the open Draft alone", n, 2*perRead)
	}
	// A pass that read the changes before the other Draft opened.
	raced := clientOf()
	if lines := droppedDraftPoolsTurn(t.Context(), raced, labMate, lab.stateDir, hqc, stateOf(dropped)); len(lines) != 0 || raced.CallCount("DeleteService") != 0 {
		t.Fatalf("the pool a Draft opened since the pass read the changes carries was touched: %q", lines)
	}

	lab.hq.closeChange("app", 2)
	lab.snapshotMate(t.Context())
	// A lease record that does not read may hold the pool.
	broken := filepath.Join(lab.stateDir, "leases", "sitepool-1.json")
	if err := os.WriteFile(broken, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	unread := clientOf()
	if lines := droppedDraftPoolsTurn(t.Context(), unread, labMate, lab.stateDir, hqc, stateOf(dropped, again(hq.ChangeClosed))); unread.CallCount("DeleteService") != 0 ||
		len(lines) != 1 || !strings.Contains(lines[0], "whether a lease holds it did not read") {
		t.Fatalf("lines = %q, want the pool kept and the unread leases said", lines)
	}
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	// A service somebody made under the pool's name since: only the recorded
	// id is the pool's.
	reused := platform.NewMock().WithProject(&platform.Project{ID: labMate}).WithServices([]platform.ServiceStack{liveRuntime("svc-somebodys", "sitepool", "swarm@1")})
	if lines := droppedDraftPoolsTurn(t.Context(), reused, labMate, lab.stateDir, hqc, stateOf(dropped, again(hq.ChangeClosed))); reused.CallCount("DeleteService") != 0 ||
		len(lines) != 1 || !strings.Contains(lines[0], "sitepool is kept") {
		t.Fatalf("lines = %q, %d deletes: want another service of the pool's name kept and said", lines, reused.CallCount("DeleteService"))
	}
	closed := clientOf()
	lines := droppedDraftPoolsTurn(t.Context(), closed, labMate, lab.stateDir, hqc, stateOf(dropped, again(hq.ChangeClosed)))

	if closed.CallCount("DeleteService") != 1 || len(lines) != 1 || !strings.Contains(lines[0], "sitepool is deleted") {
		t.Errorf("lines = %q, %d deletes: want the closed Draft's pool deleted and said", lines, closed.CallCount("DeleteService"))
	}
	if meta, err := workflow.ReadServiceMeta(lab.stateDir, "sitepool"); err != nil || meta != nil {
		t.Errorf("the pool's record = %+v (%v), want it gone", meta, err)
	}
}

// witness: internal/tools/pooled_draft.go | case found && head != mainHead: → case false && found && head != mainHead:
// witness: internal/tools/pooled_draft.go | if !opened.Created || !errors.As(refusal, &said) || (said.Code != platform.ErrPrerequisiteMissing && said.Code != platform.ErrInvalidParameter) { → if !opened.Created || !errors.As(refusal, &said) {
func TestPlanNewPart_NPKeepWork_ARefusalNeverClosesAChangeHoldingWork(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	if err := lab.plan(); err != nil {
		t.Fatalf("the first plan: %v", err)
	}
	lab.snapshotMate(t.Context())
	lab.leaseBranch("other-work")
	work := lab.hq.pushAppBranch("other-work", map[string]string{"site.js": "console.log('site')\n"})

	err := lab.plan()

	var refusal *platform.PlatformError
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "holds work of its own") {
		t.Fatalf("plan = %v, want a refusal that keeps the change holding work open", err)
	}
	if change := lab.hq.answeredOpen("app", "other-work"); change == nil {
		t.Error("the change carrying the branch's work was closed")
	}
	if head := lab.refHead("app", "refs/heads/other-work"); head != work {
		t.Errorf("the branch moved from the work %s to %s", work, head)
	}

	// HQ refuses the recipe repository's join on a fresh Draft for a reason
	// of its own: the plan fails, and the change it opened stays for the plan
	// sent again.
	fresh := newNewPartLab(t, true)
	fresh.leaseBranch("add-site")
	var opens atomic.Int32
	fresh.hq.refuseWith(http.StatusConflict, "conflict", "busy", 1, func(r *http.Request) bool {
		return r.Method == http.MethodPost && r.URL.Path == "/api/mate/changes" && opens.Add(1) == 2
	})
	if err := fresh.plan(); err == nil {
		t.Fatal("the plan passed though HQ refused the join")
	}
	if change := fresh.hq.answeredOpen("app", "add-site"); change == nil {
		t.Error("HQ's own refusal closed the plan's change")
	}
}

// toldWhileWorking is HQ's standing of an Accepted version in conflict whose
// Mate HQ told to bring main in (its conflict notice), with a newer
// Draft its Mate is working on: zcp repairs it and leaves the handover to the
// Mate.
func toldWhileWorking() hq.ChangeStanding {
	return hq.ChangeStanding{Draft: &hq.StandingSide{Kind: hq.DraftWorking}, Change: &hq.StandingSide{Kind: hq.StandingConflict, Notice: "taken"}}
}

// draftStanding is HQ's standing of a Draft that reads kind.
func draftStanding(kind string) hq.ChangeStanding {
	return hq.ChangeStanding{Draft: &hq.StandingSide{Kind: kind}}
}

// sitePoolYAML is a zerops.yaml a person wrote with the part site's pool
// setup as a pool runs it, or, broken, without its first preview port.
func sitePoolYAML(t *testing.T, parts []pooledPlanPart, broken bool) string {
	t.Helper()
	files, err := ops.SetupFiles(poolPartsOf(parts), schema.Embedded(), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	body, _, _ := strings.Cut(files["zerops.yaml"], "  - setup: site\n")
	var out []string
	lines := strings.Split(body, "\n")
	for i := 0; i < len(lines); i++ {
		var port int
		if _, err := fmt.Sscanf(strings.TrimSpace(lines[i]), "- port: %d", &port); err == nil && broken && port == 4001 {
			i++ // its httpSupport line
			continue
		}
		out = append(out, lines[i])
	}
	return strings.Join(out, "\n")
}

// pushAsMate pushes files onto branch of the application's repository app,
// cut from main where the branch is not there yet, as the Mate's agent in
// its own shell does.
func (l *newPartLab) pushAsMate(branch string, files map[string]string) {
	l.t.Helper()
	const repo = "app"
	f := l.hq
	clone := filepath.Join(l.t.TempDir(), "fix")
	f.git(l.t.Context(), "", "clone", "-q", f.repoDir(f.appID, repo), clone)
	if l.refHead(repo, "refs/heads/"+branch) != "" {
		f.git(l.t.Context(), clone, "checkout", "-q", branch)
	} else {
		f.git(l.t.Context(), clone, "checkout", "-q", "-b", branch, "origin/main")
	}
	for name, body := range files {
		// replayed, git made no clone: the work's directories are Go's
		if err := os.MkdirAll(filepath.Dir(filepath.Join(clone, name)), 0o700); err != nil {
			l.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(clone, name), []byte(body), 0o600); err != nil {
			l.t.Fatal(err)
		}
	}
	f.git(l.t.Context(), clone, "add", "-A")
	f.git(l.t.Context(), clone, "-c", "user.name=Mate", "-c", "user.email=mate@example.invalid", "commit", "-qm", "Add the ports a dev pool needs")
	if out, err := f.lab.combined(l.t.Context(), "", append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "FAKE_HQ_AS_HQ=1"),
		"git", "-C", clone, "push", "-q", "origin", "HEAD:refs/heads/"+branch); err != nil {
		l.t.Fatalf("the fix's push: %v\n%s", err, out)
	}
}

// NP-KEPT-REPAIR — Wherever the code is kept, a pool setup a person wrote
// that a pool cannot run refuses the plan with the Draft that carries the
// parts left open, nothing of zcp's on it, and its branch named for the
// agent's own fix, never the person sent to fix it on GitHub by hand; once
// the fix is pushed there, the same plan adds the parts on that Draft. Kept
// on GitHub, the refusal says the Draft reaches GitHub as its pull request.
// witness: internal/tools/pooled_draft.go | case onGitHub: → case false:
// witness: internal/tools/pooled_draft.go | if fixed, _ := fixedOnDraft(repos, repository, err); !fixed { → if true {
func TestPlanNewPart_NPKeptRepair_TheFixGoesOnTheDraftWhereverTheCodeIsKept(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	t.Run("kept in Mate", func(t *testing.T) {
		t.Parallel()
		lab := newNewPartLab(t, false)
		lab.hq.landAs("app", "Ada", "ada@example.invalid", "Ada's pool", map[string]string{"zerops.yaml": sitePoolYAML(t, lab.parts, true)})
		mainBefore := lab.refHead("app", "refs/heads/main")
		branch := "mate/" + labMate + "/1"

		err := lab.plan()

		var refusal *platform.PlatformError
		if !errors.As(err, &refusal) || refusal.Code != platform.ErrPrerequisiteMissing {
			t.Fatalf("plan = %v, want the person's setup refused", err)
		}
		for _, want := range []string{"kept in Mate", "git push origin " + branch, "httpSupport: true", "accept", "never ask them to fix it on GitHub by hand"} {
			if !strings.Contains(refusal.Suggestion, want) {
				t.Errorf("the suggestion lacks %q: %s", want, refusal.Suggestion)
			}
		}
		if strings.Contains(refusal.Suggestion, "once a change of theirs") {
			t.Errorf("the suggestion still sends the person: %s", refusal.Suggestion)
		}
		if lab.hq.answeredOpen("app", branch) == nil {
			t.Fatalf("no change of the Mate is open on %s: the fix has no Draft to go on", branch)
		}
		if head := lab.refHead("app", "refs/heads/"+branch); head != "" && head != mainBefore {
			t.Errorf("zcp wrote %s on %s", head, branch)
		}

		lab.pushAsMate(branch, map[string]string{"zerops.yaml": sitePoolYAML(t, lab.parts, false)})
		if err := lab.plan(); err != nil {
			t.Fatalf("the plan after the fix: %v", err)
		}
		if d := lab.birth.draft; d == nil || d.branch != branch {
			t.Fatalf("draft = %+v, want the same change on %s", d, branch)
		}
		if got := lab.refHead("app", "refs/heads/main"); got != mainBefore {
			t.Errorf("main moved from %s to %s", mainBefore, got)
		}
		zerops := lab.fileAt("app", "refs/heads/"+branch, "zerops.yaml")
		for _, want := range []string{"setup: sitepool", "setup: site\n", "port: 4010"} {
			if !strings.Contains(zerops, want) {
				t.Errorf("the Draft's zerops.yaml lacks %q:\n%s", want, zerops)
			}
		}
	})
	t.Run("kept in Mate, on the lease's Draft", func(t *testing.T) {
		t.Parallel()
		lab := newNewPartLab(t, false)
		lab.leaseBranch("add-site")
		lab.pushAsMate("add-site", map[string]string{"zerops.yaml": sitePoolYAML(t, lab.parts, true)})

		err := lab.plan()

		var refusal *platform.PlatformError
		if !errors.As(err, &refusal) || !strings.Contains(refusal.Suggestion, "git push origin add-site") {
			t.Fatalf("plan = %v, want the fix named on the lease's branch add-site", err)
		}
		if lab.hq.answeredOpen("app", "add-site") == nil {
			t.Error("no change of the Mate is open on add-site")
		}
	})
	t.Run("kept on GitHub", func(t *testing.T) {
		t.Parallel()
		lab := newNewPartLab(t, false)
		lab.hq.landAs("app", "Ada", "ada@example.invalid", "Ada's pool", map[string]string{"zerops.yaml": sitePoolYAML(t, lab.parts, true)})
		lab.hq.mu.Lock()
		lab.hq.origins["app"] = hq.RepoOrigin{URL: "https://github.com/acme/app", Mode: hq.OriginOnGitHub}
		lab.hq.mu.Unlock()
		lab.snapshotMate(t.Context())
		mainBefore := lab.refHead("app", "refs/heads/main")
		branch := "mate/" + labMate + "/1"

		err := lab.plan()

		var refusal *platform.PlatformError
		if !errors.As(err, &refusal) || refusal.Code != platform.ErrPrerequisiteMissing {
			t.Fatalf("plan = %v, want the person's setup refused", err)
		}
		for _, want := range []string{"kept on GitHub", "pull request", "git push origin " + branch, "never ask them to fix it on GitHub by hand"} {
			if !strings.Contains(refusal.Suggestion, want) {
				t.Errorf("the suggestion lacks %q: %s", want, refusal.Suggestion)
			}
		}
		if strings.Contains(refusal.Suggestion, "once a change of theirs") {
			t.Errorf("the suggestion still sends the person to GitHub: %s", refusal.Suggestion)
		}
		if lab.hq.answeredOpen("app", branch) == nil {
			t.Fatalf("no change of the Mate is open on %s: the fix has no Draft to go on", branch)
		}

		lab.pushAsMate(branch, map[string]string{"zerops.yaml": sitePoolYAML(t, lab.parts, false)})
		if err := lab.plan(); err != nil {
			t.Fatalf("the plan after the fix: %v", err)
		}
		if d := lab.birth.draft; d == nil || d.branch != branch {
			t.Fatalf("draft = %+v, want the same change on %s", d, branch)
		}
		if got := lab.refHead("app", "refs/heads/main"); got != mainBefore {
			t.Errorf("main moved from %s to %s", mainBefore, got)
		}
	})
}

// NP-DROPPED-REPAIR — A Draft that repaired a pool setup main holds broken
// (a zerops file that does not parse, or a pool setup a pool cannot run: the
// agent's fix on the Draft, B-10), closed without merging, takes the pool it
// gave birth to with it: main's broken pair holds no pool.
// witness: internal/tools/draft_dropped_pool.go | main = nil → return nil
// witness: internal/tools/draft_dropped_pool.go | if held := onMain(m.Hostname); held == nil || !reflect.DeepEqual(*held, *entry) { → if held := onMain(m.Hostname); held == nil || !reflect.DeepEqual(*held, *held) {
func TestDroppedDraftPools_NPDroppedRepair_AClosedRepairDraftsPoolIsDeleted(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, tt := range []struct {
		name string
		main func(lab *newPartLab) string
	}{
		{name: "unparsed", main: func(*newPartLab) string {
			return "zerops:\n  - setup: sitepool\n    build:\n      buildCommands: [true]\n     deployFiles: ./\n"
		}},
		{name: "pool without its first port", main: func(lab *newPartLab) string { return sitePoolYAML(t, lab.parts, true) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newNewPartLab(t, false)
			lab.leaseBranch("add-site")
			lab.hq.landAs("app", "Ada", "ada@example.invalid", "Ada's pool", map[string]string{"zerops.yaml": tt.main(lab)})
			if err := lab.plan(); err == nil {
				t.Fatal("plan over main's broken pair passed, want it refused for the agent's fix")
			}
			lab.pushAsMate("add-site", map[string]string{"zerops.yaml": sitePoolYAML(t, lab.parts, false)})
			if err := lab.plan(); err != nil {
				t.Fatalf("the plan after the fix: %v", err)
			}
			if err := workflow.WriteServiceMeta(lab.stateDir, &workflow.ServiceMeta{Hostname: "sitepool", HQ: &workflow.HQRepoRef{AppID: labApp, Repo: "app"},
				DevPool: &workflow.DevPoolRef{ServiceID: "svc-sitepool"}, Stages: []topology.StageRef{{Hostname: "sitestage", SetupName: "site"}}}); err != nil {
				t.Fatal(err)
			}
			hqc, err := hq.Open(lab.hq.client(), lab.birth.d.identity())
			if err != nil {
				t.Fatal(err)
			}
			app := labApp
			lab.hq.closeChange("app", 1)
			lab.snapshotMate(t.Context())
			state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{{Number: 1, State: hq.ChangeClosed, Branch: "add-site", Repos: []hq.ChangeRepo{{Repo: "app"}}}}})
			client := platform.NewMock().WithProject(&platform.Project{ID: labMate}).WithServices([]platform.ServiceStack{liveRuntime("svc-sitepool", "sitepool", "swarm@1")})

			lines := droppedDraftPoolsTurn(t.Context(), client, labMate, lab.stateDir, hqc, state)

			if client.CallCount("DeleteService") != 1 || len(lines) != 1 || !strings.Contains(lines[0], "sitepool is deleted") {
				t.Errorf("lines = %q, %d deletes: want the closed repair Draft's pool deleted and said", lines, client.CallCount("DeleteService"))
			}
		})
	}
}

// NP-MAIN — see plan_new_part_SENTENCES.md.
// witness: internal/tools/pooled_part.go | case b.main.head == "", err == nil && !builds: → case false && builds:
// witness: internal/tools/pooled_part.go | b.main = birthMain{firstSetup: held.declaration == "", → b.main = birthMain{firstSetup: held.declaration != "",
func TestPlanNewPart_NPMain_TheBirthKnowsWhatEachStageShows(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	site := pooledPartsFromPlan(pooledParts("site"))[0]
	seed, err := ops.SeedFiles([]ops.PoolPart{site.poolPart()}, schema.Embedded())
	if err != nil {
		t.Fatal(err)
	}
	code := map[string]string{"index.js": "console.log('app')\n"}
	withPlaceholder := maps.Clone(code)
	maps.Copy(withPlaceholder, seed)
	built := maps.Clone(withPlaceholder)
	built["zerops.yaml"] = strings.Replace(built["zerops.yaml"], ".zcp/stage-placeholder/~", "./", 1)
	const head = "main"
	for _, tc := range []struct {
		name   string
		files  map[string]string
		row    pooledPlanRow
		want   workflow.StageShows
		cause  string
		draft  bool
		serves workflow.StageShows
	}{
		{name: "code with setups that build it", files: built, row: pooledPlanRow{State: mate.RowDone, Commit: head}, want: workflow.StageShowsMain, serves: workflow.StageShowsMain},
		{name: "code whose setup is the placeholder", files: withPlaceholder, row: pooledPlanRow{State: mate.RowDone, Commit: head}, want: workflow.StageShowsPlaceholder, serves: workflow.StageShowsPlaceholder},
		{name: "a stage that failed", files: built, row: pooledPlanRow{State: mate.RowFailed, Cause: "it lacks a database"}, cause: "it lacks a database"},
		{name: "a stage on another commit", files: built, row: pooledPlanRow{State: mate.RowDone, Commit: "older"}, cause: "it runs another commit than main holds now"},
		{name: "code without setups", files: code, draft: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lab := newNewPartLabOn(t, true, tc.files)
			if err := lab.plan(); err != nil {
				t.Fatalf("plan: %v", err)
			}
			if tc.row.Commit == head {
				tc.row.Commit = lab.refHead("app", "main")
			}
			tc.row.Hostname = site.stage
			rows := []pooledPlanRow{tc.row}
			got := lab.birth.birthOf(rows, lab.parts)
			if tc.draft {
				if got.Draft == 0 || got.Draft != lab.birth.draft.number || got.MainEmpty || len(got.Stages) != 0 {
					t.Errorf("birth = %+v, want the Draft the code was brought in on", got)
				}
				return
			}
			if len(got.Stages) != 1 || got.Stages[0].Shows != tc.want || got.Stages[0].Cause != tc.cause || got.Draft != 0 {
				t.Errorf("birth = %+v, want its stage showing %q, cause %q", got, tc.want, tc.cause)
			}
			if rows[0].Serves != tc.serves {
				t.Errorf("row serves %q, want %q", rows[0].Serves, tc.serves)
			}
		})
	}
}

// witness: internal/tools/pooled_part.go | case hq.FirstComing: → case hq.FirstWord("moving"):
func TestPlanNewPart_PPFirstEnd_TheNextPlanUsesTheCurrentConnection(t *testing.T) {
	t.Parallel()
	l := newNewPartLabOn(t, false, nil)
	f := l.hq
	f.first = map[string]string{"app": "coming"}
	f.origins["app"] = hq.RepoOrigin{URL: "https://github.com/example/app", Mode: hq.OriginOnGitHub}
	var wait codeSourceOpenError
	l.snapshotMate(t.Context())
	if err := l.plan(); !errors.As(err, &wait) || len(f.changes) != 0 {
		t.Fatalf("arriving code opened %d changes, got %v", len(f.changes), err)
	}
	f.first["app"] = "unborn"
	f.origins["app"] = hq.RepoOrigin{URL: "https://github.com/example/app", Mode: hq.OriginFollowed}
	var refused *platform.PlatformError
	l.snapshotMate(t.Context())
	if err := l.plan(); !errors.As(err, &refused) || !strings.Contains(refused.Suggestion, "following it again") || len(f.changes) != 0 {
		t.Fatalf("failed follow has no remedy: %v", err)
	}
	f.first["app"] = "draft"
	f.origins["app"] = hq.RepoOrigin{URL: "https://github.com/example/app", Mode: hq.OriginOnGitHub, Main: hq.OriginMainStopped}
	l.snapshotMate(t.Context())
	if err := l.plan(); err != nil || l.birth.draft == nil || !l.birth.birthOf(nil, nil).GitHubStopped {
		t.Fatalf("stopped connection, draft = %v, error %v", l.birth.draft, err)
	}
}

// witness: internal/tools/pooled_part.go | case hq.FirstComing, hq.FirstAsked, hq.FirstUnborn, hq.FirstDraft: → case hq.FirstComing, hq.FirstUnborn, hq.FirstDraft:
// witness: internal/tools/pooled_part.go | worked = seedWorded(*whole) → worked = false
func TestPlanNewPart_PPFirstRefused_OnlyTheUnchangedSeedCloses(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, scenario := range []string{"unchanged", "reused", "joined", "renamed", "noted", "described", "accepted", "advanced", "lost", "landed"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			l := newNewPartLabOn(t, false, nil)
			f := l.hq
			land := func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/land") }
			if scenario == "reused" {
				f.refuseWith(http.StatusConflict, "conflict", "change_on_task", 1, land)
				if err := l.plan(); err == nil || len(f.changes) != 1 || f.changes[0].State != hq.ChangeOpen {
					t.Fatalf("unrelated refusal lost the seed: %v", err)
				}
			}
			f.lands = true
			if scenario != "landed" {
				f.first = map[string]string{"app": "asked"}
			}
			if scenario == "lost" || scenario == "landed" {
				f.loseAnswers(1, http.StatusBadGateway, land)
			}
			f.around(nil, func(r *http.Request) {
				if !land(r) {
					return
				}
				c := &f.changes[0]
				switch scenario {
				case "joined":
					c.Joined = []string{hq.RecipeRepo}
				case "renamed":
					c.Title = "Work in progress"
				case "noted":
					c.Body = "Keep this work"
				case "described":
					f.described["app#1"] = *f.branchHead(r.Context(), c)
				case "accepted":
					c.AcceptedVersion = &hq.AcceptedVersion{Number: 1}
				}
				l.snapshotMate(t.Context()) //nolint:contextcheck // the lab's read outlives the answer it follows
				if scenario == "advanced" {
					dir := f.repoDir(f.appID, c.Repo)
					head := *f.branchHead(r.Context(), c)
					next := f.git(r.Context(), dir, "-c", "user.name=HQ", "-c", "user.email=hq@hq.invalid", "commit-tree", head+"^{tree}", "-p", head, "-m", "Keep this work")
					f.git(r.Context(), dir, "update-ref", c.Branch, next)
				}
			})
			err := l.plan()
			want := hq.ChangeOpen
			switch scenario {
			case "unchanged", "reused":
				want = hq.ChangeClosed
			case "landed":
				want = hq.ChangeMerged
			}
			if len(f.changes) != 1 {
				t.Fatalf("got %d changes, error %v", len(f.changes), err)
			}
			var waiting codeSourceOpenError
			if scenario != "landed" && scenario != "lost" && !errors.As(err, &waiting) {
				t.Fatalf("expected a wait after the refusal, got %v", err)
			}
			if (err == nil) != (want == hq.ChangeMerged) || f.changes[0].State != want {
				t.Fatalf("seed state = %s, want %s, error %v", f.changes[0].State, want, err)
			}
		})
	}
}
