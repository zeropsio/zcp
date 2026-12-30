package tools

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// DiagnosedDestruction is the structured "what's about to be erased"
// payload attached to an ErrDiagnosisRequired error response. Empirical
// scope today is import-override; the shape is intentionally minimal
// (operation/targets/loss) so adding gates to other always-dangerous
// tools (env-set, env-delete, generate-dotenv) is a 30-LOC delta when
// evidence emerges. Plan v4 §3.1.
type DiagnosedDestruction struct {
	// Operation names the destructive action class. Canonical values:
	//   "import-override" — import with override=true tears down matching
	//                       service stacks (containers, deployed code,
	//                       env vars, SSHFS mounts).
	//   "pool-retire"     — the pool migration deletes a part's old dev
	//                       service, by the id it read, after its bundle.
	//   "delete-pool", "delete-dev" — zerops_delete of a pool whose copies, or
	//                       of a dev service that, hold unsaved work.
	//   "pool-shrink"     — lowering a pool's maxContainers over a lease.
	// Future: "env-set", "env-delete", "generate-dotenv".
	Operation string `json:"operation"`
	// Targets are the service hostnames or copy aliases whose state would be
	// erased; one with unsaved work carries its mark, <name>@<mark>
	// (deletedCopies).
	// Set comparison against confirmDestructive.AcknowledgedTargets.
	Targets []string `json:"targets"`
	// Loss describes what categories of state vanish. Categories are
	// additive — new destructive tools populate the relevant sub-fields.
	Loss DestructionLoss `json:"wouldDestroy"`
	// Diagnoses carries the gate's OWN per-target failure verdict (R6-P3) so the
	// agent never re-diagnoses what the gate already computed at refusal time.
	Diagnoses []TargetDiagnosis `json:"diagnoses,omitempty"`
	// Retry is the complete, executable corrective (R6-P4): the exact call that,
	// re-sent, clears the gate AND reaches the intended end state in one shot.
	// Present for a fresh-misconfigured target, and (docs/spec-workflows.md §8
	// "Recovery classification" R2, amended) for failed-build/stuck-building on
	// a git-provisioned target with no container — neither shape has anything
	// deployed to lose. Every other failed-*/stuck-building target carries
	// Next/Then instead, never a ready-made re-import.
	Retry *RetryCall `json:"retryCall,omitempty"`
	// Next is the one read-only next call for a failed-*/stuck-building
	// target that is NOT retry-safe: read the failure timeline before any
	// reset (R2). Mutually exclusive with Retry.
	Next *topology.Recovery `json:"next,omitempty"`
	// Then names the corrective ComputeRecoveryState derived for the target's
	// shape (R2) — the never-gated `zerops_deploy appVersion=latest` in-place
	// redeploy for a never-activated failed-init service, the fix-then-
	// re-import sequence alongside Retry for the git-no-container failed-
	// build/stuck-building shape, or the plain non-gated `zerops_deploy`
	// fallback. Set alongside Next when Retry is absent; set alongside Retry
	// only for the git-no-container shape (never for fresh-misconfigured,
	// where the retry alone recovers).
	Then string `json:"then,omitempty"`
}

// TargetDiagnosis carries the gate's per-target verdict (R6-P3). FailureClass /
// Cause come from the failed-appVersion classifier the gate already runs;
// NeedsStartWithoutCode is true when the target's live status lacks an ACTIVE
// version, so override alone would re-land it in READY_TO_DEPLOY —
// startWithoutCode:true completes the transition in the same call.
type TargetDiagnosis struct {
	Hostname              string `json:"hostname"`
	FailureClass          string `json:"failureClass,omitempty"`
	Cause                 string `json:"cause,omitempty"`
	NeedsStartWithoutCode bool   `json:"needsStartWithoutCode,omitempty"`
}

// RetryCall is the complete corrective the diagnose-before-destruct gate emits
// (R6-P4). It is NON-AUTHORING: it references the agent's OWN filePath/content
// (ZCP validates YAML, it never regenerates it) and lists structured patchHints
// — e.g. which targets need startWithoutCode:true — rather than a rewritten
// document. Pasted back through the handler with the named edits applied, it
// clears the gate and reaches ACTIVE without a second reimport.
type RetryCall struct {
	Tool       string         `json:"tool"`
	Args       map[string]any `json:"args"`
	PatchHints []string       `json:"patchHints,omitempty"`
}

// DestructionLoss enumerates the categories of state a destructive
// operation removes. Empty fields are omitted from JSON so the wire
// shape is compact.
type DestructionLoss struct {
	ServiceStacks   []string `json:"serviceStacks,omitempty"`
	LocalFiles      []string `json:"localFiles,omitempty"`
	UncommittedCode bool     `json:"uncommittedCode,omitempty"`
	// Projects are whole Zerops project IDs a destructive op deletes
	// (launch-production reset with launchKey deletes the orphan target
	// project, not just the local state file).
	Projects []string `json:"projects,omitempty"`
	// Containers are pool containers a destructive op deletes, by lease
	// alias, each with its /var/www (lowering a pool's maxContainers).
	Containers []string `json:"containers,omitempty"`
	// ServiceIDs are the ids ServiceStacks are deleted by, read directly —
	// never resolved from a hostname through the lagging search (pool-retire).
	ServiceIDs []string `json:"serviceIds,omitempty"`
	// UnsavedWork names the work on a service or a copy that its origin
	// lacks: gone with it, or for pool-retire kept in the bundle it writes
	// first.
	UnsavedWork []string `json:"unsavedWork,omitempty"`
	// NotKept names what no copy keeps (pool-retire: .env files, the
	// service's own URLs, ignored files, git config and hooks).
	NotKept []string `json:"notKept,omitempty"`
}

// DestructiveAck is the agent-supplied acknowledgment that a destructive
// operation may proceed. Sent on the second call after the first call
// returns ErrDiagnosisRequired with a DiagnosedDestruction payload. Set
// comparison on AcknowledgedTargets — order doesn't matter, but every
// target the handler diagnoses must appear (and no extras).
//
// DiagnosedFailureClass is optional today (Phase 3.2 ships it without
// hard enforcement); Phase 4 escalates to required-match if the eval
// suggests agents are treating the ack as a checkbox. The class string
// matches topology.FailureClass values ("build", "start", etc.).
type DestructiveAck struct {
	Operation             string   `json:"operation"`
	AcknowledgedTargets   []string `json:"acknowledgedTargets"`
	DiagnosedFailureClass string   `json:"diagnosedFailureClass,omitempty"`
}

// ValidateDestructiveAck returns nil when ack matches expected; otherwise
// a typed PlatformError carrying ErrDiagnosisRequired so callers can
// convert it through the existing error-wire pipeline. Callers attach a
// WouldDestroy block to the error response separately (see WithWouldDestroy).
//
// Match semantics:
//   - Operation must equal expected.Operation exactly.
//   - AcknowledgedTargets must be a set-equal match for expected.Targets
//     (order-insensitive, no extras, no missing entries).
//   - DiagnosedFailureClass is NOT enforced here in Phase 3.1; Phase 4
//     escalates if the eval suggests agents skip diagnosis.
func ValidateDestructiveAck(ack *DestructiveAck, expected DiagnosedDestruction) error {
	if ack == nil {
		return platform.NewPlatformError(
			platform.ErrDiagnosisRequired,
			fmt.Sprintf("%s requires confirmDestructive after diagnosis", expected.Operation),
			suggestionForFirstCallRefusal(expected),
		)
	}
	if ack.Operation != expected.Operation {
		return platform.NewPlatformError(
			platform.ErrDiagnosisRequired,
			fmt.Sprintf("confirmDestructive.operation=%q does not match expected %q", ack.Operation, expected.Operation),
			"Set confirmDestructive.operation to the operation field on the wouldDestroy payload.",
		)
	}
	if !targetSetsEqual(ack.AcknowledgedTargets, expected.Targets) {
		return platform.NewPlatformError(
			platform.ErrDiagnosisRequired,
			fmt.Sprintf("confirmDestructive.acknowledgedTargets %v does not match expected %v", sortedCopy(ack.AcknowledgedTargets), sortedCopy(expected.Targets)),
			mismatchSuggestion(expected),
		)
	}
	return nil
}

// mismatchSuggestion: targets of unsaved work carry its mark, so a mismatch
// may be work written after the person agreed, and they have to hear of it.
func mismatchSuggestion(expected DiagnosedDestruction) string {
	if expected.Operation != poolRetireOperation && len(expected.Loss.UnsavedWork) > 0 {
		return "The work may have changed since the last answer. " +
			"If the mark keeps changing, stop the app that writes to these files. " +
			"Read the work again before asking for confirmation. " + workSuggestion(expected)
	}
	return "Acknowledge every target on the wouldDestroy.targets list, no extras."
}

// targetSetsEqual returns true when a and b contain the same hostnames
// regardless of order, with no duplicates affecting the comparison.
func targetSetsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sa := sortedCopy(a)
	sb := sortedCopy(b)
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return true
}

func sortedCopy(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	sort.Strings(out)
	return out
}

// WithWouldDestroy attaches a structured DiagnosedDestruction block to the
// error response. Used by destructive-tool handlers (zerops_import
// override, future env-set/delete) to populate the first-call refusal so
// the agent has a machine-readable description of what would be erased.
func WithWouldDestroy(d *DiagnosedDestruction) ErrorOption {
	return func(w *ErrorWire) {
		if d == nil {
			return
		}
		// Defensive copy on Targets so handler-side mutation can't reach
		// the wire shape.
		copyTargets := make([]string, len(d.Targets))
		copy(copyTargets, d.Targets)
		out := *d
		out.Targets = copyTargets
		w.WouldDestroy = &out
	}
}

// JoinTargets returns a human-readable comma-separated list of targets.
// Used by error-message construction in destructive-tool handlers.
func (d DiagnosedDestruction) JoinTargets() string {
	return strings.Join(d.Targets, ", ")
}

// suggestionForFirstCallRefusal builds the agent-facing suggestion string
// for the ack==nil case: a one-line restate of "read logs first" plus a
// copy-paste JSON snippet of the next tool call. Pre-fix the agent had to
// hand-construct the ack payload from the wouldDestroy shape; reading the
// suggestion now produces a directly executable retry.
//
// Operation→tool mapping is centralized so each new destructive operation
// (env-set, env-delete, ...) drops in one switch arm and the snippet
// stays in sync with the actual handler signature.
func suggestionForFirstCallRefusal(expected DiagnosedDestruction) string {
	const fallback = "Read zerops_events for the targets (failed/never-started services have no runtime logs), then re-call with confirmDestructive matching wouldDestroy."
	switch expected.Operation {
	case poolShrinkOperation:
		return poolShrinkSuggestion(expected)
	case poolRetireOperation:
		return poolRetireSuggestion(expected)
	case deletePoolOperation, deleteDevOperation:
		return workSuggestion(expected)
	case importOverrideOperation:
		if len(expected.Loss.UnsavedWork) > 0 {
			text := workSuggestion(expected)
			if expected.Then != "" {
				text = "Read zerops_events for a service that failed: " + expected.Then + ". " + text
			}
			return text
		}
	}
	if expected.Retry == nil {
		// A failed-*/stuck-building target (R2): no ready-made re-import —
		// read the timeline first, then the non-gated corrective is Then
		// (a plain zerops_deploy), never a re-import.
		if expected.Then != "" {
			return fmt.Sprintf("Read zerops_events for the targets first (failed/never-started services have no runtime logs) — recovery is never a re-import; once diagnosed, retry with %s.", expected.Then)
		}
		return fallback
	}
	tool, paramPrefix := retryShapeFor(expected.Operation)
	if tool == "" {
		return fallback
	}
	if expected.Retry.Args["override"] == true {
		paramPrefix = "override=true "
	}
	type ackPayload struct {
		Operation           string   `json:"operation"`
		AcknowledgedTargets []string `json:"acknowledgedTargets"`
	}
	blob, err := json.Marshal(ackPayload{
		Operation:           expected.Operation,
		AcknowledgedTargets: append([]string{}, expected.Targets...),
	})
	if err != nil {
		return fallback
	}
	return fmt.Sprintf("After reading zerops_events, retry with: %s %sconfirmDestructive=%s", tool, paramPrefix, string(blob))
}

// retryShapeFor maps an Operation token to the tool call shape used by
// the suggestion text. Empty tool means "no recipe yet for this
// operation" — caller falls back to generic guidance.
//
// Add new destructive operations here as they land (env-set, env-delete).
func retryShapeFor(operation string) (tool, paramPrefix string) {
	shape, ok := retryShapes[operation]
	if !ok {
		return "", ""
	}
	return shape.tool, shape.paramPrefix
}

var retryShapes = map[string]struct {
	tool        string
	paramPrefix string
}{
	importOverrideOperation: {tool: "zerops_import"},
	launchResetOperation:    {tool: "zerops_workflow", paramPrefix: `action="reset" workflow="launch-production" productionProjectName="<your-target-name>" `},
}

// poolShrinkSuggestion is the first-call refusal of lowering a pool's
// maxContainers over a lease: what goes and whose it is, the corrective that
// keeps the leases (Then), and the acknowledgment that deletes them anyway.
func poolShrinkSuggestion(expected DiagnosedDestruction) string {
	parts := make([]string, 0, len(expected.Diagnoses))
	for _, d := range expected.Diagnoses {
		parts = append(parts, d.Hostname+" ("+d.Cause+")")
	}
	parts = append(parts, expected.Loss.UnsavedWork...)
	ack, err := json.Marshal(struct {
		Operation           string   `json:"operation"`
		AcknowledgedTargets []string `json:"acknowledgedTargets"`
	}{expected.Operation, append([]string{}, expected.Targets...)})
	if err != nil {
		return "Re-call with confirmDestructive matching wouldDestroy."
	}
	text := "Lowering the pool's maxContainers deletes its highest-numbered containers above the new maximum, leased ones included, each with its /var/www: " +
		strings.Join(parts, ", ") + ". "
	if expected.Then != "" {
		text += expected.Then + ". "
	}
	if len(expected.Loss.UnsavedWork) > 0 {
		text += "Tell the person what this deletes. "
	}
	return text + "To lower it anyway, re-send the same call with confirmDestructive=" + string(ack) + "."
}
