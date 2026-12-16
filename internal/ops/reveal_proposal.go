package ops

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zeropsio/zcp/internal/platform"
)

// ProposalEnvReveal shows the person a hidden value the agent cannot read.
const ProposalEnvReveal = "env.reveal"

// AppEnvironmentMate is the Mate's own project, beside its application's
// stage and production.
const AppEnvironmentMate = "mate"

// RevealNote is what a reveal's result says: the agent never sees the value
// and is never told it was shown.
const RevealNote = "Nothing is shown to you, now or later: the person reveals the value on the card, on their own screen and with their own access, and you are not told they did. Never restate it, never ask them to paste the value into the chat, and don't propose it again unless they ask."

// mateProjectTitle names the Mate's own project on a card.
const mateProjectTitle = "This Mate"

// RevealInput is what a reveal names: where the value lives (Environment,
// with Project picking one stage or production by id or name, and Service a
// service's own value), its Key, what the value is in people's words (Label,
// the card's title, as a vault request's label), and why — never the value.
type RevealInput struct {
	Environment string
	Project     string
	Service     string
	Key         string
	Label       string
	Reason      string
}

// RevealParams are env.reveal's params: the variable's key and scope. What
// the value is in people's words is the proposal's summary, never a param:
// the client decodes params strictly.
type RevealParams struct {
	Scope string `json:"scope"`
	Key   string `json:"key"`
}

// revealLabelHint is how a refused label is put right.
const revealLabelHint = "label: what the value is, in people's words, as the card's title says it after Show (the shop admin's password, the payment provider's secret key); the variable's name goes in key."

// validateRevealLabel checks the card's title words: one short line a person
// reads, never the variable's name, a token standing in for one, or a value.
func validateRevealLabel(label, key string) error {
	if err := validateRequestLine("label", label, RequestLabelMax, revealLabelHint); err != nil {
		return err
	}
	if namesKey(label, key) || !strings.ContainsFunc(label, wordLetter) ||
		strings.ContainsFunc(label, func(r rune) bool { return r == '_' || r == '=' || r == '$' }) {
		return invalid("the label is a variable's name, not words a person reads", revealLabelHint)
	}
	if looksLikeValue(label, key) {
		return invalid("the label holds what looks like a value", revealLabelHint)
	}
	return nil
}

// wordLetter is a letter words are written in: a lowercase one, or one of a
// script without case (CJK, Arabic, Hebrew). A label of capitals alone is a
// variable's name.
func wordLetter(r rune) bool {
	return unicode.IsLetter(r) && !unicode.IsUpper(r) && !unicode.IsTitle(r)
}

// acronymMax is the longest key that may also be a word of its label: "the
// Sentry DSN" names DSN in words, "the shop's PASSWORD" does not.
const acronymMax = 4

// namesKey reports whether label writes key, as written, as one of its words:
// a key with capitals, longer than an acronym ("the database password" for
// a key `password` is words).
func namesKey(label, key string) bool {
	if !strings.ContainsFunc(key, unicode.IsUpper) || utf8.RuneCountInString(key) <= acronymMax {
		return false
	}
	words := strings.FieldsFunc(label, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	return slices.Contains(words, key)
}

// revealWhyMax bounds the reason to the one line the card shows whole.
const revealWhyMax = RequestWhyMax

// valueLike is a run that reads as a secret rather than words: twenty or more
// characters a token is made of, with letters and digits both.
var valueLike = regexp.MustCompile(`[A-Za-z0-9+/=_\-.~]{20,}`)

// looksLikeValue reports whether reason holds what reads as a value: the key
// followed by `=` or `:` and something, or a token-like run.
func looksLikeValue(reason, key string) bool {
	for rest := reason; ; {
		at := strings.Index(rest, key)
		if at < 0 {
			break
		}
		rest = strings.TrimLeft(rest[at+len(key):], " ")
		if (strings.HasPrefix(rest, "=") || strings.HasPrefix(rest, ":")) && strings.TrimSpace(rest[1:]) != "" {
			return true
		}
	}
	for _, run := range valueLike.FindAllString(reason, -1) {
		if strings.ContainsAny(run, "0123456789") && strings.IndexFunc(run, isLetter) >= 0 {
			return true
		}
	}
	return false
}

// RevealUnreadNote follows a reveal's note where the place's variable names
// could not be read: the card is offered, and nothing says the value is there.
const RevealUnreadNote = " Whether %s holds %s could not be read, so the card may find nothing there: never tell the person it is there."

// ProposeReveal checks a reveal against where its value lives and returns it
// as an env.reveal proposal (docs/spec-mate.md §2.11). Nothing is read but the
// place and the names of the variables it holds, never a value: the person's
// client reveals the value with their own access, only on their screen, and
// the agent never holds it. A key the place's names do not hold (Zerops
// compares names ignoring case) is refused, naming the place, the key and
// where it is added; names that could not be read refuse nothing, and the
// note says so. A key or reason that carries a value is refused before
// anything is read.
func ProposeReveal(ctx context.Context, src AppSource, newID func() string, mateProjectID string, in RevealInput) (*OrgProposalResult, error) {
	key := strings.TrimSpace(in.Key)
	// A key that is no name may hold its value: refused without repeating it.
	if !envKeyPattern.MatchString(key) {
		return nil, invalid("key is not a variable name",
			"Pass the variable's name only: letters, digits and `_`, never KEY=value.")
	}
	if err := validateRequestKey(key); err != nil {
		return nil, err
	}
	label := strings.TrimSpace(in.Label)
	if err := validateRevealLabel(label, key); err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return nil, invalid("a reveal needs a reason", "Say in one sentence why the person wants to see it")
	}
	if err := validateRequestLine("reason", reason, revealWhyMax, "reason: one line the card shows whole; never a value."); err != nil {
		return nil, err
	}
	if looksLikeValue(reason, key) {
		return nil, invalid("the reason holds what looks like a value",
			"A reveal carries the name and why, never a value: you cannot read it, and the person sees it on the card.")
	}
	scope, hostname := OrgScopeProject, strings.TrimSpace(in.Service)
	if hostname != "" {
		scope = OrgScopeService
	}
	params := RevealParams{Scope: scope, Key: key}
	// The card's chip names where the value lives; the title says what it is.
	summary := "Show " + label

	environment := strings.ToLower(strings.TrimSpace(in.Environment))
	switch environment {
	case AppEnvironmentMate:
		p := &orgProject{Project: platform.Project{ID: mateProjectID, Name: mateProjectTitle}}
		var s *platform.ServiceStack
		if hostname != "" {
			// This Mate's own services are its vault's: the card finds the service by name there.
			s = &platform.ServiceStack{Name: hostname}
		}
		return revealResult(newID, reason, p, s, summary, params)
	case AppEnvironmentStage, AppEnvironmentProduction:
	default:
		return nil, invalid(fmt.Sprintf("%q is not where a reveal can show a value", in.Environment),
			"environment is stage, production or mate (this Mate's own project)")
	}
	ref := strings.TrimSpace(in.Project)
	if ref == "" {
		ref = environment
	}
	env, err := appEnvironment(ctx, src, ref)
	if err != nil {
		return nil, err
	}
	if env.Kind != environment {
		return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("%q is your application's %s, not its %s", ref, env.Kind, environment),
			"zerops_observe action=environments lists your application's stage and production")
	}
	p := &orgProject{Project: platform.Project{ID: env.ProjectID, Name: env.Name}}
	var s *platform.ServiceStack
	place, serviceID := env.Name, ""
	if hostname != "" {
		if p.Services, err = src.Services(ctx, env.ProjectID); err != nil {
			return nil, fmt.Errorf("read the services of %s: %w", env.Name, err)
		}
		if s, err = appService(p, hostname); err != nil {
			return nil, err
		}
		place, serviceID = fmt.Sprintf("%s of %s", s.Name, env.Name), s.ID
	}
	keys, err := src.VariableKeys(ctx, env.ProjectID, serviceID)
	if err == nil && !slices.ContainsFunc(keys, func(k string) bool { return strings.EqualFold(k, key) }) {
		return nil, invalid(fmt.Sprintf("%s holds no %s, so there is nothing to show", place, key), revealMissingHint(environment))
	}
	result, rerr := revealResult(newID, reason, p, s, summary, params)
	if result != nil && err != nil {
		result.Note += fmt.Sprintf(RevealUnreadNote, place, key)
	}
	return result, rerr
}

// revealMissingHint is the way to a value an environment lacks: production's
// are added by the release sheet, Stage's from this Mate's vault.
func revealMissingHint(environment string) string {
	if environment == AppEnvironmentProduction {
		return "Tell the person production lacks it: the release sheet adds production's missing values when they put the app live."
	}
	return "Tell the person Stage lacks it: Stage's values are added from this Mate's vault — ask for it with zerops_propose_env secret=true."
}

// revealResult is the proposal with the reveal's own note.
func revealResult(newID func() string, reason string, p *orgProject, s *platform.ServiceStack, summary string, params RevealParams) (*OrgProposalResult, error) {
	result, err := proposalResult(newID, ProposalEnvReveal, reason, p, s, summary, params)
	if result != nil {
		result.Note = RevealNote
	}
	return result, err
}
