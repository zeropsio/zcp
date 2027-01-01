package ops

import (
	"context"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/held"
	"github.com/zeropsio/zcp/internal/platform"
)

// SecretAskInput is what a Mate asks the person to give in its application's
// stage or production: where the secret goes (Project names the environment,
// Scope project or service, Service the service's own), its Key, why, and
// the services that read it — never the value.
type SecretAskInput struct {
	Project string
	Scope   string
	Service string
	Key     string
	Value   string
	Reason  string
	Restart []string
	// Generate is a preprocessor expression the person's browser expands
	// into a random value at their press (SecretGenerate's allow-list).
	Generate string
	// StateDir keeps the asks and their declines; "" keeps none.
	StateDir string
	// Again asks for one that the person declined.
	Again bool
}

// SecretAskEnvironment is the stage or production a secret goes to, named
// as Mate's menu names it.
type SecretAskEnvironment struct {
	Kind      string `json:"kind"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
}

// SecretAskService is a service the person's card restarts once a secret is
// saved or a plain value set: a running process reads a changed value only
// after a restart.
type SecretAskService struct {
	ServiceID string `json:"serviceId"`
	Hostname  string `json:"hostname"`
}

// SecretAsk is the ask Mate's engine opens on the call (docs/spec-mate.md
// §5.8): env request's `requested` shape plus the environment and what
// restarts. It never carries a value: the person types or generates it on the
// card, which writes it hidden with their own access.
type SecretAsk struct {
	Key             string               `json:"key"`
	Label           string               `json:"label"`
	Why             string               `json:"why"`
	Scope           EnvRequestScope      `json:"scope"`
	ServiceHostname string               `json:"serviceHostname,omitempty"`
	Sensitive       bool                 `json:"sensitive"`
	Environment     SecretAskEnvironment `json:"environment"`
	Restart         []SecretAskService   `json:"restart,omitempty"`
	// NotRunning are the named services that run nothing now (stopped, or
	// waiting for their first deploy): nothing restarts them, and their next
	// start or release reads the value.
	NotRunning []string `json:"notRunning,omitempty"`
	// Generate is the random value the card makes in the person's browser
	// when they press, as a preprocessor expression in its canonical form;
	// absent, the person types or pastes the value.
	Generate string `json:"generate,omitempty"`
}

// SecretAskResult is zerops_propose_env's answer for a secret, one of: only
// Requested opens a card, where a person is the one who gives the value.
type SecretAskResult struct {
	Requested *SecretAsk `json:"requested,omitempty"`
	// AlreadySet is one the environment holds, or that stays empty there.
	AlreadySet *SecretAsk `json:"alreadySet,omitempty"`
	// Brought is one HQ writes there itself from main's recipe.
	Brought *SecretAsk `json:"brought,omitempty"`
	// Unread is one whose place could not be read, for Unanswered.
	Unread     *SecretAsk `json:"unread,omitempty"`
	Unanswered error      `json:"-"`
	// LeftEmpty is true where what AlreadySet names stands empty on purpose:
	// Mate's chat then says that, not that it is set.
	LeftEmpty bool `json:"leftEmpty,omitempty"`
	// Declined (RFC 3339) is when the person declined this ask.
	// The decline ends when the environment holds the value or the agent asks with Again.
	Declined string `json:"declined,omitempty"`
	// Withdrawn is the ask the person refused in the chat, whose card closes.
	Withdrawn   *WithdrawnAsk `json:"withdrawn,omitempty"`
	NextActions string        `json:"nextActions"`
}

func secretAskEnvironment(ctx context.Context, src AppSource, in SecretAskInput) (AppEnvironment, error) {
	scope, hostname := strings.TrimSpace(in.Scope), strings.TrimSpace(in.Service)
	switch {
	case scope == OrgScopeService && hostname == "":
		return AppEnvironment{}, invalid("a service's own secret needs the service", "Pass service, or scope project")
	case scope == OrgScopeProject && hostname != "":
		return AppEnvironment{}, invalid("scope project names no service", "Drop service, or scope service")
	case scope != OrgScopeService && scope != OrgScopeProject:
		return AppEnvironment{}, invalid(fmt.Sprintf("unknown scope %q", scope), "scope is project or service")
	}
	env, err := appEnvironment(ctx, src, in.Project)
	if err != nil {
		return AppEnvironment{}, err
	}
	if !IsEnvironmentID(env.ProjectID) {
		return AppEnvironment{}, fmt.Errorf("HQ returned no valid project id for %s", env.Name)
	}
	return env, nil
}

// WithdrawSecretAsk closes the card even if zcp cannot keep the decline.
func WithdrawSecretAsk(ctx context.Context, src AppSource, in SecretAskInput) (*SecretAskResult, error) {
	// A new ask can open while HQ lists the environments.
	refusedAt := time.Now()
	req, err := WithdrawEnvRequest(in.Service, strings.TrimSpace(in.Scope) == OrgScopeProject, in.Key)
	if err != nil {
		return nil, err
	}
	env, err := secretAskEnvironment(ctx, src, in)
	if err != nil {
		return nil, err
	}
	next := fmt.Sprintf("The request for %s in %s is closed. No message follows. Go on without it. ", req.Key, env.Name)
	if in.StateDir != "" {
		req.Environment = env.ProjectID
		if _, err := DeclineVaultAsk(in.StateDir, req, refusedAt); err != nil {
			next += "The decline could not be recorded, so a later request may ask for it again. "
		}
	}
	return &SecretAskResult{
		Withdrawn: &WithdrawnAsk{
			Key: req.Key, Scope: req.Scope, ServiceHostname: req.ServiceHostname,
			Environment: &SecretAskEnvironment{Kind: env.Kind, ProjectID: env.ProjectID, Name: env.Name},
		},
		NextActions: next + "If they later want to give it, ask with again=true.",
	}, nil
}

// ProposeSecretAsk retires a decline once the environment holds the value.
// Only the person's card can save it and restart the services that read it.
func ProposeSecretAsk(ctx context.Context, src AppSource, in SecretAskInput) (*SecretAskResult, error) {
	if in.Value != "" {
		return nil, invalid("a secret is never in the call",
			"Drop value: the person types or generates it on the card, and you never see it.")
	}
	key := strings.TrimSpace(in.Key)
	if !envKeyPattern.MatchString(key) {
		return nil, invalid("key is not a variable name",
			"Pass the variable's name only: letters, digits and `_`, never KEY=value.")
	}
	if err := validateRequestKey(key); err != nil {
		return nil, err
	}
	reason, err := proposalReason(in.Reason)
	if err != nil {
		return nil, err
	}
	if looksLikeValue(reason, key) {
		return nil, invalid("the reason holds what looks like a value",
			"An ask carries the name and why, never a value: the person gives it on the card.")
	}
	generate, err := SecretGenerate(in.Generate)
	if err != nil {
		return nil, err
	}
	env, err := secretAskEnvironment(ctx, src, in)
	if err != nil {
		return nil, err
	}
	hostname := strings.TrimSpace(in.Service)
	name := held.Name{Service: hostname, Key: key}
	readAt := time.Now()
	answers, unanswered := src.ValuesHeld(ctx, env.ProjectID, []held.Name{name})
	there := answers[name]
	ask := SecretAsk{
		Key:         key,
		Label:       LabelOfKey(key),
		Why:         reason,
		Scope:       EnvRequestScopeShared,
		Sensitive:   true,
		Environment: SecretAskEnvironment{Kind: env.Kind, ProjectID: env.ProjectID, Name: env.Name},
		Generate:    generate,
	}
	if hostname != "" {
		ask.Scope, ask.ServiceHostname = EnvRequestScopeService, hostname
	}
	if !there.Known() {
		return &SecretAskResult{Unread: &ask, Unanswered: unanswered, NextActions: secretUnreadWords(ask)}, nil
	}
	if there.Held() {
		EndDeclineOfHeld(in.StateDir, ask.vaultRequest(), readAt)
	}
	p := &orgProject{Project: platform.Project{ID: env.ProjectID, Name: env.Name}}
	if len(secretAskRestarts(hostname, in.Restart)) > 0 {
		if p.Services, err = src.Services(ctx, env.ProjectID); err != nil {
			return nil, fmt.Errorf("read the services of %s: %w", env.Name, err)
		}
	}
	restart, notRunning, err := readerRestarts(p, hostname, in.Restart)
	if err != nil {
		return nil, err
	}
	if len(restart) > 0 {
		ask.Restart = restart
	}
	ask.NotRunning = notRunning
	switch {
	case there.AsksPerson():
		if at := claimSecretAsk(in.StateDir, ask, in.Again); !at.IsZero() {
			declined := at.UTC().Format(time.RFC3339)
			return &SecretAskResult{Declined: declined, NextActions: secretDeclinedWords(ask, declined)}, nil
		}
		return &SecretAskResult{Requested: &ask, NextActions: secretAskWords(ask)}, nil
	case there.RecipeBrings():
		return &SecretAskResult{Brought: &ask, NextActions: secretBroughtWords(ask)}, nil
	case there.Lacks():
		return nil, invalid(fmt.Sprintf("%s is a name Zerops or Mate keeps for itself, so no person can give it a value in %s", key, env.Name),
			"Have the code read another name, and ask for that one.")
	}
	return &SecretAskResult{AlreadySet: &ask, LeftEmpty: there.LeftEmpty(), NextActions: secretHeldWords(ask, there)}, nil
}

func (ask SecretAsk) vaultRequest() *EnvRequestResult {
	return &EnvRequestResult{Key: ask.Key, Label: ask.Label, Scope: ask.Scope, ServiceHostname: ask.ServiceHostname, Environment: ask.Environment.ProjectID}
}

// Mate reuses an open card in the same conversation, so its original time must still count.
// Replace a decline in one write. A late reply can recreate a missing record.
func claimSecretAsk(stateDir string, ask SecretAsk, again bool) (declinedAt time.Time) {
	if stateDir == "" {
		return time.Time{}
	}
	req := ask.vaultRequest()
	unlock, lockErr := lockVaultAsks(stateDir)
	if lockErr == nil {
		defer unlock()
	}
	recorded, found, err := readVaultAsk(stateDir, req, false)
	if err != nil {
		return time.Time{}
	}
	found = found && recorded.AnsweredAt.IsZero()
	if found && (!again || recorded.DeclinedAt.IsZero()) {
		return recorded.DeclinedAt
	}
	if lockErr == nil {
		_ = rewriteVaultAsk(stateDir, req, NewVaultAsk(req, time.Now()))
	}
	return time.Time{}
}

// EndDeclineOfHeld ends the decline of req, whose value a read begun at readAt
// saw held: gone again, it is asked for. A decline told since stands.
func EndDeclineOfHeld(stateDir string, req *EnvRequestResult, readAt time.Time) {
	if stateDir == "" {
		return
	}
	recorded, found, err := readVaultAsk(stateDir, req, false)
	if err == nil && found && recorded.AnsweredAt.IsZero() &&
		!recorded.DeclinedAt.IsZero() && !recorded.DeclinedAt.After(readAt) {
		MarkVaultAskAnswered(stateDir, req, recorded)
	}
}

func serviceAskRequest(projectID, service, key string) *EnvRequestResult {
	return &EnvRequestResult{Environment: projectID, Scope: EnvRequestScopeService, ServiceHostname: service, Key: key}
}

// EndServiceDeclineOfHeld is EndDeclineOfHeld for key on service of another
// environment.
func EndServiceDeclineOfHeld(stateDir, projectID, service, key string, readAt time.Time) {
	if projectID != "" && service != "" {
		EndDeclineOfHeld(stateDir, serviceAskRequest(projectID, service, key), readAt)
	}
}

func ServiceAskDeclined(stateDir, projectID, service, key string) bool {
	if stateDir == "" || projectID == "" || service == "" {
		return false
	}
	ask, found, _ := readVaultAsk(stateDir, serviceAskRequest(projectID, service, key), false)
	return found && ask.AnsweredAt.IsZero() && !ask.DeclinedAt.IsZero()
}

func secretDeclinedWords(ask SecretAsk, at string) string {
	return fmt.Sprintf("The person declined %s for %s at %s, so nothing was asked. Go on without it. "+
		"If the app cannot run without it, or they now want to give a value, ask with again=true and say in the reason what fails.", ask.Key, ask.Environment.Name, at)
}

// secretUnreadWords: nobody was asked, since whether the value is there is not
// known.
func secretUnreadWords(ask SecretAsk) string {
	return fmt.Sprintf("%s, so nobody was asked for %s: whether it holds a value is not known. Never tell the person that it is missing; ask again once it can be read.",
		held.Unread(ask.Environment.Name), ask.Key)
}

// secretBroughtWords: nobody was asked, since HQ writes the value itself.
func secretBroughtWords(ask SecretAsk) string {
	when := "the next Update of that Stage"
	if ask.Environment.Kind == AppEnvironmentProduction {
		when = "the next release"
	}
	return fmt.Sprintf("%s has no %s yet, and nobody was asked: main's recipe gives it one, which Mate writes there with %s. Tell the person that where the code waits for it.",
		ask.Environment.Name, ask.Key, when)
}

// secretHeldWords: nothing was asked, since the environment holds the key,
// among its Shared variables too, or it stays empty there on purpose.
func secretHeldWords(ask SecretAsk, there held.Answer) string {
	if there.LeftEmptyByRecipe() {
		return fmt.Sprintf("Main's recipe leaves %s empty in %s on purpose, so nobody was asked: it has no value there. Make the code work without one; "+
			"where it cannot, take the empty value out of the recipe with a change, and ask again after its merge.", ask.Key, ask.Environment.Name)
	}
	if there.LeftEmpty() {
		give := fmt.Sprintf("they give it a value themselves in %s's variables in Zerops", ask.Environment.Name)
		if there.Shared() && ask.Scope == EnvRequestScopeService {
			give = fmt.Sprintf("they add %s on the service %s itself in Zerops and leave the Shared one, which other services may read", ask.Key, ask.ServiceHostname)
		}
		return fmt.Sprintf("A person left %s empty in %s on purpose, so nobody was asked: it has no value there. Make the code work without one; "+
			"where it cannot, tell the person why, and that %s.", ask.Key, ask.Environment.Name, give)
	}
	declared, wrong := "", fmt.Sprintf("If that value is wrong, tell the person which one and why, and that they change it themselves in %s's variables in Zerops. ", ask.Environment.Name)
	switch {
	case ask.Scope != EnvRequestScopeService:
	case there.Shared():
		declared = fmt.Sprintf("It is a Shared variable there, which %s reads too. ", ask.ServiceHostname)
		wrong = fmt.Sprintf("If %s needs another value than that, tell the person why, and that they add %s on the service %s itself in Zerops and leave the Shared one, which other services may read. ", ask.ServiceHostname, ask.Key, ask.ServiceHostname)
	case there.FromZeropsYAML():
		declared = fmt.Sprintf("It is a line of %s's zerops.yaml: check that the line reads a value that is set. ", ask.ServiceHostname)
		wrong = "If that value is wrong, change the line with a Draft. "
	}
	if as := there.As(); as != "" {
		declared += fmt.Sprintf("It stands there as %s, which Zerops counts as the same name and the code does not: have the code read %s. ", as, as)
	}
	return fmt.Sprintf("%s is already set in %s, so nobody was asked: an answer would replace a value in use. %s%s"+
		"A service reads a value set since it started only after a restart or its next deploy.", ask.Key, ask.Environment.Name, declared, wrong)
}

// The preprocessor directives a person's browser expands exactly as zParser
// does (mate's apps/web/src/components/zerops/vault/secretGenerate.ts):
// generateRandomString(<N>) — N bytes, each mapped onto zParser's 65
// characters — and generateRandomInt(<min>, <max>), uniform in [min, max].
// generateRandomBytes is left out: raw bytes are no text a browser writes.
var (
	generateString = regexp.MustCompile(`^<@generateRandomString\(<(\d+)>\)>$`)
	generateInt    = regexp.MustCompile(`^<@generateRandomInt\(<(-?\d+)>,\s*<(-?\d+)>\)>$`)
)

// The lengths a generated string takes: the recipe's shortest secret, and
// zParser's own limit (maxRandBytesLen).
const (
	minSecretGenerate = 16
	maxSecretGenerate = 1024
)

// SecretGenerate checks a generate expression against the allow-list and
// returns it canonical (no spaces); "" for none. Anything else — a
// modifier, a literal beside the directive, another function, a length out
// of bounds — is refused without repeating it.
func SecretGenerate(expr string) (string, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return "", nil
	}
	const allowed = "generate is one directive and nothing else: <@generateRandomString(<32>)> (16 to 1024 characters) or <@generateRandomInt(<min>, <max>)>."
	if m := generateString.FindStringSubmatch(expr); m != nil {
		n, err := strconv.Atoi(m[1])
		if err != nil || n < minSecretGenerate || n > maxSecretGenerate {
			return "", invalid(fmt.Sprintf("a generated secret is %d to %d characters", minSecretGenerate, maxSecretGenerate), allowed)
		}
		return fmt.Sprintf("<@generateRandomString(<%d>)>", n), nil
	}
	if m := generateInt.FindStringSubmatch(expr); m != nil {
		low, errLow := strconv.ParseInt(m[1], 10, 64)
		high, errHigh := strconv.ParseInt(m[2], 10, 64)
		if errLow != nil || errHigh != nil || high <= low {
			return "", invalid("a generated number needs min below max, each a 64-bit integer", allowed)
		}
		// zParser draws from max-min+1, which must stay a 64-bit integer.
		if new(big.Int).Sub(big.NewInt(high), big.NewInt(low)).Cmp(big.NewInt(1<<62)) >= 0 {
			return "", invalid("a generated number's range is too wide", allowed)
		}
		return fmt.Sprintf("<@generateRandomInt(<%d>, <%d>)>", low, high), nil
	}
	return "", invalid("generate is not a directive the card can make", allowed)
}

// readerRestarts splits the services a changed value's card restarts — a
// service's own value's service, then the ones named — into the running ones
// it restarts and the ones that run nothing now (stopped, or waiting for their
// first deploy), which read the value when they next start. Only an app reads
// a value: a running service with no deployed version (a database, a cache,
// storage — HQ's status carries no type) is refused when named, and left out
// as a value's own service. A name the environment lacks is refused.
func readerRestarts(p *orgProject, service string, named []string) ([]SecretAskService, []string, error) {
	var (
		restart    []SecretAskService
		notRunning []string
	)
	for _, ref := range secretAskRestarts(service, named) {
		s, err := appService(p, ref)
		if err != nil {
			return nil, nil, err
		}
		if s.IsLive() && s.ActiveAppVersion == nil {
			if strings.TrimSpace(ref) == service {
				continue
			}
			return nil, nil, invalid(fmt.Sprintf("%s runs no code of yours (a database, cache or storage), so it reads no value", s.Name),
				"Name in restart only the apps whose zerops.yaml reads the value")
		}
		// A restart is for a running process; one that runs nothing reads the value when it starts.
		if !s.IsLive() {
			notRunning = append(notRunning, s.Name)
			continue
		}
		restart = append(restart, SecretAskService{ServiceID: s.ID, Hostname: s.Name})
	}
	return restart, notRunning, nil
}

// secretAskRestarts is each service the card restarts, once: a service's
// own value's service first, then the ones named.
func secretAskRestarts(service string, named []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, name := range append([]string{service}, named...) {
		if name = strings.TrimSpace(name); name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// secretAskPlace is where the secret goes, as the engine's message names it:
// "Production · Shared/AUTH_SECRET".
func secretAskPlace(ask SecretAsk) string {
	vault := "Shared"
	if ask.Scope == EnvRequestScopeService {
		vault = ask.ServiceHostname
	}
	return fmt.Sprintf("%s · %s/%s", ask.Environment.Name, vault, ask.Key)
}

// secretAskWords is the agent's next step: say why in one sentence, never
// ask in the chat or send the person anywhere, wait for the message, then
// read the environment before saying it works.
func secretAskWords(ask SecretAsk) string {
	restarted := " Nothing restarts by itself: once it is saved, propose restarting what reads it with zerops_propose_service."
	if len(ask.Restart) > 0 {
		names := make([]string, 0, len(ask.Restart))
		for _, s := range ask.Restart {
			names = append(names, s.Hostname)
		}
		restarted = fmt.Sprintf(" The card restarts %s once it is saved.", domainList(names))
	}
	if len(ask.NotRunning) > 0 {
		restarted += fmt.Sprintf(" %s runs nothing now, so nothing restarts it: its next start or release reads the value.", domainList(ask.NotRunning))
	}
	made := "their card takes it, typed or generated, and saves it hidden with their own access."
	if ask.Generate != "" {
		made = "their card makes it in their browser at their press, never shown, and saves it hidden with their own access."
	}
	read := fmt.Sprintf("Each app that needs it lists it in its zerops.yaml run.envVariables, under the name the app reads and never the same name (APP_KEY: ${%s}).", ask.Key)
	if ask.Scope == EnvRequestScopeService {
		read = fmt.Sprintf("%s has it by its name, so it needs no line in zerops.yaml.", ask.ServiceHostname)
	}
	return fmt.Sprintf("Now waiting on the person for %s in %s: %s%s "+
		"Tell them in one sentence why it is needed, and nothing about how they give it: the card is where it is given, so never ask for the value in the chat. "+
		"A message of its own tells you how it ended: saved to %s (naming a service that did not restart, and why), or declined. "+SaidNoWords("zerops_propose_env withdraw=true")+"Once saved, read zerops_observe action=logs for %s before you say it works. "+
		"%s",
		ask.Key, ask.Environment.Name, made, restarted, secretAskPlace(ask), ask.Environment.Name, read) + CardPlace
}
