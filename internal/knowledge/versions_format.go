package knowledge

import (
	"strings"

	"github.com/zeropsio/zcp/internal/schema"
)

// FormatStackList formats the schema-derived catalog as a compact markdown list
// for workflow embedding. Returns "" when the schema is unavailable/empty.
func FormatStackList(schemas *schema.Schemas) string {
	cv := buildCatalogView(schemas)
	if cv == nil {
		return ""
	}
	lines := append(catalogLines(cv, nil), poolLines(cv)...)
	if len(lines) == 0 {
		return ""
	}
	return "## Available Service Stacks (live public schema)\n" +
		osLegendLine(cv) + "\n" +
		"Pick a concrete version (newest marked `(latest)`). " +
		"Family aliases (`go@1`) and rolling tags (`latest`/`canary`) are omitted — they resolve at import and won't match. " +
		"Want another version? Pass it; if it is not in the public schema ZCP lists the alternatives.\n" +
		strings.Join(lines, "\n") + "\n"
}

// FormatServiceStacks formats the schema-derived catalog as rich markdown for
// briefing injection: runtimes carry a [B] marker when the base is also a valid
// build.base, and a "Build-only:" line lists build bases with no matching
// runtime type (e.g. `php` — its runtime is `php-nginx`/`php-apache`). Returns
// "" when the schema is unavailable/empty.
func FormatServiceStacks(schemas *schema.Schemas) string {
	cv := buildCatalogView(schemas)
	if cv == nil {
		return ""
	}
	lines := catalogLines(cv, cv.buildBaseNames)
	if len(cv.buildOnly) > 0 {
		entries := make([]string, 0, len(cv.buildOnly))
		for _, bv := range cv.buildOnly {
			entries = append(entries, compactBase(bv))
		}
		lines = append(lines, "Build-only: "+strings.Join(entries, " | "))
	}
	lines = append(lines, poolLines(cv)...)
	if len(lines) == 0 {
		return ""
	}
	return "## Service Stacks (live public schema)\n" +
		osLegendLine(cv) + "\n" +
		"[B]=also usable as build.base in zerops.yaml\n\n" +
		strings.Join(lines, "\n") + "\n"
}

// osLegendLine renders the single OS-identifier legend sentence both catalog
// renderers place right after their heading, before the category lines. The
// except-clause is derived from cv.osExceptions — schema-observed OS
// availability per runtime base, not a hardcoded list — so a future catalog
// change (a new single-OS runtime, or an existing one gaining its missing OS)
// updates the sentence automatically. Omitted entirely when no runtime base
// is single-OS.
func osLegendLine(cv *catalogView) string {
	ubuntuOnly, alpineOnly := cv.osExceptions()
	except := ""
	if len(ubuntuOnly) > 0 || len(alpineOnly) > 0 {
		var clauses []string
		if len(ubuntuOnly) > 0 {
			clauses = append(clauses, "ubuntu-only: "+strings.Join(ubuntuOnly, ", "))
		}
		if len(alpineOnly) > 0 {
			clauses = append(clauses, "alpine-only: "+strings.Join(alpineOnly, ", "))
		}
		except = " except " + strings.Join(clauses, "; ")
	}
	return "Identifiers: runtime = `<os>/<tech>@<ver>` (e.g. ubuntu/nodejs@22, alpine/nodejs@22) — " +
		"every runtime below exists as alpine/ and ubuntu/" + except + ". " +
		"Managed = `<tech>:single@<ver>` or `<tech>:ha@<ver>`. " +
		"A bare `<tech>@<ver>` is legacy and means alpine, or ubuntu when alpine lacks that version — always write the prefix."
}

// catalogLines renders the runtime/managed/storage buckets as one markdown line
// each. When buildBases is non-nil, runtime entries whose base is a build base
// get a [B] marker.
func catalogLines(cv *catalogView, buildBases map[string]bool) []string {
	var lines []string
	if line := catalogLine("Runtime", cv.runtime, buildBases); line != "" {
		lines = append(lines, line)
	}
	if line := catalogLine("Managed", cv.managed, nil); line != "" {
		lines = append(lines, line)
	}
	if localTypes := concreteStorageTypes(cv.localStorage); len(localTypes) > 0 {
		lines = append(lines, "Local storage: "+strings.Join(localTypes, " | "))
	}
	// Named SeaweedFS, never "Shared storage": the Shared Storage service was
	// retired and every instance converted in place, so the agent is shown the
	// concrete seaweedfs types it can actually provision. The `shared-storage:*`
	// aliases stay valid input — they are just never what we recommend.
	if seaweed := concreteStorageTypes(cv.seaweedFS); len(seaweed) > 0 {
		lines = append(lines, "SeaweedFS: "+strings.Join(seaweed, " | "))
	}
	if cv.objectStorage {
		lines = append(lines, "Object storage: object-storage")
	}
	return lines
}

// Header and purpose lines of the pool/sandbox group (spec-workflows.md §8 PS-1).
const (
	poolsGroupHeader = "Pools and sandboxes (infrastructure an app uses, not app runtimes; " +
		"no alpine/ and ubuntu/ pair — write each type exactly as listed):"
	poolPurpose    = "Swarm pool: up to 10 containers its orchestrator hands out (leases, exec, snapshots)"
	sandboxPurpose = "Zerops Box: microVM sandboxes that run code the app's users send, apart from the app (beta; projects in prg1 only)"
)

// poolLines renders Swarm pools and Zerops Box as their own group, apart from
// the app runtimes: a pool or Box is infrastructure an app uses, never the app.
// Empty when the schema lists neither.
func poolLines(cv *catalogView) []string {
	var entries []string
	if len(cv.pools) > 0 {
		names := make([]string, 0, len(cv.pools))
		for _, bv := range cv.pools {
			names = append(names, compactBase(bv))
		}
		entries = append(entries, "- "+strings.Join(names, " | ")+" — "+poolPurpose)
	}
	if boxes := concreteStorageTypes(cv.sandboxes); len(boxes) > 0 {
		entries = append(entries, "- "+strings.Join(boxes, " | ")+" — "+sandboxPurpose)
	}
	if len(entries) == 0 {
		return nil
	}
	return append([]string{poolsGroupHeader}, entries...)
}

func catalogLine(label string, group []baseVersions, buildBases map[string]bool) string {
	if len(group) == 0 {
		return ""
	}
	entries := make([]string, 0, len(group))
	for _, bv := range group {
		entry := compactBase(bv)
		if buildBases != nil && buildBases[bv.base] {
			entry += " [B]"
		}
		entries = append(entries, entry)
	}
	return label + ": " + strings.Join(entries, " | ")
}
