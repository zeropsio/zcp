package bundle

import (
	"fmt"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// hidden reports a value a person marked sensitive or the platform withheld
// from zcp's token. An empty value marked sensitive hides nothing.
func (e ProjectEnvVar) hidden() bool {
	return e.Masked || e.Value == platform.MaskedEnvValue || e.Sensitive && e.Value != ""
}

// HeldBack decides for export, launch and a launch into a given project that a
// hidden value, a project's or a service's, is written as
// ExternalSecretPlaceholder whatever its bucket, and says why; a bucket that
// drops the variable or generates it anew carries no value to hold back.
func HeldBack(what string, env ProjectEnvVar, bucket topology.SecretClassification) (warning string, held bool) {
	if !env.hidden() {
		return "", false
	}
	switch bucket {
	case topology.SecretClassInfrastructure, topology.SecretClassExclude, topology.SecretClassAutoSecret:
		return "", false
	case topology.SecretClassPlainConfig, topology.SecretClassExternalSecret, topology.SecretClassUnset:
	}
	return fmt.Sprintf(
		"%s %q: its value is hidden in the source project, so it was left out and stands as %q; the person sets the real value in the target project before the runtime depends on it",
		what, env.Key, ExternalSecretPlaceholder), true
}
