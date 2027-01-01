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

// SetupAsk asks HQ what becomes of each service the application's setup lists on main at Recipe, "" before its first
// commit: Tiers is the setup as this Mate would write it, by tier, one it does not write left out; Runs what its
// project runs; Variants the previews it builds; and Asked the service a person wants out of the setup, "" for none.
type SetupAsk struct {
	Recipe   string            `json:"recipe"`
	Tiers    map[string]string `json:"tiers"`
	Runs     []SetupRun        `json:"runs"`
	Variants []SetupVariant    `json:"variants"`
	Asked    string            `json:"asked,omitempty"`
}

// SetupRun is a service of the Mate's project: Named is the name Stage and Production run it under where that is
// another one, MateOnly that a person said it serves only this Mate. One with ReplacedBy is gone, and the service of
// that name took its work over.
type SetupRun struct {
	Hostname   string `json:"hostname"`
	Named      string `json:"named,omitempty"`
	ReplacedBy string `json:"replacedBy,omitempty"`
	MateOnly   bool   `json:"mateOnly,omitempty"`
}

// SetupVariant is a setup of a repository the Mate builds as a preview, and the one Stage and Production build for it.
type SetupVariant struct {
	Repo   string `json:"repo"`
	Setup  string `json:"setup"`
	Builds string `json:"builds"`
}

// What HQ answers becomes of a service of the setup.
const (
	FateWritten = "written"
	FateGoes    = "goes"
	FateStays   = "stays"
)

// StopUnread is SetupStop.Why of a tier HQ has not read yet.
const StopUnread = "unread"

// Why a service stays: the project runs it, it is written from ServiceFate.From, which the project runs, a person wants
// another part gone, or nobody asked.
const (
	WhyRuns        = "runs"
	WhyWrittenFrom = "written_from"
	WhyAnotherPart = "another_part"
	WhyNotAsked    = "not_asked"
)

// ServiceFate is what becomes of one service of one tier on main: one written under another name has it in As.
type ServiceFate struct {
	Tier     string `json:"tier"`
	Hostname string `json:"hostname"`
	Verdict  string `json:"verdict"`
	As       string `json:"as"`
	Why      string `json:"why"`
	From     string `json:"from"`
}

// SetupStop is a tier on main HQ cannot answer for: Why is "unreadable", or "unread" while HQ has not read it yet.
type SetupStop struct {
	Tier string `json:"tier"`
	Why  string `json:"why"`
}

// SetupFates is what becomes of every service of every tier on main, or the one tier that keeps it unanswered.
type SetupFates struct {
	Recipe   string        `json:"recipe"`
	Services []ServiceFate `json:"services"`
	Stop     *SetupStop    `json:"stop"`
}

// SetupFates asks HQ, which holds main and decides what merges by itself, what becomes of the setup's services. It
// changes nothing. A main other than ask.Recipe is refused with the reason "recipe_moved".
func (c Client) SetupFates(ctx context.Context, ask SetupAsk) (SetupFates, error) {
	var out SetupFates
	err := c.call.json(ctx, http.MethodPost, "/api/mate/recipe/services", c.authorization(), ask, &out)
	return out, err
}

type ServiceNeeds struct {
	Application string           `json:"application"`
	Recipe      string           `json:"recipe"`
	Needs       []string         `json:"needs"`
	Failed      []ServiceFailure `json:"failed"`
}

type ServiceFailure struct {
	Ask string `json:"ask"`
	Why string `json:"why"`
}

// ServiceCreate is the person's permission to create the asked service.
const ServiceCreate = "create"

type ServiceAsk struct {
	ID       string `json:"id"`
	Hostname string `json:"hostname"`
	Answer   string `json:"answer"`
}

// Services reports the whole set. HQ records the start of each creation it allows.
func (c Client) Services(ctx context.Context, needs ServiceNeeds) ([]ServiceAsk, error) {
	const path = "/api/mate/services"
	if needs.Needs == nil {
		needs.Needs = []string{}
	}
	if needs.Failed == nil {
		needs.Failed = []ServiceFailure{}
	}
	var out struct {
		Asks []ServiceAsk `json:"asks"`
	}
	if err := c.Once().call.json(ctx, http.MethodPut, path, c.authorization(), needs, &out); err != nil {
		return nil, err
	}
	if out.Asks == nil || len(out.Asks) != len(needs.Needs) {
		return nil, fmt.Errorf("HQ answered %d of %d service needs", len(out.Asks), len(needs.Needs))
	}
	wanted := map[string]bool{}
	for _, host := range needs.Needs {
		wanted[host] = true
	}
	ids := map[string]bool{}
	for _, ask := range out.Asks {
		if !wanted[ask.Hostname] || ask.ID == "" || ids[ask.ID] || (ask.Answer != "asked" && ask.Answer != ServiceCreate && ask.Answer != "not_now") {
			return nil, fmt.Errorf("invalid answer from HQ for service %q", ask.Hostname)
		}
		delete(wanted, ask.Hostname)
		ids[ask.ID] = true
	}
	return out.Asks, nil
}
