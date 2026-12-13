package ops

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// StageCheckMarkKey is the variable a stage check service carries: the
// alias of the lease it checks, so a leftover is attributable to its lease
// (docs/spec-mate.md §2.8e Stage check).
const StageCheckMarkKey = "ZCP_STAGE_CHECK"

// stageCheckSuffix ends every stage check hostname. A hostname ending in a
// letter never has a preview's shape (<part>c<number>), so a check is never
// read as a change's preview.
const stageCheckSuffix = "chk"

// stageCheckHostnameMax is Zerops's hostname limit.
const stageCheckHostnameMax = 25

// stageCheckDeleteBudget bounds one deletion of a check service: Zerops's
// delete process is waited for at most this long, and one that runs on is
// named by its process id.
const stageCheckDeleteBudget = 5 * time.Minute

// stageCheckIDLen is the length of a check's own id in its hostname.
const stageCheckIDLen = 4

// StageCheckHostname is the hostname of one stage check of the lease alias
// (<pool>-<number>) whose own id is id: the pool's name, cut to fit, its
// container number, the id and "chk". The lease is readable in the name, and
// each check has a name of its own, so a leftover still being deleted never
// holds the next check's.
func StageCheckHostname(alias, id string) string {
	pool, number, found := strings.Cut(alias, "-")
	if !found {
		number = ""
	}
	room := max(stageCheckHostnameMax-len(number)-len(id)-len(stageCheckSuffix), 1)
	if len(pool) > room {
		pool = pool[:room]
	}
	return pool + number + id + stageCheckSuffix
}

// UnusedStageCheckHostname is a check name of alias that no service in the
// listing holds, its id drawn from next: a draw that repeats an earlier
// check's id, one still being deleted among them, is drawn again.
func UnusedStageCheckHostname(services []platform.ServiceStack, alias string, next func() string) string {
	for {
		host := StageCheckHostname(alias, next())
		if _, err := FindService(services, host); err != nil {
			return host
		}
	}
}

// NewStageCheckID is one check's own id: stageCheckIDLen lowercase letters,
// so it never reads as part of the container number before it.
func NewStageCheckID() string {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	b := make([]byte, stageCheckIDLen)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = letters[int(b[i])%len(letters)]
	}
	return string(b)
}

// ImportStageCheck imports the stage check service of the lease alias: the
// stage's type, one container, the lease's mark and no subdomain — a private
// service nobody is given an address of. It is set up as a change's preview
// is (ImportPreviewService), so it builds and starts as Accept's will. Its import processes are waited for,
// bounded; a failure names the service.
func ImportStageCheck(ctx context.Context, client platform.Client, projectID, hostname, serviceType, alias string) error {
	return importOneService(ctx, client, projectID, map[string]any{
		"hostname":      hostname,
		"type":          serviceType,
		"minContainers": 1,
		"maxContainers": 1,
		"envVariables":  map[string]string{StageCheckMarkKey: alias},
	})
}

// StageCheckAliasOf is the lease alias svc's mark names: ok false for a
// service that carries no mark, which is never a stage check service.
func StageCheckAliasOf(ctx context.Context, client platform.Client, svc platform.ServiceStack) (string, bool, error) {
	if !strings.HasSuffix(svc.Name, stageCheckSuffix) || svc.IsSystem() {
		return "", false, nil
	}
	envs, err := client.GetServiceEnv(ctx, svc.ID)
	if err != nil {
		return "", false, fmt.Errorf("read the mark of %s: %w", svc.Name, err)
	}
	for _, env := range envs {
		if env.Key == StageCheckMarkKey && env.Content != "" {
			return env.Content, true, nil
		}
	}
	return "", false, nil
}

// DeleteStageCheck deletes a stage check service and waits for Zerops's
// delete process, bounded by stageCheckDeleteBudget, on a context of its own:
// the check that created it deletes it whatever ended the check. A failure
// names the service and the process.
func DeleteStageCheck(ctx context.Context, client platform.Client, svc platform.ServiceStack) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stageCheckDeleteBudget)
	defer cancel()
	process, err := client.DeleteService(ctx, svc.ID)
	if err != nil {
		return fmt.Errorf("delete the stage check %s: %w", svc.Name, err)
	}
	if process == nil || process.ID == "" {
		return nil
	}
	waited, err := WaitProcesses(ctx, client, []string{process.ID}, nil)
	switch {
	case err != nil:
		return fmt.Errorf("delete the stage check %s: Zerops's process %s could not be followed: %w", svc.Name, process.ID, err)
	case waited.TimedOut:
		return fmt.Errorf("delete the stage check %s: Zerops's process %s was still running: %s", svc.Name, process.ID, waited.Message)
	}
	for _, p := range waited.Processes {
		if p.FailReason != nil || strings.EqualFold(p.Status, "FAILED") {
			reason := p.Status
			if p.FailReason != nil {
				reason = *p.FailReason
			}
			return fmt.Errorf("delete the stage check %s: Zerops's process %s failed: %s", svc.Name, process.ID, reason)
		}
	}
	return nil
}

// DeleteStageChecks starts deleting every stage check service among
// services whose lease ended answers true for, by the lease its mark names,
// and waits for none: a release or a pass never waits on Zerops, and the
// next reader sees whether it is gone. A service already being deleted is
// passed by. Each one it could not read or start deleting is a line.
func DeleteStageChecks(ctx context.Context, client platform.Client, services []platform.ServiceStack, ended func(alias string) bool) []string {
	var lines []string
	for _, svc := range services {
		if deleting := platform.ServiceDeleting(svc.Status); deleting {
			continue
		}
		alias, ok, err := StageCheckAliasOf(ctx, client, svc)
		switch {
		case err != nil:
			lines = append(lines, err.Error())
			continue
		case !ok || !ended(alias):
			continue
		}
		if _, err := client.DeleteService(context.WithoutCancel(ctx), svc.ID); err != nil {
			lines = append(lines, fmt.Sprintf("start deleting the stage check %s: %v", svc.Name, err))
		}
	}
	return lines
}

// DeleteLeaseStageCheck deletes the stage check service of the lease alias,
// if one is left: the lease's end ends its check (docs/spec-mate.md §2.8e).
// A failure is a note, never a reason to keep the lease.
func DeleteLeaseStageCheck(ctx context.Context, client platform.Client, projectID, alias string) string {
	if client == nil {
		return ""
	}
	services, err := ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		return fmt.Sprintf("could not read whether %s left a stage check: %v", alias, err)
	}
	// Each check has a name of its own: the mark finds every one the lease
	// left.
	lines := DeleteStageChecks(ctx, client, services, func(a string) bool { return a == alias })
	return strings.Join(lines, "; ")
}

// VerifyStageCheck runs zerops_verify's checks on the stage check service svc,
// resolved by the caller from a direct listing (a search lags the import):
// a private service, so no public address is asked of it.
func VerifyStageCheck(ctx context.Context, client platform.Client, fetcher platform.LogFetcher, httpClient HTTPDoer, projectID string, svc platform.ServiceStack) (*VerifyResult, error) {
	access := PublicAccessInput{Record: topology.PublicAccessRecord{Intent: topology.PublicAccessNone}}
	return verifyService(ctx, client, fetcher, httpClient, projectID, &svc, RuntimeMeta{}, access)
}

// ErrStageCheckTaken is a check hostname held by a service that is no stage
// check: zcp never deletes a service it did not mark.
var ErrStageCheckTaken = errors.New("the stage check's hostname is held by a service zcp did not create")

// DeleteOwnStageCheck deletes the check service named hostname, if it is
// there, and waits for the delete: the end of the check of alias that
// created it. A service of that name without the mark of alias is refused
// (ErrStageCheckTaken); one already being deleted is on its way out.
func DeleteOwnStageCheck(ctx context.Context, client platform.Client, services []platform.ServiceStack, hostname, alias string) error {
	for _, svc := range services {
		if svc.Name != hostname || platform.ServiceDeleting(svc.Status) {
			continue
		}
		marked, ok, err := StageCheckAliasOf(ctx, client, svc)
		switch {
		case err != nil:
			return err
		case !ok || marked != alias:
			return fmt.Errorf("%s: %w", hostname, ErrStageCheckTaken)
		}
		return DeleteStageCheck(ctx, client, svc)
	}
	return nil
}
