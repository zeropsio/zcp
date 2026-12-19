package ops

import (
	"fmt"
	"sort"

	"github.com/zeropsio/zcp/internal/platform"
)

// redactedSetAgain is the one sentence that tells what to do with a value an
// export masked; the export's notice and the import's refusal both say it.
const redactedSetAgain = "Zerops returns each sensitive value of an export as REDACTED (it reveals them only in sudo mode). Set each one again before importing: write its real value, or <@generateRandomString(<32>)> for a secret the app may regenerate (with #zeropsPreprocessor=on as the YAML's first line)."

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
	return fmt.Sprintf("This YAML does not re-import as it is: %d value(s) are REDACTED, not their secret: %v. %s zerops_import refuses a REDACTED value.", len(redacted), redacted, redactedSetAgain)
}

// refuseRedacted refuses an import that carries a masked value, before
// anything is applied: imported, it becomes a secret whose value is the
// literal text REDACTED.
func refuseRedacted(doc map[string]any) error {
	redacted := RedactedValues(doc)
	if len(redacted) == 0 {
		return nil
	}
	return platform.NewPlatformError(
		platform.ErrInvalidImportYml,
		fmt.Sprintf("%v: REDACTED is an export's mask, not a value; imported, the secret's value would be the text REDACTED", redacted),
		redactedSetAgain,
	)
}
