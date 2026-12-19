package ops

import (
	"fmt"
	"sort"

	"github.com/zeropsio/zcp/internal/platform"
)

// redactedSetAgain is the one sentence that tells what a REDACTED value is and
// what to do with it; the export's notice and the import's warning both say it.
const redactedSetAgain = "Zerops hid these sensitive values when it exported them (it reveals them only in sudo mode): REDACTED is not the real value. Each must be set before the app uses it, by the person or by you: its real value, or a generated one with zerops_env action=\"set\" value=\"<@generateRandomString(<32>)>\" sensitive=true."

// RedactedValues lists, sorted, every env value of an import or export
// document that is the platform's mask (platform.MaskedEnvValue) rather than
// a value: project.{vault,envVariables,envSecrets} and each service's
// {vault,envVariables,envSecrets}, written `KEY: REDACTED` or
// `KEY: {value: REDACTED, …}`. Each is named `project.vault.KEY` or
// `services[host].vault.KEY`.
func RedactedValues(doc map[string]any) []string {
	var found []string
	scan := func(owner string, holder map[string]any) {
		for _, block := range []string{"vault", "envVariables", "envSecrets"} {
			values, _ := holder[block].(map[string]any)
			for key, raw := range values {
				value := raw
				if object, ok := raw.(map[string]any); ok {
					value = object["value"]
				}
				if text, ok := value.(string); ok && text == platform.MaskedEnvValue {
					found = append(found, fmt.Sprintf("%s.%s.%s", owner, block, key))
				}
			}
		}
	}
	if project, ok := doc["project"].(map[string]any); ok {
		scan("project", project)
	}
	services, _ := doc["services"].([]any)
	for i, raw := range services {
		svc, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		owner := fmt.Sprintf("services[%d]", i)
		if hostname, ok := svc["hostname"].(string); ok && hostname != "" {
			owner = "services[" + hostname + "]"
		}
		scan(owner, svc)
	}
	sort.Strings(found)
	return found
}

// RedactedNotice is the export's word on its masked values, or "" when it
// has none.
func RedactedNotice(redacted []string) string {
	if len(redacted) == 0 {
		return ""
	}
	return fmt.Sprintf("%d value(s) in this YAML read REDACTED: %v. %s Imported as it is, each holds the text REDACTED until it is set.", len(redacted), redacted, redactedSetAgain)
}

// redactedImportWarning is the import's word on the masked values it carried,
// or "" when it carried none. The import goes through: each value can be set
// afterwards.
func redactedImportWarning(redacted []string) string {
	if len(redacted) == 0 {
		return ""
	}
	return fmt.Sprintf("Imported with %d value(s) that read REDACTED: %v. %s", len(redacted), redacted, redactedSetAgain)
}
