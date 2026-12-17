package topology

import (
	"encoding/json"
	"regexp"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// envRefPattern is a reference as Zerops reads it: the name, then an optional `:-default`, then any `|modifier`.
var envRefPattern = regexp.MustCompile(`\$\{([a-zA-Z_][a-zA-Z0-9_]*)(:-[^|}]*)?((?:\|[^|}]*)*)\}`)

// EnvRef is one `${NAME}`, `${NAME:-default}` or `${NAME|modifier}` reference inside a value.
type EnvRef struct {
	Raw  string
	Name string
	// Default is what the reference gives when nothing has the name, if HasDefault is set. It can be empty.
	Default    string
	HasDefault bool
	Modifiers  []string
	// Start and End are the indices of Raw in the value.
	Start, End int
}

// FindEnvRefs returns every reference in value, in source order.
func FindEnvRefs(value string) []EnvRef {
	matches := envRefPattern.FindAllStringSubmatchIndex(value, -1)
	refs := make([]EnvRef, 0, len(matches))
	for _, m := range matches {
		ref := EnvRef{Raw: value[m[0]:m[1]], Name: value[m[2]:m[3]], Start: m[0], End: m[1]}
		if m[4] >= 0 {
			ref.Default, ref.HasDefault = strings.TrimPrefix(value[m[4]:m[5]], ":-"), true
		}
		if m[6] < m[7] {
			ref.Modifiers = strings.Split(value[m[6]+1:m[7]], "|")
		}
		refs = append(refs, ref)
	}
	return refs
}

// Modify applies the reference's modifiers to value in their order. Like Zerops, it ignores one that it doesn't know.
func (r EnvRef) Modify(value string) string {
	for _, name := range r.Modifiers {
		if modify, ok := envModifiers[name]; ok {
			value = modify(value)
		}
	}
	return value
}

// envModifiers are the modifiers of Zerops, by name.
var envModifiers = map[string]func(string) string{
	"upper": strings.ToUpper,
	"lower": strings.ToLower,
	"title": func(value string) string { return cases.Title(language.English, cases.NoLower).String(value) },
	"stringify": func(value string) string {
		quoted, err := json.Marshal(value)
		if err != nil {
			return value
		}
		return strings.Trim(string(quoted), `"`)
	},
	"json_stringify": func(value string) string {
		var object map[string]any
		if json.Unmarshal([]byte(value), &object) != nil {
			return value
		}
		compact, err := json.Marshal(object)
		if err != nil {
			return value
		}
		return string(compact)
	},
	"pipe_to_comma": func(value string) string { return strings.ReplaceAll(value, "|", ",") },
	"twice":         func(value string) string { return value + value },
}
