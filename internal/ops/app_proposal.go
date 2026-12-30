package ops

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/held"
	"github.com/zeropsio/zcp/internal/platform"
)

// The kinds of environment HQ lets a Mate propose a change in.
const (
	AppEnvironmentStage      = "stage"
	AppEnvironmentProduction = "production"
)

// AppEnvironment is one of the Mate's application's environments as HQ
// observes it: its project, its name and its kind.
type AppEnvironment struct {
	ProjectID string
	Name      string
	Kind      string
}

// AppEnvironments is the application's environments as HQ lists them;
// Truncated is HQ's own word that the list was cut short.
type AppEnvironments struct {
	List      []AppEnvironment
	Truncated bool
}

// AppSource is what a Mate reads of its application to check a proposal:
// HQ's observation of the environments, and of one environment's services.
type AppSource interface {
	Environments(ctx context.Context) (AppEnvironments, error)
	Services(ctx context.Context, projectID string) ([]platform.ServiceStack, error)
	// ValuesHeld is HQ's answer on each of names in one environment, never a
	// value. An error is a place nobody could read: nothing is known of it.
	ValuesHeld(ctx context.Context, projectID string, names []held.Name) (held.Answers, error)
}

// ProposeAppAction validates a change to the Mate's application's stage or
// production against what HQ observes there and returns it as a proposal of
// the Chief's shape (docs/spec-mate.md §2.11). It runs nothing: the person
// approves it on a card and their client makes the change with their own
// token. Only the target environment's services are read.
func ProposeAppAction(ctx context.Context, src AppSource, newID func() string, in OrgActionInput) (*OrgProposalResult, error) {
	switch in.Kind {
	case ProposalServiceRestart, ProposalServiceStart, ProposalServiceStop, ProposalEnvSet:
	default:
		return nil, invalid(fmt.Sprintf("%q is not something a Mate can propose", in.Kind),
			"Propose service.restart, service.start, service.stop or env.set")
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return nil, invalid("a proposal needs a reason", "Say in one sentence why, for the person deciding")
	}
	env, err := appEnvironment(ctx, src, in.Project)
	if err != nil {
		return nil, err
	}
	services, err := src.Services(ctx, env.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("read the services of %s: %w", env.Name, err)
	}
	p := &orgProject{Project: platform.Project{ID: env.ProjectID, Name: env.Name}, Services: services}
	service := func(ref string) (*platform.ServiceStack, error) { return appService(p, ref) }

	var (
		s       *platform.ServiceStack
		summary string
		params  any = struct{}{}
	)
	if in.Kind == ProposalEnvSet {
		var env OrgEnvSetParams
		if summary, s, env, err = envProposal(p, in, service); err != nil {
			return nil, err
		}
		// A running process reads a changed value only after a restart: the card restarts its readers.
		owner := ""
		if s != nil {
			owner = s.Name
		}
		if env.Restart, env.NotRunning, err = readerRestarts(p, owner, in.Restart); err != nil {
			return nil, err
		}
		params = env
	} else {
		if s, err = service(in.Service); err != nil {
			return nil, err
		}
		if summary, err = serviceProposal(in.Kind, p, s); err != nil {
			return nil, err
		}
	}
	return proposalResult(newID, in.Kind, reason, p, s, summary, params)
}

// appEnvironment is the application's stage or production that ref names:
// its project id, else the one environment whose name, kind or title it is.
// Several are refused with their list; none is "not listed", unless HQ's list
// was cut short, when the environment may exist beyond it.
func appEnvironment(ctx context.Context, src AppSource, ref string) (AppEnvironment, error) {
	const listed = "zerops_observe action=environments lists your application's stage and production"
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return AppEnvironment{}, platform.NewPlatformError(platform.ErrInvalidParameter, "project is required", "Pass an environment's projectId or name; "+listed)
	}
	envs, err := src.Environments(ctx)
	if err != nil {
		return AppEnvironment{}, fmt.Errorf("read your application's environments: %w", err)
	}
	var named []AppEnvironment
	for _, env := range envs.List {
		if env.Kind != AppEnvironmentStage && env.Kind != AppEnvironmentProduction {
			continue
		}
		title := appEnvironmentTitle(env)
		if env.ProjectID == ref {
			env.Name = title
			return env, nil
		}
		if strings.EqualFold(env.Name, ref) || strings.EqualFold(env.Kind, ref) || strings.EqualFold(title, ref) {
			named = append(named, env)
		}
	}
	switch {
	case len(named) == 1:
		env := named[0]
		env.Name = appEnvironmentTitle(env)
		return env, nil
	case len(named) > 1:
		each := make([]string, 0, len(named))
		for _, env := range named {
			each = append(each, fmt.Sprintf("%s %q (projectId %s)", env.Kind, appEnvironmentTitle(env), env.ProjectID))
		}
		return AppEnvironment{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("%q names %d of your application's environments: %s", ref, len(named), strings.Join(each, ", ")),
			"Pass the projectId of the one you mean, or ask the person which")
	case envs.Truncated:
		return AppEnvironment{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("%q is not among the environments HQ listed, and its list was cut short", ref),
			"It may lie beyond HQ's list: pass the environment's projectId, or ask the person")
	case strings.EqualFold(ref, AppEnvironmentStage) || strings.EqualFold(ref, AppEnvironmentProduction):
		return AppEnvironment{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("Your application has no %s listed", strings.ToLower(ref)), listed)
	}
	return AppEnvironment{}, platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("%q is not your application's stage or production", ref), listed)
}

// hqStageName is a stage name HQ made from the application's slug and the tier.
var hqStageName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*-stage$`)

// appEnvironmentTitle names an environment as Mate's menu does, so a card
// reads like the place the person sees: "Production"; a stage by its own name
// with its first letter capitalised, or "Stage" where HQ made the name.
// OnlyAppEnvironment is the one stage or production an observation without a
// projectId reads: the application's only one, else a refusal naming each.
func OnlyAppEnvironment(envs AppEnvironments, action string) (AppEnvironment, error) {
	var listed []AppEnvironment
	for _, env := range envs.List {
		if env.Kind == AppEnvironmentStage || env.Kind == AppEnvironmentProduction {
			listed = append(listed, env)
		}
	}
	switch {
	case len(listed) == 1 && !envs.Truncated:
		env := listed[0]
		env.Name = appEnvironmentTitle(env)
		return env, nil
	case len(listed) == 0 && !envs.Truncated:
		return AppEnvironment{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("Your application has no stage or production listed, so action=%s has nothing to read", action),
			"A stage or production appears in zerops_observe action=environments once the person adds one in Mate")
	}
	// Each by its own name: two stages HQ named both read as "Stage" titled.
	each := make([]string, 0, len(listed))
	for _, env := range listed {
		name := strings.TrimSpace(env.Name)
		if name == "" {
			name = appEnvironmentTitle(env)
		}
		each = append(each, fmt.Sprintf("%s %q (projectId %s)", env.Kind, name, env.ProjectID))
	}
	more := ""
	if envs.Truncated {
		more = ", and HQ's list was cut short"
	}
	return AppEnvironment{}, platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("action=%s needs a projectId: your application has %d environments: %s%s", action, len(listed), strings.Join(each, ", "), more),
		"Pass the projectId of the one you mean, or ask the person which")
}

func appEnvironmentTitle(env AppEnvironment) string {
	if env.Kind == AppEnvironmentProduction {
		return "Production"
	}
	own := strings.TrimSpace(env.Name)
	if own == "" || hqStageName.MatchString(own) {
		return "Stage"
	}
	r, size := utf8.DecodeRuneInString(own)
	return string(unicode.ToUpper(r)) + own[size:]
}

// appService is one of the environment's services by hostname or id. HQ's
// observation leaves the platform's own services out.
func appService(p *orgProject, ref string) (*platform.ServiceStack, error) {
	listed := fmt.Sprintf("zerops_observe action=status projectId=%q lists its services", p.ID)
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, platform.NewPlatformError(platform.ErrServiceRequired, "service is required", "Pass the service's hostname; "+listed)
	}
	for i := range p.Services {
		if s := &p.Services[i]; s.Name == ref || s.ID == ref {
			return s, nil
		}
	}
	return nil, platform.NewPlatformError(platform.ErrServiceNotFound, fmt.Sprintf("%s has no service %q", p.Name, ref), listed)
}

// ProposalServiceCreate creates services the application's production lacks
// (docs/spec-mate.md §2.11): the person's to do, with their own access.
const ProposalServiceCreate = "service.create"

// CreateServiceNote follows a service.create proposal's note.
const CreateServiceNote = " Read zerops_observe action=status for production before you say a service is there or propose the release."

// ProductionTier is the production tier of the application's recipe as HQ
// holds it on main: whether main has it, its import YAML and the head of the
// recipe it was read at.
type ProductionTier struct {
	Present    bool
	ImportYAML string
	Head       string
}

// RecipeSource is what a Mate reads of its application's recipe to check a
// creation: the production tier on main.
type RecipeSource interface {
	ProductionTier(ctx context.Context) (ProductionTier, error)
}

// CreateServiceInput is what a creation names: the hostnames and why.
type CreateServiceInput struct {
	Services []string
	Reason   string
}

// ServiceCreateParams are service.create's params: hostnames only — the
// card reads the import from HQ's own plan — and the recipe head the
// production tier declared them at.
type ServiceCreateParams struct {
	Services   []string `json:"services"`
	RecipeHead string   `json:"recipeHead"`
}

// proposalReason is a proposal's why: one line the card shows whole.
func proposalReason(text string) (string, error) {
	reason := strings.TrimSpace(text)
	if reason == "" {
		return "", invalid("a proposal needs a reason", "Say in one sentence why, for the person deciding")
	}
	if err := validateRequestLine("reason", reason, RequestWhyMax, "reason: one line the card shows whole."); err != nil {
		return "", err
	}
	return reason, nil
}

// ProposeCreateService checks that each named service is declared by the
// production tier of the recipe on main and missing in production as HQ
// observes it, and returns the creation as a service.create proposal. It
// creates nothing: the person creates them on the card with their own
// access. What the tier does not declare is refused before anything is
// observed.
func ProposeCreateService(ctx context.Context, app AppSource, recipe RecipeSource, newID func() string, in CreateServiceInput) (*OrgProposalResult, error) {
	reason, err := proposalReason(in.Reason)
	if err != nil {
		return nil, err
	}
	var hostnames []string
	seen := map[string]bool{}
	for _, name := range in.Services {
		if name = strings.TrimSpace(name); name != "" && !seen[name] {
			seen[name] = true
			hostnames = append(hostnames, name)
		}
	}
	if len(hostnames) == 0 {
		return nil, invalid("services is required", "Name the hostnames the production tier declares and production lacks")
	}

	tier, err := recipe.ProductionTier(ctx)
	if err != nil {
		return nil, err
	}
	if !tier.Present {
		return nil, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"The recipe has no production tier on main, so nothing is declared for production",
			"A service is created in production once the recipe's production tier declares it on main.")
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(tier.ImportYAML), &doc); err != nil {
		return nil, platform.NewPlatformError(platform.ErrInvalidImportYml,
			fmt.Sprintf("The recipe's production tier on main does not read as an import: %v", err), "")
	}
	declared := map[string]bool{}
	for _, hostname := range extractHostnames(doc) {
		declared[hostname] = true
	}
	var problems []string
	for _, hostname := range hostnames {
		if !declared[hostname] {
			problems = append(problems, hostname+" is not declared for production")
		}
	}
	if len(problems) > 0 {
		return nil, invalid(strings.Join(problems, "; "),
			"The production tier on main declares "+domainList(extractHostnames(doc))+": a service is created there once the tier declares it.")
	}

	env, err := appProduction(ctx, app)
	if err != nil {
		return nil, err
	}
	services, err := app.Services(ctx, env.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("read the services of %s: %w", env.Name, err)
	}
	present := map[string]bool{}
	for _, s := range services {
		present[s.Name] = true
	}
	for _, hostname := range hostnames {
		if present[hostname] {
			problems = append(problems, hostname+" is already in production")
		}
	}
	if len(problems) > 0 {
		return nil, invalid(strings.Join(problems, "; "),
			fmt.Sprintf("Propose only what production lacks; zerops_observe action=status projectId=%q lists its services.", env.ProjectID))
	}
	p := &orgProject{Project: platform.Project{ID: env.ProjectID, Name: env.Name}}
	result, err := proposalResult(newID, ProposalServiceCreate, reason, p, nil,
		fmt.Sprintf("Create %s in %s", domainList(hostnames), env.Name),
		ServiceCreateParams{Services: hostnames, RecipeHead: tier.Head})
	if result != nil {
		result.Note += CreateServiceNote
	}
	return result, err
}

// appProduction is the application's production as HQ observes it.
func appProduction(ctx context.Context, src AppSource) (AppEnvironment, error) {
	envs, err := src.Environments(ctx)
	if err != nil {
		return AppEnvironment{}, fmt.Errorf("read your application's environments: %w", err)
	}
	for _, env := range envs.List {
		if env.Kind == AppEnvironmentProduction {
			env.Name = appEnvironmentTitle(env)
			return env, nil
		}
	}
	if envs.Truncated {
		return AppEnvironment{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"HQ's list of your application's environments was cut short before any production, so nothing was proposed", "Ask the person whether the application has a production; HQ listed only part of its environments.")
	}
	return AppEnvironment{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		"Your application has no production yet, so there is nothing to create a service in",
		"Production is made when the person puts the application live, with every service its tier declares.")
}

// ProposalReleaseOffer asks the person to release what waits
// (docs/spec-mate.md §2.11): theirs to do, with their own access.
const ProposalReleaseOffer = "release.offer"

// ReleaseNote follows a release.offer proposal's note: how a release ended
// is read, and a creation that failed is asked for again, never deployed past.
const ReleaseNote = " After the person releases, read zerops_observe action=deployments for how it ended before you say it is live: a job that did not go out carries reason and evidence.processes[].error. If a service could not be created, say so in plain words, name the service and propose creating it again with zerops_propose_create_service; never tell the person to run the deploy again."

// ReleaseSetupNote follows a release.offer proposal's note with the parts
// production's setup, the production tier of the recipe repository on main,
// builds from a repository: a release creates each one production lacks and
// never a part the setup does not list, so the agent says only those go out.
// A tier that is absent or does not read as an import adds nothing.
func ReleaseSetupNote(tier ProductionTier) string {
	if !tier.Present {
		return ""
	}
	var doc struct {
		Services []struct {
			Hostname     string `yaml:"hostname"`
			BuildFromGit string `yaml:"buildFromGit"`
		} `yaml:"services"`
	}
	if yaml.Unmarshal([]byte(tier.ImportYAML), &doc) != nil {
		return ""
	}
	var parts []string
	for _, svc := range doc.Services {
		if strings.TrimSpace(svc.BuildFromGit) != "" && strings.TrimSpace(svc.Hostname) != "" {
			parts = append(parts, strings.TrimSpace(svc.Hostname))
		}
	}
	never := " A release never creates a part production's setup does not list: never tell the person it will. A part production lacks goes into that setup first, as a change of the recipe repository the person merges."
	if len(parts) == 0 {
		return " Production's setup (the production tier of the recipe repository) builds no part from a repository, so this release creates none." + never
	}
	return " Production's setup (the production tier of the recipe repository) builds " + domainList(parts) + ": this release creates each of them production lacks." + never
}

// ReleaseOfferParams are release.offer's params, as HQ gave them: the head
// that pins what waits and the version HQ suggests.
type ReleaseOfferParams struct {
	Head       string `json:"head"`
	Suggestion string `json:"suggestion"`
}

// FirstRelease is how an application without a production gets one: no
// release waits there, and HQ refuses the first one while main holds no code,
// or not the project's setup. Every answer about that first time says it in
// these words, the app's own ("put it live"): what it takes, who does it,
// where, what it costs and that it starts with none of the application's
// content.
const FirstRelease = "putting it live makes one, out of what main already holds; it merges nothing itself, so the work and the project's setup have to be on main first. A person puts it live on the project's card in Mate, one who works on this project, whose Zerops role allows creating projects and who may merge where the application limits who does: production is a new Zerops project, paid for from then on, whose databases and file storage start empty. When the application has content, say so before they put it live and offer to bring it along (zerops_knowledge uri=\"zerops://playbooks/mate-application\", A release)"

// OutsideRelease is what the agent does about a release where production runs outside Mate.
const OutsideRelease = "Tell the person that what is merged gets there the way they deploy it themselves, and promise neither when nor that it did."

// ReleaseGap is why HQ names no release offer.
type ReleaseGap int

const (
	ReleaseNothingWaits ReleaseGap = iota
	ReleaseNoProduction
	ReleaseOutside
)

// ProposeRelease returns the release that waits (offer, as HQ's Mate state
// names it; nil when HQ names none) as a release.offer proposal from the
// Mate's own project. It releases nothing: the person reviews what goes out
// and releases with their own access. Without an offer the refusal says why
// by gap: nothing waits, how a first production is put live, or that
// production runs outside Mate.
func ProposeRelease(projectID, projectName string, newID func() string, offer *ReleaseOfferParams, gap ReleaseGap, reason string) (*OrgProposalResult, error) {
	reason, err := proposalReason(reason)
	if err != nil {
		return nil, err
	}
	if offer == nil || strings.TrimSpace(offer.Head) == "" {
		switch gap {
		case ReleaseNoProduction:
			return nil, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				"No production yet",
				"This application has no production, so no release is offered and nothing was proposed: "+FirstRelease+". Tell the person that.")
		case ReleaseOutside:
			return nil, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				"Production runs outside Mate",
				"Mate releases nothing to this application's production, so nothing was proposed. "+OutsideRelease)
		case ReleaseNothingWaits:
		}
		return nil, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"Nothing waits for release",
			"A release carries what is merged to main and not yet released; nothing was proposed.")
	}
	summary := "Release to production"
	if version := strings.TrimSpace(offer.Suggestion); version != "" {
		summary = fmt.Sprintf("Release %s to production", version)
	}
	p := &orgProject{Project: platform.Project{ID: projectID, Name: projectName}}
	result, err := proposalResult(newID, ProposalReleaseOffer, reason, p, nil, summary, *offer)
	if result != nil {
		result.Note += ReleaseNote
	}
	return result, err
}
