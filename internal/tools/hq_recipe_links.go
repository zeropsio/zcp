package tools

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A part's link to another is a service variable of its stage — the wiring
// of the stage's environment, never the stage setup, which production builds
// too. A tier on main holds a runtime's values as they were when it was
// written, a shape change is the only reason zcp proposes its own tier anew,
// and a stand-up adds no variable to a service the project has: so a link set
// after the tiers landed never reached a Mate made from them, whose main
// preview then called nothing (a joining Mate's page, 2026-12-19). The
// composer already writes every runtime's link as its tier names the called
// part; the pass brings the ones main's code names and main's tiers lack to
// every tier, as the Mate's one change titled recipeLinksTitle (spec-mate
// §2.8a.5, Links).
//
// A Shared variable set after the tiers landed has the same way out once a
// zerops.yaml on main reads it: every place that runs main needs it, and a
// place takes its variables from its tier (another Mate's preview answered
// 503, 2026-12-23). The same change brings it, titled by the variables' names
// (recipeSharedTitle). A variable only a Draft's code names is the Draft's,
// and reaches the tiers with it (draftValues), never through this pass.

// recipeLinksTitle is the title of the pass's proposal of the links main's
// tiers lack; recipeVariablesTitle once it carries a Shared variable whose
// name alone reads as a service's (recipeSharedTitle).
const (
	recipeLinksTitle     = "Link the app's parts in its environments"
	recipeVariablesTitle = "Add the variables the app reads to its environments"
)

// recipeSharedTitleMax bounds a title naming every variable, so it stays one
// line on the change's page and in a list.
const recipeSharedTitleMax = 72

// recipeSharedTitleForm is the form of recipeSharedTitle naming variables:
// the first name holds a capital or an underscore, which no hostname does, so
// the title never reads as a part's (recipeTitleHosts).
var recipeSharedTitleForm = regexp.MustCompile(`^Add [A-Za-z0-9_]*[A-Z_][A-Za-z0-9_]*(?:(?:, | and )\w+)*(?: and \d+ more)? to the app's environments$`)

// recipeSharedTitle is the title of a proposal carrying the Shared variables
// keys: all by name while the title stays short, else the first and how many
// more. Names that all read as hostnames would title a service's proposal,
// so those have recipeVariablesTitle.
func recipeSharedTitle(keys []string) string {
	first := slices.IndexFunc(keys, func(key string) bool { return strings.ToLower(key) != key || strings.Contains(key, "_") })
	if first < 0 {
		return recipeVariablesTitle
	}
	named := append([]string{keys[first]}, slices.Delete(slices.Clone(keys), first, first+1)...)
	const add, to = "Add ", " to the app's environments"
	if len(named) == 1 {
		return add + named[0] + to
	}
	last := len(named) - 1
	if all := add + strings.Join(named[:last], ", ") + " and " + named[last] + to; len(all) <= recipeSharedTitleMax {
		return all
	}
	return fmt.Sprintf("%s%s and %d more%s", add, named[0], last, to)
}

// recipeSharedTitled matches the titles of a proposal carrying a Shared
// variable.
func recipeSharedTitled(title string) bool {
	return title == recipeVariablesTitle || recipeSharedTitleForm.MatchString(title)
}

// recipeWiringTitled matches every title of the pass's one wiring proposal.
func recipeWiringTitled(title string) bool {
	return title == recipeLinksTitle || recipeSharedTitled(title)
}

// links is, for each tier file on main, the link values its runtimes' entries
// lack (bundle.TierLinkValues) and needs names, and the Shared variables its
// project lacks and reads names, added as the composer wires them for
// that tier; carried is the variables so added, by name.
func (t recipeTiers) links(needs func(path, host, key string) bool, reads func(key string) bool) (tiers []recipeServiceTier, carried []string) {
	for _, file := range t.composed {
		body, found := t.main[file.Path]
		if !found {
			continue
		}
		tier := recipeServiceTier{path: file.Path, body: body}
		values := bundle.TierLinkValues(body, file.Body)
		for host := range values {
			values[host] = slices.DeleteFunc(values[host], func(key string) bool { return !needs(file.Path, host, key) })
		}
		maps.DeleteFunc(values, func(_ string, keys []string) bool { return len(keys) == 0 })
		if shared := bundle.TierProjectValues(body, file.Body, reads); len(shared) > 0 {
			tier.wire(file.Body, map[string][]string{"": shared})
			if len(tier.wired) > 0 {
				carried = append(carried, shared...)
			}
		}
		tier.wire(file.Body, values)
		tiers = append(tiers, tier)
	}
	slices.Sort(carried)
	return tiers, slices.Compact(carried)
}

// lackedLinks is every link key a tier on main lacks (bundle.TierLinkValues).
func (t recipeTiers) lackedLinks() []string {
	keys := map[string]bool{}
	for _, file := range t.composed {
		if body, found := t.main[file.Path]; found {
			for _, lacked := range bundle.TierLinkValues(body, file.Body) {
				for _, key := range lacked {
					keys[key] = true
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(keys))
}

// lacksShared reports a tier on main lacking a Shared variable the Mate holds.
func (t recipeTiers) lacksShared() bool {
	return slices.ContainsFunc(t.composed, func(file recipe.File) bool {
		body, found := t.main[file.Path]
		return found && len(bundle.TierProjectValues(body, file.Body, func(string) bool { return true })) > 0
	})
}

// recipeMainReads is every variable the zerops.yaml on main of each of the
// app's repositories reads as ${NAME}, a build's ${RUNTIME_NAME} among them, off HQ: a pair's composed body
// (groupRecipePairYAML) is its checkout's, which holds an open Draft's lines.
// What a Draft reads travels with the Draft (draftValues).
func recipeMainReads(ctx context.Context, comp groupRecipeComposition) (map[string]bool, error) {
	repos, err := comp.state.Repos()
	if err != nil {
		return nil, fmt.Errorf("read the app's repositories: %w", err)
	}
	main := recipeMainSetupReader(comp.hqc, comp.appID, comp.stateDir)
	read := map[string]bool{}
	for _, repo := range repos {
		if repo.Name == hq.RecipeRepo {
			continue
		}
		setup, err := main(ctx, repo.Name)
		if err != nil {
			return nil, err
		}
		for _, ref := range topology.FindEnvRefs(setup.ZeropsYAML) {
			read[ref.Name], read[strings.TrimPrefix(ref.Name, bundle.RuntimeLiftPrefix)] = true, true
		}
	}
	return read, nil
}

// recipeWithLinks is outcome with the pass's turn for the links and the read
// Shared variables main's tiers lack (recipeLinksTurn), after its new parts and
// which parts are public (recipeWithAccess): while it proposes one of those, the
// links wait for a later pass.
func recipeWithLinks(ctx context.Context, comp groupRecipeComposition, outcome recipeOutcome) recipeOutcome {
	if outcome.newParts != nil {
		return outcome
	}
	outcome, proposed := recipeWithAccess(ctx, comp, outcome)
	if proposed {
		return outcome
	}
	line, err := recipeLinksTurn(ctx, comp)
	if err != nil {
		line, outcome.unfinished = fmt.Sprintf("the links and variables the app's environments lack are not proposed yet (%v) — retrying on the next pass", err), true
	}
	switch {
	case line != "" && outcome.Line != "":
		outcome.Line += "; " + line
	case line != "":
		outcome.Line = line
	}
	return outcome
}

// recipeLinksTurn is the pass's own proposal of the links and the read Shared
// variables main's tiers lack:
// the change carrying them, moved forward or opened — brought to main's tree
// once main carries them — or left for a later pass while another recipe
// change of the Mate is open. A proposal a person closed unmerged is not
// made again until a later recipe change of the Mate merges; one that carried
// links alone turned no variable down. line says what
// it did, "" when nothing moved.
func recipeLinksTurn(ctx context.Context, comp groupRecipeComposition) (string, error) {
	t, err := readRecipeTiers(ctx, comp)
	if err != nil {
		return "", err
	}
	open := openRecipeChange(comp.state)
	ours := open != nil && open.Title != nil && recipeWiringTitled(*open.Title)
	declined := func(titled func(string) bool) bool {
		return !ours && recipeDeclined(ctx, comp.scratch, comp.main, comp.state, titled)
	}
	var read map[string]bool
	if t.lacksShared() && !declined(recipeSharedTitled) {
		if read, err = recipeMainReads(ctx, comp); err != nil {
			return "", err
		}
	}
	var names draftNames
	if lacked := t.lackedLinks(); len(lacked) > 0 && !declined(recipeWiringTitled) {
		if names, err = namesInCode(ctx, comp, lacked); err != nil {
			return "", err
		}
	}
	tiers, carried := t.links(names.mainNeeds, func(key string) bool { return read[key] })
	edits, unwired := serviceTierEdits(tiers), linksUnwired(tiers)
	if !ours && len(edits) == 0 {
		return unwired, nil
	}
	title, what := recipeLinksTitle, "the links between this Mate's parts"
	if len(carried) > 0 {
		title, what = recipeSharedTitle(carried), "the variables the app reads"
	}
	under := title
	if ours {
		under = *open.Title
	}
	if len(edits) == 0 {
		title = under
	}
	message := title + ", from " + comp.inputs.MateProjectName
	if len(edits) > 0 {
		message += "\n\n" + strings.Join(edits, "\n")
	}
	if unwired != "" {
		message += "\n\n" + unwired
	}
	written, err := writeRecipeChange(ctx, comp, open, under, message, recipeTierBodies(tiers))
	if err != nil {
		return "", err
	}
	if title != under && written.other == nil && !written.edited {
		if err := retitleRecipeChange(ctx, comp, written, title); err != nil {
			unwired = strings.TrimSpace(fmt.Sprintf("Its title still names what it brought before (%v). %s", err, unwired))
		}
	}
	url := comp.hqc.ChangeURL(comp.appID, written.number)
	switch {
	case written.other != nil && len(edits) > 0:
		return fmt.Sprintf("%s the tiers on %q of the recipe repository %q lack (%s) wait for its change #%d there (%q) to be merged or closed: it keeps one recipe proposal open at a time, and the next pass proposes them",
			what, hqBase, hq.RecipeRepo, strings.Join(edits, "; "), written.other.number, written.other.title), nil
	case written.edited:
		return recipeEditedLine(written.number, url), nil
	case (written.created || written.pushed) && len(edits) > 0:
		return fmt.Sprintf("%s the tiers on %q of the recipe repository %q lack are proposed as change #%d (%s): %s — every other line of each tier as main has it. Once it lands, every Mate of the app gets those it lacks, and Stage and Production get them with their next deploy. %s.%s",
			what, hqBase, hq.RecipeRepo, written.number, url, strings.Join(edits, "; "), recipeLanding, spaced(unwired)), nil
	case written.pushed:
		return fmt.Sprintf("main of the recipe repository %q carries what it lacked, so change #%d (%s), which proposed them, now adds nothing", hq.RecipeRepo, written.number, url), nil
	}
	return "", nil
}

// retitleRecipeChange titles the Mate's own open recipe change title, in HQ
// and in zcp's record of it.
func retitleRecipeChange(ctx context.Context, comp groupRecipeComposition, written recipeWrite, title string) error {
	if _, err := comp.hqc.EditChange(ctx, written.number, hq.ChangeEdit{Title: &title}); err != nil {
		return err
	}
	return recordHQChange(comp.stateDir, comp.appID, []string{hq.RecipeRepo}, written.number, written.branch, title, workflow.HQChangeFromOpen)
}

// linksUnwired names, tier by tier, each link the text edit could not write,
// for a person to add; "" when there is none.
func linksUnwired(tiers []recipeServiceTier) string {
	var out []string
	for _, tier := range tiers {
		if len(tier.unwired) > 0 {
			out = append(out, "in "+tierTitle(tier.path)+", "+strings.Join(tier.unwired, "; "))
		}
	}
	if len(out) == 0 {
		return ""
	}
	return "zcp could not write these values into the tiers, so a person adds them, or a Mate or an environment made from a tier runs without them: " + strings.Join(out, "; ") + "."
}

// spaced is text after one space, "" for no text.
func spaced(text string) string {
	if text == "" {
		return ""
	}
	return " " + text
}
