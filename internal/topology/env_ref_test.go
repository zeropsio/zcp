package topology

import (
	"reflect"
	"testing"
)

// witness: internal/topology/env_ref.go | (:-[^|}]*)? → (:-[^}]*)?
func TestFindEnvRefs_ERGrammar_NameDefaultAndModifiers(t *testing.T) {
	t.Parallel()
	tests := map[string][]EnvRef{
		"a ${db_user}:${db_port} b": {
			{Raw: "${db_user}", Name: "db_user", Start: 2, End: 12},
			{Raw: "${db_port}", Name: "db_port", Start: 13, End: 23},
		},
		"${LOG_LEVEL:-info}":      {{Raw: "${LOG_LEVEL:-info}", Name: "LOG_LEVEL", Default: "info", HasDefault: true, End: 18}},
		"${EMPTY:-}":              {{Raw: "${EMPTY:-}", Name: "EMPTY", HasDefault: true, End: 10}},
		"${URL:-http://x:80/:-a}": {{Raw: "${URL:-http://x:80/:-a}", Name: "URL", Default: "http://x:80/:-a", HasDefault: true, End: 23}},
		"${R|title|twice}":        {{Raw: "${R|title|twice}", Name: "R", Modifiers: []string{"title", "twice"}, End: 16}},
		"${S:-dev|upper}":         {{Raw: "${S:-dev|upper}", Name: "S", Default: "dev", HasDefault: true, Modifiers: []string{"upper"}, End: 15}},
		"$$dollar $noref":         {},
		"${incomplete":            {},
		"${1bad} ${}":             {},
	}
	for value, want := range tests {
		if got := FindEnvRefs(value); !reflect.DeepEqual(got, want) {
			t.Errorf("FindEnvRefs(%q) = %+v, want %+v", value, got, want)
		}
	}
}

// witness: internal/topology/env_ref.go | cases.NoLower → cases.Compact
func TestEnvRef_ERModify_AsZeropsDoes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		modifiers   []string
		value, want string
	}{
		{[]string{"upper"}, "dev", "DEV"},
		{[]string{"lower"}, "DEV", "dev"},
		{[]string{"title"}, "hello WORLD", "Hello WORLD"},
		{[]string{"title", "twice"}, "hello", "HelloHello"},
		{[]string{"stringify"}, "a \"b\"\nc", `a \"b\"\nc`},
		{[]string{"json_stringify"}, "{ \"a\": 1 }", `{"a":1}`},
		{[]string{"json_stringify"}, "no json", "no json"},
		{[]string{"pipe_to_comma"}, "a|b", "a,b"},
		{[]string{"unknown"}, "a", "a"},
	}
	for _, tt := range tests {
		if got := (EnvRef{Modifiers: tt.modifiers}).Modify(tt.value); got != tt.want {
			t.Errorf("%v of %q = %q, want %q", tt.modifiers, tt.value, got, tt.want)
		}
	}
}
