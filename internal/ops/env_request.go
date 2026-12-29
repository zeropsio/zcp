package ops

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zeropsio/zcp/internal/platform"
)

// EnvRequestScope names the vault a requested value goes to, and the vault a
// set wrote to (EnvSetResult).
type EnvRequestScope string

const (
	// EnvRequestScopeShared is the project's Shared vault (project env).
	EnvRequestScopeShared EnvRequestScope = "shared"
	// EnvRequestScopeService is one service's own vault (its user data).
	EnvRequestScopeService EnvRequestScope = "service"
)

// EnvRequestResult is the answer to a request for a value only the person
// has. It never carries a value: the person types it into Mate, which writes
// it to the vault directly, so it never crosses the conversation.
type EnvRequestResult struct {
	Key string `json:"key"`
	// Label is what the value is, in people's words ("Stripe secret key"),
	// and Why the one line of what it is for ("for checkout"): Mate asks
	// "Milo needs your Stripe secret key, for checkout".
	Label           string          `json:"label"`
	Why             string          `json:"why"`
	Scope           EnvRequestScope `json:"scope"`
	ServiceHostname string          `json:"serviceHostname,omitempty"`
	// Environment is the project of the stage or production the value is asked
	// for, "" for the Mate's own.
	Environment string `json:"-"`
	// Sensitive is the flag the value is asked with (the caller's, else the
	// default by name) — or, when AlreadySet, the flag the stored row carries.
	Sensitive bool `json:"sensitive"`
	// AlreadySet is true when the key is already in that vault: nothing is
	// asked, the agent references it by name.
	AlreadySet bool `json:"alreadySet,omitempty"`
	// Replace is true when the person is asked to replace the value the
	// vault holds: Why then ends with what is wrong with it.
	Replace bool `json:"replace,omitempty"`
	// HeldID and HeldChanged are the vault's row under the key when asked
	// — its id and when it last changed, never its value — so a later
	// request tells a save since from an ask still open. Not on the wire.
	HeldID      string    `json:"-"`
	HeldChanged time.Time `json:"-"`
	// readAt is just before the vault was read.
	readAt time.Time
}

// envKeyPattern is a key the platform takes (alphanumerics and `_`) that a
// shell also reads as a variable name (no leading digit).
var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// platformKeyPrefix is the prefix the platform refuses on a custom env.
const platformKeyPrefix = "ZEROPS_"

// IsEnvKeyName reports whether text is an env key's name and nothing more —
// never a KEY=value, which a caller must not echo.
func IsEnvKeyName(text string) bool {
	return envKeyPattern.MatchString(text)
}

// ValidateEnvKey refuses a key the vault cannot store under that name.
func ValidateEnvKey(key string) error {
	if !IsEnvKeyName(key) {
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("%q is not an env key", key),
			"An env key is letters, digits and `_`, not starting with a digit — the name only, never KEY=value.")
	}
	if strings.HasPrefix(strings.ToUpper(key), platformKeyPrefix) {
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("%q uses the %s prefix, which the platform keeps for itself", key, platformKeyPrefix),
			"Pick a name without the "+platformKeyPrefix+" prefix.")
	}
	return nil
}

// keyAcronyms are the words a key's name holds that people write in capitals.
var keyAcronyms = map[string]bool{
	"API": true, "AWS": true, "CI": true, "DB": true, "DSN": true, "ID": true, "IP": true,
	"JWT": true, "S3": true, "SMTP": true, "SSH": true, "SSO": true, "URL": true,
}

// LabelOfKey names a value by its key, in words a person reads, for a
// request that gave no label: STRIPE_SECRET_KEY is "Stripe secret key".
func LabelOfKey(key string) string {
	parts := strings.FieldsFunc(key, func(r rune) bool { return r == '_' })
	for i, part := range parts {
		upper := strings.ToUpper(part)
		switch {
		case keyAcronyms[upper]:
			parts[i] = upper
		case i == 0:
			parts[i] = upper[:1] + strings.ToLower(part[1:])
		default:
			parts[i] = strings.ToLower(part)
		}
	}
	return strings.Join(parts, " ")
}

// RequestLabelMax bounds the label to a name. RequestWhyMax bounds the why
// to what Mate's engine keeps of it (REASON_MAX in mate's
// apps/server/src/engine/pump/vaultAsk.ts and originAsk.ts), so every
// character zcp lets through is one the person reads: what the value is for
// and where they find it. Steps belong in the chat.
const (
	RequestLabelMax = 60
	RequestWhyMax   = 280
)

// replacingWords joins a replace request's why and its replaceWhy into the
// one line Mate shows after the label.
const replacingWords = " — replacing the saved value: "

// The names Mate's vault never lists: the keys Mate and zcp keep for
// themselves (zcp's admin token, Mate's git and setup keys). A value asked for
// under one would land where the person can neither see nor remove it. This
// list must agree with isMateOwned in mate's
// packages/client-runtime/src/data/projections/vault.ts (case-sensitive
// prefixes, one exact name).
var (
	vaultHiddenPrefixes = []string{"ZCP_", "MATE_", "GITEA_"}
	vaultHiddenNames    = []string{"GIT_TOKEN"}
)

// IsVaultHidden reports whether Mate's vault keeps key out of every list.
func IsVaultHidden(key string) bool {
	for _, prefix := range vaultHiddenPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return slices.Contains(vaultHiddenNames, key)
}

// The names the Mate's own vault hides besides (docs/spec-mate.md §5.8a,
// C-15): the container's own machinery, which Mate and zcp wrote on the
// container service for themselves under names the first rule does not
// cover — the Mate server's launch environment, the password of the
// container's editor, and zcp's pool bearer references (leaseTokenAliasKey).
// In the Shared vault and an app's vault these names are ordinary. A variable
// zcp starts writing on the container for itself is named under one of the
// two rules. This list must agree with the same rule for the Mate's own
// vault in mate's packages/client-runtime/src/data/projections/vault.ts
// (case-sensitive: one prefix, one exact name, one suffix).
var (
	ownVaultHiddenPrefixes = []string{"T3CODE_"}
	ownVaultHiddenNames    = []string{"VSCODE_PASSWORD"}
	ownVaultHiddenSuffixes = []string{"_" + leaseTokenAliasKey}
)

// IsOwnVaultHidden reports whether the Mate's own vault keeps key out of
// every list: a name every vault hides, or the container's own machinery.
func IsOwnVaultHidden(key string) bool {
	return IsVaultHidden(key) || isContainerMachinery(key)
}

// isContainerMachinery reports whether key is one Mate or zcp wrote on the
// Mate's container for itself, by the second rule's names.
func isContainerMachinery(key string) bool {
	for _, prefix := range ownVaultHiddenPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	for _, suffix := range ownVaultHiddenSuffixes {
		if strings.HasSuffix(key, suffix) {
			return true
		}
	}
	return slices.Contains(ownVaultHiddenNames, key)
}

// validateRequestKey refuses a key the person could not be asked for: one the
// vault cannot store, or one Mate's vault never lists.
func validateRequestKey(key string) error {
	if err := ValidateEnvKey(key); err != nil {
		return err
	}
	if IsVaultHidden(key) {
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("%q is a name Mate and zcp keep for themselves: the vault never lists it, so the person could neither see nor remove the value", key),
			"Ask for it under another name, without the ZCP_, MATE_ or GITEA_ prefix and not GIT_TOKEN, and reference that name in zerops.yaml.")
	}
	return nil
}

// WithdrawnAsk names the ask a withdraw closes, by the key, the vault and, for
// a secret of stage or production, the environment its request named: Mate's
// engine closes the open card that matches all of them. Never a value.
type WithdrawnAsk struct {
	Key             string                `json:"key"`
	Scope           EnvRequestScope       `json:"scope"`
	ServiceHostname string                `json:"serviceHostname,omitempty"`
	Environment     *SecretAskEnvironment `json:"environment,omitempty"`
}

// SaidNoWords is the agent's step when the person refuses in the chat what a
// card asks them for: the card hears nothing of the chat, so it would go on
// calling them until call closes it.
func SaidNoWords(call string) string {
	return fmt.Sprintf("If they say no in the chat instead, close it with %s, same key and place, or it keeps calling them. ", call)
}

// WithdrawEnvRequest names the ask for key in the project's vault, or in the
// service hostname's.
func WithdrawEnvRequest(hostname string, project bool, key string) (*EnvRequestResult, error) {
	key, hostname = strings.TrimSpace(key), strings.TrimSpace(hostname)
	if err := validateRequestKey(key); err != nil {
		return nil, err
	}
	if project {
		return &EnvRequestResult{Key: key, Scope: EnvRequestScopeShared}, nil
	}
	if hostname == "" || strings.ContainsAny(hostname, "/\\\x00") {
		return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			"withdraw needs the vault the value was asked for", "Pass serviceHostname, project=true or mate=true, as the request did.")
	}
	return &EnvRequestResult{Key: key, Scope: EnvRequestScopeService, ServiceHostname: hostname}, nil
}

// ValidateRequestWords refuses a label or a why the person could not read in
// one line: none, more than one line, or longer than a name or a short line.
// A second line is where a value pasted by mistake would hide.
func ValidateRequestWords(label, why string) error {
	if err := validateRequestLine("label", label, RequestLabelMax,
		"label: what the value is, in people's words (Stripe secret key)."); err != nil {
		return err
	}
	return validateRequestLine("why", why, RequestWhyMax,
		"why: what it is for and where the person finds it, one line Mate shows whole (for checkout, from the Stripe dashboard's API keys). Steps go in the chat; never a value.")
}

// validateReplace refuses a replace that does not say what is wrong with the
// saved value, and a replaceWhy without replace.
func validateReplace(replace bool, replaceWhy string) error {
	switch {
	case replace && strings.TrimSpace(replaceWhy) == "":
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"replace=true needs a replaceWhy", replaceWhyHint)
	case !replace && strings.TrimSpace(replaceWhy) != "":
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"replaceWhy goes with replace=true",
			"Pass replace=true to ask the person to replace the saved value, or leave replaceWhy out.")
	case replace:
		return validateRequestLine("replaceWhy", replaceWhy, RequestWhyMax, replaceWhyHint)
	}
	return nil
}

const replaceWhyHint = "replaceWhy: what is wrong with the saved value, one line the person reads (it is not in Google's format). Never a value."

// replacingWhy is the line Mate shows for a replace request: the why, then
// what is wrong with the saved value.
func replacingWhy(why, replaceWhy string) string {
	return strings.TrimRight(strings.TrimSpace(why), ". ") + replacingWords + strings.TrimSpace(replaceWhy)
}

func validateRequestLine(field, text string, limit int, hint string) error {
	trimmed := strings.TrimSpace(text)
	switch {
	case trimmed == "":
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"A request needs its "+field, hint)
	case strings.ContainsAny(trimmed, "\r\n"):
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"The "+field+" is one line", hint)
	case utf8.RuneCountInString(trimmed) > limit:
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("The %s is longer than %d characters", field, limit), hint)
	}
	return nil
}

// EnvRequestInput is what a request names: the vault (Project for Shared, else
// Hostname's own), the key, what it is in people's words (Label), the line of
// what it is for (Why) and the flag it is asked with (Sensitive; nil picks it
// by name).
type EnvRequestInput struct {
	Hostname  string
	Project   bool
	Key       string
	Label     string
	Why       string
	Sensitive *bool
	// Replace asks even though the vault holds the key: the person replaces
	// its value. ReplaceWhy is the line they read on what is wrong with it.
	Replace    bool
	ReplaceWhy string
}

// EnvRequest checks a request for a vault value and writes nothing: it
// validates the key, resolves the scope (project wins over a hostname, as in
// set/delete) and reports whether the key is already in that vault, by
// presence only — the value is never read into the result.
func EnvRequest(ctx context.Context, client platform.Client, projectID string, in EnvRequestInput) (*EnvRequestResult, error) {
	key, label, why := in.Key, in.Label, in.Why
	if err := validateRequestKey(key); err != nil {
		return nil, err
	}
	if strings.TrimSpace(label) == "" {
		label = LabelOfKey(key)
	}
	if err := ValidateRequestWords(label, why); err != nil {
		return nil, err
	}
	if err := validateReplace(in.Replace, in.ReplaceWhy); err != nil {
		return nil, err
	}
	if in.Hostname == "" && !in.Project {
		return nil, platform.NewPlatformError(platform.ErrInvalidUsage,
			"Provide serviceHostname or set project=true",
			"project=true asks for a Shared value; serviceHostname for one service's own.")
	}

	asked := resolveSensitive(key, "", in.Sensitive)
	result := &EnvRequestResult{Key: key, Label: strings.TrimSpace(label), Why: strings.TrimSpace(why), Sensitive: asked}
	if in.Project {
		result.Scope = EnvRequestScopeShared
		result.readAt = time.Now()
		envs, err := client.GetProjectEnv(ctx, projectID)
		if err != nil {
			return nil, fmt.Errorf("read the Shared vault: %w", err)
		}
		markAlreadySet(result, envs)
	} else {
		svc, err := LookupService(ctx, client, projectID, in.Hostname)
		if err != nil {
			return nil, err
		}
		result.Scope = EnvRequestScopeService
		result.ServiceHostname = svc.Name
		result.readAt = time.Now()
		envs, err := client.GetServiceEnv(ctx, svc.ID)
		if err != nil {
			return nil, fmt.Errorf("read %s's vault: %w", svc.Name, err)
		}
		markAlreadySet(result, envs)
		if row := slices.IndexFunc(envs, func(e platform.ServiceEnvVar) bool { return strings.EqualFold(e.Key, key) }); row >= 0 && !result.AlreadySet {
			// The empty row may mirror a line of the service's zerops.yaml, which no person's write changes.
			layers, err := fetchServiceEnvLayers(ctx, client, svc.ID)
			if err != nil {
				return nil, fmt.Errorf("read %s's vault: %w", svc.Name, err)
			}
			if _, owned := layers.yamlOwned[envs[row].Key]; owned {
				markHeld(result, envs[row])
			}
		}
	}
	if in.Replace && result.AlreadySet {
		return replacing(result, in.ReplaceWhy, asked)
	}
	return result, nil
}

// replacing turns a request for a held key into the ask to replace its value:
// the person reads the why and what is wrong with the saved value as one line,
// and a held secret stays secret.
func replacing(result *EnvRequestResult, replaceWhy string, asked bool) (*EnvRequestResult, error) {
	why := replacingWhy(result.Why, replaceWhy)
	if utf8.RuneCountInString(why) > RequestWhyMax {
		return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("The why and the replaceWhy together are longer than %d characters", RequestWhyMax),
			"Mate shows them as one line: the why says what the value is for, the replaceWhy what is wrong with the saved one. Shorten either.")
	}
	result.AlreadySet = false
	result.Replace = true
	result.Why = why
	result.Sensitive = asked || result.Sensitive
	return result, nil
}

// markAlreadySet flags the result when envs hold a value under the key, in any
// case as the platform compares keys. An empty plain row is a key nobody gave a
// value.
func markAlreadySet[T platform.EnvAccessor](result *EnvRequestResult, envs []T) {
	for _, e := range envs {
		if strings.EqualFold(e.GetKey(), result.Key) && (e.IsSensitive() || e.GetContent() != "") {
			markHeld(result, e)
			return
		}
	}
}

// markHeld takes the stored row's sensitive flag, its id and when it last
// changed — never its value.
func markHeld(result *EnvRequestResult, row platform.EnvAccessor) {
	result.AlreadySet = true
	result.Sensitive = row.IsSensitive()
	result.HeldID = row.GetID()
	result.HeldChanged = row.GetLastUpdate()
}
