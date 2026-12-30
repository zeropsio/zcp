package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// refuseKeptService refuses an agent tool's write to hostname when, in a
// Mate, the preview machinery keeps it (docs/spec-mate.md §2.8e "Only zcp
// writes them"): a change's preview, a service whose mark decodes, for every
// write; for a deploy, which names its source in deployFrom ("" for any other
// write), also a stage half (docs/spec-workflows.md §8 DP-8) — a stage a pair
// records or, from a lease, any app runtime. Nil outside a Mate, for any other
// service, and for a hostname the project lacks, which the tool itself
// reports. A mark that cannot be read refuses too, with the read's class: the
// write is never made on a guess.
func refuseKeptService(ctx context.Context, client platform.Client, projectID, stateDir string, mate bool, hostname, deployFrom string) error {
	if !mate || hostname == "" {
		return nil
	}
	if deployFrom != "" {
		if meta, _ := workflow.FindServiceMeta(stateDir, hostname); meta != nil {
			if _, stage := meta.StageFor(hostname); stage {
				return keptStageRefusal(stateDir, hostname)
			}
		}
	}
	fromLease := deployFrom != "" && isLease(stateDir, deployFrom)
	if !fromLease && !topology.CanBePreviewName(hostname) {
		return nil
	}
	svc, err := ops.LookupService(ctx, client, projectID, hostname)
	if err != nil {
		var pe *platform.PlatformError
		if errors.As(err, &pe) && pe.Code == platform.ErrServiceNotFound {
			return nil
		}
		return keptReadFailed(hostname, err)
	}
	if topology.CanBePreviewName(hostname) {
		previews, err := ops.ReadPreviewServices(ctx, client, []platform.ServiceStack{*svc})
		if err != nil {
			return keptReadFailed(hostname, err)
		}
		if len(previews) > 0 {
			mark := previews[0].Mark
			return platform.NewPlatformError(platform.ErrInvalidUsage,
				fmt.Sprintf("%s is a change's preview (#%d) that zcp keeps: no agent tool deploys, starts, stops, restarts, scales or deletes it, or changes its variables or subdomain", hostname, mark.Number),
				"Leave it to zcp: it builds a change's preview when the person accepts the change, and stops or deletes it with its change. Its logs, its build log and zerops_check_log stay open to read.")
		}
	}
	if fromLease {
		typ := svc.ServiceStackTypeInfo.ServiceStackTypeVersionName
		if !topology.IsPoolOrSandboxType(typ) && !topology.IsManagedService(typ) {
			return keptStageRefusal(stateDir, hostname)
		}
	}
	return nil
}

// keptStageRefusal names who deploys a Mate's stage half (DP-8).
func keptStageRefusal(stateDir, hostname string) error {
	if hosts, err := awaitedServices(stateDir); err != nil {
		return keptReadFailed(hostname, err)
	} else if len(hosts) > 0 {
		return platform.NewPlatformError(platform.ErrInvalidUsage, fmt.Sprintf("Only zcp deploys %s in this Mate.", hostname), mainWaitWords(hosts))
	}
	return platform.NewPlatformError(platform.ErrInvalidUsage,
		fmt.Sprintf("%s is a stage, its part's main's preview, and in a Mate zcp alone deploys it: the preview pass keeps it on main", hostname),
		"Where its deploy of main failed and what it lacked is in place now, zerops_standup builds main there again. zcp builds a change's preview when the person accepts the change. Before that the person tries the work on the lease's dev server: start it with zerops_dev_server and hand the Draft over, whose card opens it. A repository's tests run in its CI on the change's pull request.")
}

// keptReadFailed is a write refused because whether zcp keeps hostname could
// not be read. It keeps the read's own class, so a wait can tell a
// timeout from a refusal.
func keptReadFailed(hostname string, err error) error {
	message := fmt.Sprintf("could not read whether %s is a change's preview zcp keeps, so nothing was changed: %v", hostname, err)
	failed := platform.NewPlatformError(platform.ErrAPIError, message, "Call again once the read answers.")
	var read *platform.PlatformError
	if errors.As(err, &read) {
		copied := *read
		copied.Message, copied.Suggestion = failed.Message, failed.Suggestion
		failed = &copied
	}
	failed.Cause = err
	return failed
}

// passPreviews is services without a change's previews: in a Mate every
// reader of the project's services but the preview machinery passes them by,
// so a marked service is never a pair, a part or a tier's service
// (docs/spec-mate.md §2.8e). Outside a Mate it is services as given. A mark
// that cannot be read is the error.
func passPreviews(ctx context.Context, client platform.Client, mate bool, services []platform.ServiceStack) ([]platform.ServiceStack, error) {
	if !mate {
		return services, nil
	}
	previews, err := ops.ReadPreviewServices(ctx, client, services)
	if err != nil {
		return nil, fmt.Errorf("pass previews by: %w", err)
	}
	marked := ops.PreviewHostnames(previews)
	return slices.DeleteFunc(slices.Clone(services), func(svc platform.ServiceStack) bool { return marked[svc.Name] }), nil
}
