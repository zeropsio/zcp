package hq

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// The application's recipe (SPEC §3.2c; @t3tools/shared/hqRecipe, which
// these mirror): one directory per tier on `main` of its recipe repository,
// each with the whole-project import.yaml that creates it. HQ answers a tier
// by its name.

// RecipeRepo is an application's recipe repository, beside its services':
// the name is reserved for it.
const RecipeRepo = "group"

// RecipeClone is the clone of the recipe repository at url into ./group by
// a Mate's agent in its own shell: the clone keeps the helper that answers
// git with the Mate's credential (`zcp hq git-credential`), so a later fetch
// or push in it authenticates too.
func RecipeClone(url string) string { return RepoClone(url, RecipeRepo) }

// RepoClone is the clone of the Mate's repository at url into dir, git asking
// the Mate's own credential (`zcp hq git-credential`) for it.
func RepoClone(url, dir string) string {
	return "git clone -c credential.helper= -c 'credential.helper=!zcp hq git-credential' " + shellQuote(url) + " " + dir
}

// RecipeBranchRead is how a Mate's agent reads branch of the recipe
// repository at url — what it holds and its diff against main — in a clone
// of its own, made once and fetched again on every later read: no pool holds
// the recipe repository, so no lease reads it. url "" names the repository
// alone.
func RecipeBranchRead(url, branch string) string {
	if url == "" {
		return fmt.Sprintf("clone the recipe repository %q and diff origin/main...origin/%s", RecipeRepo, branch)
	}
	return fmt.Sprintf("`(test -d %s || %s) && git -C %s fetch -q origin && git -C %s diff origin/main...origin/%s`",
		RecipeRepo, RecipeClone(url), RecipeRepo, RecipeRepo, branch)
}

// shellQuote is s as one POSIX shell word.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// RecipeProposalTitle is the exact title of a Mate's recipe proposal of the
// tiers main lacks, in the person's words: HQ shows a setup change by its
// own title, and zcp knows its proposal by it.
const RecipeProposalTitle = "Set up the app's environments"

// The tiers, by the name HQ answers them by: a Mate's, a stage's, a
// production's.
const (
	RecipeTierMate       = "mate"
	RecipeTierStage      = "stage"
	RecipeTierProduction = "production"
)

// RecipeTierPaths are each tier's import file in the recipe repository.
var RecipeTierPaths = map[string]string{
	RecipeTierMate:       "0 — AI Agent/import.yaml",
	RecipeTierStage:      "3 — Stage/import.yaml",
	RecipeTierProduction: "4 — Small Production/import.yaml",
}

// RecipeFrontDoorPath is the application's front door in the recipe
// repository: the part people open, by the name its Stage and Small
// Production tiers give it (mate-hq spec/structure.md, front door). HQ reads
// its `hostname` and carries it to every surface that names the
// application's address.
const RecipeFrontDoorPath = "front-door.yaml"

// RecipeFrontDoor is the front door file naming hostname.
func RecipeFrontDoor(hostname string) string {
	return "# The part people open: Mate names its address wherever it names the application's.\nhostname: " + hostname + "\n"
}

// The states a tier is in on `main`.
const (
	RecipePresent = "present"
	RecipeAbsent  = "absent"
)

// RecipeTier is a tier as `main` of the recipe repository holds it:
// ImportYAML and the MainHead it was read at when present.
type RecipeTier struct {
	State      string `json:"state"`
	ImportYAML string `json:"importYaml"`
	MainHead   string `json:"mainHead"`
}

// RecipeTier reads tier of the application HQ holds the Mate in.
func (c Client) RecipeTier(ctx context.Context, tier string) (RecipeTier, error) {
	var read RecipeTier
	err := c.call.json(ctx, http.MethodGet, "/api/mate/recipe/"+url.PathEscape(tier), c.authorization(), nil, &read)
	return read, err
}
