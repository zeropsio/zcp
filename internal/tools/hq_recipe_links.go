package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
)

// A part's link to another is a service variable of its stage — the wiring
// of the stage's environment, never the stage setup, which production builds
// too. A tier on main holds a runtime's values as they were when it was
// written, a shape change is the only reason zcp proposes its own tier anew,
// and a stand-up adds no variable to a service the project has: so a link set
// after the tiers landed never reached a Mate made from them, whose main
// preview then called nothing (a joining Mate's page, 2026-12-19). The
// composer already writes every runtime's link as its tier names the called
// part; the pass brings the ones main lacks to every tier, as the Mate's one
// change titled recipeLinksTitle (spec-mate §2.8a.5, Links).

// recipeLinksTitle is the title of the pass's proposal of the links main's
// tiers lack.
const recipeLinksTitle = "Link the app's parts in its environments"

// links is, for each tier file on main, the link values its runtimes' entries
// lack (bundle.TierLinkValues) added as the composer wires them for that tier.
func (t recipeTiers) links() []recipeServiceTier {
	var tiers []recipeServiceTier
	for _, file := range t.composed {
		body, found := t.main[file.Path]
		if !found {
			continue
		}
		tier := recipeServiceTier{path: file.Path, body: body}
		tier.wire(file.Body, bundle.TierLinkValues(body, file.Body))
		tiers = append(tiers, tier)
	}
	return tiers
}

// recipeWithLinks is outcome with the pass's turn for the links main's tiers
// lack (recipeLinksTurn), after its new parts: while it proposes new parts,
// which carry their own callers' values, the links wait for a later pass.
func recipeWithLinks(ctx context.Context, comp groupRecipeComposition, outcome recipeOutcome) recipeOutcome {
	if outcome.newParts != nil {
		return outcome
	}
	line, err := recipeLinksTurn(ctx, comp)
	if err != nil {
		line, outcome.unfinished = fmt.Sprintf("the links between this Mate's parts are not proposed yet (%v) — retrying on the next pass", err), true
	}
	switch {
	case line != "" && outcome.Line != "":
		outcome.Line += "; " + line
	case line != "":
		outcome.Line = line
	}
	return outcome
}

// recipeLinksTurn is the pass's own proposal of the links main's tiers lack:
// the change carrying them, moved forward or opened — brought to main's tree
// once main carries them — or left for a later pass while another recipe
// change of the Mate is open. A proposal a person closed unmerged is not
// made again until a later recipe change of the Mate merges. line says what
// it did, "" when nothing moved.
func recipeLinksTurn(ctx context.Context, comp groupRecipeComposition) (string, error) {
	t, err := readRecipeTiers(ctx, comp)
	if err != nil {
		return "", err
	}
	tiers := t.links()
	edits := serviceTierEdits(tiers)
	open := openRecipeChange(comp.state)
	ours := open != nil && open.Title != nil && *open.Title == recipeLinksTitle
	unwired := linksUnwired(tiers)
	switch {
	case !ours && recipeDeclined(ctx, comp.scratch, comp.main, comp.state, recipeTitled(recipeLinksTitle)):
		return "", nil
	case !ours && len(edits) == 0:
		return unwired, nil
	}
	message := recipeLinksTitle + ", from " + comp.inputs.MateProjectName
	if len(edits) > 0 {
		message += "\n\n" + strings.Join(edits, "\n")
	}
	if unwired != "" {
		message += "\n\n" + unwired
	}
	written, err := writeRecipeChange(ctx, comp, open, recipeLinksTitle, message, recipeTierBodies(tiers))
	if err != nil {
		return "", err
	}
	url := comp.hqc.ChangeURL(comp.appID, written.number)
	switch {
	case written.other != nil && len(edits) > 0:
		return fmt.Sprintf("the links between this Mate's parts the tiers on %q of the recipe repository %q lack (%s) wait for its change #%d there (%q) to be merged or closed: it keeps one recipe proposal open at a time, and the next pass proposes them",
			hqBase, hq.RecipeRepo, strings.Join(edits, "; "), written.other.number, written.other.title), nil
	case written.edited:
		return recipeEditedLine(written.number, url), nil
	case (written.created || written.pushed) && len(edits) > 0:
		return fmt.Sprintf("the links between this Mate's parts the tiers on %q of the recipe repository %q lack are proposed as change #%d (%s): %s — every other line of each tier as main has it. A Mate or an environment made from the tiers once it lands starts with them; one made before keeps the variables it holds. %s.%s",
			hqBase, hq.RecipeRepo, written.number, url, strings.Join(edits, "; "), recipeLanding, prefixed(" ", unwired)), nil
	case written.pushed:
		return fmt.Sprintf("main of the recipe repository %q carries the links between this Mate's parts, so change #%d (%s), which proposed them, now adds nothing", hq.RecipeRepo, written.number, url), nil
	}
	return "", nil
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
	return "zcp could not write these links between the app's parts into the tiers, so a person adds them, or a Mate or an environment made from a tier starts that runtime calling nothing: " + strings.Join(out, "; ") + "."
}

// prefixed is text after sep, "" for no text.
func prefixed(sep, text string) string {
	if text == "" {
		return ""
	}
	return sep + text
}
