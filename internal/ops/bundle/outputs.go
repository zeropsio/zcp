package bundle

import (
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
)

// ExportBundle is the generator output for the export-buildFromGit
// workflow. Self-referential single-repo shape per export plan §3.1:
// zerops-project-import.yaml + zerops.yaml + code, all checked into
// ONE git repo. ImportYAML and ZeropsYAML are file contents the agent
// writes at repo root before publishing via git-push.
//
// Atom corpus references-fields entry points:
//   - bundle.ExportBundle.ImportYAML
//   - bundle.ExportBundle.ZeropsYAML
//   - bundle.ExportBundle.Warnings
//
// Pinned by internal/workflow/atom_reference_field_integrity_test.go.
type ExportBundle struct {
	ImportYAML       string
	ZeropsYAML       string
	ZeropsYAMLSource string // "live" | "scaffolded"
	RepoURL          string
	TargetHostname   string
	SetupName        string
	Classifications  map[string]topology.SecretClassification
	Warnings         []string
	Errors           []schema.ValidationError
}

// LaunchBundle is the composer output for launch-production. Same
// general shape as ExportBundle but specialized for the launch flow:
// prod-tier transforms applied (HA promotion, shared cpuMode,
// minContainers), source snapshot hashes recorded for immutability
// guard.
//
// SourceSnapshot is the immutability guard substrate: BuildLaunch
// records a deterministic digest of source state at compose-time; the
// workflow handler re-computes before mutation and rejects on drift
// (P-LP-3).
type LaunchBundle struct {
	ImportYAML        string
	TargetProjectName string
	SourceProjectID   string
	SourceSnapshot    SourceSnapshot
	SourceIncomplete  bool
	Classifications   map[string]topology.SecretClassification
	// ManagedDeps is the structured per-dep wiring state (one entry per
	// promoted managed dep, deduped). The PR-4 unreferenced warning
	// derives from the same scan; the ready-to-launch preview surfaces
	// Referenced so exclusion can be recommended pre-mutation.
	ManagedDeps []ManagedDepReference
	// ManagedHostnames are the managed services ImportYAML creates, in import
	// order.
	ManagedHostnames []string
	// Boxes are the hostnames of the Zerops Boxes the bundle carries — each
	// one a launched runtime reads (P-LP-19) — in import order. A pool, or
	// a Box it leaves out, is named in Warnings instead.
	Boxes    []string
	Warnings []string
	Errors   []schema.ValidationError
}

// SourceSnapshot is a deterministic digest of source state at the
// moment BuildLaunch composed the bundle. Used by the workflow
// handler's source-immutability guard: re-compute these hashes before
// invoking ProjectAdminClient.CreateAndImportProject; if any field
// changed, publish is rejected with a `source-drift` blocker.
type SourceSnapshot struct {
	// Each source runtime contributes its name and commit or file digest.
	GitCommitSHA     string `json:"gitCommitSha,omitempty"`
	ZeropsYAMLSHA256 string `json:"zeropsYamlSha256,omitempty"`
	// ProjectEnvsDigest covers the source variables before classification.
	ProjectEnvsDigest string `json:"projectEnvsDigest,omitempty"`
	// ServiceListDigest includes each runtime's own variables and scale.
	ServiceListDigest string `json:"serviceListDigest,omitempty"`
}
