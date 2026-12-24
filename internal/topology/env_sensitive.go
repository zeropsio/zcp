package topology

import (
	"regexp"
	"slices"
	"strings"
)

// sensitiveNameParts are the key fragments that make a name read as a
// secret (DefaultSensitive).
var sensitiveNameParts = []string{"SECRET", "TOKEN", "KEY", "PASSWORD", "PASS", "DSN", "PRIVATE", "CREDENTIAL"}

// settingWords end a name that says something about a secret and is not one:
// CACHE_KEY_PREFIX, TOKEN_TTL. Each is a property word of the group recipe's
// own rule too (ops/bundle recipePropertyWords), which else takes the value
// for a secret again. One whose value may be or hold the secret itself — a
// URL, a FILE, an ID, a HEADER — is none: in doubt a value is hidden.
var settingWords = map[string]bool{
	"TTL": true, "EXPIRY": true, "EXPIRE": true, "EXPIRES": true, "EXPIRATION": true,
	"LIFETIME": true, "AGE": true, "TIMEOUT": true, "INTERVAL": true, "ROTATION": true,
	"LENGTH": true, "LEN": true, "SIZE": true, "BITS": true, "MIN": true, "MAX": true,
	"PREFIX": true, "SUFFIX": true, "NAME": true, "TYPE": true, "ALGORITHM": true, "ALG": true,
	"PORT": true, "REGION": true, "ENABLED": true, "DISABLED": true, "REQUIRED": true, "MODE": true, "PROVIDER": true,
}

// settingUnits follow a setting's word: JWT_SECRET_EXPIRES_IN, TOKEN_TTL_SECONDS.
var settingUnits = []string{"IN", "AFTER", "MS", "SECONDS", "MINUTES", "HOURS", "DAYS"}

// namesSetting reports a name whose last word is a setting's (settingWords),
// a unit after it aside.
func namesSetting(key string) bool {
	words := nameWords(key)
	if len(words) > 1 && slices.Contains(settingUnits, words[len(words)-1]) {
		words = words[:len(words)-1]
	}
	return len(words) > 1 && settingWords[words[len(words)-1]]
}

// nameWords splits a variable's name into its words, upper-cased.
func nameWords(key string) []string {
	return strings.FieldsFunc(strings.ToUpper(key), func(r rune) bool { return r == '_' || r == '-' || r == '.' })
}

// DefaultSensitive is the name rule: the flag a value gets when nobody says.
// A key whose name reads as a secret (SECRET, TOKEN, KEY, PASSWORD, PASS,
// DSN, PRIVATE, CREDENTIAL, any case) is sensitive, any other plain — but a
// name ReadableByDesign, or a setting's (namesSetting), stays plain.
func DefaultSensitive(key string) bool {
	if ReadableByDesign(key) || namesSetting(key) {
		return false
	}
	return readsSecret(key)
}

// readsSecret reports a name with a secret's fragment in it.
func readsSecret(key string) bool {
	upper := strings.ToUpper(key)
	return slices.ContainsFunc(sensitiveNameParts, func(part string) bool { return strings.Contains(upper, part) })
}

// ReadableByDesign reports a secret-shaped name that stays plain unless
// someone says otherwise, even when zcp generates its value: a name public by
// design — PUBLIC or PUBLISHABLE a word of it and no SECRET, PASSWORD or
// PRIVATE beside it — because a browser bundle ships its value anyway.
// Nothing else needs to: a sensitive value is hidden, not lost — Mate's vault
// shows it to the person who asks (Zerops reveals it to their personal access
// token, which is always in sudo mode; measured 2026-10-07), so an admin's
// sign-in password is sensitive like any other.
func ReadableByDesign(key string) bool {
	words := nameWords(key)
	has := func(set ...string) bool {
		return slices.ContainsFunc(words, func(word string) bool { return slices.Contains(set, word) })
	}
	return has("PUBLIC", "PUBLISHABLE") && !has("SECRET", "PASSWORD", "PRIVATE")
}

// referenceOnly matches a value made only of references. A default is a literal, so a reference with one is no wiring.
var referenceOnly = regexp.MustCompile(`^(\$\{[^}:]+\})+$`)

// IsReferenceOnly reports a value made only of `${name}` references: wiring
// that holds no secret of its own (`DB_PASSWORD: ${db_password}`).
func IsReferenceOnly(value string) bool {
	return referenceOnly.MatchString(strings.TrimSpace(value))
}

// DefaultSensitiveValue is the flag a value gets when nobody says: plain for
// wiring (IsReferenceOnly), so the agent can still read how a value is wired,
// else the name rule (DefaultSensitive) — but a setting's name over a value
// no setting has (opaqueValue) is a secret under the wrong name.
func DefaultSensitiveValue(key, value string) bool {
	return !IsReferenceOnly(value) && (DefaultSensitive(key) || namesSetting(key) && readsSecret(key) && opaqueValue(value))
}

// opaqueValue reports a value that may be a key, a token or a password: 16
// characters or more with no space, and a digit or no separator among them.
func opaqueValue(value string) bool {
	return len(value) >= 16 && !strings.ContainsAny(value, " \t\n") &&
		(strings.ContainsAny(value, "0123456789") || !strings.ContainsAny(value, "-_.:/"))
}
