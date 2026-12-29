// Package tools — launch-token staging (single-token launch lifecycle,
// plans/archive/launch-single-token-lifecycle-2026-06-11.md).
//
// The protocol: the launch-window token is resolved ONCE per mutation —
// either the user's integration token enters the conversation exactly
// once (the launchKey-bearing mutation call), or, on the delegated path
// (plans/archive/token-delegation-implementation-spec-2026-07-10.md), it enters
// zero times because ZCP mints it itself from a one-time platform
// delegation. Either way the mutation immediately stages the resolved
// token as a SERVICE-scope SECRET (ops.LaunchTokenEnvKey =
// ZCP_LAUNCH_TOKEN) on the source push service — staged strictly BEFORE
// the irreversible project create, so a staging failure aborts with
// nothing to clean up. From then on every launch-window operation
// (prod-ops, pipeline resume, reset, confirm-production) resolves the
// token from the staged secret instead of re-asking; the GitHub Actions
// repo-secret conveyance reads the same env over ssh. The token is one per
// service, so it belongs to every launch of the service whose window is open:
// the last of them to end deletes the env (unstageLaunchToken).
package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// stageLaunchToken writes the launch-window token as a service-scope
// SECRET on the source push service (pair-keyed dev half — the same
// hostname the prodCD conveyance and the later staged reads use).
// Upsert semantics come from ops.EnvSetService (delete existing,
// recreate), so a retried mutation re-stages idempotently.
//
// P-LP-1 holds: the value flows platform-ward only; the returned error
// never echoes it (EnvSetService error paths name the key, not
// the value).
func stageLaunchToken(ctx context.Context, client platform.Client, projectID, pushHostname, token string) error {
	svc, err := ops.LookupService(ctx, client, projectID, pushHostname)
	if err != nil {
		return fmt.Errorf("locate push-source service %q: %w", pushHostname, err)
	}
	if _, err := ops.EnvSetService(ctx, client, svc.ID, ops.LaunchTokenEnvKey, token, true); err != nil {
		return fmt.Errorf("write %s secret on %q: %w", ops.LaunchTokenEnvKey, pushHostname, err)
	}
	return nil
}

// takeStagedToken takes the staged token of one service for a launch that
// stages it or ends. It is held from the read of the token or of the launch
// records until the launch's own record is written, so a launch that ends sees
// every launch the token was staged for. When another call holds it, the
// refusal answers instead. release may be called more than once.
func takeStagedToken(stateDir, projectID, host string) (release func(), refusal *mcp.CallToolResult) {
	if host == "" {
		return func() {}, nil
	}
	lock, err := tryLaunchLock(stateDir, "token-"+generateLaunchID(projectID, host))
	if errors.Is(err, errLaunchHeld) {
		return nil, convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("another launch of %q is staging or clearing its launch token, so this call changed nothing", host),
			"Call again in a few seconds; while the other launch is being reset, once its project is deleted.",
		), WithRecoveryStatus())
	}
	if err != nil {
		return nil, launchLockFailedResponse(err)
	}
	return sync.OnceFunc(lock.release), nil
}

// stagedTokenEnd is what the end of a launch did with its staged token.
type stagedTokenEnd struct {
	deleted bool
	// neededBy are the other launches the token stays for.
	neededBy []string
}

// stays says that the token is kept and for whom, "" when it is not.
func (e stagedTokenEnd) stays(host string) string {
	if len(e.neededBy) == 0 {
		return ""
	}
	return fmt.Sprintf("The staged %s secret on %s stays, because %s may still read it; the last of these launches to be confirmed or reset deletes it. A call for a launch that has a token of its own passes that as launchKey, which wins over the staged one.",
		ops.LaunchTokenEnvKey, host, strings.Join(e.neededBy, " and "))
}

// errTokenHostGone: the project's services were read and the one that holds the
// staged token is not among them, so the token is gone with it.
var errTokenHostGone = errors.New("the service is gone, and the token staged on it")

// tokenHostService is the service the token is staged on; errTokenHostGone when
// the project has none of that name.
func tokenHostService(ctx context.Context, client platform.Client, projectID, host string) (*platform.ServiceStack, error) {
	// A failed list request can also return ErrServiceNotFound.
	services, err := ops.ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		return nil, err
	}
	svc, err := ops.FindService(services, host)
	var pe *platform.PlatformError
	if errors.As(err, &pe) && pe.Code == platform.ErrServiceNotFound {
		return nil, fmt.Errorf("%w: %w", errTokenHostGone, err)
	}
	return svc, err
}

// unstageLaunchToken ends state's use of the staged token: it deletes it
// unless another launch of the service needs it. One that is not there is no
// error. The caller holds the token (takeStagedToken).
func unstageLaunchToken(ctx context.Context, client platform.Client, stateDir string, state *launchState) (stagedTokenEnd, error) {
	host := state.tokenHost()
	if host == "" {
		return stagedTokenEnd{}, nil
	}
	neededBy, err := launchesNeedingToken(stateDir, state)
	if err != nil {
		return stagedTokenEnd{}, err
	}
	end := stagedTokenEnd{neededBy: neededBy}
	if len(end.neededBy) > 0 {
		return end, nil
	}
	svc, err := tokenHostService(ctx, client, state.SourceProjectID, host)
	if errors.Is(err, errTokenHostGone) {
		return end, nil
	}
	if err != nil {
		return stagedTokenEnd{}, fmt.Errorf("locate push-source service %q: %w", host, err)
	}
	if end.deleted, err = ops.EnvDeleteServiceKeyIfPresent(ctx, client, svc.ID, ops.LaunchTokenEnvKey); err != nil {
		return stagedTokenEnd{}, fmt.Errorf("delete %s secret on %q: %w", ops.LaunchTokenEnvKey, host, err)
	}
	return end, nil
}

// sharedLaunchToken says for which other launches the token would stay if
// state's window closed now, "" when for none.
func sharedLaunchToken(stateDir string, state *launchState) string {
	neededBy, _ := launchesNeedingToken(stateDir, state)
	return stagedTokenEnd{neededBy: neededBy}.stays(state.tokenHost())
}

// launchesNeedingToken names the other launches that read the token staged for
// state. A record it cannot read may be one of them.
func launchesNeedingToken(stateDir string, state *launchState) ([]string, error) {
	dir := filepath.Join(stateDir, launchStateDir)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read the launch records: %w", err)
	}
	var needing []string
	for _, entry := range entries {
		name := entry.Name()
		launchID := stripJSONSuffix(name)
		if !hasJSONSuffix(name) || name == launchAuditLogName || launchID == state.LaunchID {
			continue
		}
		s, err := readLaunchState(stateDir, launchID)
		switch {
		case errors.Is(err, ErrLaunchStateMissing):
		case err != nil:
			needing = append(needing, "the launch whose record cannot be read ("+filepath.Join(dir, name)+")")
		case s.SourceProjectID == state.SourceProjectID && s.tokenHost() == state.tokenHost() && s.needsStagedToken():
			needing = append(needing, s.words())
		}
	}
	return needing, nil
}

// words names the launch in an answer.
func (s *launchState) words() string {
	return fmt.Sprintf("the launch of %q", s.TargetProjectName)
}

// needsStagedToken reports whether a later call of the launch reads the staged
// token. A launch into a given project that imported nothing brings its own
// token when it is made again.
func (s *launchState) needsStagedToken() bool {
	refused := s.Status == topology.LaunchStatusFailed && s.TargetClientID != "" && s.TargetProjectID == ""
	return s.WindowClosedAt.IsZero() && s.Status != topology.LaunchStatusReadyToLaunch && !refused
}

// launchKeyFromStage resolves the launch-window token from the staged
// service secret — the T2 read every launch-window operation (prod-ops,
// pipeline resume, reset, confirm-production) uses when the call
// carries no explicit launchKey. Reads the source project's env store
// through the platform API (works in container AND local mode, and
// even when the dev container is stopped — recovery paths need both).
// If the launch records no host, the key is absent or the window is closed,
// it returns "". If the recorded service is gone, it returns errTokenHostGone.
//
// The returned value is IN-REQUEST ONLY: callers hand it to the admin
// client factory and drop it — never logged, persisted, or echoed
// (P-LP-1 extension, pinned by the staged-token sentinel tests).
func launchKeyFromStage(ctx context.Context, client platform.Client, projectID string, state *launchState) (string, error) {
	host := state.tokenHost()
	if client == nil || host == "" || !state.WindowClosedAt.IsZero() {
		return "", nil
	}
	svc, err := tokenHostService(ctx, client, projectID, host)
	if err != nil {
		return "", fmt.Errorf("locate stage service %q: %w", host, err)
	}
	envs, err := ops.FetchServiceEnv(ctx, client, svc.ID)
	if err != nil {
		return "", fmt.Errorf("read staged secret on %q: %w", host, err)
	}
	for _, e := range envs {
		if e.Key == ops.LaunchTokenEnvKey {
			// A masked copy is not the token: absent, so the caller asks for launchKey.
			if e.Masked {
				return "", nil
			}
			return e.Content, nil
		}
	}
	return "", nil
}

// resolveLaunchWindowToken resolves the launch-window token for a window
// operation (prod-ops, pipeline resume, reset, confirm-production). The
// explicit launchKey wins (P-LP-14): the staged token is the one the service's
// latest launch staged, which may not reach this launch's project. A stage-READ
// error is returned distinctly, so that a transient read failure surfaces as
// "retry the read" and not as "token absent".
func resolveLaunchWindowToken(ctx context.Context, client platform.Client, projectID string, state *launchState, explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	return launchKeyFromStage(ctx, client, projectID, state)
}

// launchTokenStageFailedMessage is the shared abort message when
// staging fails. mintedName is empty on every existing-project call site
// and on the new-project explicit-launchKey path (D-5): the message
// there is the byte-for-byte original — no project was created, no
// state persisted, the same launchKey can be re-supplied once the cause
// is fixed. mintedName is non-empty ONLY on the new-project delegated
// path (token-delegation spec §4.4 outcome-table row 3): the one-time
// delegation was already consumed minting that token, so this uses the
// shared D-7 consumed-delegation narrative instead — and phrases the
// staging failure as "not confirmed" rather than "failed", since the
// write may have already committed before the error returned.
func launchTokenStageFailedMessage(stageErr error, pushHostname, mintedName string) string {
	if mintedName == "" {
		return fmt.Sprintf(
			"Staging the launch token as a %s service secret on %q failed: %v. "+
				"Nothing was created — the staged secret is the single working copy every later launch-window call reads, so the launch refuses to proceed without it. "+
				"Fix the cause (service reachable? env write permitted?) and re-call with the same launchKey.",
			ops.LaunchTokenEnvKey, pushHostname, stageErr)
	}
	return delegationConsumedNarrative(mintedName, fmt.Sprintf(
		"staging it as the %s service secret on %q was not confirmed (the write may have already committed before the error): %v",
		ops.LaunchTokenEnvKey, pushHostname, stageErr))
}
