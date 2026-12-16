package tools

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
)

// An application with a storefront and an API beside it answers at both, and
// nothing a reader sees says which one people open: a release's "Live at"
// named whichever part opened first. The part people open is the Mate's
// agent's to say — it knows which part is the storefront, or asks the person
// — and never zcp's to read off a name or a port. zcp writes the agent's word
// as front-door.yaml on main of the recipe repository (hq.RecipeFrontDoorPath),
// the file HQ reads and carries to every surface that names the application's
// address (mate-hq spec/structure.md, front door), through the recipe's own
// change machinery: one targeted proposal over main, which changes no
// environment, so Core lands it by itself. zcp writes none unasked; a pass
// whose group tiers run several parts while main names none of them says the
// call (recipeFrontDoorSteer).

// recipeFrontDoorTitle is the title of a front door proposal's change.
func recipeFrontDoorTitle(name string) string {
	return "Mate: " + name + " as the front door"
}

// frontDoorHostname is how HQ reads a front door's hostname: lowercase
// letters and digits, starting with a letter, at most 25.
var frontDoorHostname = regexp.MustCompile(`^[a-z][a-z0-9]{0,24}$`)

// recipeGroupTierPaths are the tiers a group environment is made from, the
// ones a front door names a part of: Stage, then Small Production.
func recipeGroupTierPaths() []string {
	return []string{hq.RecipeTierPaths[hq.RecipeTierStage], hq.RecipeTierPaths[hq.RecipeTierProduction]}
}

// recipeGroupRuntimes are the runtimes the group tiers on main carry, by the
// name they give them, in tier then file order, each once; held is false
// when main carries neither tier.
func recipeGroupRuntimes(ctx context.Context, scratch *hq.Scratch, main string) (runtimes []string, held bool, err error) {
	if main == "" {
		return nil, false, nil
	}
	for _, path := range recipeGroupTierPaths() {
		body, found, err := scratch.File(ctx, main, path)
		if err != nil {
			return nil, false, fmt.Errorf("could not read %q of the recipe repository %q (%w)", path, hq.RecipeRepo, err)
		}
		if !found {
			continue
		}
		held = true
		for _, part := range bundle.HeldRuntimes(body) {
			if !slices.Contains(runtimes, part.Hostname) {
				runtimes = append(runtimes, part.Hostname)
			}
		}
	}
	return runtimes, held, nil
}

// recipeFrontDoorOnMain is the hostname front-door.yaml on main names, as HQ
// reads it; "" when main holds no such file or one HQ would not read.
func recipeFrontDoorOnMain(ctx context.Context, scratch *hq.Scratch, main string) (string, error) {
	if main == "" {
		return "", nil
	}
	body, found, err := scratch.File(ctx, main, hq.RecipeFrontDoorPath)
	if err != nil {
		return "", fmt.Errorf("could not read %q of the recipe repository %q (%w)", hq.RecipeFrontDoorPath, hq.RecipeRepo, err)
	}
	if !found {
		return "", nil
	}
	return frontDoorNamed(body), nil
}

// frontDoorMax is the largest front door file HQ reads.
const frontDoorMax = 4096

// frontDoorNamed is the hostname a front door file names as HQ reads it: at
// most frontDoorMax bytes, a mapping whose `hostname` is a hostname; "" for
// anything else.
func frontDoorNamed(body string) string {
	if len(body) > frontDoorMax {
		return ""
	}
	var doc struct {
		Hostname any `yaml:"hostname"`
	}
	if yaml.Unmarshal([]byte(body), &doc) != nil {
		return ""
	}
	if name, _ := doc.Hostname.(string); frontDoorHostname.MatchString(name) {
		return name
	}
	return ""
}

// recipeFrontDoorName is the name the group tiers give host: the composer's
// name for its part in Stage, else in Small Production (a pair's stage
// `appstage` is `app` there), else host itself — when one of those is a
// runtime they carry; "" otherwise.
func recipeFrontDoorName(tierHosts map[string]map[string]string, runtimes []string, host string) string {
	for _, path := range recipeGroupTierPaths() {
		if name := tierHostname(tierHosts, path, host); slices.Contains(runtimes, name) {
			return name
		}
	}
	return ""
}

// recipeFrontDoorSteer is the pass's line while the group tiers on main run
// several parts and main names none of them as the front door
// (frontDoorSteerLine).
func recipeFrontDoorSteer(ctx context.Context, comp groupRecipeComposition) (string, error) {
	runtimes, _, err := recipeGroupRuntimes(ctx, comp.scratch, comp.main)
	if err != nil || len(runtimes) < 2 {
		return "", err
	}
	named, err := recipeFrontDoorOnMain(ctx, comp.scratch, comp.main)
	if err != nil {
		return "", err
	}
	return frontDoorSteerLine(runtimes, named), nil
}

// frontDoorSteerLine is what a pass says of the front door, given the
// runtimes the group tiers on main run and the hostname main's front door
// names ("" for none): while they run several parts and named is none of
// them — no file, or one naming a part they no longer run — that the agent
// asks which part people open and names it with the call. One part needs
// none, and is told nothing.
func frontDoorSteerLine(runtimes []string, named string) string {
	if len(runtimes) < 2 || slices.Contains(runtimes, named) {
		return ""
	}
	why := "the application names no front door"
	if named != "" {
		why = fmt.Sprintf("the application's front door on main of the recipe repository %q, %s, is no part its Stage or Small Production runs", hq.RecipeRepo, named)
	}
	return fmt.Sprintf("%s, so Mate names no address as the application's among its parts (%s): ask the person which part people open, unless it is plain (the storefront, not its API), then call zerops_workflow action=\"group-recipe\" frontDoor=\"<hostname>\" — never guess",
		why, strings.Join(runtimes, ", "))
}

// frontDoorVerdict is what a front door call does: write the file naming
// name, answer that main names it already, or refuse (refusal, and next).
type frontDoorVerdict struct {
	name          string
	already       bool
	refusal, next string
}

// decideFrontDoor is the call's verdict for host, given the composer's
// tier names (tierHosts), the runtimes the group tiers on main run, whether
// main carries either of them (held), and what main's front door names.
func decideFrontDoor(tierHosts map[string]map[string]string, runtimes []string, held bool, named, host string) frontDoorVerdict {
	if !held {
		return frontDoorVerdict{
			refusal: fmt.Sprintf("main of the recipe repository %q carries neither a Stage nor a Small Production tier, whose part a front door names.", hq.RecipeRepo),
			next:    "Call again once the group recipe's tiers landed on main (zerops_workflow action=\"group-recipe\" proposes them).",
		}
	}
	host = strings.TrimSpace(host)
	name := recipeFrontDoorName(tierHosts, runtimes, host)
	if name == "" {
		carried := "they run no runtime"
		if len(runtimes) > 0 {
			carried = "the runtimes they run: " + strings.Join(runtimes, ", ")
		}
		return frontDoorVerdict{
			refusal: fmt.Sprintf("the Stage and Small Production tiers on main of the recipe repository %q run no %s; %s.", hq.RecipeRepo, host, carried),
			next:    "Name the part people open by one of those hostnames, or by this Mate's stage of it.",
		}
	}
	return frontDoorVerdict{name: name, already: named == name}
}

// handleGroupRecipeFrontDoor is `zerops_workflow action="group-recipe"
// frontDoor=<host>`: the Mate's change in the recipe repository writing
// front-door.yaml over main, naming the part host is in the group tiers.
// Refused while main carries neither group tier, for a host they carry no
// runtime of, while another recipe change of the Mate is open, and once
// someone else wrote on its branch; a file already naming it proposes
// nothing.
func handleGroupRecipeFrontDoor(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	rt runtime.Info,
	stateDir, host string,
	schemas *schema.Cache,
) (*mcp.CallToolResult, any, error) {
	refuse := func(message, next string) *mcp.CallToolResult {
		return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
			"The front door was not proposed: "+message, next), WithRecoveryStatus())
	}
	comp, outcome, ok := composeGroupRecipe(ctx, client, httpClient, rt, stateDir, schemas)
	if !ok {
		reason := outcome.Blocked
		if reason == "" {
			reason = outcome.Line
		}
		return refuse(reason, "Retry once this Mate is linked to its HQ and a pair has its repository there."), nil, nil
	}
	defer comp.close()
	runtimes, held, err := recipeGroupRuntimes(ctx, comp.scratch, comp.main)
	if err != nil {
		return frontDoorProposalFailed(err), nil, nil
	}
	named, err := recipeFrontDoorOnMain(ctx, comp.scratch, comp.main)
	if err != nil {
		return frontDoorProposalFailed(err), nil, nil
	}
	verdict := decideFrontDoor(comp.tierHosts, runtimes, held, named, host)
	if verdict.refusal != "" {
		return refuse(verdict.refusal, verdict.next), nil, nil
	}
	name := verdict.name
	result := map[string]any{"groupRepo": hq.RecipeRepo, "frontDoor": name}
	if verdict.already {
		result["message"] = fmt.Sprintf("%s is already the application's front door on main of the recipe repository %q — nothing to propose.", name, hq.RecipeRepo)
		return jsonResult(result), nil, nil
	}
	written, err := writeRecipeChange(ctx, comp, openRecipeChange(comp.state), recipeFrontDoorTitle(name),
		"recipe: "+name+" as the front door, from "+comp.inputs.MateProjectName,
		func(context.Context, *hq.Scratch, string, []string) (map[string]string, error) {
			return map[string]string{hq.RecipeFrontDoorPath: hq.RecipeFrontDoor(name)}, nil
		})
	switch {
	case err != nil:
		return frontDoorProposalFailed(err), nil, nil
	case written.edited:
		return recipeEditedRefusal("The front door proposal", comp, written), nil, nil
	case written.other != nil:
		return refuse(fmt.Sprintf("this Mate's change #%d in the recipe repository %q (%q) is open, and this Mate keeps one recipe proposal open at a time.",
			written.other.number, hq.RecipeRepo, written.other.title),
			fmt.Sprintf("Retry once change #%d is merged or closed (%s).", written.other.number, comp.hqc.ChangeURL(comp.appID, written.other.number))), nil, nil
	}
	result["change"] = written.number
	result["changeUrl"] = comp.hqc.ChangeURL(comp.appID, written.number)
	result["branch"] = written.branch
	result["message"] = fmt.Sprintf("Proposed %s as the application's front door to the recipe repository %q as change #%d (%s): it writes only %s, which changes no environment, so HQ lands it on main by itself; from then on Mate names %s's address wherever it names the application's.",
		name, hq.RecipeRepo, written.number, result["changeUrl"], hq.RecipeFrontDoorPath, name)
	return jsonResult(result), nil, nil
}

func frontDoorProposalFailed(err error) *mcp.CallToolResult {
	return convertError(causedError(err, platform.ErrAPIError,
		"The front door was not proposed: "+err.Error(),
		"Retry the call; the project is unaffected."), WithRecoveryStatus())
}
