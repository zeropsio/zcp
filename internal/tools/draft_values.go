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

	"github.com/zeropsio/zcp/internal/held"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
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
//
// A managed service rides with it the same way: one main's tiers lack and the
// Draft's zerops.yaml, or a value the Draft brings, newly reads as
// ${<host>_…} (serviceRead), and a service built from a public repository with the
// value that names it (valueTier.utilities).

// draftValuesBound bounds the carry's reads and writes inside the hand-over's
// own (describeWriteBound).
const draftValuesBound = time.Minute

// draftCarriesTrailer names, on the commit that brings them, the values zcp
// wrote for the Draft as <service>/<KEY>, the project's under draftProject and
// those of a service of that name under draftProjectService, and the services
// it added by hostname alone, carriesNone where it brings none. Every commit zcp writes to a Draft's tiers bears it: it is how a
// later hand-over tells zcp's commits from a person's or the agent's, whose
// author is the same.
const (
	draftCarriesTrailer = "Zcp-Carries: "
	draftProject        = "project"
	draftProjectService = "service:project"
	carriesNone         = "-"
)

// carried is e as the trailer names it (draftCarriesTrailer).
func (e branchEntry) carried() string {
	if e.key == "" {
		return e.host
	}
	host := cmp.Or(e.host, draftProject)
	if e.host == draftProject {
		host = draftProjectService
	}
	return host + "/" + e.key
}

// zcpTierMessage is message on a commit of zcp's own to a Draft's tiers,
// carrying carries.
func zcpTierMessage(message string, carries ...string) string {
	if len(carries) == 0 {
		carries = []string{carriesNone}
	}
	return strings.TrimRight(message, "\n") + "\n\n" + draftCarriesTrailer + strings.Join(carries, ", ") + "\n"
}

// draftValuesLine is the line of the change's description naming the services
// and the variables the Draft brings (draftCarry.brings).
var draftValuesLine = regexp.MustCompile("^Brings (?:the services? )?" + namedKeysForm + "(?:, with " + namedKeysForm + ",)? to the app's environments when it merges\\.$")

// namedKeysForm matches what namedKeys writes.
const namedKeysForm = "`[^`]+`(?:(?:, | and )`[^`]+`)*"

// draftCarry is what a hand-over wrote of its Draft's services and variables:
// the commit on the Draft's branch in the recipe repository ("" when nothing
// was written), the services and the variables the Draft brings, by name, and
// the line the hand-over's answer adds. read is whether they were compared, so
// those are all there is to say.
type draftCarry struct {
	head, line     string
	services, keys []string
	// mates are the services the Draft brings to the app's Mates alone.
	mates []string
	// mended are the variables the Draft corrects in main's tiers
	// (draftWrite.mends).
	mended []string
	read   bool
}

// brings names what the Draft brings, "" for nothing.
func (c draftCarry) brings() string {
	services := "the service " + namedKeys(c.services)
	if len(c.services) > 1 {
		services = "the services " + namedKeys(c.services)
	}
	switch {
	case len(c.services) == 0:
		return namedKeys(c.keys)
	case len(c.keys) == 0:
		return services
	}
	return services + ", with " + namedKeys(c.keys) + ","
}

// described is text, a change's description, naming what the Draft brings;
// text as it is where that was not read.
func (c draftCarry) described(text string) string {
	if !c.read {
		return text
	}
	var lines []string
	if brings := c.brings(); brings != "" {
		lines = []string{"Brings " + brings + " to the app's environments when it merges."}
	}
	text = withMarkedLines(text, draftValuesLine, lines)
	lines = nil
	if len(c.mates) > 0 {
		lines = []string{"Gives every other Mate of the app " + namedKeys(c.mates) + " to run when it merges; Stage and Production do not get it."}
	}
	text = withMarkedLines(text, draftMatesLine, lines)
	lines = nil
	if len(c.mended) > 0 {
		lines = []string{"Corrects " + namedKeys(c.mended) + " in the app's environments, where it names a service they do not run."}
	}
	return withMarkedLines(text, draftMendsLine, lines)
}

// draftMatesLine is the line of the change's description naming the services
// the Draft brings to the app's Mates alone (draftCarry.mates), in its wording
// before too.
var draftMatesLine = regexp.MustCompile("^Gives every (?:new|other) Mate of the app " + namedKeysForm + " to run when it merges; Stage and Production do not get it\\.$")

// draftMendsLine is the line of the change's description naming the variables
// the Draft corrects in main's tiers (draftCarry.mended).
var draftMendsLine = regexp.MustCompile("^Corrects " + namedKeysForm + " in the app's environments, where it names a service they do not run\\.$")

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
// titled title, on branch, at heads in each repository it touches. under is the
// Accepted version it starts on (openBase): what that one brings is its own.
type draftValues struct {
	number        int
	title, branch string
	heads         map[string]string
	under         hq.ChangeBase
}

// openBase is the Accepted version that change number starts on, numbered 0
// for none and once state holds that change settled. Another Mate's is not in
// state: HQ clears the base of a change once it settles.
func openBase(state hq.MateState, number int) (hq.ChangeBase, error) {
	change, err := state.Change(number)
	if err != nil || change == nil || change.Base == nil {
		return hq.ChangeBase{}, err
	}
	base, err := state.Change(change.Base.Number)
	if err != nil || base != nil && base.State != hq.ChangeOpen {
		return hq.ChangeBase{}, err
	}
	return *change.Base, nil
}

// carry brings the Draft's services and variables onto its branch in the
// recipe repository (above). What HQ or Zerops did not answer leaves the hand-over to go on, its
// line asking for it again; a join HQ refuses (the Draft closed meanwhile)
// refuses the hand-over.
func (d draftValues) carry(ctx context.Context, deps ops.LeaseDeps, httpClient ops.HTTPDoer, rt runtime.Info, work serverWork, appID string) (draftCarry, error) {
	if work.schemas == nil || deps.Client == nil {
		return draftCarry{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, draftValuesBound)
	defer cancel()
	comp, outcome, ok := composeGroupRecipePass(ctx, deps.Client, httpClient, rt, deps.StateDir, work.schemas, false, &d, nil)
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
	declined := declinedValues(comp.stateDir, comp.inputs.ProjectEnvs)
	names, err := d.names(ctx, comp, tiers, declined)
	if err != nil {
		return valuesUnread("which services and variables the Draft's code names", err), nil
	}
	reads, err := recipeMainReads(ctx, comp)
	if err != nil {
		return valuesUnread("the zerops.yaml main of the app's repositories holds", err), nil
	}
	wrote := draftWrite{files: map[string]string{}, brought: map[branchEntry]bool{}, services: map[string]bool{}, drawn: map[branchEntry]bool{}}
	for i := range tiers.of {
		if err := wrote.tier(comp, tiers.of[i], names); err != nil {
			return valuesUnread("the recipe repository's tiers", err), nil
		}
	}
	carry := draftCarry{read: true, services: slices.Sorted(maps.Keys(wrote.services)), keys: wrote.carried(), mates: wrote.matesAlone(), mended: wrote.mendedKeys(false)}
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
	told := slices.Concat(wrote.told, names.unsetOnServices(comp, tiers))
	// A branch HQ does not count as this Draft's merges with nothing: a closed
	// Draft leaves its own under the name.
	change, err := comp.state.Change(d.number)
	joined := len(wrote.files) > 0 || (err == nil && change != nil && change.Touches(hq.RecipeRepo))
	var adds map[string][]string
	if joined {
		adds = wrote.adds(tiers.of)
	}
	open := names.unbrought(comp, tiers, reads)
	comp.environments = comp.app.answered(ctx, comp.environments, func(env appEnvironment) []held.Name {
		var asked []held.Name
		for _, value := range told {
			if value.tier == env.tier {
				asked = append(asked, held.Name{Service: value.entry.host, Key: value.entry.key})
			}
		}
		for entry := range open {
			asked = append(asked, held.Name{Service: entry.host, Key: entry.key})
		}
		return asked
	})
	carry.line = strings.TrimSpace(wrote.words(carry.brings(), names, tiers, comp, adds) + d.waiting(names, tiers) + " " + names.leftOpen(comp, tiers, open, declined))
	carry.line = strings.TrimSpace(carry.line + " " + comp.valueWords(told))
	standing := map[string]string{}
	for _, tier := range tiers.of {
		standing[tier.path] = tier.held
	}
	carry.line = strings.TrimSpace(carry.line + " " + recipeGapWords(comp.gapsOf(d.zeropsFiles(ctx, comp, names.files)), standing))
	if !joined {
		return carry, nil
	}
	if withdrawn := withdrawCarriedProposal(ctx, comp, adds); withdrawn != "" {
		carry.line = strings.TrimSpace(carry.line + " " + withdrawn)
	}
	return carry, nil
}

// waiting is what the hand-over's answer says of the variables the Draft names
// on a service that comes with the one it starts on, after one space, "" for
// none.
func (d draftValues) waiting(names draftNames, tiers valueTiers) string {
	waits := map[branchEntry]bool{}
	for _, tier := range tiers.of {
		for host, keys := range tier.waits {
			for _, key := range keys {
				if names.at(tier.path, host).newly[key] && !names.gives[tier.path][host][key] {
					waits[branchEntry{host, key}] = true
				}
			}
		}
	}
	if len(waits) == 0 {
		return ""
	}
	var said []string
	for _, entry := range slices.SortedFunc(maps.Keys(waits), compareEntries) {
		said = append(said, fmt.Sprintf("%s of %s", namedKeys([]string{entry.key}), entry.host))
	}
	if tiers.clash {
		return fmt.Sprintf(" Not written yet, since main gained the service and holds an entry this Draft changed its own way: %s. Hand this Draft over again once its conflict in the recipe repository %q is settled and before it merges, or the merged code runs without it in every other environment.", strings.Join(said, ", "), hq.RecipeRepo)
	}
	return fmt.Sprintf(" Not written yet, since the service comes with Draft #%d, which this one starts on: %s. Hand this Draft over again once #%d merged and before this one does, or the merged code runs without it in every other environment.", d.under.Number, strings.Join(said, ", "), d.under.Number)
}

// setups reads a repository's setup files off the Draft's branch there; none
// for a repository the Draft does not touch, and nil with no Draft.
func (d *draftValues) setups(hqc hq.Client, appID string) recipeRepoSetup {
	if d == nil {
		return nil
	}
	return func(ctx context.Context, repo string) (recipeMainSetup, error) {
		if _, touched := d.heads[repo]; !touched {
			return recipeMainSetup{}, nil
		}
		scratch, err := hqc.OpenScratch(ctx, appID, repo)
		if err != nil {
			return recipeMainSetup{}, fmt.Errorf("%s of %s: %w", d.branch, repo, err)
		}
		defer scratch.Close()
		tip, found, err := scratch.FetchTip(ctx, d.branch)
		if err != nil || !found {
			return recipeMainSetup{}, err
		}
		setup, err := recipeSetupAt(ctx, scratch, tip)
		if err != nil {
			return recipeMainSetup{}, fmt.Errorf("%s of %s: %w", d.branch, repo, err)
		}
		return setup, nil
	}
}

// valuesUnread is a hand-over whose variables were not brought: it goes on, and
// its line says what a Draft that adds one needs before it merges.
func valuesUnread(what string, err error) draftCarry {
	if err != nil {
		what += fmt.Sprintf(" (%v)", err)
	}
	return draftCarry{line: fmt.Sprintf("zcp could not read or write %s, so a variable or a service this Draft adds does not travel with it yet: if it adds one, hand it over again before it merges, or the merged code runs without it in every other environment.", what)}
}

// valueTier is one tier file as the carry reads it: main's body, the branch's
// without the values an earlier hand-over brought, the branch's own as it
// stands, and this Mate's composition of it.
type valueTier struct {
	path, main, bare, held, composed string
	// forked is the tier where the branch left main: what it holds, the merge
	// adds to nothing.
	forked string
	// under is the tier in the version this Draft starts on, main's where there
	// is none: what it holds comes to main before this Draft.
	under string
	// waits are the variables of the services the Draft's branch has no entry
	// for yet: one only under lists, or one main gained where the two clash.
	waits map[string][]string
	// owned is whether held carries zcp's mark for this Mate intact, which
	// then follows the edit.
	owned bool
	// services are the managed services main's body lacks of the composition;
	// brought those of them an earlier hand-over added to the branch.
	services, brought []string
	// utilities are the services built from a public repository main's body
	// lacks of the composition.
	utilities []string
	// theirs are the entries a person or the agent changed last on the
	// branch (peoples): one they hold stays as it is, one they took out
	// stays out.
	theirs map[branchEntry]bool
	// mends are the values main's body holds that name a service the tier
	// does not run (bundle.TierMends); undone are those an earlier hand-over
	// mended that are right again (tierMends).
	mends, undone []bundle.TierMend
}

func compareEntries(a, b branchEntry) int {
	return cmp.Or(cmp.Compare(a.host, b.host), cmp.Compare(a.key, b.key))
}

// branchEntry is one entry of a tier: the variable key of the service host, of
// the project for "", or for no key the service itself.
type branchEntry struct{ host, key string }

// in is the entry as body holds it; placed is false where body does not list
// the service the variable is of.
func (e branchEntry) in(body string) (value string, held, placed bool) {
	switch {
	case e.key == "":
		return "", bundle.TierListsService(body, e.host), true
	case e.host != "" && !bundle.TierListsService(body, e.host):
		return "", false, false
	}
	return bundle.TierVaultValue(body, e.host, e.key), bundle.TierHoldsValue(body, e.host, e.key), true
}

// tookOut reports whether a person or the agent took e out of the tier.
func (t valueTier) tookOut(e branchEntry) bool {
	_, held, _ := e.in(t.held)
	return t.theirs[e] && !held
}

// valueTiers are the tiers of the recipe repository a Draft's variables go
// into: at the Draft's branch there, or at main where it has none.
type valueTiers struct {
	base string
	of   []valueTier
	// clash is whether main gained a service the branch lacks and does not
	// merge into it: a person settles what the two hold their own way.
	clash bool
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
	fork, under := comp.main, ""
	var stacked bool
	if d.under.Number != 0 {
		if under, stacked, err = comp.scratch.FetchVersion(ctx, d.under); err != nil {
			return valueTiers{}, err
		}
	}
	var brought map[string][]string
	var services []string
	var commits []hq.BranchCommit
	if onBranch {
		if out.base, out.clash, err = withMainServices(ctx, comp, read.main, head); err != nil {
			return valueTiers{}, err
		}
		if fork, err = comp.scratch.MergeBase(ctx, out.base, comp.main); err != nil {
			return valueTiers{}, err
		}
		if commits, err = comp.scratch.CommitsSince(ctx, comp.main, out.base); err != nil {
			return valueTiers{}, err
		}
		brought, services = draftBrought(commits)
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
		tier := valueTier{path: file.Path, main: main, held: held, bare: held, composed: file.Body, under: main}
		if stacked {
			body, found, err := comp.scratch.File(ctx, under, file.Path)
			if err != nil {
				return valueTiers{}, err
			}
			if found {
				tier.under, tier.waits = body, bundle.TierOwnValues(body, file.Body)
				maps.DeleteFunc(tier.waits, func(host string, _ []string) bool { return bundle.TierListsService(main, host) })
			}
		}
		if out.clash {
			tier.waits = bundle.TierOwnValues(main, file.Body)
			maps.DeleteFunc(tier.waits, func(host string, _ []string) bool { return bundle.TierListsService(held, host) })
		}
		mate, intact, _ := bundle.TierStamp(held)
		tier.owned = intact && mate == comp.mateID
		for _, host := range slices.Sorted(maps.Keys(brought)) {
			// A key main has come to hold is main's now, whoever brought it.
			keys := slices.DeleteFunc(slices.Clone(brought[host]), func(key string) bool { return bundle.TierHoldsValue(main, host, key) })
			if tier.bare, err = bundle.RemoveTierVaultValues(tier.bare, host, keys); err != nil {
				return valueTiers{}, fmt.Errorf("%s: %w", tierTitle(file.Path), err)
			}
		}
		tier.services = slices.DeleteFunc(lackedServices(comp, main, file.Body), func(host string) bool { return bundle.TierListsService(tier.under, host) })
		tier.utilities = slices.DeleteFunc(lackedUtilities(comp, main, file.Body), func(host string) bool { return bundle.TierListsService(tier.under, host) })
		forked, _, err := comp.scratch.File(ctx, fork, file.Path)
		if err != nil {
			return valueTiers{}, err
		}
		tier.forked = forked
		if tier.mends, tier.undone, err = tierMends(main, held, forked, tier.under, comp.tierWithout[file.Path]); err != nil {
			return valueTiers{}, fmt.Errorf("%s: %w", tierTitle(file.Path), err)
		}
		for _, host := range services {
			if bundle.TierListsService(held, host) && !bundle.TierListsService(main, host) {
				tier.brought = append(tier.brought, host)
			}
		}
		if tier.theirs, err = peoples(ctx, comp.scratch, commits, file.Path, main, tier.entries(brought)); err != nil {
			return valueTiers{}, err
		}
		// The trailer names a service for every tier: one someone added to this
		// tier by hand is theirs.
		tier.brought = slices.DeleteFunc(tier.brought, func(host string) bool { return tier.theirs[branchEntry{host: host}] })
		out.of = append(out.of, tier)
	}
	return out, nil
}

// withMainServices is the head of a Draft's branch in the recipe repository a
// hand-over writes on: head, or main merged into it (mergedTiers), not pushed
// yet, where a tier of main's (mains, by path) gained a service since head left
// it, which has no entry on head to write a variable to. clash is whether the
// two hold an entry their own way, which leaves head as it is.
func withMainServices(ctx context.Context, comp groupRecipeComposition, mains map[string]string, head string) (at string, clash bool, err error) {
	fork, err := comp.scratch.MergeBase(ctx, head, comp.main)
	if err != nil || fork == comp.main {
		return head, false, err
	}
	gained := false
	for _, path := range slices.Sorted(maps.Keys(mains)) {
		held, _, err := comp.scratch.File(ctx, head, path)
		if err != nil {
			return "", false, err
		}
		forked, _, err := comp.scratch.File(ctx, fork, path)
		if err != nil {
			return "", false, err
		}
		gained = gained || slices.ContainsFunc(bundle.TierHostnames(mains[path]), func(host string) bool {
			return !bundle.TierListsService(held, host) && !bundle.TierListsService(forked, host)
		})
	}
	if !gained {
		return head, false, nil
	}
	merge, err := mergedTiers(ctx, comp.scratch, head, comp.main, nil, false, nil)
	if err != nil {
		return "", false, err
	}
	if slices.ContainsFunc(merge.disputes, func(d tierDispute) bool { return !d.Settled }) {
		return head, true, nil
	}
	at, err = merge.commitOn(ctx, comp.scratch, head, comp.main, fmt.Sprintf("Merge %s, keeping the Draft's tier edits", hqBase))
	return at, false, err
}

// tierMends are what main's tier holds of a service that neither it nor held,
// the same tier on the Draft's branch, runs. undone are the values the branch
// lacks addresses of, each naming a service one of the two runs now. A value
// that differs between main and fork, the tier the branch started from, is in
// neither: main changed it since, and the merge brings that. One that differs
// between main and under, the tier the Draft starts on, is that one's to mend.
func tierMends(main, held, fork, under string, without func(string, []string) (string, string, bool)) (mends, undone []bundle.TierMend, err error) {
	if without == nil {
		return nil, nil, nil
	}
	as := func(body, other string, m bundle.TierMend) bool {
		return bundle.TierHoldsValue(body, m.Host, m.Key) == bundle.TierHoldsValue(other, m.Host, m.Key) &&
			bundle.TierVaultValue(body, m.Host, m.Key) == bundle.TierVaultValue(other, m.Host, m.Key)
	}
	runs := slices.Concat(bundle.TierHostnames(main), bundle.TierHostnames(held))
	mends, err = bundle.TierMends(main, func(value string, _ []string) (rest, names string, public bool) {
		return without(value, runs)
	})
	if err != nil {
		return nil, nil, err
	}
	mends = slices.DeleteFunc(mends, func(m bundle.TierMend) bool { return !as(fork, main, m) || !as(under, main, m) })
	all, err := bundle.TierMends(main, func(string, []string) (rest, names string, public bool) { return "", "", false })
	if err != nil {
		return nil, nil, err
	}
	for _, m := range all {
		stands := slices.ContainsFunc(mends, func(other bundle.TierMend) bool { return other.Host == m.Host && other.Key == m.Key })
		if !stands && as(fork, main, m) && !as(held, main, m) && m.RunsAgain(held, main, runs) {
			undone = append(undone, m)
		}
	}
	return mends, undone, nil
}

// entries are the entries a hand-over may write to the tier: the variables
// brought names, each variable and service the tier lacks, and each value main's
// holds that it mends or mended.
func (t valueTier) entries(brought map[string][]string) []branchEntry {
	entries := map[branchEntry]bool{}
	for _, keys := range []map[string][]string{brought, t.lacks()} {
		for host := range keys {
			for _, key := range keys[host] {
				entries[branchEntry{host, key}] = true
			}
		}
	}
	for _, mend := range slices.Concat(t.mends, t.undone) {
		entries[branchEntry{mend.Host, mend.Key}] = true
	}
	for _, lacked := range slices.Concat(t.services, t.utilities, t.brought) {
		entries[branchEntry{host: lacked}] = true
	}
	return slices.Collect(maps.Keys(entries))
}

// lackedServices are the managed services this Mate's project runs that
// composed, its composition of a tier, lists and body does not.
func lackedServices(comp groupRecipeComposition, body, composed string) []string {
	var lacks []string
	for _, m := range comp.inputs.ManagedServices {
		if bundle.TierListsService(composed, m.Hostname) && !bundle.TierListsService(body, m.Hostname) {
			lacks = append(lacks, m.Hostname)
		}
	}
	return lacks
}

// lackedUtilities is lackedServices of the services built from a public
// repository. composed leaves a mail catcher out of every tier but the AI Agent
// one.
func lackedUtilities(comp groupRecipeComposition, body, composed string) []string {
	var lacks []string
	for _, u := range comp.inputs.Utilities {
		if bundle.TierListsService(composed, u.Hostname) && !bundle.TierListsService(body, u.Hostname) {
			lacks = append(lacks, u.Hostname)
		}
	}
	return lacks
}

// serviceRead is the key draftNames holds a read of the service host under: no
// variable's name, since a zerops.yaml reads a service by a variable of it or
// by its address (bundle.ServicesRead).
func serviceRead(host string) string { return serviceReadPrefix + host }

const serviceReadPrefix = "service "

// draftBrought is what the commits' trailers say zcp brought onto a Draft's
// branch: keys by service, the project's under "", and the services it added.
func draftBrought(commits []hq.BranchCommit) (brought map[string][]string, services []string) {
	brought = map[string][]string{}
	for _, commit := range commits {
		for line := range strings.SplitSeq(commit.Message, "\n") {
			list, ok := strings.CutPrefix(line, draftCarriesTrailer)
			if !ok {
				continue
			}
			for entry := range strings.SplitSeq(list, ", ") {
				host, key, ok := strings.Cut(strings.TrimSpace(entry), "/")
				if !ok {
					if host != "" && host != carriesNone && !slices.Contains(services, host) {
						services = append(services, host)
					}
					continue
				}
				switch host {
				case draftProject:
					host = ""
				case draftProjectService:
					host = draftProject
				}
				if !slices.Contains(brought[host], key) {
					brought[host] = append(brought[host], key)
				}
			}
		}
	}
	return brought, services
}

// peoples is which of entries in the tier at path, main's body of it main, the
// last of commits to change it, a Draft's branch newest first, is not zcp's: taking one out is a
// change as writing one is. A merge changed what none of its parents holds,
// and what one of them does is whose it was there.
func peoples(ctx context.Context, scratch *hq.Scratch, commits []hq.BranchCommit, path, main string, entries []branchEntry) (map[branchEntry]bool, error) {
	type state struct {
		value        string
		held, theirs bool
	}
	theirs := map[branchEntry]bool{}
	if len(entries) == 0 || len(commits) == 0 {
		return theirs, nil
	}
	onMain := make(map[branchEntry]state, len(entries))
	for _, entry := range entries {
		if value, held, placed := entry.in(main); placed {
			onMain[entry] = state{value: value, held: held}
		}
	}
	at := make(map[string]map[branchEntry]state, len(commits))
	for _, commit := range slices.Backward(commits) {
		body, _, err := scratch.File(ctx, commit.SHA, path)
		if err != nil {
			return nil, err
		}
		byZcp := strings.Contains(commit.Message, "\n"+draftCarriesTrailer)
		var parents []map[branchEntry]state
		for _, parent := range commit.Parents {
			if was, onBranch := at[parent]; onBranch {
				parents = append(parents, was)
			}
		}
		if len(parents) == 0 {
			// It follows main.
			parents = append(parents, onMain)
		}
		at[commit.SHA] = make(map[branchEntry]state, len(entries))
		for _, entry := range entries {
			value, held, placed := entry.in(body)
			if !placed {
				// A service that left took its variables with it.
				continue
			}
			now := state{value, held, !byZcp}
			kept := slices.DeleteFunc(slices.Clone(parents), func(parent map[branchEntry]state) bool {
				return parent[entry].value != value || parent[entry].held != held
			})
			if len(kept) > 0 {
				now.theirs = slices.ContainsFunc(kept, func(parent map[branchEntry]state) bool { return parent[entry].theirs })
			}
			at[commit.SHA][entry] = now
		}
	}
	for entry, last := range at[commits[0].SHA] {
		theirs[entry] = last.theirs
	}
	return theirs, nil
}

// lacks is what the tier, without what zcp brought, lacks of this Mate's
// composition and main does too: keys by service, the project's under "".
func (t valueTier) lacks() map[string][]string {
	lacks := bundle.TierOwnValues(t.bare, t.composed)
	if shared := bundle.TierProjectValues(t.bare, t.composed, func(string) bool { return true }); len(shared) > 0 {
		lacks[""] = shared
	}
	for host := range lacks {
		lacks[host] = slices.DeleteFunc(lacks[host], func(key string) bool {
			return bundle.TierHoldsValue(t.main, host, key) || bundle.TierHoldsValue(t.under, host, key)
		})
	}
	maps.DeleteFunc(lacks, func(_ string, keys []string) bool { return len(keys) == 0 })
	return lacks
}

// kept is what a person changed of the values zcp brought that lacks does not
// name: this Mate's composition holds it no more, or under came to hold it.
// Keyed as lacks.
func (t valueTier) kept() map[string][]string {
	kept := map[string][]string{}
	for _, e := range slices.SortedFunc(maps.Keys(t.theirs), compareEntries) {
		if !t.theirs[e] || e.key == "" || !bundle.TierHoldsValue(t.held, e.host, e.key) {
			continue
		}
		writes := bundle.TierHoldsValue(t.composed, e.host, e.key) && !bundle.TierHoldsValue(t.under, e.host, e.key)
		if !writes && !bundle.TierHoldsValue(t.main, e.host, e.key) && !bundle.TierHoldsValue(t.bare, e.host, e.key) {
			kept[e.host] = append(kept[e.host], e.key)
		}
	}
	return kept
}

// draftNames is what code names of the keys main's tiers lack: newly those a
// Draft names on a line that file holds neither on main nor where the Draft
// left main (a constant main calls by the same name is no reading of it); moved,
// by setup, those it names whose value it takes out of that setup, where main
// gives it still (movedOut); atAll those it names anywhere,
// onMain those main names in the same repositories. A managed service is named
// as serviceRead(host), in a zerops.yaml main's does not read it in. on is the branch each of newly was first
// found on. files is the Draft's zerops.yaml by repository, and gives the keys
// its run.envVariables give each service: such a value travels in the code, and
// Zerops refuses the service's own beside it. constant and readOnMain split onMain
// (mainLine): the keys main gives a fixed value in its code, and those it reads
// from its environment.
type draftNames struct {
	newly, atAll, onMain map[string]bool
	moved                map[string]map[string]bool
	constant, readOnMain map[string]bool
	on, files            map[string]string
	gives                map[string]map[string]map[string]bool
	// byRepo is the same of each repository alone, and builtFrom the repository
	// and setup each service is built from (at), by tier as gives is (inTiers).
	byRepo    map[string]draftNames
	builtFrom map[string]map[string]repoSetup
	// services are the project's: a reference is of the longest name it fits.
	services []string
}

// newDraftNames is what no code names yet, its Draft's setup files going to
// files.
func newDraftNames(files map[string]string) draftNames {
	return draftNames{newly: map[string]bool{}, moved: map[string]map[string]bool{}, atAll: map[string]bool{}, onMain: map[string]bool{}, constant: map[string]bool{}, readOnMain: map[string]bool{}, on: map[string]string{}, files: files, byRepo: map[string]draftNames{}}
}

// repoSetup is the setup of a repository's zerops.yaml a service is built from,
// "" for one zcp cannot tell.
type repoSetup struct{ repo, setup string }

// at is what the repository names that host of the tier at path, "" for this
// Mate, is built from, whose code alone reads host's own variables: every
// repository's for the project ("") and for a host zcp knows no repository of.
func (n draftNames) at(path, host string) draftNames {
	if from, known := n.builtFrom[path][host]; known {
		return n.byRepo[from.repo].movedOut(from.setup)
	}
	return n
}

// movedOut is n, one repository's, for the code setup runs, or for every setup
// of it with "": what the Draft takes out of that setup it newly names there,
// where main has no use for the variable yet.
func (n draftNames) movedOut(setup string) draftNames {
	n.newly, n.onMain = maps.Clone(n.newly), maps.Clone(n.onMain)
	for of, keys := range n.moved {
		if setup != "" && of != setup {
			continue
		}
		for key := range keys {
			n.newly[key], n.onMain[key] = true, false
		}
	}
	return n
}

// add adds what repo names, one, to n: a key another repository's main reads
// stays main's, whatever a Draft takes out of one's.
func (n draftNames) add(repo string, one draftNames) {
	n.byRepo[repo] = one
	one = one.movedOut("")
	for _, of := range [][2]map[string]bool{{n.newly, one.newly}, {n.atAll, one.atAll}, {n.onMain, one.onMain}, {n.constant, one.constant}, {n.readOnMain, one.readOnMain}} {
		for key, named := range of[1] {
			of[0][key] = of[0][key] || named
		}
	}
	for key, branch := range one.on {
		n.on[key] = cmp.Or(n.on[key], branch)
	}
}

// carriesService reports whether the Draft brings the service host, which
// main's t lacks, given body, the tier with the values it brings: its
// zerops.yaml newly reads the service, or body does and main's t does not. A
// utility comes with any value body gains that names it, as the hostname alone.
func (n draftNames) carriesService(t valueTier, body, host string) bool {
	if slices.Contains(t.utilities, host) && bundle.TierGainsAddress(t.main, body, host) {
		return true
	}
	return n.newly[serviceRead(host)] || n.readsService(body, host) && !n.readsService(t.main, host)
}

// readsService reports whether body, a tier's, reads the service host.
func (n draftNames) readsService(body, host string) bool {
	return bundle.ServicesRead(body, append(slices.Clone(n.services), host))[host]
}

// mainReadsService reports whether main reads the managed service host: its
// code's zerops.yaml does, or one of tiers, main's.
func (n draftNames) mainReadsService(host string, tiers ...string) bool {
	return n.onMain[serviceRead(host)] || slices.ContainsFunc(tiers, func(body string) bool { return n.readsService(body, host) })
}

// brings reports whether an open Draft's merge brings main a line that names
// key, a variable main has no use for yet: nothing there names it, a constant of
// main's has that name, or main's zerops.yaml still gives it. One main reads is
// main's own, whatever a Draft adds, and so is one main names in a way zcp
// cannot tell.
func (n draftNames) brings(key string) bool {
	return n.newly[key] && (!n.onMain[key] || n.constant[key] && !n.readOnMain[key])
}

// environmentWord is what a line reading the environment has in it in the
// languages an app is written in: process.env, os.environ, getenv, ENV[…].
var environmentWord = regexp.MustCompile(`(?i)env(iron)?\b`)

// configFile is a file that only ever names variables.
var configFile = regexp.MustCompile(`(^|/)\.env[^/]*$|\.(ya?ml|json)$`)

// setupFile is a repository's zerops.yaml, at any depth.
var setupFile = regexp.MustCompile(`(^|/)zerops\.ya?ml$`)

// mainLine reports whether line, one of main's that names key, gives it a fixed
// value in the code (constant) or reads it from the environment (read). Neither
// for one that may do either.
func mainLine(line hq.Line, key string) (constant, read bool) {
	if configFile.MatchString(line.File) || environmentWord.MatchString(line.Text) {
		return false, true
	}
	named := regexp.QuoteMeta(key) + `\b['"]?\s*`
	fixed := regexp.MustCompile(`\b` + named + "(:?\\s*\\w+\\s*)?(=>|:=|=|:)\\s*['\"`\\d]|\\bdefine\\(\\s*['\"]" + named + ",")
	return fixed.MatchString(line.Text), false
}

// carries reports whether the Draft brings key to host's entry of t. A service
// main's tier does not list comes with the Draft, so its variables do too.
func (n draftNames) carries(t valueTier, host, key string) bool {
	at := n.at(t.path, host)
	return !n.gives[t.path][host][key] && (at.newly[key] || at.atAll[key] && host != "" && !bundle.TierListsService(t.main, host))
}

// givenIn is the keys the merged zerops.yaml gives each runtime of comp's in
// its setup's run.envVariables (inTiers): files, the Draft's by repository,
// else the one the runtime is composed from.
func (c groupRecipeComposition) givenIn(files map[string]string) map[string]map[string]map[string]bool {
	gives := map[string]map[string]bool{}
	for _, r := range c.inputs.Runtimes {
		_, repo, ok := hq.RepoOf(r.RepoURL, c.hqc.Address(), c.appID)
		if !ok {
			continue
		}
		r.ZeropsYAMLBody = cmp.Or(files[repo], r.ZeropsYAMLBody)
		gives[r.DevHostname] = bundle.SetupRunKeys(r.ZeropsYAMLBody, r.SetupName)
		maps.Copy(gives, bundle.StageRunKeys(r))
	}
	return inTiers(c, gives)
}

// serviceNames are the hostnames of comp's runtimes, their stages and managed
// services.
func (c groupRecipeComposition) serviceNames() []string {
	names := make([]string, 0, len(c.inputs.ManagedServices)+2*len(c.inputs.Runtimes))
	for _, m := range c.inputs.ManagedServices {
		names = append(names, m.Hostname)
	}
	for _, r := range c.inputs.Runtimes {
		names = append(names, r.DevHostname)
		for _, stage := range r.Stages {
			names = append(names, stage.Hostname)
		}
	}
	return names
}

// builtFrom is what each runtime of comp's is built from (inTiers).
func (c groupRecipeComposition) builtFrom() map[string]map[string]repoSetup {
	from := map[string]repoSetup{}
	for _, r := range c.inputs.Runtimes {
		_, repo, ok := hq.RepoOf(r.RepoURL, c.hqc.Address(), c.appID)
		if !ok {
			continue
		}
		from[r.DevHostname] = repoSetup{repo, r.SetupName}
		setups := bundle.StageSetups(r)
		for _, stage := range r.Stages {
			from[stage.Hostname] = repoSetup{repo, setups[stage.Hostname]}
		}
	}
	return inTiers(c, from)
}

// inTiers is of, a fact of each runtime by its hostname here, by the import
// file of each tier and the hostname that tier runs it under, and by "" as it
// is here: one tier's name for a runtime may be another runtime's elsewhere.
func inTiers[V any](c groupRecipeComposition, of map[string]V) map[string]map[string]V {
	tiers := map[string]map[string]V{"": of}
	for path, hosts := range c.tierHosts {
		tiers[path] = maps.Clone(of)
		for here, host := range hosts {
			if fact, known := of[here]; known {
				tiers[path][host] = fact
			}
		}
	}
	return tiers
}

// mainNeeds reports whether main's code needs key of the tier at path's host:
// it names it, and for a service's own value no open Draft names it anew, whose
// variable it may be.
func (n draftNames) mainNeeds(path, host, key string) bool {
	at := n.at(path, host)
	return at.onMain[key] && (host == "" || !at.newly[key])
}

// names reads the Draft's code in each repository it touches for the keys the
// tiers lack, those they leave a person to set, and declined.
func (d draftValues) names(ctx context.Context, comp groupRecipeComposition, tiers valueTiers, declined []string) (draftNames, error) {
	lacking := map[string]bool{}
	for _, key := range declined {
		lacking[key] = true
	}
	for _, value := range comp.devOnly {
		lacking[value.Key] = true
	}
	for _, address := range comp.unplaced {
		lacking[address.Key] = true
	}
	for _, tier := range tiers.of {
		for _, values := range []map[string][]string{tier.lacks(), tier.kept(), tier.waits} {
			for _, keys := range values {
				for _, key := range keys {
					lacking[key] = true
				}
			}
		}
		for _, unset := range comp.tierToSet[tier.path] {
			if unset.Host != "" {
				lacking[unset.Key] = true
			}
		}
		for _, host := range slices.Concat(tier.services, tier.utilities) {
			lacking[serviceRead(host)] = true
		}
	}
	branches := map[string][]string{}
	for repo := range d.heads {
		branches[repo] = []string{d.branch}
	}
	names, err := readDraftNames(ctx, comp, branches, d.under, slices.Sorted(maps.Keys(lacking)), map[string]string{})
	names.gives = comp.givenIn(names.files)
	return names, err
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
	return readDraftNames(ctx, comp, branches, hq.ChangeBase{}, keys, nil)
}

// readDraftNames reads main and the given branches of each code repository for
// keys, and fills files, unless nil, with each branch's zerops.yaml. under is
// the version they start on, numbered 0 for main: a line it holds is not theirs.
func readDraftNames(ctx context.Context, comp groupRecipeComposition, branches map[string][]string, under hq.ChangeBase, keys []string, files map[string]string) (draftNames, error) {
	names := newDraftNames(files)
	names.builtFrom, names.services = comp.builtFrom(), comp.serviceNames()
	if len(keys) == 0 {
		return names, nil
	}
	for _, repo := range slices.Sorted(maps.Keys(branches)) {
		if repo == hq.RecipeRepo {
			continue
		}
		one := newDraftNames(files)
		one.services = names.services
		if err := one.read(ctx, comp, repo, branches[repo], under, keys); err != nil {
			return draftNames{}, fmt.Errorf("%s: %w", repo, err)
		}
		names.add(repo, one)
	}
	return names, nil
}

// read adds what repo names of keys, on main and at the tip of each branch,
// which start on under (readDraftNames).
func (n draftNames) read(ctx context.Context, comp groupRecipeComposition, repo string, branches []string, under hq.ChangeBase, keys []string) error {
	scratch, err := comp.hqc.OpenScratch(ctx, comp.appID, repo)
	if err != nil {
		return err
	}
	defer scratch.Close()
	// A build has a variable of its service under the lifted name alone
	// (bundle.BuildLifts).
	var words, hosts []string
	for _, key := range keys {
		if host, service := strings.CutPrefix(key, serviceReadPrefix); service {
			hosts = append(hosts, host)
		} else {
			words = append(words, key, bundle.RuntimeLiftPrefix+key)
		}
	}
	named := func(rev string) (map[string]map[hq.Line]bool, error) {
		named, err := scratch.Naming(ctx, rev, words)
		if err != nil {
			return nil, err
		}
		lifted := slices.ContainsFunc(keys, func(key string) bool { return len(named[bundle.RuntimeLiftPrefix+key]) > 0 })
		if len(hosts) == 0 && !lifted {
			return named, nil
		}
		files, err := scratch.SetupFiles(ctx, rev)
		if err != nil {
			return nil, err
		}
		for file, body := range files {
			lifts := bundle.BuildLifts(body)
			for _, key := range keys {
				for line := range named[bundle.RuntimeLiftPrefix+key] {
					if line.File != file || !lifts[key] {
						continue
					}
					if named[key] == nil {
						named[key] = map[hq.Line]bool{}
					}
					named[key][line] = true
				}
			}
			read := bundle.ServicesRead(body, slices.Concat(n.services, hosts))
			for _, host := range hosts {
				if !read[host] {
					continue
				}
				key := serviceRead(host)
				if named[key] == nil {
					named[key] = map[hq.Line]bool{}
				}
				named[key][hq.Line{File: file}] = true
			}
		}
		return named, nil
	}
	at := func(branch string) (map[string]map[hq.Line]bool, error) {
		tip, found, err := scratch.FetchTip(ctx, branch)
		if err != nil || !found {
			return nil, err
		}
		if n.files != nil && branch != hqBase {
			for _, name := range []string{"zerops.yaml", "zerops.yml"} {
				body, found, err := scratch.File(ctx, tip, name)
				if err != nil {
					return nil, err
				}
				if found {
					n.files[repo] = body
					break
				}
			}
		}
		return named(tip)
	}
	onMain, err := at(hqBase)
	if err != nil {
		return err
	}
	for _, key := range keys {
		n.onMain[key] = n.onMain[key] || len(onMain[key]) > 0
		for line := range onMain[key] {
			constant, read := mainLine(line, key)
			n.constant[key], n.readOnMain[key] = n.constant[key] || constant, n.readOnMain[key] || read
		}
	}
	// stands is what the branches are laid over: a setting taken out of it is
	// theirs, one the Draft under them took out already is not.
	var onUnder map[string]map[hq.Line]bool
	stands := hqBase
	if under.Number != 0 {
		tip, found, err := scratch.FetchVersion(ctx, under)
		if err != nil {
			return err
		}
		if found {
			if onUnder, err = named(tip); err != nil {
				return err
			}
			stands = tip
		}
	}
	inSetup := inSetupFile(onMain) || inSetupFile(onUnder)
	for _, branch := range branches {
		onBranch, err := at(branch)
		if err != nil {
			return err
		}
		taken, err := takenStillNamed(ctx, scratch, stands, branch, inSetup, onBranch, keys)
		if err != nil {
			return err
		}
		added := len(taken) > 0
		for _, key := range keys {
			n.atAll[key] = n.atAll[key] || len(onBranch[key]) > 0
			maps.DeleteFunc(onBranch[key], func(line hq.Line, _ bool) bool { return onMain[key][line] || onUnder[key][line] })
			added = added || len(onBranch[key]) > 0
		}
		if !added {
			continue
		}
		base, err := forkPoint(ctx, scratch, branch)
		if err != nil {
			return err
		}
		onBase, err := named(base)
		if err != nil {
			return err
		}
		since := taken
		if len(taken) > 0 && stands == hqBase {
			if since, err = takenOut(ctx, scratch, base, branch); err != nil {
				return err
			}
		}
		n.moves(branch, taken, since)
		for _, key := range keys {
			maps.DeleteFunc(onBranch[key], func(line hq.Line, _ bool) bool { return onBase[key][line] })
			if len(onBranch[key]) > 0 {
				n.newly[key] = true
				n.on[key] = cmp.Or(n.on[key], branch)
			}
		}
	}
	return nil
}

// inSetupFile reports whether named holds a line of a zerops.yaml.
func inSetupFile(named map[string]map[hq.Line]bool) bool {
	for _, lines := range named {
		for line := range lines {
			if setupFile.MatchString(line.File) {
				return true
			}
		}
	}
	return false
}

// moves records what branch takes out of each setup: what it is laid over gives
// it still (taken) and gave it where branch left main (since).
func (n draftNames) moves(branch string, taken, since map[string]map[string]bool) {
	for setup := range taken {
		for key := range taken[setup] {
			if !since[setup][key] {
				continue
			}
			if n.moved[setup] == nil {
				n.moved[setup] = map[string]bool{}
			}
			n.moved[setup][key] = true
			n.on[key] = cmp.Or(n.on[key], branch)
		}
	}
}

// takenStillNamed is what branch takes out of the settings of what it stands
// on, those of keys its code (onBranch) still names; nothing unless inSetup, a
// zerops.yaml under it naming one at all.
func takenStillNamed(ctx context.Context, scratch *hq.Scratch, stands, branch string, inSetup bool, onBranch map[string]map[hq.Line]bool, keys []string) (map[string]map[string]bool, error) {
	if !inSetup || onBranch == nil {
		return map[string]map[string]bool{}, nil
	}
	taken, err := takenOut(ctx, scratch, stands, branch)
	if err != nil {
		return nil, err
	}
	for setup := range taken {
		maps.DeleteFunc(taken[setup], func(key string, _ bool) bool { return len(onBranch[key]) == 0 || !slices.Contains(keys, key) })
	}
	maps.DeleteFunc(taken, func(_ string, keys map[string]bool) bool { return len(keys) == 0 })
	return taken, nil
}

// takenOut is the variables the zerops.yaml rev's services are built from gives
// each setup in its run.envVariables and the same setup on branch no longer
// gets, by setup.
func takenOut(ctx context.Context, scratch *hq.Scratch, rev, branch string) (map[string]map[string]bool, error) {
	was, err := scratch.SetupFiles(ctx, rev)
	if err != nil {
		return nil, err
	}
	files, err := scratch.SetupFiles(ctx, branch)
	if err != nil {
		return nil, err
	}
	return bundle.RunKeysTaken(cmp.Or(was["zerops.yaml"], was["zerops.yml"]), cmp.Or(files["zerops.yaml"], files["zerops.yml"])), nil
}

// forkPoint is main's commit branch started from or last took in: a line both
// hold that main's tip does not is one main changed since, not branch's.
func forkPoint(ctx context.Context, scratch *hq.Scratch, branch string) (string, error) {
	main, _, err := scratch.Fetch(ctx, hqBase)
	if err != nil {
		return "", err
	}
	head, _, err := scratch.Fetch(ctx, branch)
	if err != nil {
		return "", err
	}
	return scratch.MergeBase(ctx, main, head)
}

// draftWrite is what a hand-over writes of a Draft's services and variables:
// each edited tier by its path, what each edited tier gains, as a person reads
// it and as the trailer names it, what the edit could not write, which of the
// values a person sets in each environment, and every service the merge adds
// to the app's environments, a new part's too.
type draftWrite struct {
	files          map[string]string
	edits, unwired []string
	brought        map[branchEntry]bool
	services       map[string]bool
	// mates are the services brought to the AI Agent tier.
	mates []string
	// drawn are those of brought whose value each environment draws anew.
	drawn map[branchEntry]bool
	// left is each entry the Draft would bring that someone took out of its
	// tier on the branch, as the answer names it.
	left []string
	// mends is, by the tier's title, what main's holds that names a service
	// the tier does not run and the Draft corrects.
	mends map[string][]draftMend
	// returned are the variables given back the value main holds, by tier.
	returned []string
	// told are the variables brought and corrected, as each tier then holds
	// them. One drawn anew is none: it leaves nothing to check or to set.
	told []toldValue
}

// draftMend is one value the Draft corrects in main's tier.
type draftMend struct {
	bundle.TierMend
	// written: this hand-over wrote the correction, no earlier one.
	written bool
	// failed is why zcp could not write it.
	failed error
}

// mend corrects in body what main's t holds of a service t does not run, and
// keeps each for the answer: a value the branch already corrected is one, and
// one a person wrote there is theirs. A service the branch no longer lists took
// its values with it. A value mended before that is right again is main's.
func (w *draftWrite) mend(t valueTier, body string) string {
	for _, m := range t.undone {
		_, _, placed := (branchEntry{m.Host, m.Key}).in(body)
		if t.theirs[branchEntry{m.Host, m.Key}] || !placed {
			continue
		}
		// An edit it refuses leaves the value for the person, as it stood.
		if back, err := m.Undone(body, t.main); err == nil {
			body = back
			w.returned = append(w.returned, namedKeys([]string{m.Key})+" in "+tierTitle(t.path))
		}
	}
	for _, m := range t.mends {
		entry := branchEntry{m.Host, m.Key}
		stands, _, placed := entry.in(body)
		if !placed {
			continue
		}
		onMain, _, _ := entry.in(t.main)
		mend := draftMend{TierMend: m}
		switch {
		case m.Made(body):
		case t.theirs[entry] || stands != onMain:
			continue
		default:
			body, mend.failed = m.In(body)
			mend.written = mend.failed == nil
		}
		if mend.failed == nil {
			told := toldValue{entry: entry, tier: t.path, nothing: m.Public}
			if !m.Rest && !m.Public {
				told.unset, told.names = true, m.Names
			}
			w.told = append(w.told, told)
		}
		if w.mends == nil {
			w.mends = map[string][]draftMend{}
		}
		w.mends[tierTitle(t.path)] = append(w.mends[tierTitle(t.path)], mend)
	}
	return body
}

// mendedKeys are the variables the Draft corrects, by name. With written, only
// those this hand-over wrote.
func (w *draftWrite) mendedKeys(written bool) []string {
	keys := map[string]bool{}
	for _, mends := range w.mends {
		for _, m := range mends {
			if m.failed == nil && (m.written || !written) {
				keys[m.Key] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(keys))
}

// mendWords is what the hand-over's answer says of what the Draft corrects in
// main's tiers, "" for nothing.
func (w *draftWrite) mendWords() string {
	in := map[string][]string{}
	for _, title := range slices.Sorted(maps.Keys(w.mends)) {
		for _, m := range w.mends[title] {
			key := namedKeys([]string{m.Key})
			if m.Host != "" {
				key += " on " + m.Host
			}
			line := "main gives " + key + " the address of a service that does not run there"
			if m.Names != "" {
				line += ", " + m.Names
			}
			switch {
			case m.failed != nil:
				line += fmt.Sprintf(", and zcp could not correct it (%v): tell the person.", m.failed)
			case m.Rest:
				line += ": this Draft takes that address out and keeps the others."
			case m.Public:
				line += ": this Draft leaves it empty, and nobody is asked for one."
			default:
				line += ": this Draft takes it out."
			}
			in[line] = append(in[line], title)
		}
	}
	var said []string
	for _, line := range slices.Sorted(maps.Keys(in)) {
		said = append(said, "In "+joinedNames(in[line])+" "+line)
	}
	if len(w.returned) > 0 {
		said = append(said, "An earlier hand-over took these out, and the environment runs the service they name now, so each is again as main holds it: "+strings.Join(w.returned, ", ")+".")
	}
	return strings.Join(said, " ")
}

// tier writes the services and the variables the Draft brings to t, and what it
// corrects there.
func (w *draftWrite) tier(comp groupRecipeComposition, t valueTier, names draftNames) error {
	values := t.lacks()
	for host, keys := range t.kept() {
		values[host] = append(values[host], keys...)
	}
	for host := range values {
		values[host] = slices.DeleteFunc(values[host], func(key string) bool {
			return !names.carries(t, host, key) || w.leaves(t, branchEntry{host, key})
		})
	}
	maps.DeleteFunc(values, func(_ string, keys []string) bool { return len(keys) == 0 })
	edited := recipeServiceTier{path: t.path, body: t.bare}
	kept, composed := map[string][]string{}, map[string][]string{}
	for host, keys := range values {
		for _, key := range keys {
			from := composed
			if t.theirs[branchEntry{host, key}] {
				from = kept
			}
			from[host] = append(from[host], key)
		}
	}
	edited.wire(t.composed, composed)
	edited.wire(t.held, kept)
	if err := w.managed(t, &edited, names); err != nil {
		return err
	}
	gains := edited.wired
	if len(edited.added) > 0 {
		gains = append([]string{"adds " + strings.Join(edited.added, ", ")}, gains...)
	}
	if len(gains) > 0 {
		w.edits = append(w.edits, tierTitle(t.path)+": "+strings.Join(gains, "; "))
	}
	if len(edited.unwired) > 0 {
		w.unwired = append(w.unwired, "in "+tierTitle(t.path)+", "+strings.Join(edited.unwired, "; "))
	}
	byHand, err := ops.TierProjectVariablesToSet(edited.body, func(string) bool { return false })
	if err != nil {
		return err
	}
	for host, keys := range values {
		for _, key := range keys {
			if !bundle.TierHoldsValue(edited.body, host, key) {
				continue
			}
			entry := branchEntry{host, key}
			w.brought[entry] = true
			if strings.Contains(bundle.TierVaultValue(edited.body, host, key), "<@") {
				w.drawn[entry] = true
				continue
			}
			told := toldValue{entry: entry, tier: t.path, unset: host == "" && slices.Contains(byHand, key)}
			told.nothing = !told.unset && bundle.TierVaultValue(edited.body, host, key) == ""
			if at := slices.IndexFunc(comp.tierToSet[t.path], func(u recipe.Unset) bool { return u.Host == host && u.Key == key }); told.unset && at >= 0 {
				told.names = comp.tierToSet[t.path][at].Names
			}
			w.told = append(w.told, told)
		}
	}
	body := w.mend(t, edited.body)
	// The AI Agent tier names a part by its pair, which the others name as
	// the app's people do.
	if t.path != hq.RecipeTierPaths[hq.RecipeTierMate] {
		for _, host := range bundle.TierHostnames(body) {
			w.services[host] = w.services[host] || !bundle.TierListsService(t.main, host)
		}
	} else {
		w.mates = edited.added
	}
	maps.DeleteFunc(w.services, func(_ string, adds bool) bool { return !adds })
	switch {
	case sameYAML(body, t.main):
		body = t.main
	case sameYAML(body, t.held):
		body = t.held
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

// managed writes the services the Draft brings to edited, t's edit: each it
// reads where it lacks it, one an earlier hand-over added and the Draft still
// reads as the branch holds it, and none an earlier one added that it reads no
// more.
func (w *draftWrite) managed(t valueTier, edited *recipeServiceTier, names draftNames) error {
	needs := names.needs(t, edited.body)
	for _, host := range t.brought {
		if needs[host] {
			edited.added = append(edited.added, host)
			w.brought[branchEntry{host: host}] = true
			continue
		}
		body, err := bundle.RemoveTierService(edited.body, host)
		if err != nil {
			return err
		}
		edited.body = body
	}
	for _, host := range slices.Concat(t.utilities, t.services) {
		if bundle.TierListsService(edited.body, host) || !needs[host] || w.leaves(t, branchEntry{host: host}) {
			continue
		}
		body, err := bundle.AddTierServiceInRank(edited.body, t.composed, host)
		if err != nil {
			edited.unwired = append(edited.unwired, fmt.Sprintf("the service %s: %v", host, err))
			continue
		}
		edited.body = body
		edited.added = append(edited.added, host)
		w.brought[branchEntry{host: host}] = true
	}
	return nil
}

// matesAlone is the services the Draft brings to the app's Mates and to no
// other environment.
func (w *draftWrite) matesAlone() []string {
	alone := slices.DeleteFunc(slices.Clone(w.mates), func(host string) bool { return w.services[host] })
	slices.Sort(alone)
	return alone
}

// needs is which services the Draft brings to t, given body, its edit with the
// values: each those values or the code read, and each the variables of one of
// these read in turn. One an earlier hand-over added counts by that alone.
func (n draftNames) needs(t valueTier, body string) map[string]bool {
	needs := map[string]bool{}
	for _, host := range t.brought {
		body = withoutTierService(body, host)
	}
	for grew := true; grew; {
		grew = false
		for _, host := range slices.Concat(t.brought, t.utilities, t.services) {
			if needs[host] || !n.carriesService(t, body, host) {
				continue
			}
			needs[host], grew = true, true
			if t.tookOut(branchEntry{host: host}) {
				continue
			}
			from := t.composed
			if slices.Contains(t.brought, host) {
				from = t.held
			}
			// One the edit cannot place brings nothing of its own.
			if with, err := bundle.AddTierServiceInRank(body, from, host); err == nil {
				body = with
			}
		}
	}
	return needs
}

// leaves reports whether e, which the Draft would bring to t, stays out of it
// because someone took it out there, and keeps it for the answer.
func (w *draftWrite) leaves(t valueTier, e branchEntry) bool {
	if !t.tookOut(e) {
		return false
	}
	w.left = append(w.left, namedKeys([]string{cmp.Or(e.key, e.host)})+" in "+tierTitle(t.path))
	return true
}

// withoutTierService is body without host's own entry, body itself where the
// edit cannot take it out.
func withoutTierService(body, host string) string {
	if without, err := bundle.RemoveTierService(body, host); err == nil {
		return without
	}
	return body
}

// adds is the services the merge of the Draft's branch adds to each tier, by
// path, as the hand-over leaves it.
func (w *draftWrite) adds(tiers []valueTier) map[string][]string {
	adds := make(map[string][]string, len(tiers))
	for _, t := range tiers {
		body := t.held
		if wrote, ok := w.files[t.path]; ok {
			body = wrote
		}
		adds[t.path] = tierAdditions(body, t.forked, t.main)
	}
	return adds
}

// tierAdditions is the services a merge of body, a tier of a branch that left
// main where it held forked, adds to main. One forked lists is none: main took
// it out since, and the merge leaves it out.
func tierAdditions(body, forked, main string) []string {
	return slices.DeleteFunc(bundle.TierHostnames(body), func(host string) bool {
		return bundle.TierListsService(forked, host) || bundle.TierListsService(main, host)
	})
}

// branchAdditions is tierAdditions of the tier at path on head, a branch's in
// the recipe repository, with the tier as main holds it.
func branchAdditions(ctx context.Context, comp groupRecipeComposition, head, path string) (added []string, main string, err error) {
	fork, err := comp.scratch.MergeBase(ctx, head, comp.main)
	if err != nil {
		return nil, "", err
	}
	bodies := make([]string, 0, 3)
	for _, at := range []string{head, fork, comp.main} {
		body, _, err := comp.scratch.File(ctx, at, path)
		if err != nil {
			return nil, "", err
		}
		bodies = append(bodies, body)
	}
	return tierAdditions(bodies[0], bodies[1], bodies[2]), bodies[2], nil
}

// withdrawCarriedProposal takes out of the Mate's open proposal of a managed
// service each tier the Draft carries that service in, whoever wrote it there
// (onDraft, the services it adds by tier path): a person is asked once for one piece
// of work. Every other tier it proposes stays proposed, over main as it is
// now, and one that keeps no tier adds nothing. A service main reads itself
// stays proposed in every tier. Its line says so, "" when
// there is nothing to take out; a proposal a person or the agent edited stays.
func withdrawCarriedProposal(ctx context.Context, comp groupRecipeComposition, onDraft map[string][]string) string {
	open := openRecipeChange(comp.state)
	if open == nil || open.Title == nil {
		return ""
	}
	hosts := recipeTitleHosts(*open.Title)
	if len(hosts) == 0 || slices.ContainsFunc(hosts, func(host string) bool {
		return !recipeManagedService(comp, host) && !slices.ContainsFunc(comp.inputs.Utilities, func(u bundle.GroupUtility) bool { return u.Hostname == host })
	}) {
		return ""
	}
	split, err := splitProposal(ctx, comp, open.Branch, hosts, onDraft)
	if err == nil && len(split.carried) > 0 {
		split, err = splitUnreadByMain(ctx, comp, open.Branch, hosts, onDraft)
	}
	if err == nil && len(split.carried) == 0 {
		return ""
	}
	var written recipeWrite
	if err == nil {
		comp.onto = split.head
		written, err = writeRecipeWithdrawal(ctx, comp, open, split.kept, strings.Join(hosts, ", "), "a Draft brings it to "+strings.Join(split.carried, ", "))
	}
	switch {
	case err != nil:
		return fmt.Sprintf("Change #%d of the recipe repository proposes %s too and could not be withdrawn where the Draft brings it: %v.", open.Number, namedKeys(hosts), err)
	case written.edited:
		return fmt.Sprintf("Change #%d of the recipe repository proposes %s too and holds a commit zcp did not write, so zcp leaves it: it lands or closes in HQ.", open.Number, namedKeys(hosts))
	case len(split.kept) == 0:
		return fmt.Sprintf("Change #%d of the recipe repository, which proposed %s by itself, is withdrawn: the Draft brings it.", open.Number, namedKeys(hosts))
	}
	return fmt.Sprintf("Change #%d of the recipe repository, which proposes %s by itself, no longer adds it to %s, where the Draft brings it, and still adds it to %s, where the Draft does not. Should the Draft close unmerged, zerops_workflow action=\"group-recipe\" service=%q proposes it in each again.",
		open.Number, namedKeys(hosts), strings.Join(split.carried, ", "), strings.Join(tierTitles(split.kept), ", "), hosts[0])
}

// splitUnreadByMain is splitProposal with no tier given up of a service main
// reads itself: that one waits for no Draft (managedOnDraft).
func splitUnreadByMain(ctx context.Context, comp groupRecipeComposition, branch string, hosts []string, onDraft map[string][]string) (proposalSplit, error) {
	names, mains, err := managedReads(ctx, comp)
	if err != nil {
		return proposalSplit{}, err
	}
	travels := make(map[string][]string, len(onDraft))
	for path, adds := range onDraft {
		travels[path] = slices.DeleteFunc(slices.Clone(adds), func(host string) bool { return names.mainReadsService(host, mains...) })
	}
	return splitProposal(ctx, comp, branch, hosts, travels)
}

// proposalSplit is a proposal of a service, at head, beside a Draft: the tiers
// where the Draft carries all it adds, by title, and the others it adds to,
// written over main.
type proposalSplit struct {
	head    string
	carried []string
	kept    []recipeServiceTier
}

// splitProposal splits the proposal of hosts on branch by onDraft, the services
// a Draft adds by tier path. A tier it gave up to an earlier Draft is in neither half.
func splitProposal(ctx context.Context, comp groupRecipeComposition, branch string, hosts []string, onDraft map[string][]string) (proposalSplit, error) {
	head, found, err := comp.scratch.Fetch(ctx, branch)
	if err != nil || !found {
		return proposalSplit{}, err
	}
	split := proposalSplit{head: head}
	var refused error
	for _, path := range slices.Sorted(maps.Values(hq.RecipeTierPaths)) {
		proposed, main, err := branchAdditions(ctx, comp, head, path)
		if err != nil {
			return proposalSplit{}, err
		}
		adds := slices.DeleteFunc(slices.Clone(hosts), func(host string) bool { return !slices.Contains(proposed, host) })
		if len(adds) == 0 {
			continue
		}
		if !slices.ContainsFunc(adds, func(host string) bool { return !slices.Contains(onDraft[path], host) }) {
			split.carried = append(split.carried, tierTitle(path))
			continue
		}
		composed := ""
		if at := slices.IndexFunc(comp.files, func(f recipe.File) bool { return f.Path == path }); at >= 0 {
			composed = comp.files[at].Body
		}
		body := main
		for _, host := range adds {
			// Left out, the tier would leave the proposal with nobody told.
			if body, err = bundle.AddTierServiceInRank(body, composed, host); err != nil {
				refused = cmp.Or(refused, fmt.Errorf("%s keeps it and zcp cannot write it there: %w", tierTitle(path), err))
				break
			}
		}
		split.kept = append(split.kept, recipeServiceTier{path: path, body: body, added: adds})
	}
	if len(split.carried) == 0 {
		return split, nil
	}
	return split, refused
}

// tierTitles is the titles of tiers.
func tierTitles(tiers []recipeServiceTier) []string {
	titles := make([]string, 0, len(tiers))
	for _, tier := range tiers {
		titles = append(titles, tierTitle(tier.path))
	}
	return titles
}

// carried is the variables the Draft brings, by name.
func (w *draftWrite) carried() []string {
	keys := map[string]bool{}
	for entry := range w.brought {
		if entry.key != "" {
			keys[entry.key] = true
		}
	}
	return slices.Sorted(maps.Keys(keys))
}

// message is the commit's: what each environment gains, for the person who
// reviews the Draft, and the trailer.
func (w *draftWrite) message() string {
	mended := ""
	if keys := w.mendedKeys(true); len(keys) > 0 {
		mended = "Main's tiers gave " + strings.Join(keys, ", ") + " the address of a service the environment does not run."
	}
	returned := ""
	if len(w.returned) > 0 {
		returned = "As main holds it again, since the environment runs the service it names: " + strings.Join(w.returned, ", ") + "."
	}
	switch {
	case len(w.brought) == 0 && mended == "" && returned != "":
		return zcpTierMessage("Give the app's environments back what main holds\n\n" + returned)
	case len(w.brought) == 0 && mended != "":
		return zcpTierMessage("Take the address of a missing service out of the app's environments\n\n" + strings.TrimSpace(mended+"\n"+returned))
	case len(w.brought) == 0:
		return zcpTierMessage("Take what the Draft brought out of the app's environments\n\nThe Draft's code no longer names it.")
	}
	carries := make([]string, 0, len(w.brought))
	for entry := range w.brought {
		carries = append(carries, entry.carried())
	}
	slices.Sort(carries)
	return zcpTierMessage("Bring what the Draft needs to the app's environments\n\n"+strings.TrimSpace(strings.Join(w.edits, "\n")+"\n"+strings.TrimSpace(mended+"\n"+returned)),
		carries...)
}

// words is what the hand-over's answer says of what the Draft brings (brings),
// "" when it brings nothing and nothing is left to do. adds is the services the
// merge adds by tier path.
func (w *draftWrite) words(brings string, names draftNames, tiers valueTiers, comp groupRecipeComposition, adds map[string][]string) string {
	var said []string
	if brings != "" {
		line := fmt.Sprintf("The Draft brings %s: it is written for the app's environments on the Draft's branch, and the description names it. None of it leaves this Mate before the merge.", strings.TrimSuffix(brings, ","))
		if len(w.drawn) > 0 {
			line += " A secret drawn at random is drawn anew in each."
		}
		fromDev := map[[2]string][]string{}
		for _, held := range slices.SortedFunc(maps.Keys(w.brought), compareEntries) {
			if w.drawn[held] {
				continue
			}
			if dev := comp.devHolding(held); dev != "" {
				half := [2]string{dev, held.host}
				fromDev[half] = append(fromDev[half], held.key)
			}
		}
		var more strings.Builder
		for _, half := range slices.SortedFunc(maps.Keys(fromDev), func(a, b [2]string) int { return slices.Compare(a[:], b[:]) }) {
			fmt.Fprintf(&more, " Of these, %s is set here on %s and not on %s, so what runs as %s gets the value %s holds, in every environment: if that is a value for development only, set the right one on %s and hand over again.", namedKeys(fromDev[half]), half[0], half[1], half[1], half[0], half[1])
		}
		line += more.String()
		if slices.ContainsFunc(w.told, func(value toldValue) bool { return value.unset && value.names == "" }) {
			line += " If the person declines one you asked for here, hand over again."
		}
		said = append(said, line)
	}
	if mates := w.matesAlone(); len(mates) > 0 {
		said = append(said, "Every other Mate of the app gets "+namedKeys(mates)+" to run with the merge, which the description says; Stage and Production do not.")
	}
	if mended := w.mendWords(); mended != "" {
		said = append(said, mended)
	}
	if len(w.unwired) > 0 {
		said = append(said, "zcp could not write these into the tiers, so a person adds them, or an environment runs the merged code without them: "+strings.Join(w.unwired, "; ")+".")
	}
	if len(w.left) > 0 {
		said = append(said, "A commit on the Draft's branch took these out, so this hand-over leaves them out: "+strings.Join(slices.Sorted(slices.Values(w.left)), ", ")+". Write one there again if that environment needs it.")
	}
	if unnamed := names.unnamed(tiers); len(unnamed) > 0 {
		said = append(said, fmt.Sprintf("Set or asked for here and named nowhere in this Draft's code or main's, in the repositories this Draft touches: %s. If this change needs one, such as a value a framework reads by its name alone, write that name in a comment in zerops.yaml, commit, push and hand over again; otherwise this hand-over adds it to no environment.", namedKeys(unnamed)))
	}
	if unread := names.unread(tiers); len(unread) > 0 {
		said = append(said, fmt.Sprintf("Runs here and is read by no zerops.yaml, this Draft's or main's, in the repositories this Draft touches: %s. If this change needs it, read its address there as ${<service>_hostname}, commit, push and hand over again; otherwise this hand-over adds it to no environment.", namedKeys(unread)))
		for _, host := range unread {
			var in []string
			for _, tier := range tiers.of {
				if slices.Contains(adds[tier.path], host) {
					in = append(in, tierTitle(tier.path))
				}
			}
			if len(in) > 0 {
				said = append(said, fmt.Sprintf("The Draft's own branch of the recipe repository adds %s to %s, so the merge brings it there.", namedKeys([]string{host}), strings.Join(in, ", ")))
			}
		}
	}
	return strings.Join(said, " ")
}

// unsetOnServices are the values the Draft's code names that a tier leaves for
// a person on a service of its own, and the links it leaves out.
func (n draftNames) unsetOnServices(comp groupRecipeComposition, tiers valueTiers) []toldValue {
	var told []toldValue
	for _, tier := range tiers.of {
		for _, unset := range comp.tierToSet[tier.path] {
			if unset.Host != "" && n.carries(tier, unset.Host, unset.Key) && !bundle.TierHoldsValue(tier.held, unset.Host, unset.Key) {
				told = append(told, toldValue{entry: branchEntry{unset.Host, unset.Key}, tier: tier.path, unset: true, names: unset.Names})
			}
		}
		for _, link := range comp.tierLinks[tier.path] {
			if n.carries(tier, link.Host, link.Key) {
				told = append(told, toldValue{entry: branchEntry{link.Host, link.Key}, tier: tier.path, nothing: true})
			}
		}
	}
	return told
}

// unbrought are the values set here that main names in its code and the merge
// brings to no environment: one of the project's no zerops.yaml reads (reads),
// and one a dev half alone holds, by its stage half.
func (n draftNames) unbrought(comp groupRecipeComposition, tiers valueTiers, reads map[string]bool) map[branchEntry]bool {
	open := map[branchEntry]bool{}
	for _, tier := range tiers.of {
		lacks := tier.lacks()
		for host, keys := range lacks {
			at := n.at(tier.path, host)
			for _, key := range keys {
				entry := branchEntry{host, key}
				if at.atAll[key] && at.onMain[key] && !at.newly[key] && !n.gives[tier.path][host][key] && !tier.tookOut(entry) && comp.devHolding(entry) != "" {
					open[entry] = true
				}
			}
		}
		for _, key := range lacks[""] {
			if entry := (branchEntry{key: key}); n.onMain[key] && !n.newly[key] && !reads[key] && !tier.tookOut(entry) {
				open[entry] = true
			}
		}
	}
	return open
}

// leftOpen is what the hand-over's answer says of the values the merged code
// may run without in another environment, which nothing brings there, "" for
// none: open (unbrought), less an environment that HQ says holds it, one set by hand on a service of its
// own, which no tier carries, one there naming a service the AI Agent tier
// lacks, and one of declined the Draft's code names.
func (n draftNames) leftOpen(comp groupRecipeComposition, tiers valueTiers, open map[branchEntry]bool, declined []string) string {
	own, here := map[branchEntry]bool{}, map[branchEntry]bool{}
	type absentValue struct {
		entry branchEntry
		names string
	}
	links, lost := map[absentValue]bool{}, map[absentValue]bool{}
	for _, tier := range tiers.of {
		for _, link := range comp.tierLinks[tier.path] {
			if n.carries(tier, link.Host, link.Key) {
				links[absentValue{branchEntry{link.Host, link.Key}, link.Names}] = true
			}
		}
		for _, unset := range comp.tierToSet[tier.path] {
			if unset.Host != "" && tier.path == hq.RecipeTierPaths[hq.RecipeTierMate] && n.carries(tier, unset.Host, unset.Key) {
				lost[absentValue{branchEntry{unset.Host, unset.Key}, unset.Names}] = true
			}
			if unset.Host != "" && unset.Names == "" && n.carries(tier, unset.Host, unset.Key) && !bundle.TierHoldsValue(tier.held, unset.Host, unset.Key) {
				own[branchEntry{unset.Host, unset.Key}] = true
				for stage, host := range comp.tierHosts[tier.path] {
					if entry := (branchEntry{stage, unset.Key}); host == unset.Host && comp.devHolding(entry) != "" {
						here[entry] = true
					}
				}
			}
		}
	}
	var said []string
	// By what the app's environments have under the name: one says it once.
	mains := map[string][]string{}
	for _, entry := range slices.SortedFunc(maps.Keys(open), compareEntries) {
		lacking, others := comp.standing(entry)
		if entry.host == "" {
			mains[others] = append(mains[others], entry.key)
			continue
		}
		without := joinedNames(append([]string{entry.host}, lacking...))
		said = append(said, fmt.Sprintf("%s holds %s and %s does not. Main's code already names it, so this Draft does not bring it, and %s%s without it.%s If they need it, write its name in a comment in zerops.yaml, commit, push and hand over again, and this Draft brings it.",
			comp.devHolding(entry), namedKeys([]string{entry.key}), entry.host, without, plural(append([]string{entry.host}, lacking...), " runs", " run"), others))
	}
	for _, others := range slices.Sorted(maps.Keys(mains)) {
		where := "while the app's environments lack it and nothing brings it to them"
		if others != "" {
			where = "and nothing brings it to the app's environments"
		}
		said = append(said, fmt.Sprintf("Set here and named in main's code, %s: %s.%s If one that lacks it needs it, read it in zerops.yaml's run.envVariables as ${<name>}, commit, push and hand over again; otherwise it stays in this Mate.", where, namedKeys(mains[others]), others))
	}
	for _, entry := range slices.SortedFunc(maps.Keys(own), compareEntries) {
		said = append(said, fmt.Sprintf("The value of %s is set by hand on the service %s itself and is copied nowhere, so every other Mate runs the merged code without it until its person sets it there.", namedKeys([]string{entry.key}), entry.host))
	}
	byEntry := func(a, b absentValue) int { return compareEntries(a.entry, b.entry) }
	for _, value := range slices.SortedFunc(maps.Keys(lost), byEntry) {
		said = append(said, fmt.Sprintf("%s on the service %s names %s, which the recipe creates in no Mate, so every other Mate runs the merged code without it, or with the Shared variable of that name, until its person sets it on the service there.", namedKeys([]string{value.entry.key}), value.entry.host, value.names))
	}
	for _, link := range slices.SortedFunc(maps.Keys(links), byEntry) {
		said = append(said, fmt.Sprintf("%s holds the public address of %s, which only this Mate runs, so Stage and Production get no value of it, now or with the merge, and nobody is asked for one. If the merged code needs an address there, tell the person to set it.", namedKeys([]string{link.entry.key}), link.names))
	}
	for _, entry := range slices.SortedFunc(maps.Keys(here), compareEntries) {
		said = append(said, fmt.Sprintf("%s holds %s in this Mate and its main preview %s lacks it, so that runs the merged code without it: ask the person for it there too, with zerops_propose_env secret=true scope=\"service\" service=%q key=%q.", comp.devHolding(entry), namedKeys([]string{entry.key}), entry.host, entry.host, entry.key))
	}
	lone := map[recipe.DevValue][]string{}
	for _, value := range comp.devOnly {
		if n.at("", value.Stage).newly[value.Key] && !n.gives[""][value.Stage][value.Key] {
			of := recipe.DevValue{Dev: value.Dev, Key: value.Key, Address: value.Address}
			lone[of] = append(lone[of], value.Stage)
		}
	}
	for _, value := range slices.SortedFunc(maps.Keys(lone), func(a, b recipe.DevValue) int {
		return cmp.Or(cmp.Compare(a.Dev, b.Dev), cmp.Compare(a.Key, b.Key))
	}) {
		stages := strings.Join(slices.Sorted(slices.Values(lone[value])), " or ")
		said = append(said, fmt.Sprintf("%s is set on %s and not on %s, and its value names %s, which only this Mate runs. So no environment gets it there and the merged code runs without it: set it on %s with the address to read, and hand over again.", namedKeys([]string{value.Key}), value.Dev, stages, value.Address, stages))
	}

	for _, address := range comp.unplaced {
		if n.newly[address.Key] {
			said = append(said, unplacedWords(address)+" Create that service or correct the value, then hand over again; otherwise the merged code runs without it.")
		}
	}
	if named := slices.DeleteFunc(slices.Clone(declined), func(key string) bool { return !n.newly[key] || tiers.hold(key) }); len(named) > 0 {
		said = append(said, fmt.Sprintf("The person declined %s, which this Draft's code still names: no environment gets it and nobody is asked for it. Make sure the code runs without it; if it cannot, ask again with again=true and say what fails.", namedKeys(named)))
	}
	return strings.Join(said, " ")
}

// devHolding is the dev half that holds entry's key while its stage entry.host
// does not, whose value the composition gave the stage
// (bundle.GroupRecipeInputs.DevValues); "" for none.
func (c groupRecipeComposition) devHolding(entry branchEntry) string {
	holds := func(envs []bundle.ProjectEnvVar) bool {
		return slices.ContainsFunc(envs, func(env bundle.ProjectEnvVar) bool { return env.Key == entry.key })
	}
	for _, r := range c.inputs.Runtimes {
		for _, stage := range r.Stages {
			if stage.Hostname == entry.host && holds(r.ServiceEnvs) && !holds(stage.ServiceEnvs) {
				return r.DevHostname
			}
		}
	}
	return ""
}

// hold reports whether a tier on main holds the Shared value key.
func (t valueTiers) hold(key string) bool {
	return slices.ContainsFunc(t.of, func(tier valueTier) bool { return bundle.TierHoldsValue(tier.main, "", key) })
}

// unread is the managed services the tiers lack that neither the Draft nor
// main reads, in the repositories the Draft touches.
func (n draftNames) unread(tiers valueTiers) []string {
	unread := map[string]bool{}
	for _, tier := range tiers.of {
		for _, host := range tier.services {
			if !n.atAll[serviceRead(host)] && !n.mainReadsService(host, tier.main, tier.held) {
				unread[host] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(unread))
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
