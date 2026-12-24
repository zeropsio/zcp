package tools

import (
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/zeropsio/zcp/internal/runtime"
)

// mateRefusedFields are the zerops_workflow fields that only actions a Mate
// refuses read: launch-production's start, git-push-setup, build-integration,
// the recipe route, and release and pool-env outside a Mate. prod-ops,
// confirm-production and a launch's reset run in a Mate whose project launched
// before it had one, so their fields stay offered.
var mateRefusedFields = []string{
	"launchKey",
	"existingProdToken",
	"confirmLaunch",
	"prodSetupNameOverride",
	"promotables",
	"mergeStrategy",
	"corePackage",
	"skipBuildIntegration",
	"runtimeScaling",
	"existingProjectId",
	"skipPipelineSetup",
	"skipStageRecommendation",
	"managedDeps",
	"pipelineTagRegex",
	"keepNonHa",
	"region",
	"gitToken",
	"remoteUrl",
	"trackedRef",
	"integration",
	"buildTarget",
	"copyGitToken",
	"releaseVersion",
	"releaseCommit",
	"recipeSlug",
	"recipeNarrow",
}

// UnofferedFields names, per tool, the input fields tools/list leaves out in
// this runtime. The registered schema keeps them: the SDK refuses an unknown
// field before any handler, so a call that still sends one reaches the
// handler, whose refusal says what to do instead (docs/spec-mate.md, "The
// context a Mate's agent is sent").
func UnofferedFields(rt runtime.Info) map[string][]string {
	if !rt.InContainer || !rt.MateEnabled {
		return nil
	}
	return map[string][]string{"zerops_workflow": mateRefusedFields}
}

// mateTrimmedClauses are the clauses of the kept fields' descriptions that
// offer what a Mate refuses: removed (or reworded) in a trimmed Mate, the
// rest of each description kept as it is.
var mateTrimmedClauses = []struct{ field, old, next string }{
	{"route", "adopt, recipe, classic, or resume", "adopt, classic, or resume"},
	{"action", " git-push-setup (not in a Mate: verify + configure git-push — pass service + remoteUrl + gitToken in container mode; auth probed BEFORE any state is written), build-integration (not in a Mate: wire ZCP CI — pass service + integration),", ""},
	{"action", "release (in a Mate: hand off to the person; otherwise: tag + push user-confirmed releaseVersion from a clean, pushed source; pass service and omit releaseVersion for guidance)", "release (hands off to the person in Mate)"},
	{"closeMode", " Delivery via git push is a separate dimension — run action=git-push-setup (works under either close-mode).", ""},
	{"service", "action=git-push-setup, action=build-integration, ", ""},
	{"targetService", "; workflow=\"launch-production\" (the runtime service to promote into the new production project — pair-keyed dev-half hostname; a stage-half is normalized to the dev half)", ""},
}

// trimForMate drops mateTrimmedClauses from a Mate container's zerops_workflow
// schema; every other runtime keeps its bytes. What the schema accepts is
// unchanged.
func trimForMate(s *jsonschema.Schema, rt runtime.Info) {
	if s == nil || !rt.InContainer || !rt.MateEnabled {
		return
	}
	for _, c := range mateTrimmedClauses {
		if prop := s.Properties[c.field]; prop != nil {
			prop.Description = strings.Replace(prop.Description, c.old, c.next, 1)
		}
	}
}
