package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
)

// A Mate's recipe change is zcp's only while its branch holds what zcp last
// pushed there, or exactly what zcp composes now (a push HQ took whose answer
// was lost). Anyone else's commit on it — the Mate's agent editing a tier
// it disagrees with, a person in HQ — makes the change theirs, and zcp pushes
// nothing over it again: on a Mate's change #2 (2026-10-28) the agent
// pushed stage and production without the owner's cloud agent, and every
// pass after pushed zcp's composition back over it.
//
// What tells zcp's pushes from others' is the tree zcp last pushed on the
// change, which it keeps (recipePushedDir): who authored a commit cannot tell
// (the agent's commits carry zcp's own robot identity, ops.DeployGitIdentity),
// nor can its subject (the agent words it as it likes). A pass then pushes
// only when what it composes differs from that tree — never because the
// branch differs from the composition. A change no record names — pushed by a
// zcp from before the record, or handed over from a Mate that is gone — is
// read once, file by file (recipeFileIsZcps): it is zcp's while every file it
// changes beyond the main it last took in is exactly as a zcp wrote it, and
// the record is kept from then on. One more file, or one fewer, is a person's.

// recipePushedDir keeps, per change, the tree zcp last pushed on it:
// <stateDir>/hq-recipe-pushed/<appID>-<number>.json.
const recipePushedDir = "hq-recipe-pushed"

// recipePushedRecord is the tree zcp last pushed on a recipe change, and
// whether status has still to say that Core landed that push by itself
// (recipeJudgedSteps): set by the push, cleared once status said it, or
// once the change waits for a person, closed or left the Mate's state.
type recipePushedRecord struct {
	Tree    string `json:"tree"`
	Landing bool   `json:"landing,omitempty"`
}

func recipePushedPath(stateDir, appID string, number int) string {
	return filepath.Join(stateDir, recipePushedDir, appID+"-"+strconv.Itoa(number)+".json")
}

// readRecipePushed is the tree zcp last pushed on change number of appID's
// recipe repository; ok is false when no record names it.
func readRecipePushed(stateDir, appID string, number int) (tree string, ok bool) {
	record, ok := readRecipePushedRecord(stateDir, appID, number)
	return record.Tree, ok
}

func readRecipePushedRecord(stateDir, appID string, number int) (recipePushedRecord, bool) {
	data, err := os.ReadFile(recipePushedPath(stateDir, appID, number))
	if err != nil {
		return recipePushedRecord{}, false
	}
	var record recipePushedRecord
	if json.Unmarshal(data, &record) != nil || record.Tree == "" {
		return recipePushedRecord{}, false
	}
	return record, true
}

// recipeLandingsUnsaid are appID's recipe changes whose last push by zcp
// status has still to say the landing of, by number.
func recipeLandingsUnsaid(stateDir, appID string) []int {
	entries, err := os.ReadDir(filepath.Join(stateDir, recipePushedDir))
	if err != nil {
		return nil
	}
	var numbers []int
	for _, entry := range entries {
		rest, ok := strings.CutPrefix(entry.Name(), appID+"-")
		if !ok {
			continue
		}
		number, err := strconv.Atoi(strings.TrimSuffix(rest, ".json"))
		if err != nil {
			continue
		}
		if record, ok := readRecipePushedRecord(stateDir, appID, number); ok && record.Landing {
			numbers = append(numbers, number)
		}
	}
	slices.Sort(numbers)
	return numbers
}

// forgetRecipeLanding clears change number's landing still to say.
func forgetRecipeLanding(stateDir, appID string, number int) {
	if record, ok := readRecipePushedRecord(stateDir, appID, number); ok && record.Landing {
		writeRecipePushed(stateDir, appID, number, record.Tree, false)
	}
}

// writeRecipePushed keeps tree as the one zcp last pushed on change number,
// and whether status has still to say where that push landed (landing).
// Best-effort: a record that cannot be written leaves the next pass reading
// the change as someone else's, which pushes nothing over anything, unless
// the branch holds what that pass composes.
func writeRecipePushed(stateDir, appID string, number int, tree string, landing bool) {
	path := recipePushedPath(stateDir, appID, number)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: recipe change record: %v\n", err)
		return
	}
	data, err := json.Marshal(recipePushedRecord{Tree: tree, Landing: landing})
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: recipe change record: %v\n", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: recipe change record: %v\n", err)
	}
}

// recipeChangeIsZcps reports whether the branch of change number, at head,
// still holds what zcp last pushed there: its tree the recorded one, or tree,
// what zcp composes now (HQ can take a push zcp then does not record), or, with
// no record, every file it changes beyond its merge base with main written by a
// zcp (recipeFileIsZcps) or on main as it stands there.
func recipeChangeIsZcps(ctx context.Context, comp groupRecipeComposition, number int, head, tree string, written map[string]string) (bool, error) {
	held, err := comp.scratch.Tree(ctx, head)
	if err != nil {
		return false, err
	}
	if pushed, ok := readRecipePushed(comp.stateDir, comp.appID, number); ok {
		return held == pushed || held == tree, nil
	}
	base, err := comp.scratch.MergeBase(ctx, head, comp.main)
	if err != nil {
		return false, err
	}
	was, err := comp.scratch.Blobs(ctx, base)
	if err != nil {
		return false, err
	}
	now, err := comp.scratch.Blobs(ctx, head)
	if err != nil {
		return false, err
	}
	landed, err := comp.scratch.Blobs(ctx, comp.main)
	if err != nil {
		return false, err
	}
	for path := range was {
		if _, kept := now[path]; !kept {
			return false, nil // zcp takes no file out
		}
	}
	for _, path := range slices.Sorted(maps.Keys(now)) {
		if now[path] == was[path] || now[path] == landed[path] {
			continue
		}
		if own, err := recipeFileIsZcps(ctx, comp, head, path, written); err != nil || !own {
			return false, err
		}
	}
	passed, err := comp.scratch.CameOrWent(ctx, comp.main, head)
	if err != nil {
		return false, err
	}
	// Whether zcp or a person took a proposed file out, the change does not say: it is left as theirs.
	return !slices.ContainsFunc(passed, func(path string) bool {
		_, kept := now[path]
		return !kept
	}), nil
}

// recipeFileIsZcps is whether path as head holds it is zcp's: a tier by its
// intact mark; another file, which carries none, by its words, those zcp writes
// there now (written) or composes from the project.
func recipeFileIsZcps(ctx context.Context, comp groupRecipeComposition, head, path string, written map[string]string) (bool, error) {
	body, _, err := comp.scratch.File(ctx, head, path)
	if err != nil {
		return false, err
	}
	if slices.Contains(slices.Collect(maps.Values(hq.RecipeTierPaths)), path) {
		_, intact, stamped := bundle.TierStamp(body)
		return stamped && intact, nil
	}
	now, writes := written[path]
	return writes && now == body || slices.Contains(comp.files, recipe.File{Path: path, Body: body}), nil
}

// recipeEditedLine is what a pass says of change number, at url, whose
// branch holds a commit zcp did not write.
func recipeEditedLine(number int, url string) string {
	return fmt.Sprintf("change #%d (%s) of the recipe repository %q holds a commit zcp did not write — the Mate's own edit or a person's — so the change is theirs and zcp pushes nothing over it: it lands or closes in HQ as they leave it",
		number, url, hq.RecipeRepo)
}

// recipeEditedRefusal is a targeted proposal (what, e.g. "The scaling
// proposal") refused because the Mate's change it would go on holds a commit
// zcp did not write.
func recipeEditedRefusal(what string, comp groupRecipeComposition, written recipeWrite) *mcp.CallToolResult {
	url := comp.hqc.ChangeURL(comp.appID, written.number)
	return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("%s was not made: this Mate's change #%d in the recipe repository %q holds a commit zcp did not write — the Mate's own edit or a person's — and zcp pushes nothing over it.",
			what, written.number, hq.RecipeRepo),
		fmt.Sprintf("Edit the change's branch %q yourself, or have change #%d merged or closed in HQ (%s) and call again.", written.branch, written.number, url)),
		WithRecoveryStatus())
}
