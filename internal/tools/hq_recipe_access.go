package tools

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// Whether a part is public is a person's answer, and a tier on main holds the
// one given when it was written: closed later, the part would be public in
// every Mate and environment made from the tier. So closing or opening a part
// owes the tiers its new answer (workflow.ServiceMeta.TierAccessOwed), and the
// pass brings it to each tier on main that names the part, that one line alone,
// as the Mate's one change titled recipeAccessTitle. HQ lands it by itself: it
// changes no environment that runs, whose address is switched there.

// recipeAccessTitle is the title of the pass's proposal of who can open the
// app's parts. No form of a part's title matches it (recipeTitleHosts).
const recipeAccessTitle = "Set which parts are public in the app's environments"

// recipeAccessOwed is a part whose closing or opening the tiers do not have
// yet: change is the proposal carrying it, 0 for none yet. pool is whether it
// is a dev pool, which a tier says is public by saying nothing of it.
type recipeAccessOwed struct {
	host, intent string
	change       int
	pool         bool
}

// recipeAccessOwedIn is what stateDir's records owe the tiers, by host.
func recipeAccessOwedIn(stateDir string) []recipeAccessOwed {
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return nil
	}
	var owed []recipeAccessOwed
	for _, m := range metas {
		for _, host := range slices.Sorted(maps.Keys(m.TierAccessOwed)) {
			owed = append(owed, recipeAccessOwed{host: host, intent: string(m.PublicAccessFor(host).Intent), change: m.TierAccessOwed[host], pool: m.DevIsPool() && host == m.Hostname})
		}
	}
	return owed
}

// recipeAccessTier is one tier on main with what the owed parts change in it.
type recipeAccessTier struct {
	path, body     string
	edits, refused []string
}

// access is each tier file on main with the owed answers written, the hosts an
// edit writes in some tier (carried), and those whose answer every tier naming
// them already holds (held). A tier that is not composed now or does not parse
// may name any part, and a part the Mate does not serve as it was asked yet is
// held by none.
func (t recipeTiers) access(owed []recipeAccessOwed, tierHosts map[string]map[string]string) (tiers []recipeAccessTier, carried, held map[string]bool) {
	lacked := map[string]bool{}
	carried, held = map[string]bool{}, map[string]bool{}
	lacksAll := func() {
		for _, o := range owed {
			lacked[o.host] = true
		}
	}
	if t.uncomposed {
		lacksAll()
	}
	for _, file := range t.composed {
		body, found := t.main[file.Path]
		if !found {
			continue
		}
		tier := recipeAccessTier{path: file.Path, body: body}
		if !bundle.TierParses(body) {
			lacksAll()
			tier.refused = append(tier.refused, "the file does not parse")
			tiers = append(tiers, tier)
			continue
		}
		for _, o := range owed {
			composed := tierHostname(tierHosts, file.Path, o.host)
			want := bundle.TierPublicAccess(file.Body, composed)
			closed := o.intent == string(topology.PublicAccessNone)
			for _, name := range t.accessNames(file.Body, body, composed) {
				now := bundle.TierPublicAccess(body, name)
				value := want
				switch {
				case want == "" && closed == o.pool, want == strconv.FormatBool(closed):
					lacked[o.host] = true
					continue
				case want == "" && closed && now == strconv.FormatBool(true):
					value = strconv.FormatBool(false)
				case want == now, want == "" && (closed || now != strconv.FormatBool(false)):
					held[o.host] = true
					continue
				}
				lacked[o.host] = true
				edited, err := bundle.SplicePublicAccess(tier.body, name, value)
				if err != nil {
					tier.refused = append(tier.refused, err.Error())
					continue
				}
				tier.body = edited
				carried[o.host] = true
				word := "opens "
				if closed {
					word = "closes "
				}
				tier.edits = append(tier.edits, word+name)
			}
		}
		tiers = append(tiers, tier)
	}
	maps.DeleteFunc(held, func(host string, _ bool) bool { return lacked[host] })
	return tiers, carried, held
}

// accessNames are the hostnames main's body of a tier runs the composed host
// under: host itself where main lists it for that part, else the part's entries
// there, renamed in this tier alone.
func (t recipeTiers) accessNames(composedBody, body, host string) []string {
	var names []string
	for _, held := range bundle.HeldRuntimes(composedBody, t.place) {
		if held.Hostname == host {
			names = t.partHosts(body, recipePart{held.RepoURL, recipePartSetup(t.runtimes, held)}, false)
			names = slices.DeleteFunc(names, t.devHalf)
		}
	}
	if slices.Contains(names, host) || len(names) == 0 && bundle.TierListsService(body, host) {
		return []string{host}
	}
	return names
}

// recipeAccessTurn is the pass's own proposal of the closings and openings
// main's tiers lack: the change carrying them, moved forward or opened, or left
// for a later pass while another recipe change of the Mate is open. An answer is
// owed no more once a person closed its proposal unmerged, or every tier on main
// holds it and no change of this name is open, which could still land the
// opposite. line says what it did, "" when nothing moved; ours is whether the
// Mate's open change is this one.
func recipeAccessTurn(ctx context.Context, comp groupRecipeComposition) (line string, ours bool, err error) {
	open := openRecipeChange(comp.state)
	ours = open != nil && open.Title != nil && *open.Title == recipeAccessTitle
	if len(comp.accessOwed) == 0 {
		return "", ours, nil
	}
	t, err := readRecipeTiers(ctx, comp)
	if err != nil {
		return "", ours, err
	}
	var owed []recipeAccessOwed
	for _, o := range comp.accessOwed {
		if recipeAccessDeclined(ctx, comp, t, o) {
			if err := settleTierAccess(comp.stateDir, o, false, 0); err != nil {
				return "", ours, err
			}
			continue
		}
		owed = append(owed, o)
	}
	tiers, carried, held := t.access(owed, comp.tierHosts)
	var edits, refused []string
	bodies := make([]recipeServiceTier, 0, len(tiers))
	for _, tier := range tiers {
		if len(tier.edits) > 0 {
			bodies = append(bodies, recipeServiceTier{path: tier.path, body: tier.body})
			edits = append(edits, tierTitle(tier.path)+": "+strings.Join(tier.edits, ", "))
		}
		for _, why := range tier.refused {
			refused = append(refused, tierTitle(tier.path)+" ("+why+")")
		}
	}
	left := ""
	if len(refused) > 0 {
		left = " Still owed, left as main has it until the entry is edited by hand: " + strings.Join(refused, "; ")
	}
	var written recipeWrite
	if ours || len(edits) > 0 {
		message := recipeAccessTitle + ", from " + comp.inputs.MateProjectName
		if len(edits) > 0 {
			message += "\n\n" + strings.Join(edits, "\n")
		}
		if written, err = writeRecipeChange(ctx, comp, open, recipeAccessTitle, message, recipeTierBodies(bodies)); err != nil {
			return "", ours, err
		}
	}
	if written.other == nil {
		for _, o := range owed {
			switch {
			case held[o.host] && written.number == 0:
				err = errors.Join(err, settleTierAccess(comp.stateDir, o, false, 0))
			case carried[o.host] && !written.edited:
				err = errors.Join(err, settleTierAccess(comp.stateDir, o, true, written.number))
			}
		}
	}
	ours = written.other == nil && written.number != 0
	url := comp.hqc.ChangeURL(comp.appID, written.number)
	switch {
	case written.other != nil:
		return fmt.Sprintf("which parts are public (%s) waits for this Mate's change #%d in the recipe repository %q (%q) to be merged or closed: it keeps one recipe proposal open at a time, and the next pass proposes it",
			strings.Join(edits, "; "), written.other.number, hq.RecipeRepo, written.other.title), ours, err
	case written.edited:
		return recipeEditedLine(written.number, url) + left, ours, err
	case (written.created || written.pushed) && len(edits) > 0:
		return fmt.Sprintf("which parts are public is proposed to the tiers on %q of the recipe repository %q as change #%d (%s): %s — every other line of each tier as main has it. It reaches new Mates and environments not live yet; %s. %s.%s",
			hqBase, hq.RecipeRepo, written.number, url, strings.Join(edits, "; "), accessWhereItRuns, recipeLanding, left), ours, err
	case written.pushed:
		return fmt.Sprintf("main of the recipe repository %q already says which parts are public, so change #%d (%s) now adds nothing", hq.RecipeRepo, written.number, url), ours, err
	}
	return strings.TrimPrefix(left, " "), ours, err
}

// recipeAccessDeclined reports whether a person closed the change that carried o
// unmerged: its branch holds o where main's tiers, t, still take the edit. One
// that did not carry o, or was emptied before HQ closed it, declined nothing. A
// branch that cannot be read leaves the close a decline.
func recipeAccessDeclined(ctx context.Context, comp groupRecipeComposition, t recipeTiers, o recipeAccessOwed) bool {
	at := slices.IndexFunc(comp.state.changes, func(c hq.MateChange) bool { return o.change != 0 && c.Number == o.change })
	if at < 0 {
		return false
	}
	closed := comp.state.changes[at]
	if closed.State != hq.ChangeClosed || closed.OnMain() {
		return false
	}
	in, _ := closed.In(hq.RecipeRepo)
	if in.Head == nil {
		return true
	}
	if _, found, err := comp.scratch.Fetch(ctx, closed.Branch); err != nil || !found {
		return true
	}
	theirs := t
	theirs.main = make(map[string]string, len(t.main))
	for path := range t.main {
		body, found, err := comp.scratch.File(ctx, *in.Head, path)
		if err != nil {
			return true
		}
		if found {
			theirs.main[path] = body
		}
	}
	holds := map[string]bool{}
	proposed, _, _ := theirs.access([]recipeAccessOwed{o}, comp.tierHosts)
	for _, tier := range proposed {
		holds[tier.path] = len(tier.edits)+len(tier.refused) == 0
	}
	tiers, _, _ := t.access([]recipeAccessOwed{o}, comp.tierHosts)
	return slices.ContainsFunc(tiers, func(tier recipeAccessTier) bool { return len(tier.edits) > 0 && holds[tier.path] })
}

// accessWhereItRuns is what a closing or an opening does not reach.
const accessWhereItRuns = "a Stage or Production that already runs, and the app's other Mates, keep the part's address as it is until it is switched there"

// recipeWithAccess is outcome with the pass's turn for which parts are public
// (recipeAccessTurn), and whether the Mate's one open recipe change is that.
func recipeWithAccess(ctx context.Context, comp groupRecipeComposition, outcome recipeOutcome) (recipeOutcome, bool) {
	line, ours, err := recipeAccessTurn(ctx, comp)
	if err != nil {
		line, outcome.unfinished = fmt.Sprintf("which parts are public is not in the app's environments yet (%v) — retrying on the next pass", err), true
	}
	switch {
	case line != "" && outcome.Line != "":
		outcome.Line += "; " + line
	case line != "":
		outcome.Line = line
	}
	return outcome, ours
}

// settleTierAccess keeps o owed under change, or ends it, unless the answer or
// the mark moved since o was read.
func settleTierAccess(stateDir string, o recipeAccessOwed, owes bool, change int) error {
	err := workflow.UpdateServiceMeta(stateDir, o.host, func(m *workflow.ServiceMeta) error {
		now, still := m.TierAccessOwed[o.host]
		if !still || now != o.change || string(m.PublicAccessFor(o.host).Intent) != o.intent || owes && now == change {
			return workflow.ErrSkipWrite
		}
		if owes {
			m.TierAccessOwed[o.host] = change
			return nil
		}
		m.ForgetTierAccess(o.host)
		return nil
	})
	if errors.Is(err, workflow.ErrServiceMetaNotFound) {
		return nil
	}
	return err
}
