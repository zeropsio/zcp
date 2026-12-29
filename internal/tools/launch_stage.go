// Package tools — launch-token staging (single-token launch lifecycle,
// plans/archive/launch-single-token-lifecycle-2026-06-11.md).
//
// The protocol: the launch-window token is resolved ONCE per mutation —
// either the user's integration token enters the conversation exactly
// once (the launchKey-bearing mutation call), or, on the delegated path
// (plans/archive/token-delegation-implementation-spec-2026-07-10.md), it enters
// zero times because ZCP mints it itself from a one-time platform
// delegation. Either way the mutation immediately stages the resolved
// token as a SERVICE-scope SECRET on the source push service — staged
// strictly BEFORE the irreversible project create, so a staging failure
// aborts with nothing to clean up. From then on every launch-window operation
// (prod-ops, pipeline resume, reset, confirm-production) resolves the
// token from the staged secret instead of re-asking; the GitHub Actions
// repo-secret conveyance reads the same env over ssh.
//
// Each launch stages under a name of its own (ops.LaunchTokenKey) and deletes
// only that one. An older zcp staged every launch's token under one name
// (ops.LaunchTokenEnvKey), where the newest replaced the others: a call may try
// that copy, but it is never conveyed, because nothing says whose token it is.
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
	"github.com/zeropsio/zcp/internal/workflow"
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
func stageLaunchToken(ctx context.Context, client platform.Client, projectID, pushHostname, launchID, token string) error {
	svc, err := ops.LookupService(ctx, client, projectID, pushHostname)
	if err != nil {
		return fmt.Errorf("locate push-source service %q: %w", pushHostname, err)
	}
	key := ops.LaunchTokenKey(launchID)
	if _, err := ops.EnvSetService(ctx, client, svc.ID, key, token, true); err != nil {
		return fmt.Errorf("write %s secret on %q: %w", key, pushHostname, err)
	}
	return nil
}

// unrecordedLaunch refuses to go on with a launch whose record could not be
// written before next; left says what the call leaves behind.
func unrecordedLaunch(corpus []workflow.KnowledgeAtom, stateDir string, state *launchState, next, left string, err error) *mcp.CallToolResult {
	_ = appendAuditLog(stateDir, launchAuditEntry{
		LaunchID:          state.LaunchID,
		Action:            "publish-rejected",
		SourceProjectID:   state.SourceProjectID,
		TargetProjectName: state.TargetProjectName,
		Result:            "failure",
		ErrorMessage:      "write launch state before " + next + ": " + err.Error(),
	})
	return launchFailedResponse(corpus, topology.BlockerCategoryOther, "launch-state-write-failed",
		fmt.Sprintf("Recording the launch before %s failed: %v. %s; re-call once the state directory is writable.", next, err, left))
}

// takeStagedToken takes the staged tokens of one service for a launch that
// stages one or ends, and for a retire that deletes the service. It is held
// until the launch's own record is written, so whoever takes it next sees every
// launch that has a token there. When another call holds it, the refusal
// answers instead. release may be called more than once.
func takeStagedToken(stateDir, projectID, host string) (release func(), refusal *mcp.CallToolResult) {
	if host == "" {
		return func() {}, nil
	}
	lock, err := tryLaunchLock(stateDir, "token-"+generateLaunchID(projectID, host))
	if errors.Is(err, errLaunchHeld) {
		return nil, convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("another launch of %q is staging or clearing its launch token, or a retire is deleting the service, so this call changed nothing", host),
			"Call again in a few seconds; while the other launch is being reset, once its project is deleted, and during a retire, once it ends.",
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
	// neededBy are the other launches the token an older zcp staged stays for.
	neededBy []string
}

// stays says that the token an older zcp staged is kept and for whom, "" when
// it is not.
func (e stagedTokenEnd) stays(host string) string {
	if len(e.neededBy) == 0 {
		return ""
	}
	return fmt.Sprintf("The %s secret an older zcp staged on %s stays, because %s may still read it; the last of these launches to be confirmed or reset deletes it.",
		ops.LaunchTokenEnvKey, host, strings.Join(e.neededBy, " and "))
}

// tokenService is the id of the service host, "" when the project no longer has
// it: the secrets staged there went with it.
func tokenService(ctx context.Context, client platform.Client, projectID, host string) (string, error) {
	// A failed list request can also answer ErrServiceNotFound.
	services, err := ops.ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		return "", fmt.Errorf("locate push-source service %q: %w", host, err)
	}
	svc, err := ops.FindService(services, host)
	var pe *platform.PlatformError
	if errors.As(err, &pe) && pe.Code == platform.ErrServiceNotFound {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("find push-source service %q: %w", host, err)
	}
	return svc.ID, nil
}

// unstageLaunchToken deletes the token state's launch staged under its own
// name. One that is not there is no error.
func unstageLaunchToken(ctx context.Context, client platform.Client, state *launchState) (deleted bool, err error) {
	host := state.tokenHost()
	if host == "" {
		return false, nil
	}
	service, err := tokenService(ctx, client, state.SourceProjectID, host)
	if err != nil || service == "" {
		return false, err
	}
	key := ops.LaunchTokenKey(state.LaunchID)
	if deleted, err = ops.EnvDeleteServiceKeyIfPresent(ctx, client, service, key); err != nil {
		return false, fmt.Errorf("delete %s secret on %q: %w", key, host, err)
	}
	return deleted, nil
}

// mayHaveStaged reports whether an attempt of the launch may have staged a
// token. A preview stages none.
func (s *launchState) mayHaveStaged() bool {
	return s.tokenHost() != "" && s.Status != topology.LaunchStatusReadyToLaunch
}

// clearEarlierToken ends an earlier attempt's use of the tokens staged on
// another service than host, before the record that names that service is
// replaced. release frees that service's tokens; it is called once the new
// record is written, and may be called more than once.
func clearEarlierToken(ctx context.Context, client platform.Client, stateDir string, corpus []workflow.KnowledgeAtom, earlier *launchState, host string) (release func(), refusal *mcp.CallToolResult) {
	if !earlier.mayHaveStaged() || earlier.tokenHost() == host {
		return func() {}, nil
	}
	release, busy := takeStagedToken(stateDir, earlier.SourceProjectID, earlier.tokenHost())
	if busy != nil {
		return nil, busy
	}
	if _, err := endStagedToken(ctx, client, stateDir, earlier); err != nil {
		release()
		return nil, launchFailedResponse(corpus, topology.BlockerCategoryOther, "launch-token-stage-failed",
			fmt.Sprintf("An earlier attempt of this launch may have left its token on %q, and it could not be deleted there: %v. Nothing was launched; re-call once that service can be reached.", earlier.tokenHost(), err))
	}
	return release, nil
}

// endStagedToken ends state's use of the staged tokens: it deletes the
// launch's own, and the one an older zcp staged once no other launch of the
// service depends on it. The caller holds the tokens (takeStagedToken).
func endStagedToken(ctx context.Context, client platform.Client, stateDir string, state *launchState) (stagedTokenEnd, error) {
	deleted, err := unstageLaunchToken(ctx, client, state)
	end := stagedTokenEnd{deleted: deleted}
	host := state.tokenHost()
	if err != nil || host == "" {
		return end, err
	}
	service, err := tokenService(ctx, client, state.SourceProjectID, host)
	if err != nil || service == "" {
		return end, err
	}
	envs, err := ops.FetchServiceEnv(ctx, client, service)
	if err != nil {
		return end, fmt.Errorf("read the staged secrets on %q: %w", host, err)
	}
	staged := make(map[string]bool, len(envs))
	for _, e := range envs {
		staged[e.Key] = true
	}
	if !staged[ops.LaunchTokenEnvKey] {
		return end, nil
	}
	if end.neededBy, err = launchesNeedingToken(stateDir, state, staged); err != nil || len(end.neededBy) > 0 {
		return end, err
	}
	old, err := ops.EnvDeleteServiceKeyIfPresent(ctx, client, service, ops.LaunchTokenEnvKey)
	if err != nil {
		return end, fmt.Errorf("delete %s secret on %q: %w", ops.LaunchTokenEnvKey, host, err)
	}
	end.deleted = end.deleted || old
	return end, nil
}

// launchesNeedingToken names the other launches of state's service that read a
// token staged there, but for those with a variable of their own in staged. A
// record it cannot read may be one of them.
func launchesNeedingToken(stateDir string, state *launchState, staged map[string]bool) ([]string, error) {
	others, unread, err := otherLaunches(stateDir, state.LaunchID)
	if err != nil {
		return nil, err
	}
	var needing []string
	for _, s := range others {
		if s.SourceProjectID == state.SourceProjectID && s.tokenHost() == state.tokenHost() && s.needsStagedToken() && !staged[ops.LaunchTokenKey(s.LaunchID)] {
			needing = append(needing, s.words())
		}
	}
	for _, path := range unread {
		needing = append(needing, "the launch whose record cannot be read ("+path+")")
	}
	return needing, nil
}

// otherLaunches reads the launch records beside launchID's. unread are the
// paths of those that could not be read.
func otherLaunches(stateDir, launchID string) (others []*launchState, unread []string, err error) {
	dir := filepath.Join(stateDir, launchStateDir)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("read the launch records: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		id := stripJSONSuffix(name)
		if !hasJSONSuffix(name) || name == launchAuditLogName || id == launchID {
			continue
		}
		s, err := readLaunchState(stateDir, id)
		switch {
		case errors.Is(err, ErrLaunchStateMissing):
		case err != nil:
			unread = append(unread, filepath.Join(dir, name))
		default:
			others = append(others, s)
		}
	}
	return others, unread, nil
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
	return s.WindowClosedAt.IsZero() && s.mayHaveStaged() && !refused
}

// launchKeyFromStage resolves the launch-window token from the staged
// service secret — the T2 read every launch-window operation (prod-ops,
// pipeline resume, reset, confirm-production) uses when the call
// carries no explicit launchKey. Reads the source project's env store
// through the platform API (works in container AND local mode, and
// even when the dev container is stopped — recovery paths need both),
// returns "" when the stage location or the key is absent (never staged, or
// service gone) and when the launch's window is closed. The launch's own
// token wins; without one, the token an older zcp staged is tried: Zerops
// refuses it when it is another launch's.
//
// The returned value is IN-REQUEST ONLY: callers hand it to the admin
// client factory and drop it — never logged, persisted, or echoed
// (P-LP-1 extension, pinned by the staged-token sentinel tests).
func launchKeyFromStage(ctx context.Context, client platform.Client, projectID string, state *launchState) (string, error) {
	if !state.WindowClosedAt.IsZero() {
		return "", nil
	}
	return readStagedToken(ctx, client, projectID, state.tokenHost(), ops.LaunchTokenKey(state.LaunchID), ops.LaunchTokenEnvKey)
}

// readStagedToken is the value under the first of keys that host carries, ""
// when it carries none.
func readStagedToken(ctx context.Context, client platform.Client, projectID, host string, keys ...string) (string, error) {
	if client == nil || host == "" {
		return "", nil
	}
	service, err := tokenService(ctx, client, projectID, host)
	if err != nil || service == "" {
		return "", err
	}
	envs, err := ops.FetchServiceEnv(ctx, client, service)
	if err != nil {
		return "", fmt.Errorf("read staged secret on %q: %w", host, err)
	}
	for _, key := range keys {
		for _, e := range envs {
			if e.Key != key {
				continue
			}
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
// explicit launchKey wins (P-LP-14): a token an older zcp staged may not reach
// this launch's project. A stage-READ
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
// and on the new-project explicit-launchKey path (D-5): no project was
// created, and the same launchKey can be re-supplied once the cause is fixed. mintedName is non-empty ONLY on the new-project delegated
// path (token-delegation spec §4.4 outcome-table row 3): the one-time
// delegation was already consumed minting that token, so this uses the
// shared D-7 consumed-delegation narrative instead — and phrases the
// staging failure as "not confirmed" rather than "failed", since the
// write may have already committed before the error returned.
func launchTokenStageFailedMessage(stageErr error, pushHostname, launchID, mintedName string) string {
	if mintedName == "" {
		return fmt.Sprintf(
			"Staging the launch token as a %s service secret on %q failed: %v. "+
				"Nothing was created — the staged secret is the single working copy every later launch-window call reads, so the launch refuses to proceed without it. "+
				"Fix the cause (service reachable? env write permitted?) and re-call with the same launchKey.",
			ops.LaunchTokenKey(launchID), pushHostname, stageErr)
	}
	return delegationConsumedNarrative(mintedName, fmt.Sprintf(
		"staging it as the %s service secret on %q was not confirmed (the write may have already committed before the error): %v",
		ops.LaunchTokenKey(launchID), pushHostname, stageErr))
}
