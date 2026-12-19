package tools

import (
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/zeropsio/zcp/internal/runtime"
)

// The one-line descriptions a trimmed Mate publishes for the zerops_workflow
// fields that only actions a Mate refuses or never offers read. Each says
// where the field applies, so an old call or a recovery text naming it still
// reads true.
const (
	launchOnlyLine      = "launch-production only; a Mate refuses it: its production is the application's release in Mate."
	gitPushOnlyLine     = "git-push-setup only; a Mate refuses it: CI/CD is HQ's."
	integrationOnlyLine = "build-integration only; a Mate refuses it: CI/CD is HQ's."
)

// mateTrimmedFields maps each such field to its line (docs/spec-mate.md,
// "The context a Mate's agent is sent"). Names, types and validation stay:
// the SDK refuses an unknown field before any handler, so removing one would
// turn the handler's own refusal into a schema error.
var mateTrimmedFields = map[string]string{
	"launchKey":               launchOnlyLine,
	"existingProdToken":       launchOnlyLine,
	"confirmLaunch":           launchOnlyLine,
	"prodSetupNameOverride":   launchOnlyLine,
	"promotables":             launchOnlyLine,
	"mergeStrategy":           launchOnlyLine,
	"corePackage":             launchOnlyLine,
	"skipBuildIntegration":    launchOnlyLine,
	"runtimeScaling":          launchOnlyLine,
	"existingProjectId":       launchOnlyLine,
	"skipPipelineSetup":       launchOnlyLine,
	"productionProjectName":   launchOnlyLine,
	"skipStageRecommendation": launchOnlyLine,
	"managedDeps":             launchOnlyLine,
	"pipelineTagRegex":        launchOnlyLine,
	"keepNonHa":               launchOnlyLine,
	"region":                  launchOnlyLine,
	"confirmFunctional":       "confirm-production only, outside a Mate.",
	"prodOperation":           "prod-ops only, outside a Mate.",
	"gitToken":                gitPushOnlyLine,
	"remoteUrl":               gitPushOnlyLine,
	"trackedRef":              gitPushOnlyLine,
	"integration":             integrationOnlyLine,
	"buildTarget":             integrationOnlyLine,
	"copyGitToken":            "pool-env outside a Mate only.",
	"releaseVersion":          "release outside a Mate only; in a Mate omit it: release hands off to the person.",
}

// mateTrimmedClauses are the clauses of the kept fields' descriptions that
// offer what a Mate refuses: removed (or reworded) in a trimmed Mate, the
// rest of each description kept as it is.
var mateTrimmedClauses = []struct{ field, old, next string }{
	{"action", " git-push-setup (not in a Mate: verify + configure git-push — pass service + remoteUrl + gitToken in container mode; auth probed BEFORE any state is written), build-integration (not in a Mate: wire ZCP CI — pass service + integration),", ""},
	{"action", "release (in a Mate: hand off to the person; otherwise: tag + push user-confirmed releaseVersion from a clean, pushed source; pass service and omit releaseVersion for guidance)", "release (hands off to the person in Mate)"},
	{"closeMode", " Delivery via git push is a separate dimension — run action=git-push-setup (works under either close-mode).", ""},
	{"service", "action=git-push-setup, action=build-integration, ", ""},
	{"targetService", "; workflow=\"launch-production\" (the runtime service to promote into the new production project — pair-keyed dev-half hostname; a stage-half is normalized to the dev half)", ""},
}

// trimForMate shortens the published zerops_workflow schema of a Mate's
// container; every other runtime keeps its bytes. What the schema accepts is unchanged: only descriptions
// move.
func trimForMate(s *jsonschema.Schema, rt runtime.Info) {
	if s == nil || !rt.InContainer || !rt.MateEnabled {
		return
	}
	for key, line := range mateTrimmedFields {
		prop := s.Properties[key]
		if prop == nil {
			continue
		}
		dropDescriptions(prop)
		prop.Description = line
	}
	for _, c := range mateTrimmedClauses {
		if prop := s.Properties[c.field]; prop != nil {
			prop.Description = strings.Replace(prop.Description, c.old, c.next, 1)
		}
	}
}

// dropDescriptions clears every description in n's subtree (a promotable's
// fields, a scaling entry's), leaving its types and constraints.
func dropDescriptions(n *jsonschema.Schema) {
	seen := map[*jsonschema.Schema]bool{}
	var walk func(n *jsonschema.Schema)
	walk = func(n *jsonschema.Schema) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		n.Description = ""
		for _, c := range n.Properties {
			walk(c)
		}
		for _, c := range n.Defs {
			walk(c)
		}
		for _, c := range n.OneOf {
			walk(c)
		}
		for _, c := range n.AnyOf {
			walk(c)
		}
		walk(n.Items)
		walk(n.AdditionalProperties)
	}
	walk(n)
}
