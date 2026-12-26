package bundle

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
)

// What a group recipe does with a live variable.
//
// The recipe composes unattended — a reconcile, with nobody to classify a
// variable the way the export and launch flows ask the agent to — and what it
// writes lands in a repository the whole group reads, landed by Core without
// a person when the proposal only adds files. So the composer decides
// every variable itself, and it fails closed: a value is written as it is
// only when nothing says secret and the value has a config shape.
//
//   - A value made only of `${name}` references is wiring, kept as written
//     whatever its name or flag says: a reference carries no secret of its
//     own, and replacing `STORE_PUBLISHABLE_KEY: ${medusa_CHANNEL_PUBLISHABLE_KEY}`
//     with a random string would cut the storefront off its backend.
//   - A value the platform flags sensitive or reads back masked (`REDACTED`,
//     a read without the right to see it) is generated.
//   - A name public by design — PUBLIC or PUBLISHABLE a word of it, and no
//     SECRET, PASSWORD or PRIVATE beside it — is written as it is: a browser
//     bundle ships its value anyway. A private key or a vendor's secret key
//     under it is still generated.
//   - Anything else is generated when its name says credential
//     (recipeCredentialName), when its value is shaped like a secret (a
//     private key, a JWT, a URL carrying a password), or when its value has
//     none of the narrow shapes a person writes a setting in
//     (recipeConfigShape) — an opaque value is regenerated, never published.
//
// The platform's flag cannot be the only signal. It is the person's, not the
// variable's: the 2026-08 migration read every older service secret back as
// sensitive:false, a project variable's flag never persisted, and ZCP_API_KEY
// — a bearer token — reads false (spec-zerops-env-lifecycle.md §7). So the
// flag, the name and the shape can each only add secrets, and a value none of
// them marks is still written only in a config shape.
//
// A secret an app makes and reads itself (recipeAppSecret) becomes
// `<@generateRandomString(<N>)>`, N the live value's length and at least 16,
// so every environment the tier creates gets its own value of the shape its
// reader expects: any random value serves it. Every other secret a person set
// by hand — a vendor's key, an OAuth client's ID, a password, an opaque value
// — no random value serves: a Mate's project, made from another's AI Agent
// tier, got KIOSK_GOOGLE_CLIENT_ID as 32 random characters and Google answered
// invalid_client. So it is left out of the vault it was in, the environment
// holding no such variable until a person sets it, and the tier's header
// names it as what to set before the environment can work (unsetValue). An
// empty secret stays empty: there was nothing to hide or to make up.

// minGeneratedSecret is the shortest secret the recipe generates.
const minGeneratedSecret = 16

// maxGeneratedSecret is the preprocessor's own limit for generateRandomString.
const maxGeneratedSecret = 1024

// maskedSecretLength stands in for a masked value's unknown length: the
// platform recipes' own default.
const maskedSecretLength = 32

// recipeCredentialWords are the words a credential goes by, wherever they
// stand in a name. A name is the only signal for what no shape tells from a
// hostname or a word — a one-case run of letters, a passphrase, a PIN — so
// the list is wide: a seed, a PIN, a phrase. AUTH is one only as the last
// word (`MP_UI_AUTH`): before another it names a mechanism
// (`AUTH_PROVIDER`). CODE is none: a ZIP_CODE is config.
var recipeCredentialWords = map[string]bool{
	"PASS": true, "PWD": true, "PW": true, "PIN": true, "PINS": true,
	"SALT": true, "SALTS": true, "PEPPER": true, "PEPPERS": true, "CREDS": true,
}

// recipeCredentialEndings end a word that names a credential, alone or run
// into the words before it: `PASSWORD`, `DBPASSWORD`, `SECRETKEY`,
// `MASTERKEY`, `AUTHTOKEN`, `jwtSecret`'s `SECRET`.
var recipeCredentialEndings = []string{
	"PASSWORD", "PASSWORDS", "PASSWD", "PASSPHRASE", "PASSPHRASES", "PASSCODE", "PASSCODES",
	"SECRET", "SECRETS", "TOKEN", "TOKENS", "KEY", "KEYS", "CREDENTIAL", "CREDENTIALS",
	"MNEMONIC", "MNEMONICS", "PHRASE", "PHRASES", "SEED", "SEEDS", "WEBHOOK", "WEBHOOKS",
}

// recipeAddressWords are the property words a webhook's address goes by:
// the address of a webhook is its credential, so they leave it one.
var recipeAddressWords = map[string]bool{"URL": true, "URI": true, "ENDPOINT": true}

// recipePropertyWords, after a credential word, make the name one about the
// credential rather than the credential itself: `TOKEN_TTL`,
// `CACHE_KEY_PREFIX`, `JWT_SECRET_EXPIRES_IN`, `DB_PASSWORD_FILE`. Any other
// word after it — `DB_PASSWORD_PROD` — leaves it a credential. A missing word
// here costs setting a value again; its value is still judged by its shape.
var recipePropertyWords = map[string]bool{
	"TTL": true, "EXPIRY": true, "EXPIRE": true, "EXPIRES": true, "EXPIRATION": true,
	"LIFETIME": true, "AGE": true, "TIMEOUT": true, "INTERVAL": true, "ROTATION": true,
	"LENGTH": true, "LEN": true, "SIZE": true, "BITS": true, "MIN": true, "MAX": true,
	"PREFIX": true, "SUFFIX": true, "HEADER": true, "NAME": true, "FIELD": true, "PARAM": true,
	"TYPE": true, "ALGORITHM": true, "ALG": true, "ISSUER": true, "AUDIENCE": true,
	"URL": true, "URI": true, "ENDPOINT": true, "HOST": true, "PORT": true, "REGION": true,
	"PATH": true, "FILE": true, "DIR": true, "ID": true,
	"ENABLED": true, "DISABLED": true, "REQUIRED": true, "MODE": true, "PROVIDER": true,
}

// recipeCredentialName reports a name that says credential: a credential
// word (recipeCredentialWords, recipeCredentialEndings) with no property word
// after it — but for a webhook's address, which is the credential.
func recipeCredentialName(key string) bool {
	words := recipeNameWords(key)
	for i, word := range words {
		credential := recipeCredentialWords[word] ||
			(word == "AUTH" && i == len(words)-1) ||
			hasAnySuffix(word, recipeCredentialEndings)
		webhook := hasAnySuffix(word, []string{"WEBHOOK", "WEBHOOKS"})
		property := func(w string) bool { return recipePropertyWords[w] && (!webhook || !recipeAddressWords[w]) }
		if credential && !slices.ContainsFunc(words[i+1:], property) {
			return true
		}
	}
	return false
}

// recipeBoolean is a switch's value: it hides nothing, whatever the name.
var recipeBoolean = regexp.MustCompile(`^(?i:true|false|yes|no|on|off|0|1)$`)

// recipePublicName reports a name public by design — PUBLIC or PUBLISHABLE a
// word of it: `NEXT_PUBLIC_*`, `*_PUBLISHABLE_KEY` — that says nothing
// secret beside it: in `S3_PUBLIC_BUCKET_SECRET_KEY` the value is the
// secret.
func recipePublicName(key string) bool {
	words := recipeNameWords(key)
	if slices.ContainsFunc(words, recipeSecretWord) {
		return false
	}
	return slices.ContainsFunc(words, func(w string) bool { return w == "PUBLIC" || w == "PUBLISHABLE" })
}

// recipeSecretWords end a name's word that says its value is secret
// whatever else the name says.
var recipeSecretWords = []string{"SECRET", "SECRETS", "PASSWORD", "PASSWORDS", "PASSWD", "PASSPHRASE", "PASSPHRASES", "PRIVATEKEY"}

// recipeSecretWord reports a word that says secret: PRIVATE, and SECRET and
// PASSWORD in any of their forms.
func recipeSecretWord(word string) bool {
	switch word {
	case "PRIVATE", "PASS", "PWD", "PW":
		return true
	}
	return hasAnySuffix(word, recipeSecretWords)
}

// recipeNameWords splits a variable's name into its words, upper-cased: at
// `_ - .`, and where a lower-case letter or a digit meets an upper-case one
// (`jwtSecret` → JWT, SECRET).
func recipeNameWords(key string) []string {
	var words []string
	var word strings.Builder
	prev := rune(0)
	flush := func() {
		if word.Len() > 0 {
			words = append(words, word.String())
			word.Reset()
		}
	}
	for _, r := range key {
		switch {
		case r == '_' || r == '-' || r == '.':
			flush()
			prev = 0
			continue
		case unicode.IsUpper(r) && (unicode.IsLower(prev) || unicode.IsDigit(prev)):
			flush()
		}
		word.WriteRune(unicode.ToUpper(r))
		prev = r
	}
	flush()
	return words
}

// recipeAppSecretEndings end the name of a secret an app makes for itself.
var recipeAppSecretEndings = []string{"SECRET", "SALT", "PEPPER", "KEY_BASE"}

// recipeAppSecret reports a secret an app makes and reads itself — a name
// ending in SECRET, SALT, PEPPER or KEY_BASE, and APP_KEY and APP_KEYS: a
// signing or encryption secret any random value serves, which a fresh
// environment simply generates anew. A webhook's or a client's secret, or a
// value in a vendor's format, is the vendor's whatever its name ends in. A
// password, a passcode or a passphrase is someone's — a person signs in with
// it, or another service checks it (SMTP_PASS is the mail provider's) — so no
// random value serves it, and the name alone cannot tell the one from the
// other: it is set by hand — but for a service's own UI sign-in
// (recipeOwnUISignIn).
func recipeAppSecret(key, value string) bool {
	upper := strings.ToUpper(key)
	if recipeThirdPartySecretName.MatchString(upper) || matchesAny(recipeExternalShapes, value) {
		return false
	}
	return upper == "APP_KEY" || upper == "APP_KEYS" || hasAnySuffix(upper, recipeAppSecretEndings) || recipeOwnUISignIn(key, value)
}

// recipeOwnUISignIn reports a service's own access credential for its own
// UI: a name whose last word is AUTH with UI a word before it (mailpit's
// MP_UI_AUTH), holding one basic-auth pair of a plain-word user
// (basicAuthPair). The service checks it, so any random password serves it,
// and left out the UI answers anyone — mailpit's shows every mail the app
// sends, sign-up links and password resets among them, on a public
// subdomain. A pair under any other name may be a third party's, and is set
// by hand.
func recipeOwnUISignIn(key, value string) bool {
	words := recipeNameWords(key)
	if len(words) < 2 || words[len(words)-1] != "AUTH" || !slices.Contains(words[:len(words)-1], "UI") {
		return false
	}
	_, _, pair := basicAuthPair(value)
	return pair
}

// recipeThirdPartySecretName is a secret a vendor issues under a name that
// ends in SECRET: Stripe's webhook secret, an OAuth client's.
var recipeThirdPartySecretName = regexp.MustCompile(`(WEBHOOK|CLIENT)_?SECRETS?$`)

// recipePrivateKeyShape is a private key, PEM or PGP.
var recipePrivateKeyShape = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY`)

// recipeSecretShapes are values shaped like a secret whatever their name: a
// private key, a JWT.
var recipeSecretShapes = []*regexp.Regexp{
	recipePrivateKeyShape,
	regexp.MustCompile(`^eyJ[0-9A-Za-z_-]+\.eyJ[0-9A-Za-z_-]+\.[0-9A-Za-z_-]+$`),
}

// recipeExternalShapes are tokens in a third party's own format: Stripe,
// GitHub, GitLab, Slack, AWS, OpenAI/Anthropic, SendGrid.
var recipeExternalShapes = []*regexp.Regexp{
	regexp.MustCompile(`^(sk|rk)_(live|test)_[0-9A-Za-z]{8,}$`),
	regexp.MustCompile(`^whsec_[0-9A-Za-z]{8,}$`),
	regexp.MustCompile(`^(ghp|gho|ghu|ghs|ghr)_[0-9A-Za-z]{20,}$`),
	regexp.MustCompile(`^github_pat_[0-9A-Za-z_]{20,}$`),
	regexp.MustCompile(`^glpat-[0-9A-Za-z_-]{16,}$`),
	regexp.MustCompile(`^xox[abposr]-[0-9A-Za-z-]{10,}$`),
	regexp.MustCompile(`^AKIA[0-9A-Z]{16}$`),
	regexp.MustCompile(`^sk-[0-9A-Za-z_-]{20,}$`),
	regexp.MustCompile(`^SG\.[0-9A-Za-z_-]{16,}\.[0-9A-Za-z_-]{16,}$`),
}

// recipeSecret decides one live variable: whether its value stays out of the
// group repo, and whether a person set it by hand and sets it again — no
// random value serving it, the tier leaves it for a person to set
// (groupVaultFields). One zcp drew at random is no person's, whatever its
// name (ProjectEnvVar.Generated).
func recipeSecret(env ProjectEnvVar) (secret, setAgain bool) {
	value := strings.TrimSpace(env.Value)
	if isStrictWiring(value) {
		return false, false
	}
	if value == "" {
		return env.Sensitive || (recipeCredentialName(env.Key) && !recipePublicName(env.Key)), false
	}
	flagged := env.Sensitive || value == platform.MaskedEnvValue
	// A public name is public only for a value that is no key: a private key
	// or a vendor's secret under NEXT_PUBLIC_ is a secret in the wrong place.
	public := recipePublicName(env.Key) && !recipePrivateKeyShape.MatchString(value) && !matchesAny(recipeExternalShapes, value)
	if !flagged && (public || !recipeLooksSecret(env.Key, value)) {
		return false, false
	}
	return true, !env.Generated && !recipeAppSecret(env.Key, value)
}

// recipeLooksSecret reports a value its name or its shape keeps out of the
// repo: a credential's name — unless the value is a switch — a secret's or a
// vendor's shape, or no config shape at all.
func recipeLooksSecret(key, value string) bool {
	return (recipeCredentialName(key) && !recipeBoolean.MatchString(value)) ||
		matchesAny(recipeSecretShapes, value) ||
		matchesAny(recipeExternalShapes, value) ||
		urlCarriesPassword(value) ||
		!recipeConfigShape(value)
}

// generatedSecret is the value a secret is written as: a generator as long as
// the live value (16 to 1024 characters), 32 for a masked one whose length is
// unknown, empty for an empty one — keeping the shape its reader parses:
//
//   - `base64:…`, Laravel's APP_KEY, becomes 32 generated characters, the raw
//     key Laravel takes for AES-256 and what the platform's Laravel recipes
//     write; the same length behind the prefix would decode to a key of the
//     wrong size.
//   - `user:password`, a basic-auth pair like mailpit's MP_UI_AUTH, keeps a
//     user that is a plain word and has only the password generated: the name
//     is no secret, and a value without the colon is no pair at all.
func generatedSecret(value string) string {
	if value == "" {
		return ""
	}
	if value == platform.MaskedEnvValue {
		return generator(maskedSecretLength)
	}
	if strings.HasPrefix(value, "base64:") {
		return generator(laravelKeyLength)
	}
	if user, password, ok := basicAuthPair(value); ok {
		return user + ":" + generator(utf8.RuneCountInString(password))
	}
	return generator(utf8.RuneCountInString(value))
}

// laravelKeyLength is the raw key Laravel takes for AES-256-CBC.
const laravelKeyLength = 32

// generator is the preprocessor directive for a random string of n
// characters, kept between 16 and the preprocessor's 1024.
func generator(n int) string {
	return fmt.Sprintf("<@generateRandomString(<%d>)>", min(max(n, minGeneratedSecret), maxGeneratedSecret))
}

// basicAuthPair splits a `user:password` value whose user is a plain word
// (`admin`, `mailpit`): anything else before the colon — an access key's id,
// a token, a UUID — is as secret as what follows it, and the whole value is
// generated. A URL, a value with spaces or a second colon is no pair.
func basicAuthPair(value string) (user, password string, ok bool) {
	if strings.Contains(value, "://") || strings.ContainsFunc(value, unicode.IsSpace) {
		return "", "", false
	}
	user, password, found := strings.Cut(value, ":")
	if !found || password == "" || strings.Contains(password, ":") || !recipePlainWord.MatchString(user) {
		return "", "", false
	}
	return user, password, true
}

// stripReferences removes every complete `${...}` from a value.
func stripReferences(value string) string {
	var b strings.Builder
	for {
		start := strings.Index(value, "${")
		if start < 0 {
			break
		}
		end := strings.Index(value[start:], "}")
		if end < 0 {
			break
		}
		b.WriteString(value[:start])
		value = value[start+end+1:]
	}
	b.WriteString(value)
	return b.String()
}

// urlCarriesPassword reports a URL whose userinfo holds a literal password —
// `postgresql://user:pass@host`, not `postgresql://${db_user}:${db_password}@…`.
func urlCarriesPassword(value string) bool {
	_, rest, ok := strings.Cut(value, "://")
	if !ok {
		return false
	}
	authority := rest
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority = authority[:end]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return false
	}
	_, password, hasPassword := strings.Cut(authority[:at], ":")
	return hasPassword && strings.TrimSpace(stripReferences(password)) != ""
}

// hasAnySuffix reports whether s ends in any of suffixes.
func hasAnySuffix(s string, suffixes []string) bool {
	return slices.ContainsFunc(suffixes, func(suffix string) bool { return strings.HasSuffix(s, suffix) })
}

func matchesAny(patterns []*regexp.Regexp, value string) bool {
	for _, p := range patterns {
		if p.MatchString(value) {
			return true
		}
	}
	return false
}

// groupVaultFields writes live variables for a tier as a `vault:` block,
// sorted by key: config as written — through w, which judges what is secret
// and writes an address of the Mate's own project as the environment's own
// and a group environment's own runtimes by their names (tierAddresses; nil
// judges by recipeSecret and keeps every value as it is) — an app's own
// secret generated, and a secret no tier carries told to w (valueWriter.toSet)
// for the tier's header to name: one a person set by hand, the project's
// written empty and sensitive, so whatever makes an environment from the
// tier knows its key is to be set, a service's left out; the project's
// secret held empty, written so too; and a value naming a service the tier
// leaves out, left the same way (valueWriter.without). A value judged no secret is never
// written `{value: "", sensitive: true}`: empty, it is written plain. Each
// other value is sensitive per newVaultValue, a generated secret counting as
// one. The project's vault and
// each service's own carry the same shape.
func groupVaultFields(envs []ProjectEnvVar, w valueWriter) []yamlField {
	sorted := append([]ProjectEnvVar(nil), envs...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Key < sorted[j].Key })
	fields := make([]yamlField, 0, len(sorted))
	leave := func(u unsetValue) {
		w.toSet(u)
		if w.project() {
			fields = append(fields, yamlField{key: u.key, value: vaultValue{value: "", sensitive: true}})
		}
	}
	for _, env := range sorted {
		secret, setAgain := recipeSecret(env)
		if w != nil {
			secret, setAgain = w.secret(env)
		}
		switch {
		case !secret:
			value := env.Value
			if w != nil {
				rest, names, public := w.without(value)
				if public {
					w.leftPublic(env.Key, names)
					fields = append(fields, yamlField{key: env.Key, value: vaultValue{}})
					continue
				}
				if names != "" {
					leave(unsetValue{key: env.Key, names: names, beside: setBeside(sorted, env.Key, w)})
					continue
				}
				value = w.write(env.Key, rest)
			}
			written := newVaultValue(env.Key, value, false)
			// An empty value judged no secret is written plain whatever its
			// name: written sensitive, it would read as one to set.
			if value == "" {
				written = vaultValue{}
			}
			fields = append(fields, yamlField{key: env.Key, value: written})
		case setAgain:
			if w != nil {
				leave(unsetValue{key: env.Key})
			}
		default:
			generated := generatedSecret(env.Value)
			if generated == "" {
				if w != nil && w.project() {
					w.toSet(unsetValue{key: env.Key})
				}
				fields = append(fields, yamlField{key: env.Key, value: vaultValue{value: "", sensitive: true}})
				continue
			}
			fields = append(fields, yamlField{key: env.Key, value: newVaultValue(env.Key, generated, true)})
		}
	}
	return fields
}

// unsetValue is a value a tier leaves for a person to set before the
// environment can work: the variable's owner — `runtime "kiosk"`, "" for the
// project — the hostname the tier runs that service under ("" for the
// project), its key, and — for a value that is no secret but names a service
// the tier leaves out — that service and the keys set beside it (setBeside).
type unsetValue struct{ owner, host, key, names, beside string }

// unsetParagraph is what a tier's header says of the values it leaves for a
// person to set (unsetValue), "" for none: the secrets first, by owner, the
// project's before its services', and why no file carries them; then each value
// naming a service the environment does not run, with what it needs instead.
func unsetParagraph(unset []unsetValue, mate string) string {
	var secrets, naming []unsetValue
	for _, u := range unset {
		if u.names != "" {
			naming = append(naming, u)
		} else {
			secrets = append(secrets, u)
		}
	}
	said := make([]string, 0, 1+len(naming))
	if line := unsetSecrets(secrets, mate); line != "" {
		said = append(said, line)
	}
	for _, u := range naming {
		line := fmt.Sprintf("Set %s in %s before this environment can work: in the Mate %q it names %q, a service this environment does not run, so its value is no use there. It takes the address of what this environment uses in its place (for a mail catcher, a real mail service).",
			u.key, cmp.Or(u.owner, "the project"), mate, u.names)
		if u.beside != "" {
			line += fmt.Sprintf(" Carried as set for %q: %s; correct what the replacement needs otherwise.", u.names, u.beside)
		}
		said = append(said, line)
	}
	return strings.Join(said, " ")
}

// unsetSecrets is unsetParagraph's sentence for the secrets, "" for none.
func unsetSecrets(unset []unsetValue, mate string) string {
	if len(unset) == 0 {
		return ""
	}
	var owners []string
	keys := map[string][]string{}
	for _, u := range unset {
		if _, seen := keys[u.owner]; !seen {
			owners = append(owners, u.owner)
		}
		keys[u.owner] = append(keys[u.owner], u.key)
	}
	sort.SliceStable(owners, func(i, j int) bool { return owners[i] == "" && owners[j] != "" })
	places := make([]string, 0, len(owners))
	for _, owner := range owners {
		where := "the project"
		if owner != "" {
			where = owner
		}
		places = append(places, joinAnd(keys[owner])+" in "+where)
	}
	return fmt.Sprintf("Set before this environment can work: %s. Each is a secret of the Mate %q that a tier carries no value of and makes none up: written empty in the project's vault, left out of a service's.",
		strings.Join(places, "; "), mate)
}

// UnsetStep is the step a pass names of the values a tier leaves for a
// person to set (recipe.Tier.ToSet) that one of its environments does not hold
// yet (held, each as EnvironmentHolds reads it; none keeps every value main's
// tier does not give), "" when none is left. A value main's tier gives reaches
// an environment that lacks the key, never one that holds it empty: the
// tier's header says them to whoever creates the environment, the agent asks
// for each once the application lists it. A Mate asks for its own, so the AI
// Agent tier has no step. mate names the Mate they were set by hand in.
func UnsetStep(tier recipe.Tier, mate string, held []map[string]HeldKeys) string {
	if tier.ImportPath() == groupTiers[0].importPath() {
		return ""
	}
	var unset []unsetValue
	for _, u := range tier.ToSet {
		lacks := func(keys map[string]HeldKeys) bool {
			if _, lists := EnvironmentLists(keys, u.Host, u.Key); u.Given && !lists {
				return false
			}
			holds, _ := EnvironmentHolds(keys, u.Host, u.Key)
			return !holds
		}
		if len(held) == 0 && !u.Given || slices.ContainsFunc(held, lacks) {
			unset = append(unset, unsetValue{owner: u.Owner, host: u.Host, key: u.Key, names: u.Names, beside: u.Beside})
		}
	}
	line := unsetParagraph(unset, mate)
	if line == "" {
		return ""
	}
	return fmt.Sprintf("%s — %s Once the application lists that environment (zerops_observe action=environments), ask the person for each with zerops_propose_env secret=true.", tier.Title, line)
}

// HeldKeys are the keys of the variables one place holds, never a value.
// Empty are those of them that stand there with no value, LeftEmpty those a
// person said stay so: none of Empty, and nobody is asked for them.
type HeldKeys struct{ Keys, Empty, LeftEmpty []string }

// EnvironmentHolds reports whether an environment holds a value under key for
// its service host, or for its project with "": the service's own, or a Shared
// one, which a service reads too (shared). An empty one is no value, and a
// service's own empty one hides the Shared one from it. Every "is it set
// there" asks this.
func EnvironmentHolds(held map[string]HeldKeys, host, key string) (holds, shared bool) {
	place, lists := EnvironmentLists(held, host, key)
	return lists && !hasKey(held[place].Empty, key), lists && place != host
}

// EnvironmentLeftEmpty reports whether what the service host reads under key,
// or its project with "", stands there with no value because a person said so.
func EnvironmentLeftEmpty(held map[string]HeldKeys, host, key string) bool {
	place, lists := EnvironmentLists(held, host, key)
	return lists && hasKey(held[place].LeftEmpty, key)
}

// EnvironmentLists reports the place whose key the service host reads, "" for
// the Shared variables, and whether there is one, with a value or without. held
// is the environment's keys by hostname, matched case aside as the platform
// compares keys.
func EnvironmentLists(held map[string]HeldKeys, host, key string) (place string, lists bool) {
	if hasKey(held[host].Keys, key) {
		return host, true
	}
	return "", hasKey(held[""].Keys, key)
}

func hasKey(names []string, key string) bool {
	return slices.ContainsFunc(names, func(name string) bool { return strings.EqualFold(name, key) })
}

// joinAnd joins words as a sentence lists them: `A`, `A and B`, `A, B and C`.
func joinAnd(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}
