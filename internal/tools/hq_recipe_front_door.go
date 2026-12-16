package tools

import (
	"context"
	"fmt"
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
// whose group tiers run several public parts while main names none of them
// says the call (recipeFrontDoorSteer). HQ alone reads the file: what main
// names is HQ's answer in the Mate's state (hq.MateState.FrontDoor), never
// zcp's own reading of it.

// recipeFrontDoorTitle is the title of a front door proposal's change.
func recipeFrontDoorTitle(name string) string {
	return "Mate: " + name + " as the front door"
}

// recipeGroupTierPaths are the tiers a group environment is made from, the
// ones a front door names a part of: Stage, then Small Production.
func recipeGroupTierPaths() []string {
	return []string{hq.RecipeTierPaths[hq.RecipeTierStage], hq.RecipeTierPaths[hq.RecipeTierProduction]}
}

// recipeGroupParts are the runtimes the group tiers on main carry, by the
// name they give them, in tier then file order, each once, and of them the
// public ones, the parts a tier opens to the internet
// (`enableSubdomainAccess`); held is false when main carries neither tier.
func recipeGroupParts(ctx context.Context, scratch *hq.Scratch, main string) (runtimes, public []string, held bool, err error) {
	if main == "" {
		return nil, nil, false, nil
	}
	for _, path := range recipeGroupTierPaths() {
		body, found, err := scratch.File(ctx, main, path)
		if err != nil {
			return nil, nil, false, fmt.Errorf("could not read %q of the recipe repository %q (%w)", path, hq.RecipeRepo, err)
		}
		if !found {
			continue
		}
		held = true
		opened := tierPublicHosts(body)
		for _, part := range bundle.HeldRuntimes(body) {
			if !slices.Contains(runtimes, part.Hostname) {
				runtimes = append(runtimes, part.Hostname)
			}
			if opened[part.Hostname] && !slices.Contains(public, part.Hostname) {
				public = append(public, part.Hostname)
			}
		}
	}
	return runtimes, public, held, nil
}

// tierPublicHosts are the services a tier file opens to the internet, by
// hostname: those with `enableSubdomainAccess: true`. A file that does not
// parse opens none.
func tierPublicHosts(body string) map[string]bool {
	var doc struct {
		Services []struct {
			Hostname              string `yaml:"hostname"`
			EnableSubdomainAccess bool   `yaml:"enableSubdomainAccess"`
		} `yaml:"services"`
	}
	opened := map[string]bool{}
	if yaml.Unmarshal([]byte(body), &doc) != nil {
		return opened
	}
	for _, svc := range doc.Services {
		if svc.EnableSubdomainAccess {
			opened[strings.TrimSpace(svc.Hostname)] = true
		}
	}
	return opened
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

// recipeFrontDoorSteer is the pass's line while the group tiers on main open
// several parts to the internet and the application's front door, as HQ
// read it, is none of their runtimes (frontDoorSteerLine). A pass while
// another proposal of the Mate is open, its front door one among them, says
// no steer at all (groupRecipeProposals).
func recipeFrontDoorSteer(ctx context.Context, comp groupRecipeComposition) (string, error) {
	runtimes, public, _, err := recipeGroupParts(ctx, comp.scratch, comp.main)
	if err != nil || len(public) < 2 {
		return "", err
	}
	named, err := comp.state.FrontDoor()
	if err != nil {
		return "", err
	}
	return frontDoorSteerLine(runtimes, public, named), nil
}

// frontDoorSteerLine is what a pass says of the front door, given the
// runtimes the group tiers on main run, the public ones of them, and the
// hostname HQ read as the front door ("" for none): while several parts are
// public and named is none of the runtimes — no file, or one naming a part
// they no longer run — that the agent asks which part people open and names
// it with the call. One public part, a storefront beside a worker, needs
// none, and is told nothing.
func frontDoorSteerLine(runtimes, public []string, named string) string {
	if len(public) < 2 || slices.Contains(runtimes, named) {
		return ""
	}
	why := "the application names no front door"
	if named != "" {
		why = fmt.Sprintf("the application's front door on main of the recipe repository %q, %s, is no part its Stage or Small Production runs", hq.RecipeRepo, named)
	}
	return fmt.Sprintf("%s, so Mate names no address as the application's among its public parts (%s): ask the person which part people open, unless it is plain (the storefront, not its API), then call zerops_workflow action=\"group-recipe\" frontDoor=\"<hostname>\" — never guess",
		why, strings.Join(public, ", "))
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
	runtimes, _, held, err := recipeGroupParts(ctx, comp.scratch, comp.main)
	if err != nil {
		return frontDoorProposalFailed(err), nil, nil
	}
	named, err := comp.state.FrontDoor()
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
		func(ctx context.Context, scratch *hq.Scratch, main string, _ []string) (map[string]string, error) {
			held, found, err := scratch.File(ctx, main, hq.RecipeFrontDoorPath)
			if err != nil {
				return nil, fmt.Errorf("could not read %q of the recipe repository %q (%w)", hq.RecipeFrontDoorPath, hq.RecipeRepo, err)
			}
			if !found || named == "" {
				held = ""
			}
			return map[string]string{hq.RecipeFrontDoorPath: frontDoorFile(held, name)}, nil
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

// frontDoorFile is front-door.yaml naming name: held, the file HQ read a
// front door from, with its one top-level `hostname` line naming name and
// every other line as it is — a person's comment stays — or, where there is
// none to keep or it carries no such line, the file zcp writes
// (hq.RecipeFrontDoor).
func frontDoorFile(held, name string) string {
	lines := strings.SplitAfter(held, "\n")
	at := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "hostname:") {
			if at >= 0 {
				return hq.RecipeFrontDoor(name)
			}
			at = i
		}
	}
	if at < 0 {
		return hq.RecipeFrontDoor(name)
	}
	lines[at] = "hostname: " + name + "\n"
	return strings.Join(lines, "")
}

func frontDoorProposalFailed(err error) *mcp.CallToolResult {
	return convertError(causedError(err, platform.ErrAPIError,
		"The front door was not proposed: "+err.Error(),
		"Retry the call; the project is unaffected."), WithRecoveryStatus())
}
