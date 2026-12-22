package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// An entry of the recipe that main and a change's branch each have their own
// way stops zcp's merge of main into that branch (mergeDraftTiers), and which
// side holds is a person's choice. The line that names it carries the one
// call that carries the choice out, `zerops_workflow action="group-recipe"
// branch=<branch> keep={"<tier>: <entry>": "main"|"branch"}`: the same merge
// with what the person chose, handed over again as the pass does. The choice
// is of that call alone and is kept nowhere.

// tierDispute is a bundle.TierDispute in the tier or file titled title.
type tierDispute struct {
	title string
	bundle.TierDispute
}

// key names the entry in keep.
func (d tierDispute) key() string { return d.title + ": " + d.Part }

// tierChoiceAsk is in every cause a person's choice settles, and in no other.
const tierChoiceAsk = "which one holds is the person's choice"

// tierChoiceAsked is whether cause, a repair's, waits for a person's choice.
func tierChoiceAsked(cause string) bool { return strings.Contains(cause, tierChoiceAsk) }

// tierChoices is what keep chooses in the tier titled title, by entry.
func tierChoices(title string, keep map[string]string) map[string]string {
	chosen := map[string]string{}
	for key, side := range keep {
		if part, ok := strings.CutPrefix(key, title+": "); ok {
			chosen[part] = side
		}
	}
	return chosen
}

// tierChoiceWords is keep as the answer says it.
func tierChoiceWords(keep map[string]string) string {
	said := make([]string, 0, len(keep))
	for _, key := range slices.Sorted(maps.Keys(keep)) {
		side := "main's"
		if keep[key] == bundle.KeepBranch {
			side = "the branch's"
		}
		said = append(said, fmt.Sprintf("%q as %s", key, side))
	}
	return strings.Join(said, ", ")
}

// fileWords is what a side did to a file since the two parted, by its blob
// then and now, "" where the file was not there.
func fileWords(before, now string) string {
	switch {
	case now == "":
		return "removed it"
	case before == "":
		return "added it"
	}
	return "changed it"
}

// tierChoiceError is why keep does not settle disputes, with each one still
// open, what the sides hold, and the call that settles them; nil when it does.
func tierChoiceError(branch string, disputes []tierDispute, keep map[string]string) error {
	names := map[string]bool{}
	var open, said []string
	for _, d := range disputes {
		names[d.key()], names[d.title+": "+bundle.TierWhole] = true, true
		if d.Settled {
			continue
		}
		open = append(open, d.key())
		line := fmt.Sprintf("%q (main: %s; the branch: %s)", d.key(), d.Main, d.Branch)
		if d.Unwritten {
			whole := d.title + ": " + bundle.TierWhole
			open[len(open)-1] = whole
			line += fmt.Sprintf(", which zcp cannot write from the branch alone, as that file is laid out its own way: choose %q, which takes one side's file with everything in it", whole)
		}
		said = append(said, line)
	}
	var unknown []string
	for _, key := range slices.Sorted(maps.Keys(keep)) {
		if !names[key] {
			unknown = append(unknown, fmt.Sprintf("%q", key))
		}
	}
	wrong := ""
	if len(unknown) > 0 {
		wrong = fmt.Sprintf("keep names %s, which main and the branch do not disagree on", strings.Join(unknown, ", "))
	}
	if len(open) == 0 {
		if wrong == "" {
			return nil
		}
		return errors.New(wrong)
	}
	if wrong != "" {
		wrong += "; "
	}
	slices.Sort(open)
	return fmt.Errorf("%smain and the branch each have their own %s, and %s. Tell the person now what each side holds, in plain words, and ask which one holds; then carry their answer out with %s, which writes it, merges main in and hands over again a change that was handed over. Never choose for them, and never edit %q by hand for it",
		wrong, strings.Join(said, " | "), tierChoiceAsk, tierChoiceCall(branch, slices.Compact(open)), hq.RecipeRepo)
}

// tierChoiceCall is the call that settles keys on branch.
func tierChoiceCall(branch string, keys []string) string {
	pairs := make([]string, 0, len(keys))
	for _, key := range keys {
		name, _ := json.Marshal(key) //nolint:errchkjson // a string always marshals
		pairs = append(pairs, string(name)+": \"<main or branch>\"")
	}
	return fmt.Sprintf("zerops_workflow action=\"group-recipe\" branch=%q keep={%s}", branch, strings.Join(pairs, ", "))
}

// handleGroupRecipeKeep is `zerops_workflow action="group-recipe"
// branch=<branch> keep={...}`: the person's choice of the entries main and
// that branch each have their own way, written with the merge of main the
// repair stopped on.
func handleGroupRecipeKeep(ctx context.Context, httpClient ops.HTTPDoer, rt runtime.Info, stateDir, branch string, keep map[string]string) (*mcp.CallToolResult, any, error) {
	refuse := func(code, msg, suggestion string) *mcp.CallToolResult {
		return convertError(platform.NewPlatformError(code, "The person's choice was not written: "+msg, suggestion), WithRecoveryStatus())
	}
	if !rt.InContainer || !rt.MateEnabled {
		return refuse(platform.ErrPrerequisiteMissing, "the group recipe is a Mate's, and there is no Mate environment here.", ""), nil, nil
	}
	if branch == "" {
		return refuse(platform.ErrInvalidParameter, "keep= settles entries on a change's branch, and the call names none.", "Pass branch= as the line that named the entries has it."), nil, nil
	}
	for _, key := range slices.Sorted(maps.Keys(keep)) {
		if side := keep[key]; side != bundle.KeepMain && side != bundle.KeepBranch {
			return refuse(platform.ErrInvalidParameter, fmt.Sprintf("%q is neither side for %q.", side, key),
				fmt.Sprintf("Choose %q or %q for each entry, as the person answered.", bundle.KeepMain, bundle.KeepBranch)), nil, nil
		}
	}
	hqc, linked := openHQ(httpClient, rt)
	if !linked {
		return refuse(platform.ErrPrerequisiteMissing, "this Mate is not linked to its HQ yet, so it has no recipe repository.", ""), nil, nil
	}
	release, err := workflow.LockPair(ctx, stateDir, tierRepairLock, time.Minute)
	if err != nil {
		return refuse(platform.ErrAPIError, fmt.Sprintf("another merge of main into this Mate's changes is under way (%v).", err), "Call again once it finished; nothing changed."), nil, nil
	}
	defer release()
	state, err := hqc.ReadMate(hq.MatePartChanges, hq.MatePartRepos).State()
	if err != nil {
		return refuse(platform.ErrAPIError, fmt.Sprintf("this Mate's changes did not read from HQ (%v).", err), "Call again; nothing changed."), nil, nil
	}
	line, err := settleTierChoice(ctx, hqc, state, stateDir, branch, keep)
	if err != nil {
		return refuse(platform.ErrInvalidParameter, cmp.Or(line, err.Error()+"."), ""), nil, nil
	}
	return jsonResult(map[string]any{"branch": branch, "message": line}), nil, nil
}

// settleTierChoice repairs the change on branch with what the person chose,
// under tierRepairLock, and answers its line; one that stopped is the error,
// the line saying why.
func settleTierChoice(ctx context.Context, hqc hq.Client, state hq.MateState, stateDir, branch string, keep map[string]string) (string, error) {
	app, err := state.App()
	if err != nil {
		return "", err
	}
	changes, err := state.Changes(hq.RecipeRepo)
	if err != nil {
		return "", err
	}
	for _, c := range changes {
		repair, handBack := tierRepairOf(c)
		if !repair || c.Branch != branch || app == nil {
			continue
		}
		line, err := repairDraftTiers(ctx, hqc, *app, c, handBack, stateDir, keep)
		if err == nil && line == "" {
			line = fmt.Sprintf("%q holds main of the recipe repository %q already, so nothing was left to choose and nothing was written", branch, hq.RecipeRepo)
		}
		return line, err
	}
	return "", fmt.Errorf("no change of this Mate on %q waits for one: HQ reads no accepted change there whose one clash with main is in the recipe repository %q and that it told this Mate to bring main into; nothing changed", branch, hq.RecipeRepo)
}
