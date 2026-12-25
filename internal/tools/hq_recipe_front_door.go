package tools

import (
	"context"
	"errors"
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
	"github.com/zeropsio/zcp/internal/topology"
)

// An application with a storefront and an API beside it answers at both, and
// nothing a reader sees says which one people open: a release's "Live at"
// named whichever part opened first. The part people open is the Mate's
// agent's to say — it knows which part is the storefront, or a person asks
// it to from the application's Places and tells it which — and never zcp's to
// read off a name or a port. zcp writes the agent's word as front-door.yaml
// on main of the recipe repository (hq.RecipeFrontDoorPath), the file HQ
// reads and carries to every surface that names the application's address
// (mate-hq spec/structure.md, front door), through the recipe's own change
// machinery: one targeted proposal over main, which changes no environment,
// so Core lands it by itself. zcp writes none unasked; a pass whose group
// tiers open several parts while main names none of them tells the agent
// alone (recipeFrontDoorSteer), until a person turns it down. HQ alone reads
// the file: what main names is HQ's answer in the Mate's state
// (hq.MateState.FrontDoor), never zcp's own reading of it.
//
// A part is public as the group tiers open it (`enableSubdomainAccess`):
// zcp's key reaches the Mate's own project alone, never a Stage or a
// Production, so a part an environment opens by hand — a domain, a
// subdomain switched on there — is one zcp cannot see. Surfaces that read
// those places see it; there the person asks the Mate, whose call names
// a part the tiers open, or names it in front-door.yaml themselves.

// recipeFrontDoorTitled matches the titles of the Mate's front door
// proposals (recipeFrontDoorTitle).
func recipeFrontDoorTitled(title string) bool {
	return strings.HasPrefix(title, "Mate: ") && strings.HasSuffix(title, " as the front door")
}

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
		for _, part := range bundle.HeldRuntimes(body, topology.CanonicalRepoURL) {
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
// read it, is none of them (frontDoorSteerLine), unless a person turned the
// front door down (recipeFrontDoorDeclined). A pass while another proposal
// of the Mate is open, its front door one among them, says no steer at all
// (groupRecipeProposals).
func recipeFrontDoorSteer(ctx context.Context, comp groupRecipeComposition) (string, error) {
	runtimes, public, _, err := recipeGroupParts(ctx, comp.scratch, comp.main)
	if err != nil || len(public) < 2 {
		return "", err
	}
	named, err := comp.state.FrontDoor()
	if err != nil {
		return "", err
	}
	line := frontDoorSteerLine(runtimes, public, named)
	if line == "" || recipeFrontDoorDeclined(ctx, comp.scratch, comp.main, comp.state, named, public) {
		return "", nil
	}
	return line, nil
}

// recipeFrontDoorDeclined reports whether a person turned the front door
// down over the public parts the group tiers on main open now (public): HQ's
// state names the no (recipeFrontDoorNoAt), and the group tiers at the commit
// it was said over opened every part public now (frontDoorNoStands). A part
// made public since tells the agent again; any other recipe change — a
// worker added, a part made private, a tier edited — does not. Whatever git
// cannot tell leaves the no standing. scratch holds main of the recipe
// repository at main.
func recipeFrontDoorDeclined(ctx context.Context, scratch *hq.Scratch, main string, state recipeState, named string, public []string) bool {
	no := recipeFrontDoorNoAt(state, named)
	if !no.said {
		return false
	}
	if no.closed != nil {
		// The no was said over the closed change's head: recipeSuperseded
		// reads its branch into scratch when a merge came before it, and
		// it is read here otherwise.
		if len(no.earlier) > 0 {
			if recipeSuperseded(ctx, scratch, main, *no.closed, no.earlier) {
				return false
			}
		} else if _, found, err := scratch.Fetch(ctx, no.closed.Branch); err != nil || !found {
			return true
		}
	}
	if no.at == "" {
		return true
	}
	_, then, _, err := recipeGroupParts(ctx, scratch, no.at)
	if err != nil {
		return true
	}
	return frontDoorNoStands(public, then)
}

// frontDoorNo is a person's no over the front door as HQ's state names it.
type frontDoorNo struct {
	// said: the Mate's latest front door change was closed unmerged, or,
	// while HQ reads no front door on main, it reached main and was taken
	// away.
	said bool
	// at is the commit whose group tiers the no was said over: the closed
	// change's head, else the landing that carried it; "" when HQ names
	// none, and the no stands.
	at string
	// closed is the change closed unmerged, whose branch is read before at;
	// earlier are the merges before it, which may have superseded it
	// (recipeSuperseded): a duplicate an earlier merge superseded is no
	// decline.
	closed  *hq.MateChange
	earlier []hq.MateChange
}

// recipeFrontDoorNoAt reads the person's no over the front door from HQ's
// state alone, given the hostname HQ reads as the front door on main.
func recipeFrontDoorNoAt(state recipeState, named string) frontDoorNo {
	var latest *hq.MateChange
	for i := range state.changes {
		if c := &state.changes[i]; c.Title != nil && recipeFrontDoorTitled(*c.Title) && (latest == nil || c.Number > latest.Number) {
			latest = c
		}
	}
	switch {
	case latest == nil:
		return frontDoorNo{}
	case latest.State == hq.ChangeClosed && !latest.OnMain():
		no := frontDoorNo{said: true, closed: latest, earlier: recipeEarlierMerges(state, *latest)}
		if in, _ := latest.In(hq.RecipeRepo); in.Head != nil {
			no.at = *in.Head
		}
		return no
	case named != "" || !latest.OnMain():
		return frontDoorNo{}
	default:
		landing, _ := recipeFrontDoorLanding(state, *latest)
		return frontDoorNo{said: true, at: landing}
	}
}

// frontDoorNoStands reports whether a no said while the group tiers opened
// the parts then still holds over the parts public now: no part is public
// that was not then.
func frontDoorNoStands(public, then []string) bool {
	return !slices.ContainsFunc(public, func(part string) bool { return !slices.Contains(then, part) })
}

// recipeFrontDoorLanding is the commit the landing of front door change c,
// on main, left there — or the landing of the change that carried it; ok is
// false when HQ's state names none.
func recipeFrontDoorLanding(state recipeState, c hq.MateChange) (string, bool) {
	if carrier := c.CarriedBy(); carrier > 0 {
		i := slices.IndexFunc(state.changes, func(each hq.MateChange) bool { return each.Number == carrier })
		if i < 0 {
			return "", false
		}
		c = state.changes[i]
	}
	if in, _ := c.In(hq.RecipeRepo); in.MergedSha != nil {
		return *in.MergedSha, true
	}
	return "", false
}

// frontDoorSteerLine is what a pass tells the agent of the front door,
// given the runtimes the group tiers on main run, the public ones of them,
// and the hostname HQ read as the front door ("" for none): while several
// parts are public and named is none of them — no file, one naming a part
// they no longer run, or one they open to nobody — that it names the part
// people open with the call if it knows which, and otherwise leaves it,
// never asking the person unprompted. A person who wants it named asks from
// the application's Places, which writes their Mate's composer; then the
// agent asks them which part people open and names it. One public part, a
// storefront beside a worker, needs none, and is told nothing.
func frontDoorSteerLine(runtimes, public []string, named string) string {
	if len(public) < 2 || slices.Contains(public, named) {
		return ""
	}
	why := "none is named the front door"
	switch {
	case slices.Contains(runtimes, named):
		why = fmt.Sprintf("the front door on main of the recipe repository %q, %s, is a part its Stage and Small Production open to nobody", hq.RecipeRepo, named)
	case named != "":
		why = fmt.Sprintf("the front door on main of the recipe repository %q, %s, is no part its Stage or Small Production runs", hq.RecipeRepo, named)
	}
	return fmt.Sprintf("Several parts are public (%s) and %s. If you know which part people open, name it with zerops_workflow action=\"group-recipe\" frontDoor=\"<part>\"; otherwise leave it and never ask the person unprompted; when the person asks (from Places), ask them which part people open and name it",
		strings.Join(public, ", "), why)
}

// frontDoorVerdict is what a front door call does: write the file naming
// name, answer that main names it already, or refuse (refusal, and next).
type frontDoorVerdict struct {
	name          string
	already       bool
	refusal, next string
}

// decideFrontDoor is the call's verdict for host, given the composer's
// tier names (tierHosts), the runtimes the group tiers on main run and the
// public ones of them, whether main carries either tier (held), and what
// main's front door names.
func decideFrontDoor(tierHosts map[string]map[string]string, runtimes, public []string, held bool, named, host string) frontDoorVerdict {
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
	if !slices.Contains(public, name) {
		opened := "they open no part"
		if len(public) > 0 {
			opened = "they open " + strings.Join(public, ", ")
		}
		return frontDoorVerdict{
			refusal: fmt.Sprintf("the Stage and Small Production tiers on main of the recipe repository %q open %s to nobody (no `enableSubdomainAccess: true`), and a front door is a part people open; %s.", hq.RecipeRepo, name, opened),
			next:    "Name one of the parts they open. A part an environment opens by hand is one zcp cannot see: the person names it in " + hq.RecipeFrontDoorPath + " on main of the recipe repository.",
		}
	}
	return frontDoorVerdict{name: name, already: named == name}
}

// handleGroupRecipeFrontDoor is `zerops_workflow action="group-recipe"
// frontDoor=<host>`: the Mate's change in the recipe repository writing
// front-door.yaml over main, naming the part host is in the group tiers.
// Refused while main carries neither group tier, for a host they carry no
// runtime of or open to nobody, over a file writing its hostname over
// several lines, while another recipe change of the Mate is open, and once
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
	runtimes, public, held, err := recipeGroupParts(ctx, comp.scratch, comp.main)
	if err != nil {
		return frontDoorProposalFailed(err), nil, nil
	}
	named, err := comp.state.FrontDoor()
	if err != nil {
		return frontDoorProposalFailed(err), nil, nil
	}
	verdict := decideFrontDoor(comp.tierHosts, runtimes, public, held, named, host)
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
			file, err := frontDoorFile(held, name)
			if err != nil {
				return nil, err
			}
			return map[string]string{hq.RecipeFrontDoorPath: file}, nil
		})
	switch {
	case errors.Is(err, errFrontDoorSeveralLines):
		return refuse(fmt.Sprintf("%s on main of the recipe repository %q writes its hostname over several lines, and zcp rewrites only a one-line `hostname: <name>`.", hq.RecipeFrontDoorPath, hq.RecipeRepo),
			"Ask the person to write the hostname on one line there, or to name "+name+" in it themselves."), nil, nil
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

// errFrontDoorSeveralLines is a held front-door.yaml whose `hostname` runs
// over several lines (a block scalar, or a value on the lines below), which
// frontDoorFile never rewrites.
var errFrontDoorSeveralLines = errors.New("front-door.yaml writes its hostname over several lines")

// frontDoorFile is front-door.yaml naming name: held, the file HQ read a
// front door from, with its one top-level `hostname` line naming name and
// every other line as it is — a person's comment stays, on its own line or
// after the hostname — or, where there is none to keep or it carries no
// such line or two, the file zcp writes (hq.RecipeFrontDoor). A hostname
// written over several lines is errFrontDoorSeveralLines.
func frontDoorFile(held, name string) (string, error) {
	lines := strings.SplitAfter(held, "\n")
	at := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "hostname:") {
			if at >= 0 {
				return hq.RecipeFrontDoor(name), nil
			}
			at = i
		}
	}
	if at < 0 {
		return hq.RecipeFrontDoor(name), nil
	}
	value, comment := frontDoorValue(lines[at])
	next := ""
	if at+1 < len(lines) {
		next = lines[at+1]
	}
	if value == "" || strings.ContainsAny(value[:1], "|>") || strings.ContainsAny(value[:1], `"'`) && (len(value) < 2 || value[len(value)-1] != value[0]) ||
		strings.TrimLeft(next, " \t") != next && !strings.HasPrefix(strings.TrimSpace(next), "#") && strings.TrimSpace(next) != "" {
		return "", errFrontDoorSeveralLines
	}
	lines[at] = "hostname: " + name + comment + "\n"
	return strings.Join(lines, ""), nil
}

// frontDoorValue splits a `hostname:` line into its value, trimmed, and the
// comment after it with the blanks before it ("" for none).
func frontDoorValue(line string) (value, comment string) {
	rest := strings.TrimRight(strings.TrimPrefix(line, "hostname:"), "\r\n")
	for i := 0; i < len(rest); i++ {
		if rest[i] == '#' && (i == 0 || rest[i-1] == ' ' || rest[i-1] == '\t') {
			start := len(strings.TrimRight(rest[:i], " \t"))
			return strings.TrimSpace(rest[:i]), rest[start:]
		}
	}
	return strings.TrimSpace(rest), ""
}

func frontDoorProposalFailed(err error) *mcp.CallToolResult {
	return convertError(causedError(err, platform.ErrAPIError,
		"The front door was not proposed: "+err.Error(),
		"Retry the call; the project is unaffected."), WithRecoveryStatus())
}
