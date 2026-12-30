package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

const (
	deletePoolOperation = "delete-pool"
	deleteDevOperation  = "delete-dev"
)

type deleteConfig struct{ copies func() ops.LeaseDeps }

// DeleteOption configures zerops_delete.
type DeleteOption func(*deleteConfig)

// WithDeletedCopies makes zerops_delete name the work a pool's copies or a dev
// service hold before it deletes them (docs/spec-workflows.md §8 DR-1).
func WithDeletedCopies(deps func() ops.LeaseDeps) DeleteOption {
	return func(c *deleteConfig) { c.copies = deps }
}

// WithScaledCopies is WithDeletedCopies for lowering a pool's maxContainers
// (docs/spec-workflows.md §8 PS-7).
func WithScaledCopies(deps func() ops.LeaseDeps) ScaleToolOption {
	return func(c *scaleToolConfig) { c.copies = deps }
}

// WithReplacedCopies is WithDeletedCopies for an import that replaces the
// service (docs/spec-workflows.md §8 DR-3).
func WithReplacedCopies(deps func() ops.LeaseDeps) ImportOption {
	return func(c *importConfig) { c.copies = deps }
}

// deletedCopies is the work that goes with svc: each target with work carries
// its mark (ops.MarkedTarget), so a confirmation given for it covers that work
// and nothing written since. No UnsavedWork means nothing would be lost.
func deletedCopies(ctx context.Context, deps ops.LeaseDeps, svc *platform.ServiceStack) (DiagnosedDestruction, error) {
	var loss DiagnosedDestruction
	if deps.StateDir == "" {
		return loss, nil
	}
	loss.Loss.ServiceIDs = []string{svc.ID}
	if topology.IsPoolType(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName) {
		loss.Operation = deletePoolOperation
		copies, err := ops.ReadPoolWork(ctx, deps, svc)
		if err != nil {
			return loss, fmt.Errorf("read what deleting %s would lose: %w", svc.Name, err)
		}
		loss.addCopies(copies)
		return loss, nil
	}
	meta, err := workflow.FindServiceMeta(deps.StateDir, svc.Name)
	if err != nil {
		return loss, fmt.Errorf("read the service record before deleting %s: %w", svc.Name, err)
	}
	// A service zcp has no record of is read too: anybody could have worked in
	// it. A database or a storage has no working copy.
	if meta != nil && !meta.IsOneContainerDev(svc.Name) || topology.IsManagedService(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName) {
		return loss, nil
	}
	// No version ever ran, so there is no container to hold anything.
	if !svc.IsLive() {
		if ran, err := ops.EverRan(ctx, deps.Client, *svc); err != nil || !ran {
			return loss, err
		}
	}
	loss.Operation = deleteDevOperation
	work := ops.ReadDevWork(ctx, deps, svc.Name, poolMigrateCodeRoot(meta))
	held := devWorkNames(work)
	target := ops.MarkedTarget(svc.Name, work.Mark(len(held) > 0))
	loss.Targets, loss.Loss.Containers = []string{target}, []string{svc.Name}
	for _, name := range held {
		loss.Loss.UnsavedWork = append(loss.Loss.UnsavedWork, svc.Name+": "+name)
	}
	return loss, nil
}

func devWorkNames(work ops.DevWork) []string {
	held := poolRetireBlocking(work.Census)
	if c := work.Census; c != nil {
		if r := c.ReflogOnly; r != nil && r.Count > 0 {
			held = append(held, fmt.Sprintf("%d commits only a reflog reaches", r.Count))
		}
	}
	if n := len(work.Loose); n > 0 {
		held = append(held, fmt.Sprintf("%d files and folders in no repository (%s)", n, strings.Join(work.Loose[:min(n, 10)], ", ")))
	}
	if work.Unread != "" {
		held = append(held, "zcp could not read everything ("+work.Unread+")")
	}
	return held
}

func (loss *DiagnosedDestruction) addCopies(copies []ops.CopyWork) {
	for _, c := range copies {
		loss.Targets = append(loss.Targets, c.Target())
		if !slices.Contains(loss.Loss.Containers, c.Alias) {
			loss.Loss.Containers = append(loss.Loss.Containers, c.Alias)
		}
		if c.Mark == "" {
			continue
		}
		name := c.Alias
		if c.Branch != "" {
			name += " (" + c.Branch + ")"
		}
		loss.Loss.UnsavedWork = append(loss.Loss.UnsavedWork, name+": "+c.Text)
	}
}

// workSuggestion names the work the person has to agree to lose, and the
// confirmation that covers exactly that.
func workSuggestion(loss DiagnosedDestruction) string {
	ack, err := json.Marshal(DestructiveAck{Operation: loss.Operation, AcknowledgedTargets: loss.Targets})
	if err != nil {
		return "Tell the person what would be lost, then re-call with confirmDestructive matching wouldDestroy."
	}
	return "Tell the person what would be lost. " + strings.Join(loss.Loss.UnsavedWork, ". ") +
		". Only if they agree to lose it, repeat the call with confirmDestructive=" + string(ack)
}
