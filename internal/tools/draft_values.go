package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// A variable a Draft's code reads rides on that Draft as a part it adds does
// (docs/spec-mate.md §2.8b B-11): nothing of a Draft reaches another Mate,
// Stage or Production before it merges, and its variables are there once it
// has. The Mate's own project holds the variable from the moment it was set,
// which is what the Draft's Preview runs with. On the hand-over zcp composes
// the app's environments from that project and writes each value main's tiers
// lack and the Draft's code newly names on the Draft's own branch in the
// recipe repository, which joins the Draft. Every hand-over writes them anew
// (Zcp-Carries), so a variable the Draft no longer names leaves the branch,
// and a Draft closed unmerged leaves nothing anywhere.

// draftValuesBound bounds the carry's reads and writes inside the hand-over's
// own (describeWriteBound).
const draftValuesBound = time.Minute

// draftCarriesTrailer names, on the commit that brings them, the values zcp
// wrote for the Draft as <service>/<KEY>, the project's under draftProject. It
// is how a later hand-over tells its own from what a person wrote there.
const (
	draftCarriesTrailer = "Zcp-Carries: "
	draftProject        = "project"
)

// draftValuesLine is the line of the change's description naming the variables
// the Draft brings.
var draftValuesLine = regexp.MustCompile("^Brings `[^`]+`(?:(?:, | and )`[^`]+`)* to the app's environments when it merges\\.$")

// draftCarry is what a hand-over wrote of its Draft's variables: the commit on
// the Draft's branch in the recipe repository ("" when nothing was written),
// the variables the Draft brings, by name, and the line the hand-over's answer
// adds. read is whether they were compared, so keys is all there is to say.
type draftCarry struct {
	head, line string
	keys       []string
	read       bool
}

// described is text, a change's description, naming the variables the Draft
// brings; text as it is where they were not read.
func (c draftCarry) described(text string) string {
	if !c.read {
		return text
	}
	var lines []string
	if len(c.keys) > 0 {
		lines = []string{"Brings " + namedKeys(c.keys) + " to the app's environments when it merges."}
	}
	return withMarkedLines(text, draftValuesLine, lines)
}

// namedKeys lists keys as a sentence names them, each in code.
func namedKeys(keys []string) string {
	quoted := make([]string, 0, len(keys))
	for _, key := range keys {
		quoted = append(quoted, "`"+key+"`")
	}
	if len(quoted) < 2 {
		return strings.Join(quoted, "")
	}
	return strings.Join(quoted[:len(quoted)-1], ", ") + " and " + quoted[len(quoted)-1]
}

// draftValues is the Draft a hand-over carries the variables of: change number,
// titled title, on branch, at heads in each repository it touches.
type draftValues struct {
	number        int
	title, branch string
	heads         map[string]string
}

// carry brings the Draft's variables onto its branch in the recipe repository
// (above). What HQ or Zerops did not answer leaves the hand-over to go on, its
// line asking for it again; a join HQ refuses (the Draft closed meanwhile)
// refuses the hand-over.
func (d draftValues) carry(ctx context.Context, deps ops.LeaseDeps, httpClient ops.HTTPDoer, rt runtime.Info, work serverWork, appID string) (draftCarry, error) {
	if work.schemas == nil || deps.Client == nil {
		return draftCarry{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, draftValuesBound)
	defer cancel()
	comp, outcome, ok := composeGroupRecipe(ctx, deps.Client, httpClient, rt, deps.StateDir, work.schemas)
	switch {
	case !ok && outcome.Blocked != "":
		return draftCarry{}, nil // a Mate with no recipe yet has no tier to bring a variable to
	case !ok:
		return valuesUnread("what this Mate's project runs: "+outcome.Line, nil), nil
	}
	defer comp.close()
	if comp.appID != appID || comp.main == "" {
		return draftCarry{}, nil
	}
	tiers, err := d.tiers(ctx, comp)
	if err != nil {
		return valuesUnread("the recipe repository's tiers", err), nil
	}
	names, err := d.names(ctx, comp, tiers)
	if err != nil {
		return valuesUnread("which variables the Draft's code names", err), nil
	}
	wrote := draftWrite{files: map[string]string{}, brought: map[string]bool{}, byHand: map[string]bool{}}
	for i := range tiers.of {
		if err := wrote.tier(comp, tiers.of[i], names); err != nil {
			return valuesUnread("the recipe repository's tiers", err), nil
		}
	}
	carry := draftCarry{read: true, keys: wrote.carried()}
	if len(wrote.files) > 0 {
		if err := joinRecipeToDraft(ctx, comp.hqc, d.number, cmp.Or(d.title, "Add variables"), d.branch); err != nil {
			var said *platform.PlatformError
			if errors.As(err, &said) {
				return draftCarry{}, err
			}
			return valuesUnread("the recipe repository's join", err), nil
		}
		if carry.head, err = pushDraftCommit(ctx, comp.scratch, tiers.base, d.branch, wrote.files, wrote.message()); err != nil {
			return valuesUnread("the push of the variables to "+d.branch+" of the recipe repository", err), nil
		}
	}
	carry.line = wrote.words(names, tiers)
	return carry, nil
}

// valuesUnread is a hand-over whose variables were not brought: it goes on, and
// its line says what a Draft that adds one needs before it merges.
func valuesUnread(what string, err error) draftCarry {
	if err != nil {
		what += fmt.Sprintf(" (%v)", err)
	}
	return draftCarry{line: fmt.Sprintf("zcp could not read or write %s, so a variable this Draft adds does not travel with it yet: if it adds one, hand it over again before it merges, or the merged code runs without it in every other environment.", what)}
}

// valueTier is one tier file as the carry reads it: main's body, the branch's
// without what an earlier hand-over brought, the branch's own as it stands,
// and this Mate's composition of it.
type valueTier struct {
	path, main, bare, held, composed string
	// owned is whether held carries zcp's mark for this Mate intact, which
	// then follows the edit.
	owned bool
}

// valueTiers are the tiers of the recipe repository a Draft's variables go
// into: at the Draft's branch there, or at main where it has none.
type valueTiers struct {
	base string
	of   []valueTier
}

// tiers reads the tiers main holds beside the Draft's branch and comp.
func (d draftValues) tiers(ctx context.Context, comp groupRecipeComposition) (valueTiers, error) {
	read, err := readRecipeTiers(ctx, comp)
	if err != nil {
		return valueTiers{}, err
	}
	out := valueTiers{base: comp.main}
	head, onBranch, err := comp.scratch.Fetch(ctx, d.branch)
	if err != nil {
		return valueTiers{}, err
	}
	var brought map[string][]string
	if onBranch {
		out.base = head
		messages, err := comp.scratch.MessagesSince(ctx, comp.main, head)
		if err != nil {
			return valueTiers{}, err
		}
		brought = draftBrought(messages)
	}
	for _, file := range read.composed {
		main, onMain := read.main[file.Path]
		held, found, err := comp.scratch.File(ctx, out.base, file.Path)
		if err != nil {
			return valueTiers{}, err
		}
		if !onMain || !found {
			continue
		}
		tier := valueTier{path: file.Path, main: main, held: held, bare: held, composed: file.Body}
		mate, intact, _ := bundle.TierStamp(held)
		tier.owned = intact && mate == comp.mateID
		for _, host := range slices.Sorted(maps.Keys(brought)) {
			// A key main has come to hold is main's now, whoever brought it.
			keys := slices.DeleteFunc(slices.Clone(brought[host]), func(key string) bool { return bundle.TierHoldsValue(main, host, key) })
			if tier.bare, err = bundle.RemoveTierVaultValues(tier.bare, host, keys); err != nil {
				return valueTiers{}, fmt.Errorf("%s: %w", tierTitle(file.Path), err)
			}
		}
		out.of = append(out.of, tier)
	}
	return out, nil
}

// draftBrought is what the commits' trailers say zcp brought onto a Draft's
// branch: keys by service, the project's under "".
func draftBrought(messages []string) map[string][]string {
	brought := map[string][]string{}
	for _, message := range messages {
		for line := range strings.SplitSeq(message, "\n") {
			list, ok := strings.CutPrefix(line, draftCarriesTrailer)
			if !ok {
				continue
			}
			for entry := range strings.SplitSeq(list, ", ") {
				host, key, ok := strings.Cut(strings.TrimSpace(entry), "/")
				if !ok {
					continue
				}
				if host == draftProject {
					host = ""
				}
				if !slices.Contains(brought[host], key) {
					brought[host] = append(brought[host], key)
				}
			}
		}
	}
	return brought
}

// lacks is what the tier, without what zcp brought, lacks of this Mate's
// composition and main does too: keys by service, the project's under "".
func (t valueTier) lacks() map[string][]string {
	lacks := bundle.TierOwnValues(t.bare, t.composed)
	if shared := bundle.TierProjectValues(t.bare, t.composed, func(string) bool { return true }); len(shared) > 0 {
		lacks[""] = shared
	}
	for host := range lacks {
		lacks[host] = slices.DeleteFunc(lacks[host], func(key string) bool { return bundle.TierHoldsValue(t.main, host, key) })
	}
	maps.DeleteFunc(lacks, func(_ string, keys []string) bool { return len(keys) == 0 })
	return lacks
}

// draftNames is what code names of the keys main's tiers lack: newly those a
// Draft names in a file main does not, atAll those it names anywhere, onMain
// those main names in the same repositories.
type draftNames struct {
	newly, atAll, onMain map[string]bool
}

// carries reports whether the Draft brings key to host's entry of t. A service
// main's tier does not list comes with the Draft, so its variables do too.
func (n draftNames) carries(t valueTier, host, key string) bool {
	return n.newly[key] || n.atAll[key] && host != "" && !bundle.TierListsService(t.main, host)
}

// mainNeeds reports whether main's code needs host's key: it names it, and for
// a service's own value no open Draft names it anew, whose variable it may be.
func (n draftNames) mainNeeds(host, key string) bool {
	return n.onMain[key] && (host == "" || !n.newly[key])
}

// names reads the Draft's code in each repository it touches for the keys the
// tiers lack.
func (d draftValues) names(ctx context.Context, comp groupRecipeComposition, tiers valueTiers) (draftNames, error) {
	lacking := map[string]bool{}
	for _, tier := range tiers.of {
		for _, keys := range tier.lacks() {
			for _, key := range keys {
				lacking[key] = true
			}
		}
	}
	branches := map[string][]string{}
	for repo := range d.heads {
		branches[repo] = []string{d.branch}
	}
	return readDraftNames(ctx, comp, branches, slices.Sorted(maps.Keys(lacking)))
}

// namesInCode reads the app's code on main, and on this Mate's open Drafts,
// for keys.
func namesInCode(ctx context.Context, comp groupRecipeComposition, keys []string) (draftNames, error) {
	repos, err := comp.state.Repos()
	if err != nil {
		return draftNames{}, fmt.Errorf("read the app's repositories: %w", err)
	}
	changes, err := comp.state.Changes("")
	if err != nil {
		return draftNames{}, fmt.Errorf("read the Mate's Drafts: %w", err)
	}
	branches := map[string][]string{}
	for _, repo := range repos {
		branches[repo.Name] = nil
	}
	for _, change := range changes {
		if change.State != hq.ChangeOpen {
			continue
		}
		for _, in := range change.Repos {
			branches[in.Repo] = append(branches[in.Repo], change.Branch)
		}
	}
	return readDraftNames(ctx, comp, branches, keys)
}

// readDraftNames reads main and the given branches of each code repository for
// keys.
func readDraftNames(ctx context.Context, comp groupRecipeComposition, branches map[string][]string, keys []string) (draftNames, error) {
	names := draftNames{newly: map[string]bool{}, atAll: map[string]bool{}, onMain: map[string]bool{}}
	if len(keys) == 0 {
		return names, nil
	}
	for _, repo := range slices.Sorted(maps.Keys(branches)) {
		if repo == hq.RecipeRepo {
			continue
		}
		if err := names.read(ctx, comp, repo, branches[repo], keys); err != nil {
			return draftNames{}, fmt.Errorf("%s: %w", repo, err)
		}
	}
	return names, nil
}

// read adds what repo names of keys, on main and at the tip of each branch.
func (n draftNames) read(ctx context.Context, comp groupRecipeComposition, repo string, branches, keys []string) error {
	scratch, err := comp.hqc.OpenScratch(ctx, comp.appID, repo)
	if err != nil {
		return err
	}
	defer scratch.Close()
	at := func(branch string) (map[string]map[string]bool, error) {
		tip, found, err := scratch.FetchTip(ctx, branch)
		if err != nil || !found {
			return nil, err
		}
		return scratch.Naming(ctx, tip, keys)
	}
	onMain, err := at(hqBase)
	if err != nil {
		return err
	}
	for _, key := range keys {
		n.onMain[key] = n.onMain[key] || len(onMain[key]) > 0
	}
	for _, branch := range branches {
		onBranch, err := at(branch)
		if err != nil {
			return err
		}
		for _, key := range keys {
			n.atAll[key] = n.atAll[key] || len(onBranch[key]) > 0
			for file := range onBranch[key] {
				n.newly[key] = n.newly[key] || !onMain[key][file]
			}
		}
	}
	return nil
}

// draftWrite is what a hand-over writes of a Draft's variables: each edited
// tier by its path, the values each edited tier gains, as a person reads them
// and as the trailer names them, the ones the edit could not write, and which
// of them a person sets in each environment.
type draftWrite struct {
	files          map[string]string
	edits, unwired []string
	brought        map[string]bool
	byHand         map[string]bool
	drawn          bool
}

// tier writes the variables the Draft brings to t.
func (w *draftWrite) tier(comp groupRecipeComposition, t valueTier, names draftNames) error {
	values := t.lacks()
	for host := range values {
		values[host] = slices.DeleteFunc(values[host], func(key string) bool { return !names.carries(t, host, key) })
	}
	maps.DeleteFunc(values, func(_ string, keys []string) bool { return len(keys) == 0 })
	edited := recipeServiceTier{path: t.path, body: t.bare}
	edited.wire(t.composed, values)
	if len(edited.wired) > 0 {
		w.edits = append(w.edits, tierTitle(t.path)+": "+strings.Join(edited.wired, "; "))
	}
	if len(edited.unwired) > 0 {
		w.unwired = append(w.unwired, "in "+tierTitle(t.path)+", "+strings.Join(edited.unwired, "; "))
	}
	byHand, err := ops.TierProjectVariablesToSet(t.composed, func(string) bool { return false })
	if err != nil {
		return err
	}
	for host, keys := range values {
		for _, key := range keys {
			if !bundle.TierHoldsValue(edited.body, host, key) {
				continue
			}
			w.brought[cmp.Or(host, draftProject)+"/"+key] = true
			w.byHand[key] = w.byHand[key] || host == "" && slices.Contains(byHand, key)
			w.drawn = w.drawn || strings.Contains(bundle.TierVaultValue(t.composed, host, key), "<@")
		}
	}
	body := edited.body
	switch {
	case sameYAML(body, t.main):
		body = t.main
	case t.owned && body != t.held:
		body = bundle.StampTier(body, comp.mateID)
	}
	if body == t.held {
		return nil
	}
	if err := bundle.ValidateGroupTier(comp.validator, t.path, body); err != nil {
		return err
	}
	w.files[t.path] = body
	return nil
}

// carried is the variables the Draft brings, by name.
func (w *draftWrite) carried() []string {
	keys := map[string]bool{}
	for entry := range w.brought {
		_, key, _ := strings.Cut(entry, "/")
		keys[key] = true
	}
	return slices.Sorted(maps.Keys(keys))
}

// message is the commit's: what each environment gains, for the person who
// reviews the Draft, and the trailer.
func (w *draftWrite) message() string {
	if len(w.brought) == 0 {
		return "Take the Draft's variables out of the app's environments\n\nThe Draft's code no longer names them.\n"
	}
	return "Bring the Draft's variables to the app's environments\n\n" + strings.Join(w.edits, "\n") + "\n\n" +
		draftCarriesTrailer + strings.Join(slices.Sorted(maps.Keys(w.brought)), ", ") + "\n"
}

// words is what the hand-over's answer says of the Draft's variables, "" when
// it brings none and nothing is left to do.
func (w *draftWrite) words(names draftNames, tiers valueTiers) string {
	var said []string
	if keys := w.carried(); len(keys) > 0 {
		line := fmt.Sprintf("The Draft brings %s: zcp wrote them for the app's environments on its branch, and its description names them. Until it merges no other Mate, Stage or Production has them; the merge gives them to each before the merged code runs there.", namedKeys(keys))
		if w.drawn {
			line += " A secret drawn at random is drawn anew in each."
		}
		if byHand := slices.DeleteFunc(slices.Clone(keys), func(key string) bool { return !w.byHand[key] }); len(byHand) > 0 {
			line += fmt.Sprintf(" The value of %s was set by hand and is copied nowhere: tell the person that after the merge each environment needs its own.", namedKeys(byHand))
		}
		said = append(said, line)
	}
	if len(w.unwired) > 0 {
		said = append(said, "zcp could not write these values into the tiers, so a person adds them, or an environment runs the merged code without them: "+strings.Join(w.unwired, "; ")+".")
	}
	if unnamed := names.unnamed(tiers); len(unnamed) > 0 {
		said = append(said, fmt.Sprintf("Set here and named nowhere in this Draft's code or main's: %s. If this change needs one, such as a value a framework reads by its name alone, write that name in a comment in zerops.yaml, commit, push and hand over again; otherwise it stays in this Mate.", namedKeys(unnamed)))
	}
	return strings.Join(said, " ")
}

// unnamed is the keys the tiers lack that neither the Draft's code nor main's
// names, in the repositories the Draft touches.
func (n draftNames) unnamed(tiers valueTiers) []string {
	unnamed := map[string]bool{}
	for _, tier := range tiers.of {
		for _, keys := range tier.lacks() {
			for _, key := range keys {
				if !n.atAll[key] && !n.onMain[key] {
					unnamed[key] = true
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(unnamed))
}

// sameYAML reports whether two files say the same, their comments and layout
// aside.
func sameYAML(a, b string) bool {
	var inA, inB any
	return yaml.Unmarshal([]byte(a), &inA) == nil && yaml.Unmarshal([]byte(b), &inB) == nil && reflect.DeepEqual(inA, inB)
}
