package bundle

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/ops/bundle/hidden_value.go | return e.Masked || → return false ||
// witness: internal/ops/bundle/hidden_value.go | e.Value == platform.MaskedEnvValue → e.Value == platform.MaskedEnvValue+"x"
// witness: internal/ops/bundle/hidden_value.go | e.Sensitive && e.Value != "" → false
// witness: internal/ops/bundle/helpers.go | if warning, held := HeldBack("service env", env, classifications[env.Key]); held { → if warning, held := HeldBack("service env", env, classifications[env.Key]); held && false {
func TestHiddenValue_LNHIDDEN_NoClassCarriesAHiddenValueOfTheProjectOrAService(t *testing.T) {
	t.Parallel()
	const hidden = "blue" + "-and-" + "hidden"
	envs := map[string]ProjectEnvVar{
		"marked sensitive": {Key: "COLOR", Value: hidden, Sensitive: true},
		"withheld":         {Key: "COLOR", Sensitive: true, Masked: true},
		"the mask itself":  {Key: "COLOR", Value: "REDACTED"},
	}
	buckets := []topology.SecretClassification{
		topology.SecretClassPlainConfig, topology.SecretClassUnset, topology.SecretClassExternalSecret, "bogus",
	}
	scopes := map[string]func([]ProjectEnvVar, map[string]topology.SecretClassification) (map[string]vaultValue, []string){
		"project": composeProjectVault, "service": composeServiceVault,
	}
	for scope, compose := range scopes {
		for how, env := range envs {
			for _, bucket := range buckets {
				t.Run(scope+"/"+how+"/"+string(bucket), func(t *testing.T) {
					t.Parallel()
					out, warnings := compose([]ProjectEnvVar{env}, map[string]topology.SecretClassification{"COLOR": bucket})
					if want := (vaultValue{value: ExternalSecretPlaceholder, sensitive: true}); out["COLOR"] != want {
						t.Errorf("COLOR = %+v, want %+v", out["COLOR"], want)
					}
					said := strings.Join(warnings, "\n")
					if !strings.Contains(said, "COLOR") || strings.Contains(said, hidden) {
						t.Errorf("warnings = %q, want COLOR named and its value not", said)
					}
					if bucket == topology.SecretClassPlainConfig && !strings.Contains(said, "hidden in the source project") {
						t.Errorf("warnings = %q, want why the value was left out", said)
					}
				})
			}
		}
	}
	plain, _ := composeServiceVault([]ProjectEnvVar{{Key: "COLOR", Value: "blue"}}, map[string]topology.SecretClassification{"COLOR": topology.SecretClassPlainConfig})
	if plain["COLOR"].value != "blue" {
		t.Errorf("a readable plain value = %+v, want it carried", plain["COLOR"])
	}
}
