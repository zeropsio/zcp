package ops

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/git"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// SwarmAPI is a pool orchestrator.
type SwarmAPI interface {
	Pool(ctx context.Context) (platform.SwarmPool, error)
	Containers(ctx context.Context) ([]platform.SwarmContainer, error)
	Acquire(ctx context.Context, req platform.SwarmAcquireRequest) (platform.SwarmAcquired, error)
	Release(ctx context.Context, id, lease string, reset bool) (platform.SwarmContainer, error)
	Renew(ctx context.Context, id, lease string) (platform.SwarmContainer, error)
	Delete(ctx context.Context, id, lease string) error
	Rollout(ctx context.Context) (platform.SwarmRollout, error)
	Create(ctx context.Context, count int) ([]platform.SwarmContainer, error)
	Container(ctx context.Context, id string) (platform.SwarmContainer, error)
	Stop(ctx context.Context, id, lease string) (platform.SwarmContainer, error)
	Start(ctx context.Context, id, lease string) (platform.SwarmContainer, error)
}

// SwarmFactory builds an orchestrator client.
type SwarmFactory func(baseURL, token string) SwarmAPI

// NewSwarmFactory builds orchestrator clients over hc.
func NewSwarmFactory(hc *http.Client) SwarmFactory {
	return func(baseURL, token string) SwarmAPI { return platform.NewSwarmClient(baseURL, token, hc) }
}

var _ SwarmAPI = (*platform.SwarmClient)(nil)

// LeaseDeps are what the lease operations need.
type LeaseDeps struct {
	saves       *CopySaves
	mateAcquire bool
	// draftAcquire: the acquire is zcp's own, for a Draft (DP-44), refused
	// once the branch's group holds no copy of the agent's.
	draftAcquire bool
	// callerAcquire: the acquire is for a Draft's caller, recorded as zcp's.
	callerAcquire bool
	// NewApp: the branch is what the agent wrote before it had a container,
	// so an app without a lock file is installed from its manifest (DP-14).
	NewApp bool
	// reserveBy is the latest start of a Mate acquire's reservation (DP-39);
	// zero for no bound.
	reserveBy time.Time
	Client    platform.Client
	ProjectID string
	StateDir  string
	Swarm     SwarmFactory
	// MateEnabled comes from the container runtime.
	MateEnabled bool
	// Host is the ssh alias and mount side of a lease; the zero value does neither.
	Host LeaseHost
	// SSH runs git inside a leased container by its alias; nil means no
	// checkout and no release guard (zcp outside a container).
	SSH SSHDeployer
	// ZCPRelease is the release of the zcp that takes the leases, "" for a
	// development build, which leaves each container's supervisor as it is.
	ZCPRelease string
	// Env reads one key of the container's current env; nil means the live
	// env (LiveContainerEnv).
	Env func(key string) (string, bool)
	// HQAddress is the address of the HQ this container presents itself to, read at
	// each use ("" — or nil — for none): a repository on it is checked out as
	// HQ's git user (DP-12).
	HQAddress func() string
	// StartSource reads HQ's current branch and the Mate's state HQ answers now.
	// Only the agent's acquire uses it.
	StartSource LeaseStartSource
	// PoolMain is main as the Mate's HQ holds it, which an acquire compares
	// its pools with and rebuilds them from (DP-45); its zero value compares
	// none.
	PoolMain PoolMain
	// SettleEnded releases, before an acquire of repo's branch reserves, the
	// copies of every other branch HQ answers merged or closed at their head
	// (DP-34); nil, outside a Mate, releases none.
	SettleEnded func(ctx context.Context, repo, branch string)
	// ConversationsSilent reports whether no other conversation of the Mate
	// that took lease has started a turn since the given time. One zcp knows
	// nothing of is not silent. nil: an acquire takes nobody's idle copy.
	ConversationsSilent func(lease LeaseTargetInfo, since time.Time) bool
	// PoolRepository reads the repository a pool's leases are of from the
	// pool's ServiceMeta, its one store: the clone URL ("" for none) and
	// whether it is recorded wired in the Mate's HQ. nil reads none.
	PoolRepository func(pool string) (repo string, onHQ bool)
	// PoolParts answers which part each dev pool serves, which the Draft's
	// table keys each lease's row by (DP-22). nil answers none: no value is
	// wired.
	PoolParts PoolPartsFunc
	// HQGit runs zcp's own git against the Mate's HQ in a leased container —
	// the checkout's fetch, the release guard's, a sync's push and
	// fast-forwards — and in a warm one, its clone (DP-32), as relayed
	// sessions (RelayedSSH), answered with the Mate's project key over the
	// session (DP-16): a pool stores no HQ credential. nil — outside a Mate —
	// runs that git over SSH as any other.
	HQGit git.SSHExecutor
	// HoldWarmClone starts, in a zcp process of its own, the clone of a
	// pool's repository on the Mate's HQ into the pool's free warm container
	// (LeaseWarmCloneHeld, `zcp lease warm-clone`), which holds the clone's
	// relayed session until the clone ends — longer than the process that
	// warmed the container may live (DP-32). nil — outside a Mate — warms no
	// repository on HQ.
	HoldWarmClone func(pool, containerID string) error
	// ReadTimeout bounds one orchestrator read (a container listing); zero
	// means leaseReadTimeout. The HTTP client allows minutes, for a start or
	// a reset; a read that hangs must not hold a status call that long.
	ReadTimeout time.Duration
	// ActivityTimeout bounds the one read of a held lease's checkout a status
	// call makes (readLeaseActivity); zero means leaseActivityReadTimeout.
	ActivityTimeout time.Duration
	// Now is zcp's clock (nil: time.Now): when a lease's checkout was read,
	// and how long ago its last activity was (DP-25).
	Now func() time.Time
	// Warm keeps each pool's warm container (DP-27, lease_warm.go): a release
	// keeps its container or removes it, an acquire or a release tops the pool
	// up. nil keeps none: every release resets, nothing is created.
	Warm *LeaseWarm
	// PreparingRetry is how often an acquire refused containers-preparing is
	// retried; zero means leasePreparingRetry.
	PreparingRetry time.Duration
	// SSHReadyEvery is how often a started container's ssh is tried until it
	// answers (an unpark, a release of a parked lease), for at most
	// StartedSSHWait; zero means leaseSSHReadyEvery and leaseStartedSSHWait.
	SSHReadyEvery, StartedSSHWait time.Duration
	// GroupLockWait bounds a release's wait for its branch's lock
	// (lockReleaseGroup); zero means leaseReleaseGroupWait.
	GroupLockWait time.Duration
	// PublicAccess runs, for each lease an acquire took and started the
	// supervisor of, the public-access step of the lease's pool that
	// zerops_dev_server's start runs (the tools layer's ensurePublicAccess:
	// its eligibility, intent and enable-once stamp) — once per pool, as an
	// acquire takes one lease per pool — and answers whether the pool's
	// subdomain serves now, and a note on what it could not do. nil runs none.
	PublicAccess func(ctx context.Context, alias string) (on bool, note string)
	// GitRelay reads a branch's ref on a checkout's origin (ReadBranchRef);
	// nil reads it through this zcp's own `zcp git` (ZcpGitRelay).
	GitRelay GitRelay
}

// gitSSH runs zcp's git against a lease's origin: relayed (HQGit) for a
// repository on the Mate's HQ (onHQ), over SSH otherwise.
func (d LeaseDeps) gitSSH(onHQ bool) git.SSHExecutor {
	if onHQ && d.HQGit != nil {
		return d.HQGit
	}
	return d.SSH
}

// now reads zcp's clock.
func (d LeaseDeps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// leaseReadTimeout is the default ReadTimeout.
const leaseReadTimeout = 15 * time.Second

// containers lists the pool's containers within the read budget.
func (d LeaseDeps) containers(ctx context.Context, rp *resolvedPool) ([]platform.SwarmContainer, error) {
	budget := d.ReadTimeout
	if budget == 0 {
		budget = leaseReadTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	return rp.api.Containers(ctx)
}

// env reads key from the container's current env; a live env file that
// cannot be read is an error, never an absent key.
func (d LeaseDeps) env(key string) (string, bool, error) {
	if d.Env != nil {
		v, ok := d.Env(key)
		return v, ok, nil
	}
	return LiveContainerEnv(key)
}

// liveEnvFile is where Zerops keeps a container's current env, rewritten as
// the project's services change; a process's own environment is a snapshot
// from its start, so a pool created after zcp started is only seen here. An
// env reference to a service never deployed stays its literal text, and the
// file turns a reference to a pool's API_TOKEN into the token the moment the
// pool's first deploy lands — no restart, no re-set of the variable (live,
// 2026-11-13).
const liveEnvFile = "/etc/zerops-zembed/env.json"

// LiveContainerEnv reads key from the container's current env, fresh on every call.
func LiveContainerEnv(key string) (string, bool, error) {
	return liveContainerEnvFrom(liveEnvFile, key)
}

// liveContainerEnvFrom reads key from the live env file at path, read fresh on
// every call. Where the file exists it is the answer — a key it lacks is
// absent, never taken from the process env, which is a snapshot from the
// process's start (a re-created pool's old token would win). Only where there
// is no file (outside a Zerops container) does the process env answer. A file
// that exists and cannot be read or parsed is an error (failedRead): what it
// holds is unknown, so no key reads as absent.
func liveContainerEnvFrom(path, key string) (string, bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		v := os.Getenv(key)
		return v, v != "", nil
	}
	var env map[string]any
	if err == nil {
		err = json.Unmarshal(raw, &env)
	}
	if err != nil {
		return "", false, failedRead(fmt.Sprintf("zcp could not read the container's live env %s", path), err,
			"zcp reads the pool's bearer and the container's current env from that file; check it exists as JSON and is readable by zcp's user")
	}
	v, ok := env[key].(string)
	return v, ok && v != "", nil
}

// stateReadError is a read of a file zcp relies on that failed: the
// operation ran and failed (platform.ClassFailed), whatever its code. It
// states its own class (platform's Classed), and its PlatformError travels on
// the wire.
type stateReadError struct{ *platform.PlatformError }

// Class is platform.ClassFailed.
func (e stateReadError) Class() platform.ErrorClass { return platform.ClassFailed }

// Unwrap is the PlatformError, for errors.As.
func (e stateReadError) Unwrap() error { return e.PlatformError }

// failedRead is a stateReadError saying what, the read's own error whole as
// its diagnostic, and next.
func failedRead(what string, err error, next string) error {
	pe := platform.NewPlatformError(platform.ErrUnknown, what+": "+err.Error(), next)
	pe.Diagnostic, pe.Cause = err.Error(), err
	return stateReadError{pe}
}

// Lease states.
const (
	LeaseStateHeld          = "held"
	LeaseStateLost          = "lost"
	LeaseStateUnknownHolder = "unknown-holder"
	LeaseStateReleased      = "released"
	// LeaseStateUnmounted is a held lease whose ssh alias or mount is missing
	// on this host.
	LeaseStateUnmounted = "unmounted"
	// LeaseStateParked is a held lease whose container is stopped and kept
	// (DP-28): the orchestrator lists it STOPPED and reserved.
	LeaseStateParked = "parked"
)

// LeaseDraft is a lease's Draft address and the pool's preview ports, From
// through To: zcp-devsup forwards the lease's own port among them to the dev
// server, which listens on a port outside them.
type LeaseDraft struct {
	URL  string `json:"url,omitempty"`
	From int    `json:"reservedFrom"`
	To   int    `json:"reservedTo"`
}

// LeasePoolAsleep and LeasePoolStarting are LeaseView.PoolDown's words.
const (
	LeasePoolAsleep   = "asleep"
	LeasePoolStarting = "starting"
)

// LeaseView is a lease as the agent sees it.
type LeaseView struct {
	HolderID          string `json:"-"` // Only the DP-39 CLI answer carries this id.
	Alias             string `json:"alias"`
	Pool              string `json:"pool"`
	ContainerHostname string `json:"containerHostname"`
	Branch            string `json:"branch,omitempty"`
	// Repo is the repository the lease's group is keyed by beside Branch
	// (DP-17), credential-free (topology.RepoIdentity); "" for a lease zcp
	// holds no record of, or an older record that names none.
	Repo string      `json:"repo,omitempty"`
	HQ   *hq.RepoRef `json:"-"`
	Task string      `json:"task,omitempty"`
	// Caller: zcp holds the lease for a Draft's caller (DP-44), not the
	// agent.
	Caller bool                 `json:"caller,omitempty"`
	State  string               `json:"state"`
	Start  *topology.LeaseStart `json:"start,omitempty"`
	// Unverified marks a state read from zcp's own record because the pool's
	// orchestrator could not be asked (LeaseStatus of every pool).
	Unverified bool `json:"unverified,omitempty"`
	// PoolDown is why an unverified lease's pool answers nothing, when its
	// service says so: LeasePoolAsleep or LeasePoolStarting.
	PoolDown string `json:"-"`
	// Reused marks an acquire that returned the lease zcp already held for
	// the repository, branch and pool instead of taking another container
	// (DP-17): a client binds nothing to it.
	Reused     bool   `json:"reused,omitempty"`
	AcquiredAt string `json:"acquiredAt,omitempty"`
	Note       string `json:"note,omitempty"`
	Recovery   string `json:"recovery,omitempty"`
	// SupervisorVersion is the version the running supervisor reported when
	// this acquire or unpark made sure it was answering.
	SupervisorVersion string `json:"supervisorVersion,omitempty"`
	// supervisorDown marks an unpark whose supervisor zcp found neither
	// running nor started: the lease is held, its dev servers do not run.
	supervisorDown bool
	// Error is why a release of the lease's branch could not release this
	// lease, which stays held and recorded (DP-23); "" on every other view.
	Error string `json:"error,omitempty"`
	// Failure is the error Error says, whole — the source's code, words and
	// class — for a caller that passes it on as a wire (zcp lease release);
	// nil wherever Error is "".
	Failure error `json:"-"`
	// PreCheckout names the dev servers of a lease this acquire took that
	// still run the files from before its checkout (DP-13): its supervisor
	// answered before the checkout with them running and did not restart
	// them on the checked-out files. nil on every other view and when every
	// server runs, or starts on, what the lease checked out.
	PreCheckout []string `json:"-"`
	// Prepare is what the repository's prepare command, or zcp's install of
	// the checkout's dependencies, did after an acquire's checkout (DP-14);
	// nil when none ran.
	Prepare *LeasePrepare `json:"prepare,omitempty"`
	// DevServers are the dev servers of a lease this acquire took, as one
	// read of its supervisor at the end of the acquire found them — nothing
	// waited for (DP-30): each server's status verbatim — running, or
	// starting while its port does not answer yet, the status call being the
	// follow-up — and the preview server's preview URL. nil on every other
	// view, on a lease returned reused, for a pool whose image carries no
	// zcp-devsup, and when the read failed.
	DevServers []topology.DevServerState `json:"devServers,omitempty"`
	// Draft is where a lease this acquire took is looked at and which ports
	// its dev server leaves alone: the pool's preview ports, each a lease's
	// Draft forward. nil on every other view and for a pool whose
	// declaration names no previewPortBase.
	Draft *LeaseDraft `json:"draft,omitempty"`
	// Reaches is what the overlay the acquire handed the supervisor of a
	// lease it took reaches (DP-22, DP-30): each variable's parts and the
	// container hostnames and preview URLs it reaches them at, never a
	// value. nil when none of the lease's values points at a part or the
	// supervisor did not take the overlay (the note says why).
	Reaches *LeaseReach `json:"reaches,omitempty"`
	// Timings is how long each step of the acquire that reserved this lease
	// took (DP-5); nil on every other view, on a lease returned reused, and
	// on a held lease the acquire only finished the checkout of.
	Timings *LeaseTimings `json:"timings,omitempty"`
	// Activity is what a status call read of the lease's checkout, or why it
	// could not (DP-21); nil when it was not read (another action, or no ssh).
	Activity *topology.LeaseActivity `json:"activity,omitempty"`
	// NotAnswering is why the lease's container did not answer a status
	// call's read over ssh — its process limit, or ssh not reaching it
	// (leaseNotAnswering); "" when it answered or was not read (DP-21).
	NotAnswering string `json:"notAnswering,omitempty"`
	// Unsaved is what releasing the lease would lose, read with the release
	// guard's own reads (DP-4, DP-21); nil when it was not read.
	Unsaved *topology.LeaseUnsaved `json:"unsaved,omitempty"`
	// Idle marks a lease nothing has happened in for leaseIdleAfter, by what
	// this status call read, with what frees it (DP-25); nil otherwise. A
	// label for the result only: nothing acts on it, and the envelope never
	// carries it.
	Idle *LeaseIdle `json:"idle,omitempty"`
	// Wiring is LeaseWiringStale on a status view of a lease whose dev servers
	// run with an overlay naming a container no lease of its group holds, the
	// note saying which and the call that fixes it (DP-26); "" otherwise.
	Wiring string `json:"wiring,omitempty"`
	// overlay is what status's read found of the lease's supervisor overlay;
	// nil when it was not read or the supervisor predates it.
	overlay *leaseOverlay
	// containerDeleted: a release deleted the container because it could not
	// be reset (DP-15).
	containerDeleted bool
	// containerRemoved: a release removed the container with its lease, the
	// pool having its warm containers or being full, or the container being
	// outdated; keptWarm:
	// a release reset it and it stays in the pool as a warm one (DP-27).
	containerRemoved bool
	keptWarm         bool
	// fullPoolMax is the pool's maximum when a release removed the container
	// rather than keep it warm because the pool held that maximum and serves
	// previews (DP-27, DP-28); 0 otherwise.
	fullPoolMax int
	// recordKept says why zcp left the record at the lease's alias in place
	// when it would have dropped it — another lease's by then, or unreadable
	// (dropLeaseRecord); "" when it was dropped.
	recordKept string
}

// LeaseTimings are the milliseconds each step of an acquire took for one
// lease it reserved, read with the lease deps' clock (DP-5). A step that did
// not run is 0. TotalMs runs from the call's start to its answer, so the
// locks, bearer writes and waits for sibling members are its gap to the
// steps' sum; the prepare keeps its own LeasePrepare.Millis.
type LeaseTimings struct {
	// ReserveMs is the reservation, a preparing container's wait included.
	ReserveMs int64 `json:"reserveMs"`
	// AttachMs is the alias and the mount.
	AttachMs int64 `json:"attachMs"`
	// CheckoutMs is the ownership checks and the checkout, a warm clone's
	// wait included.
	CheckoutMs int64 `json:"checkoutMs"`
	// SupervisorMs is the supervisor's find or start, its overlay and reload.
	SupervisorMs   int64 `json:"supervisorMs"`
	PublicAccessMs int64 `json:"publicAccessMs"`
	DevServersMs   int64 `json:"devServersMs"`
	TotalMs        int64 `json:"totalMs"`
}

// sinceMs is the milliseconds from begun to now on the deps' clock.
func (d LeaseDeps) sinceMs(begun time.Time) int64 {
	return d.now().Sub(begun).Milliseconds()
}

// leaseTokenKey is the pool service's own env var that its orchestrator takes
// as the bearer token.
const leaseTokenKey = "API_TOKEN"

// leaseTokenAliasKey names the variable a zcp service carries a pool's bearer
// under when nothing hands it <pool>_API_TOKEN: <pool>_LEASE_TOKEN, set to the
// reference ${<pool>_API_TOKEN}. The name must differ from the reference it
// holds: a variable <pool>_API_TOKEN=${<pool>_API_TOKEN} stays the literal
// text under every envIsolation, and while it exists every other reference to
// that name on the service stays literal too; a different name resolves into
// the live env within about 15 s (live, 2026-10-23) — once the pool has been
// deployed: before its first image the reference stays literal (liveEnvFile),
// so no lease of a pool works until an ordinary deploy gives it one.
const leaseTokenAliasKey = "LEASE_TOKEN"

// unresolvedReference is a value that is still the text of an env reference
// (`${name}`): a reference the platform did not resolve. It is never a token.
var unresolvedReference = regexp.MustCompile(`^\$\{[A-Za-z0-9_]+\}$`)

// leaseAlias is the alias a lease is addressed by: <pool>-<container number>.
func leaseAlias(pool string, number int64) string {
	return pool + "-" + strconv.FormatInt(number, 10)
}

// orchestratorURL is where a pool's orchestrator answers (in-project network
// only).
func orchestratorURL(pool string) string {
	return "http://orch." + pool + ".zerops"
}

// resolvedPool is a pool service with a client for its orchestrator.
type resolvedPool struct {
	svc *platform.ServiceStack
	api SwarmAPI
}

// resolvePool finds the pool service by hostname, refuses any other type by
// name, and finds its API_TOKEN: in the container's live env as
// <pool>_API_TOKEN, then as <pool>_LEASE_TOKEN (a Mate's own API token sees
// the pool's secrets masked; the live env carries the token where the pool's
// env reaches this container or this service references it under a different
// name), then through the ops env read (a token with full access).
func resolvePool(ctx context.Context, d LeaseDeps, hostname string) (*resolvedPool, error) {
	svc, err := LookupService(ctx, d.Client, d.ProjectID, hostname)
	if err != nil {
		return nil, err
	}
	return orchestratorFor(ctx, d, svc)
}

// poolResolver resolves a pool by its hostname.
type poolResolver func(ctx context.Context, hostname string) (*resolvedPool, error)

// listingResolver is resolvePool: one service listing per pool.
func listingResolver(d LeaseDeps) poolResolver {
	return func(ctx context.Context, hostname string) (*resolvedPool, error) {
		return resolvePool(ctx, d, hostname)
	}
}

// resolverFrom resolves pools from services, the project's services as one
// listing already read, never a listing of its own.
func resolverFrom(d LeaseDeps, services []platform.ServiceStack) poolResolver {
	return func(ctx context.Context, hostname string) (*resolvedPool, error) {
		svc, err := FindService(services, hostname)
		if err != nil {
			return nil, err
		}
		return orchestratorFor(ctx, d, svc)
	}
}

// orchestratorFor checks svc is a pool and builds the client of its orchestrator
// (resolvePool's work once the service is in hand). A pool zcp reads no bearer
// for is refused (noBearerError).
func orchestratorFor(ctx context.Context, d LeaseDeps, svc *platform.ServiceStack) (*resolvedPool, error) {
	if err := checkPoolType(svc); err != nil {
		return nil, err
	}
	token, missing, err := readPoolBearer(ctx, d, svc)
	if err != nil {
		return nil, err
	}
	if missing != nil {
		return nil, missing.refusal()
	}
	return orchestratorClient(d, svc, token), nil
}

// checkPoolType refuses a service that is not a Swarm pool, by name.
func checkPoolType(svc *platform.ServiceStack) error {
	typ := svc.ServiceStackTypeInfo.ServiceStackTypeVersionName
	if !topology.IsPoolType(typ) {
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("Service '%s' is %s, not a Swarm pool", svc.Name, typ),
			"zerops_lease leases a container of a pool (swarm@1 or swarm-vm@1); pass the pool's hostname")
	}
	return nil
}

// orchestratorClient is the client of pool svc's orchestrator with bearer token.
func orchestratorClient(d LeaseDeps, svc *platform.ServiceStack, token string) *resolvedPool {
	return &resolvedPool{svc: svc, api: d.Swarm(orchestratorURL(svc.Name), token)}
}

// missingBearer is why zcp read no bearer for a pool: in a Mate the live env
// alone, otherwise also why the env API did not give it, and what the live
// env held instead.
type missingBearer struct {
	pool, reason string
	unresolved   []string
	// mate: zcp runs in a Mate, where the live env is the one source.
	mate bool
	// undeployed: the pool has had no successful deploy (poolUndeployed), so
	// a reference to its token stays literal until it has one.
	undeployed bool
}

// readPoolBearer reads pool svc's bearer from the live env (liveBearer); in a
// Mate that is the one source (DP-3), and outside one the pool's own env
// through the API follows. A pool neither gives one for answers missing; a
// read of the pool's env that failed answers its error, with the platform's
// words and class.
func readPoolBearer(ctx context.Context, d LeaseDeps, svc *platform.ServiceStack) (string, *missingBearer, error) {
	hostname := svc.Name
	token, unresolved, err := liveBearer(d, hostname)
	if err != nil {
		return "", nil, err
	}
	if token != "" {
		return token, nil, nil
	}
	missing := &missingBearer{pool: hostname, unresolved: unresolved, mate: d.MateEnabled, undeployed: poolUndeployed(svc.Status)}
	if d.MateEnabled {
		return "", missing, nil
	}
	envs, err := FetchServiceEnv(ctx, d.Client, svc.ID)
	if err != nil {
		return "", nil, fmt.Errorf("read %s env: %w", hostname, err)
	}
	scalars, masked := EnvScalars(envs)
	if token = scalars[leaseTokenKey]; token == "" || unresolvedReference.MatchString(token) {
		missing.reason = leaseTokenKey + " is not set on the pool"
		if slices.Contains(masked, leaseTokenKey) {
			missing.reason = leaseTokenKey + " is masked for this zcp's API token"
		}
		return "", missing, nil
	}
	return token, nil, nil
}

// liveBearer reads a pool's bearer from the container's live env:
// <pool>_API_TOKEN, then <pool>_LEASE_TOKEN. A value that is still the text of
// a reference is skipped, and named in unresolved ("<key> is the unresolved
// text ${...}"); a live env that cannot be read is its error.
func liveBearer(d LeaseDeps, pool string) (token string, unresolved []string, err error) {
	for _, key := range []string{pool + "_" + leaseTokenKey, pool + "_" + leaseTokenAliasKey} {
		v, ok, err := d.env(key)
		if err != nil {
			return "", nil, err
		}
		if !ok {
			continue
		}
		if unresolvedReference.MatchString(v) {
			unresolved = append(unresolved, key+" is the unresolved text "+v)
			continue
		}
		return v, nil, nil
	}
	return "", unresolved, nil
}

// refusal is the refusal of a pool zcp finds no bearer for: a pool with no
// successful deploy whose reference is in place is refused as having no image
// yet (noImageYetError); otherwise what the live env held instead and who
// writes the reference — a same-name variable, which keeps every reference to
// its name literal, is named for deletion.
func (m *missingBearer) refusal() error {
	apiKey := m.pool + "_" + leaseTokenKey
	aliasKey, reference := PoolBearerReference(m.pool)
	if m.undeployed && slices.ContainsFunc(m.unresolved, func(u string) bool { return strings.HasPrefix(u, aliasKey+" ") }) {
		return noImageYetError(m.pool)
	}
	msg := fmt.Sprintf("Cannot reach pool '%s': this container's env has no usable %s or %s", m.pool, apiKey, aliasKey)
	if m.reason != "" {
		msg = fmt.Sprintf("Cannot reach pool '%s': %s, and this container's env has no usable %s or %s", m.pool, m.reason, apiKey, aliasKey)
	}
	if len(m.unresolved) > 0 {
		msg += " (" + strings.Join(m.unresolved, "; ") + ")"
	}
	var suggestion strings.Builder
	fmt.Fprintf(&suggestion, "The orchestrator needs the pool's own %s as its bearer token. ", leaseTokenKey)
	if len(m.unresolved) > 0 && strings.HasPrefix(m.unresolved[0], apiKey+" ") {
		fmt.Fprintf(&suggestion, "This zcp service has a variable %s holding ${%s}: a variable named like the reference it holds never resolves, and while it exists every other reference to that name on the service stays unresolved too — delete it. ", apiKey, apiKey)
	}
	if m.mate {
		fmt.Fprintf(&suggestion, "zcp writes %s=%s on this zcp service when it creates a pool and at each of its starts: a pool made another way has it once zcp starts again", aliasKey, reference)
	} else {
		fmt.Fprintf(&suggestion, "Set %s=%s on this zcp service, or use an API token that reads the pool's %s", aliasKey, reference, leaseTokenKey)
	}
	pe := platform.NewPlatformError(platform.ErrPrerequisiteMissing, msg, suggestion.String())
	return &LeasePrerequisiteError{PlatformError: pe, cause: prerequisitePoolKey, pool: m.pool}
}

// noImageYetError is the refusal of a pool whose bearer reference zcp wrote
// (<pool>_LEASE_TOKEN) and the platform has not resolved: a pool's references
// resolve with its first successful deploy, so it has no image yet. Nothing
// is waited for and nothing is written again.
func noImageYetError(pool string) error {
	aliasKey, apiKey := pool+"_"+leaseTokenAliasKey, pool+"_"+leaseTokenKey
	pe := platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("Cannot reach pool '%s': this pool has no image yet — zcp's reference %s=${%s} is still its literal text in this container", pool, aliasKey, apiKey),
		fmt.Sprintf("A pool's references resolve with its first successful deploy: deploy %s, then call again", pool))
	return &LeasePrerequisiteError{PlatformError: pe, cause: prerequisitePoolUndeployed, pool: pool}
}

// LeaseList reports working-copy leases and unknown holders for the lease
// envelope.
func LeaseList(ctx context.Context, d LeaseDeps, pool string) ([]LeaseView, error) {
	status, err := LeaseStatus(ctx, d, pool)
	if err != nil {
		return nil, err
	}
	return status.Leases, nil
}

// LeaseStatus reports the leases of one pool, or of every pool the project
// holds or zcp has a record for when none is named. The orchestrator is the
// truth, asked with each record's own lease (the renew, all at once, DP-2): a
// record whose container is gone, being deleted, free or another holder's is
// lost (never re-leased), one whose renew is not answered is unverified — its
// state as the pool's listing gives it, nothing read from it. A reservation
// no record names is an unknown holder. A named pool that cannot be read is an error; when
// every pool is listed, one that cannot be read (stopped, unreachable) never
// fails the rest: its leases are zcp's records, marked unverified with why,
// and the pool is named in Unread. With ssh, each lease zcp holds also
// carries what one read of its checkout found (readLeaseActivities, DP-21),
// and one nothing has happened in for leaseIdleAfter is marked idle with what
// frees it (markIdleLeases, DP-25), and a lease whose servers run wired to a
// container no lease of its group holds is marked wiring: stale
// (markStaleWiring, DP-26); status changes nothing anywhere.
func LeaseStatus(ctx context.Context, d LeaseDeps, pool string) (LeaseStatusView, error) {
	records, err := readLeaseRecords(d.StateDir)
	if err != nil {
		return LeaseStatusView{}, err
	}
	byPool := map[string][]leaseRecord{}
	for _, r := range records {
		byPool[r.PoolHostname] = append(byPool[r.PoolHostname], r)
	}
	// One listing of the project's services: every pool, and the warm
	// counts, resolve from it. Every envelope waits for it, so it is the
	// direct read: Zerops' search may not answer for tens of seconds after a
	// build.
	services, err := ListProjectServicesDirect(ctx, d.Client, d.ProjectID)
	if pool != "" {
		if err != nil {
			return LeaseStatusView{}, err
		}
		views, err := listPoolLeases(ctx, d, resolverFrom(d, services), pool, byPool[pool], true)
		if err != nil {
			return LeaseStatusView{}, err
		}
		readLeaseActivities(ctx, d, records, views)
		markIdleLeases(d, records, views)
		markStaleWiring(records, views)
		return LeaseStatusView{Leases: views, Warm: d.leaseStatusWarm(ctx, services, []string{pool})}, nil
	}
	if err != nil {
		return LeaseStatusView{}, fmt.Errorf("list services: %w", err)
	}
	names := map[string]bool{}
	for name := range byPool {
		names[name] = true
	}
	for _, svc := range services {
		if topology.IsPoolType(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName) {
			names[svc.Name] = true
		}
	}
	var status LeaseStatusView
	var read []string
	for _, name := range slices.Sorted(maps.Keys(names)) {
		got, err := listPoolLeases(ctx, d, resolverFrom(d, services), name, byPool[name], false)
		if err != nil {
			note := errorNote(err)
			views := unreadPoolViews(services, name, byPool[name], note)
			for i := range views {
				if views[i].Unverified {
					views[i].PoolDown = poolDown(err)
				}
			}
			status.Leases = append(status.Leases, views...)
			status.Unread = append(status.Unread, LeasePoolUnread{Pool: name, Note: note})
			continue
		}
		status.Leases = append(status.Leases, got...)
		read = append(read, name)
	}
	readLeaseActivities(ctx, d, records, status.Leases)
	markIdleLeases(d, records, status.Leases)
	markStaleWiring(records, status.Leases)
	status.Warm = d.leaseStatusWarm(ctx, services, read)
	return status, nil
}

// unreadPoolViews are the records of a pool a status of every pool could not
// read (note says why): unverified, but for a record taken on the pool before
// it was re-created — the listed pool has another service id — which is lost,
// since the new pool holds nothing of it (DP-2, DP-20).
func unreadPoolViews(services []platform.ServiceStack, pool string, records []leaseRecord, note string) []LeaseView {
	svc, err := FindService(services, pool)
	if err != nil {
		return unverifiedViews(records, note)
	}
	var current, recreated []leaseRecord
	for _, r := range records {
		if r.PoolServiceID != svc.ID {
			recreated = append(recreated, r)
			continue
		}
		current = append(current, r)
	}
	return append(unverifiedViews(current, note), lostViews(recreated, recreatedWhy)...)
}

// listPoolLeases reconciles one pool's records against its orchestrator,
// the pool resolved through resolve. explicit: the caller named the pool, so
// an unknown pool is an error unless records for it remain to be reported.
func listPoolLeases(ctx context.Context, d LeaseDeps, resolve poolResolver, pool string, records []leaseRecord, explicit bool) ([]LeaseView, error) {
	rp, err := resolve(ctx, pool)
	if err != nil {
		var pe *platform.PlatformError
		notFound := errors.As(err, &pe) && pe.Code == platform.ErrServiceNotFound
		switch {
		case notFound && len(records) > 0:
			// The search lags writes (§3.5): its miss is decided by the
			// records' pool read by id — gone, or unread, never lost on
			// the search's word.
			var gone string
			if rp, gone, err = poolOfRecords(ctx, d, records); rp == nil {
				if gone != "" {
					return lostViews(records, gone), nil
				}
				return nil, err
			}
		case notFound && !explicit:
			return nil, nil
		default:
			return nil, err
		}
	}
	// The orchestrator of a pool that is not running answers nothing, and a
	// call to it can hang for as long as its caller waits: a listing that
	// reads the pool so is confirmed by id, and the orchestrator not asked.
	if d.Client != nil && poolAnswersNothing(rp.svc.Status) {
		if status, _ := poolRunStatus(ctx, d, rp); poolAnswersNothing(status) {
			down := poolNotRunningError(pool, "list containers", status, nil)
			if views, known := unlistedLosses(ctx, d, rp, records, down); known {
				return views, nil
			}
			return nil, down
		}
	}
	containers, err := d.containers(ctx, rp)
	if err != nil {
		if views, known := unlistedLosses(ctx, d, rp, records, err); known {
			return views, nil
		}
		return nil, leaseOrchestratorError(ctx, d, rp, "list containers", err)
	}
	byID := make(map[string]platform.SwarmContainer, len(containers))
	for _, c := range containers {
		byID[c.ID] = c
	}
	// Whose each recorded container is: the renew of the record's own lease,
	// all at once (DP-2) — the listing only tells a lease the orchestrator
	// holds no reservation of apart, free or another holder's. A lease taken
	// on a pool since re-created is lost without asking.
	type entry struct {
		rec       leaseRecord
		own       leaseOwnership
		why       string
		other     reservedNow
		container platform.SwarmContainer
	}
	entries := make([]*entry, 0, len(records))
	var renews []*entry
	for _, r := range records {
		e := &entry{rec: r}
		var listed *platform.SwarmContainer
		if c, present := byID[r.ContainerID]; present {
			listed, e.container = &c, c
		}
		if r.PoolServiceID != rp.svc.ID {
			e.own, e.why = leaseGone, recreatedWhy
		} else {
			e.other = listedReserved(listed)
			renews = append(renews, e)
		}
		entries = append(entries, e)
	}
	runMembers(renews, func(e *entry) {
		c, err := d.renewLease(ctx, rp, e.rec)
		if e.own, e.why = renewedOwnership(c, err, e.other); e.own == leaseOurs {
			e.container = c
		}
	})
	var views []LeaseView
	for _, e := range entries {
		r, c := e.rec, e.container
		if e.own.lost() {
			views = append(views, lostView(r, e.why))
			continue
		}
		var v LeaseView
		if parkedContainer(c) {
			// Parked comes before unmounted: a parked lease's mount is
			// gone on purpose (DP-28).
			v = parkedView(r, c)
		} else {
			v = r.view(LeaseStateHeld)
			if gap := d.Host.gap(ctx, r.alias()); gap != "" {
				v.State = LeaseStateUnmounted
				v.Note = gap
			}
		}
		if e.own == leaseUnverified {
			// The orchestrator did not answer whose it is: nothing is read
			// from it (readLeaseActivities skips an unverified view).
			v.Unverified = true
			v.Note = joinNotes(e.why+". "+unverifiedRemedy, v.Note)
		}
		views = append(views, v)
	}
	for _, c := range containers {
		if !leasedContainer(c) {
			continue
		}
		if slices.ContainsFunc(records, func(place leaseRecord) bool {
			return place.PoolServiceID == rp.svc.ID && place.ContainerID == c.ID
		}) {
			continue // The working-copy record was reconciled above.
		}
		views = append(views, LeaseView{Alias: leaseAlias(rp.svc.Name, c.Number), Pool: pool, ContainerHostname: c.Hostname,
			State: LeaseStateUnknownHolder,
			Note:  "reserved on the pool but zcp holds no lease for it; zcp never re-leases it, and hands one it reserved without recording back at the next acquire on this pool once the orchestrator recognises the key zcp kept for it, until then only a pool admin can release it"})
	}
	slices.SortFunc(views, func(a, b LeaseView) int { return cmp.Compare(leaseNumber(a.Alias), leaseNumber(b.Alias)) })
	return views, nil
}

// unlistedLosses are the views of records — of the pool rp, whose orchestrator
// did not list its containers (listErr) — that zcp knows are lost without it
// (DP-2, DP-20): every record of a pool being deleted by its search row or,
// once the orchestrator could not be reached, gone or being deleted by its
// read by id (the search lags), and a record taken on a pool since
// re-created. known is false — the listing's failure stands — while a record
// remains that only the orchestrator can decide.
func unlistedLosses(ctx context.Context, d LeaseDeps, rp *resolvedPool, records []leaseRecord, listErr error) (views []LeaseView, known bool) {
	if len(records) == 0 {
		return nil, false
	}
	gone := ""
	var se *platform.SwarmError
	if state := poolDeletionState(rp.svc.Status); state != "" {
		gone = fmt.Sprintf("the pool service %s (status %s)", state, rp.svc.Status)
	} else if !errors.As(listErr, &se) {
		gone = leasePoolGoneWhy(ctx, d, leaseRecord{PoolServiceID: rp.svc.ID})
	}
	views = make([]LeaseView, 0, len(records))
	for _, r := range records {
		switch {
		case r.PoolServiceID != rp.svc.ID:
			views = append(views, lostView(r, recreatedWhy))
		case gone != "":
			views = append(views, lostView(r, gone))
		default:
			return nil, false
		}
	}
	slices.SortFunc(views, func(a, b LeaseView) int { return cmp.Compare(leaseNumber(a.Alias), leaseNumber(b.Alias)) })
	return views, true
}

// leaseLockReserved is the orchestrator's lockState of a held container.
const leaseLockReserved = "reserved"

func lostView(r leaseRecord, why string) LeaseView {
	v := r.view(LeaseStateLost)
	v.AcquiredAt = r.AcquiredAt
	v.Note = why + "; zcp does not re-lease it. " + r.releaseCall() + " drops the record"
	return v
}

func lostViews(records []leaseRecord, why string) []LeaseView {
	views := make([]LeaseView, 0, len(records))
	for _, r := range records {
		views = append(views, lostView(r, why))
	}
	return views
}

// leaseNumber is the container number of an alias (0 when malformed).
func leaseNumber(alias string) int64 {
	i := strings.LastIndexByte(alias, '-')
	n, err := strconv.ParseInt(alias[i+1:], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// leaseOrchestratorError says what a failed orchestrator call on the pool
// means to the agent: a transport failure is a pool that is not running
// (its status, read by id, says so) or the "outside the project" case; a
// refusal is the orchestrator's own answer, with the platform's cause when it
// passed one on.
func leaseOrchestratorError(ctx context.Context, d LeaseDeps, rp *resolvedPool, op string, err error) error {
	pool := rp.svc.Name
	var pe *platform.PlatformError
	if errors.As(err, &pe) && pe.Code == platform.ErrNetworkError {
		if status, running := poolRunStatus(ctx, d, rp); !running {
			return poolNotRunningError(pool, op, status, err)
		}
		return platform.NewPlatformError(platform.ErrNetworkError,
			fmt.Sprintf("Cannot %s on pool '%s': %s", op, pool, pe.Message),
			fmt.Sprintf("The orchestrator (%s) answers only inside the project: run zcp in the project's container, or connect the project VPN", orchestratorURL(pool)))
	}
	var se *platform.SwarmError
	if errors.As(err, &se) {
		msg := fmt.Sprintf("Pool '%s' orchestrator refused (%s)", pool, op)
		if said := se.Said(); said != "" {
			msg += ": " + said
		}
		out := platform.NewPlatformError(platform.ErrAPIError, msg, swarmSuggestion(se))
		out.APICode = se.Reason
		out.Cause = err
		return out
	}
	return fmt.Errorf("%s %s: %w", op, pool, err)
}

// LeaseCallTimeout bounds one orchestrator call of a lease: a start or a
// reset restarts a container, and on a VM pool creating one takes minutes.
// It is also the timeout of the HTTP client the lease tool is registered with.
const LeaseCallTimeout = 10 * time.Minute

// leaseAcquireError is leaseOrchestratorError for an acquire, except a
// timeout and a full pool. A timeout on a running pool may have reserved a
// container before the answer was lost, so the agent learns where it shows
// up, not that zcp runs outside the project. A full pool (all-reserved) says
// how full it is and what frees a container (leasePoolFullError).
func leaseAcquireError(ctx context.Context, d LeaseDeps, rp *resolvedPool, err error) error {
	pool := rp.svc.Name
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		if status, running := poolRunStatus(ctx, d, rp); !running {
			return poolNotRunningError(pool, "acquire", status, err)
		}
		out := platform.NewPlatformError(platform.ErrNetworkError,
			fmt.Sprintf("The orchestrator of pool '%s' did not answer the acquire in time; it may have reserved a container whose lease zcp never received", pool),
			"zcp hands such a container back at the next acquire on this pool once its orchestrator recognises the key zcp kept for it, and until then only a pool admin can release it. Acquire again for a container of your own")
		out.Cause = err
		return out
	}
	var se *platform.SwarmError
	if errors.As(err, &se) && se.Reason == platform.SwarmReasonAllReserved {
		return leasePoolFullError(ctx, d, rp, se)
	}
	return leaseOrchestratorError(ctx, d, rp, "acquire", err)
}

// swarmSuggestion is what to do about an orchestrator refusal. A full pool
// (all-reserved) is retryable on the orchestrator's word but frees up only
// on a release, so it never reads "in a moment" (leasePoolFullError).
func swarmSuggestion(se *platform.SwarmError) string {
	switch {
	case se.Status == http.StatusUnauthorized || se.Code == "notAuthorized":
		return "The pool's API_TOKEN was refused; re-read it with zerops_env get on the pool"
	case se.Reason == platform.SwarmReasonAllReserved:
		return "Every container that can serve the call is leased and the orchestrator queues nothing: release a lease you no longer need (zerops_lease action=status lists them)"
	case se.Reason == platform.SwarmReasonContainersPreparing:
		return leasePreparingSuggestion
	case se.Retryable:
		return "The orchestrator marks this retryable: the same call may succeed in a moment"
	}
	return ""
}

// leaseRecord is zcp's own record of a lease it holds
// (.zcp/state/leases/<alias>.json, mode 0600). The orchestrator is the truth
// for the lease; the record carries the secret and what zcp needs to find its
// own leases again, and nothing that changes while the lease is held: whether
// it is parked is the orchestrator's (parkedContainer), whether its checkout
// finished the container's (leaseCheckoutState), its dev servers its
// supervisor's. Its identity fields — the container's hostname and stable
// number, the base a branch was cut from, acquiredAt, the pool's service id —
// are kept because they never change for the lease and the orchestrator
// cannot give them back. An older record's other fields (parked,
// checkoutPending, notAnswering, devServers) are ignored when decoded and
// never written again. It is never a ServiceMeta.
type leaseRecord struct {
	HolderID string `json:"holderId,omitempty"`
	// Only the reservation that created this record or the matching id release
	// may remove it. A record loaded by park or unpark retains a platform loss.
	canDrop           bool
	PoolHostname      string `json:"poolHostname"`
	PoolServiceID     string `json:"poolServiceId"`
	ContainerID       string `json:"containerId"`
	ContainerNumber   int64  `json:"containerNumber"`
	ContainerHostname string `json:"containerHostname"`
	// AppVersionID is the pool version the container was created from, ""
	// in an older record.
	AppVersionID string               `json:"appVersionId,omitempty"`
	Lease        string               `json:"lease"`
	Branch       string               `json:"branch,omitempty"`
	Repo         string               `json:"repo,omitempty"` // the repository's identity (topology.CanonicalRepoURL), never cloned from nor a credential; "" in an older record
	HQ           *hq.RepoRef          `json:"hq,omitempty"`
	Task         string               `json:"task,omitempty"`
	Start        *topology.LeaseStart `json:"start,omitempty"`
	StartHead    string               `json:"startHead,omitempty"`
	StartRefused bool                 `json:"startRefused,omitempty"`
	Combine      []leaseStartHead     `json:"combine,omitempty"`
	// Base is the main commit the branch was cut from when it was new to
	// origin, so a lease joining its group later is cut from it too (DP-17);
	// "" when the branch was tracked from origin, or in an older record.
	Base       string `json:"base,omitempty"`
	AcquiredAt string `json:"acquiredAt"`
	// StableNumber is the container's ZEROPS_StableNumber as its checkout
	// read it in the container: the lease's preview port is previewPortBase +
	// it, so a sibling's preview URL is built from it (DP-31).
	// The platform reuses the slot after deletions, so it can differ from
	// the container number; 0 when the session had none, or in an older
	// record.
	StableNumber int `json:"stableNumber,omitempty"`
	// Caller: zcp took the lease for a Draft's caller (DP-44); an agent's
	// acquire of its key takes it over, at TakenOverAt (RFC 3339, UTC).
	Caller      bool   `json:"caller,omitempty"`
	TakenOverAt string `json:"takenOverAt,omitempty"`
	// Calls are the parts of its Draft's affected set its part's values
	// point at, as the Draft's last pass read them (RecordDraftCalls).
	Calls []string `json:"calls,omitempty"`
}

func (r leaseRecord) alias() string { return leaseAlias(r.PoolHostname, r.ContainerNumber) }

// view is the record as the agent sees it: never the lease.
func (r leaseRecord) view(state string) LeaseView {
	return LeaseView{
		HolderID: r.HolderID, Alias: r.alias(), Pool: r.PoolHostname, ContainerHostname: r.ContainerHostname,
		Branch: r.Branch, Repo: topology.RepoIdentity(r.Repo), HQ: r.HQ, Task: r.Task, State: state, AcquiredAt: r.AcquiredAt, Start: r.Start, Caller: r.Caller,
	}
}

// isLeaseAliasShape is the shape of an alias (<pool>-<number>), owned by
// platform.ValidateLeaseAlias; it is also what keeps an alias from naming a
// path outside the lease directory.
func isLeaseAliasShape(alias string) bool { return platform.ValidateLeaseAlias(alias) == nil }

func leaseDir(stateDir string) string { return filepath.Join(stateDir, "leases") }

// leaseRecordLockWait bounds the wait for an alias's record lock: whoever holds
// it only reads, writes or removes one small file under it.
const leaseRecordLockWait = 10 * time.Second

// leaseRecordLockPath is the lock of the record at alias, beside the per-key
// acquire locks (a record is replaced by rename and cannot carry it).
func leaseRecordLockPath(stateDir, alias string) string {
	return filepath.Join(stateDir, leaseLocksDir, "record-"+alias+".lock")
}

// lockLeaseRecord takes the record lock of alias (a flock, across this
// process's calls and every zcp process sharing the state directory). Every
// write of the record holds it, and so does every read of it that decides a
// removal or a rewrite, so another process's write never lands between zcp's
// read and its removal (DP-2). Nothing but the record's own file is read or
// written under it. The caller MUST call the returned release function.
func lockLeaseRecord(stateDir, alias string) (func(), error) {
	if stateDir == "" {
		return nil, errors.New("no state directory")
	}
	if !isLeaseAliasShape(alias) {
		return nil, fmt.Errorf("alias %q is not <pool>-<number>", alias)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, leaseLocksDir), 0o700); err != nil {
		return nil, fmt.Errorf("create lease lock directory: %w", err)
	}
	unlock, err := lockLeaseFileWithin(leaseRecordLockPath(stateDir, alias), leaseRecordLockWait)
	if err != nil {
		return nil, fmt.Errorf("lock the record of %s: %w", alias, err)
	}
	return unlock, nil
}

// writeLeaseRecord writes the record atomically with mode 0600, under its
// alias's record lock.
func writeLeaseRecord(stateDir string, rec leaseRecord) error {
	unlock, err := lockLeaseRecord(stateDir, rec.alias())
	if err != nil {
		return err
	}
	defer unlock()
	current, found, err := readLeaseRecord(stateDir, rec.alias())
	if err != nil {
		return err
	}
	if found && current.HolderID != "" {
		return mateHeldRefusal(rec.alias())
	}
	return writeLeaseRecordLocked(stateDir, rec)
}

// rewriteLeaseRecord writes rec over its own record — only while the record
// at its alias still names rec's lease and container (DP-2), checked and
// written under the alias's record lock. kept says why it was not written:
// the alias names another lease by now, or its record is gone (a release
// elsewhere dropped it) or unreadable.
func rewriteLeaseRecord(stateDir string, rec leaseRecord) (kept string, err error) {
	unlock, err := lockLeaseRecord(stateDir, rec.alias())
	if err != nil {
		return "", err
	}
	defer unlock()
	current, found, kept := leaseRecordToKeep(stateDir, rec)
	if kept != "" {
		return kept, nil
	}
	if !found {
		return rec.alias() + "'s record is gone — a release elsewhere dropped it — so zcp did not write it again", nil
	}
	rec.Task = current.Task
	rec.HQ = current.HQ
	rec.Calls = current.Calls
	return "", writeLeaseRecordLocked(stateDir, rec)
}

// writeLeaseRecordLocked is writeLeaseRecord once the caller holds the
// alias's record lock.
func writeLeaseRecordLocked(stateDir string, rec leaseRecord) error {
	if stateDir == "" {
		return errors.New("no state directory")
	}
	if !isLeaseAliasShape(rec.alias()) {
		return fmt.Errorf("alias %q is not <pool>-<number>", rec.alias())
	}
	dir := leaseDir(stateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".lease-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	defer os.Remove(tmp.Name()) // best effort: already gone after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, rec.alias()+".json")); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	publishMateLeases(stateDir, "record")
	return nil
}

// readLeaseRecords reads every lease record. One dropped between the listing
// and its read is gone; any other record that cannot be read or parsed, or
// whose name is not its own alias, is an error naming the file (failedRead):
// the record holds the only copy of its lease, so it is never skipped.
func readLeaseRecords(stateDir string) ([]leaseRecord, error) {
	if stateDir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(leaseDir(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read lease records: %w", err)
	}
	var out []leaseRecord
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(leaseDir(stateDir), e.Name())
		raw, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		var r leaseRecord
		if err == nil {
			err = json.Unmarshal(raw, &r)
		}
		if err == nil && (r.alias()+".json" != e.Name() || !isLeaseAliasShape(r.alias())) {
			err = recordsAnotherLease(r)
		}
		if err != nil {
			return nil, unreadLeaseRecord(stateDir, path, err)
		}
		out = append(out, r)
	}
	return out, nil
}

// unreadLeaseRecord is the failed read of the lease record at path. No answer
// tells the reader to delete the file: it may hold the only copy of the lease.
func unreadLeaseRecord(stateDir, path string, err error) error {
	return failedRead("zcp could not read the lease record "+path, err,
		"It may hold the only copy of a lease, so zcp neither skips nor removes it: repair it, or move it out of "+leaseDir(stateDir)+" once no lease of yours is recorded there (zerops_lease action=status lists the leases after that)")
}

// LeaseReleaseChange releases the lease addressed by alias and removes its
// record. It first asks the orchestrator whose the container is, with the
// lease (readLeaseOwnership, DP-2): one that is no longer this lease's —
// gone, being deleted, free, another holder's — is dropped as lost with its
// mount and alias stanza (releaseLost), never read over ssh and never released
// or deleted, since the orchestrator resets a free container whatever lease
// the release carries; one the orchestrator does not answer about is refused,
// forced or not, read from nothing and sent nothing. It
// then reads the container over ssh and refuses while it holds commits on no
// remote branch or unsaved files unless discard names the work (DP-4). The refusal leaves the
// mount, the record and the lease as they were. Every release resets the
// container (processes end) — or, under the warm policy, removes it with its
// lease when the pool already has its warm container, it runs an outdated
// version, or the pool is full and serves previews (DP-27) — and asks the orchestrator again right before it is sent.
// A container ssh cannot reach is asked about again: no longer the lease's,
// it is dropped as lost, unchecked; still the lease's, the release is refused.
// If the orchestrator fails the reservation is kept and so is the record. A lease the orchestrator no longer
// knows (it ended, or the container is gone) has nothing left to release: the
// record is dropped and the view says so. Before the orchestrator is asked,
// every other lease of its branch is handed the sibling overlay without it —
// the container goes to the pool's next acquirer under the same hostname — and
// a release that then fails, the orchestrator still reserving the container,
// hands it back with the lease still in (DP-26). A parked lease (DP-28) is
// started first so the guard can read it, and a release refused after that
// stops it again, so it stays parked.
//
// A lease zcp released before is answered as released, with when and why. An
// alias given out again since is released only for a caller by shows to mean
// the lease it names now.
func LeaseReleaseChange(ctx context.Context, d LeaseDeps, alias string, by LeaseReleaseBy, discard LeaseDiscard) (LeaseChange, error) {
	if change, done := releasedAlready(d.StateDir, alias); done {
		return change, nil
	}
	rec, err := loadLeaseRecord(d.StateDir, alias)
	if err != nil {
		return LeaseChange{}, err
	}
	if rec.HolderID != "" {
		return LeaseChange{}, mateHeldRefusal(alias)
	}
	if err := by.refuse(d.StateDir, rec, discard.Asked); err != nil {
		return LeaseChange{}, err
	}
	if err := wakeLeasePools(ctx, d, alias); err != nil {
		return LeaseChange{}, err
	}
	change, _, err := releaseSingleLease(ctx, d, rec, discard, false)
	return change, err
}

// LeaseReleaseCaller releases, through the unforced guard, the copy at
// alias zcp leased for a Draft's caller at acquiredAt, as the callers pass
// read it (DP-44): one the agent took over since, or one another acquire
// holds under the alias now, is refused (ErrCallerCopyTaken), before and
// under the group's lock.
func LeaseReleaseCaller(ctx context.Context, d LeaseDeps, alias, acquiredAt string) (LeaseView, error) {
	rec, err := loadLeaseRecord(d.StateDir, alias)
	if err != nil {
		return LeaseView{}, err
	}
	if !rec.Caller || rec.AcquiredAt != acquiredAt {
		return LeaseView{}, ErrCallerCopyTaken
	}
	if err := wakeLeasePools(ctx, d, alias); err != nil {
		return LeaseView{}, err
	}
	change, _, err := releaseSingleLease(ctx, d, rec, LeaseDiscard{}, false)
	if err != nil {
		return LeaseView{}, err
	}
	return change.Leases[0], nil
}

const mateLeaseReleaseCall = "zcp lease release --lease-id <id> --json"

func (r leaseRecord) releaseCall() string {
	if r.HolderID != "" {
		return mateLeaseReleaseCall
	}
	return leaseReleaseCallOf(r.alias(), recordBranch(r))
}

func mateHeldRefusal(aliases ...string) *platform.PlatformError {
	if len(aliases) == 1 {
		return platform.NewPlatformError(platform.ErrPermissionDenied, aliases[0]+" is held by the Mate (zcp lease acquire); only the Mate releases it", mateLeaseReleaseCall)
	}
	return platform.NewPlatformError(platform.ErrPermissionDenied, strings.Join(aliases, ", ")+" are held by the Mate (zcp lease acquire); only the Mate releases them", mateLeaseReleaseCall)
}

// LeaseReleaseByID releases exactly the holding named by id. Hold the group
// and key locks from the identity and sharing checks through the release.
func LeaseReleaseByID(ctx context.Context, d LeaseDeps, id string, confirm func(LeaseTargetInfo) bool) (LeaseChange, error) {
	if id == "" {
		return LeaseChange{}, platform.NewPlatformError(platform.ErrInvalidParameter, "A lease id is required", mateLeaseReleaseCall)
	}
	records, err := readLeaseRecords(d.StateDir)
	if err != nil {
		return LeaseChange{}, fmt.Errorf("read leases for release: %w", err)
	}
	i := slices.IndexFunc(records, func(r leaseRecord) bool { return r.matchesReleaseID(id) })
	if i < 0 {
		return LeaseChange{}, refuseMateHeldByAgentID(records, id)
	}
	candidate := records[i]
	if err := wakeLeasePools(ctx, d, candidate.alias()); err != nil {
		return LeaseChange{}, err
	}
	unlock, err := lockReleaseGroup(ctx, d, []leaseRecord{candidate}, mateLeaseReleaseCall)
	if err != nil {
		return LeaseChange{}, fmt.Errorf("lock lease for release: %w", err)
	}
	defer unlock()
	rec, found, err := matchLeaseID(d.StateDir, candidate.alias(), id)
	if err != nil {
		return LeaseChange{}, fmt.Errorf("match lease for release: %w", err)
	}
	if !found || !confirm(rec.targetInfo()) {
		return LeaseChange{}, nil
	}
	change, work, err := releaseSingleLease(ctx, d, rec, LeaseDiscard{}, true)
	if len(work) > 0 {
		err = &LeaseUnsavedError{Cause: err, Leases: work}
	}
	return change, err
}

// LeaseMateHolding is the holder id of the Mate's holding of branch of repo
// on pool (DP-40), "" when it holds none. It reads the records under that
// key's lock (lockLeaseKeys) within the release's lock wait, so an acquire of
// the key still in flight answers first; it reserves nothing and wakes no
// pool, so finding no holding costs a sleeping pool nothing. repo empty is
// the pool's recorded repository, as an acquire resolves it.
func LeaseMateHolding(ctx context.Context, d LeaseDeps, pool, repo, branch string) (string, error) {
	if !leasePoolNameRe.MatchString(pool) {
		return "", platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("'%s' is no pool service hostname", pool), "Pass the pool service's hostname as pool")
	}
	if err := validateLeaseBranch(branch); err != nil {
		return "", err
	}
	repoURL, err := resolveLeaseRepo(d, pool, repo)
	if err != nil {
		return "", err
	}
	wait := cmp.Or(d.GroupLockWait, leaseReleaseGroupWait)
	lctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	unlock, err := lockLeaseKeys(lctx, d.StateDir, repoURL, branch, []string{pool})
	if err != nil {
		return "", releaseLockRefusal(ctx, err, fmt.Sprintf("an acquire of branch %s held its lease's key for over %s — across its reservation and checkout", branch, wait), mateLeaseHeldReleaseCall)
	}
	defer unlock()
	records, err := readLeaseRecords(d.StateDir)
	if err != nil {
		return "", fmt.Errorf("read leases for release: %w", err)
	}
	for _, r := range records {
		if r.HolderID != "" && r.PoolHostname == pool && recordBranch(r) == branch && topology.SameRepoURL(r.Repo, repoURL) {
			return r.HolderID, nil
		}
	}
	return "", nil
}

const mateLeaseHeldReleaseCall = "zcp lease release --pool <pool> --branch <branch> --if-held --json"

// refuseMateHeldByAgentID refuses id when it names, in an agent lease's form
// (alias/acquiredAt), a holding the Mate keeps under an id of its own (DP-40):
// that holding is the Mate's to release, and the call says so rather than
// answer an empty success. nil when no record matches.
func refuseMateHeldByAgentID(records []leaseRecord, id string) error {
	if _, _, agentForm := strings.Cut(id, "/"); !agentForm {
		return nil
	}
	for _, r := range records {
		if r.HolderID != "" && r.matchesTaskLeaseID(id) {
			return mateHeldRefusal(r.alias())
		}
	}
	return nil
}

func (r leaseRecord) matchesReleaseID(id string) bool {
	if r.HolderID != "" {
		return r.HolderID == id
	}
	return r.matchesTaskLeaseID(id)
}

func matchLeaseID(stateDir, alias, id string) (leaseRecord, bool, error) {
	unlock, err := lockLeaseRecord(stateDir, alias)
	if err != nil {
		return leaseRecord{}, false, err
	}
	defer unlock()
	rec, found, err := readLeaseRecord(stateDir, alias)
	if err != nil || !found || !rec.matchesReleaseID(id) {
		return leaseRecord{}, false, err
	}
	return rec, true, nil
}

// An id release already holds these locks from before its record match.
func lockSingleRelease(ctx context.Context, d LeaseDeps, rec leaseRecord, groupLocked bool) (func(), error) {
	if groupLocked {
		return func() {}, nil
	}
	return lockReleaseGroup(ctx, d, []leaseRecord{rec}, rec.releaseCall())
}

func releaseSingleLease(ctx context.Context, d LeaseDeps, rec leaseRecord, discard LeaseDiscard, groupLocked bool) (LeaseChange, []LeaseUnsavedWork, error) {
	alias := rec.alias()
	// Check before mutate (O3): a container that is no longer this lease's is
	// neither read nor released, and one the orchestrator does not answer
	// about is not touched, forced or not.
	verdict := readLeaseOwnership(ctx, d, rec)
	switch {
	case verdict.own.lost():
		change, err := releaseLost(ctx, d, rec, verdict.why, groupLocked)
		return change, nil, err
	case verdict.own == leaseUnverified:
		return LeaseChange{}, nil, unverifiedLeaseRefusal(alias, "released", verdict)
	}
	var guard leaseGuardResult
	var restoreNote string
	if d.SSH != nil {
		restoreNote = d.Host.refreshAliases(ctx, d)
	}
	wake, err := wakeParkedForGuard(ctx, d, rec, verdict)
	wakeFailed := err != nil
	if wakeFailed {
		if why, ended := leaseEnded(err); ended {
			change, err := releaseLost(ctx, d, rec, why, groupLocked)
			return change, nil, err
		}
		if err = discard.decide([]copyRead{{rec: rec, err: err}}, singleDiscardCall(rec), err); err != nil {
			return LeaseChange{}, nil, reparkAfterRefusal(ctx, d, rec, wake, err)
		}
	} else {
		var held []LeaseUnsavedWork
		if guard, held, err = guardRelease(ctx, d, rec, discard); err != nil {
			return LeaseChange{}, held, reparkAfterRefusal(ctx, d, rec, wake, err)
		}
	}
	guard.note = joinNotes(restoreNote, wake.note(), guard.note)
	guard.woken = wake.started
	// The rewire, the release and the drop of the record run under the
	// group's lock (lockLeaseGroup): a release of a sibling, or an acquire's
	// rewire, computes its overlay before or after this one, never across it.
	unlockGroup, err := lockSingleRelease(ctx, d, rec, groupLocked)
	if err != nil {
		return LeaseChange{}, nil, reparkAfterRefusal(ctx, d, rec, wake, err)
	}
	defer unlockGroup()
	if callerCopyTaken(d.StateDir, rec) {
		// The agent's copy now, maybe running for it since this release
		// started it: never stopped again.
		return LeaseChange{}, nil, ErrCallerCopyTaken
	}
	if guard.lost == "" && releaseTargetChanged(d.StateDir, rec) {
		if guard.lost = replacedLeaseLost(ctx, d, rec); guard.lost == "" {
			return LeaseChange{}, nil, changedTargetRefusal(alias)
		}
	}
	var siblings []leaseRecord
	var rewired []LeaseRewire
	if d.SSH != nil && !leaseRecordReplaced(d.StateDir, rec) {
		// Records that cannot be read refuse before anything is released: a
		// sibling left wired to the container would reach its next holder.
		if siblings, err = siblingRecords(d.StateDir, rec); err != nil {
			return LeaseChange{}, nil, reparkAfterRefusal(ctx, d, rec, wake, err)
		}
		rewired = rewireLeases(ctx, d, siblings, map[string]bool{alias: true}, "without "+alias)
	}
	if wakeFailed {
		verdict = readLeaseOwnership(ctx, d, rec)
		switch {
		case verdict.own.lost():
			guard.lost = verdict.why
		case verdict.own == leaseUnverified:
			err := unverifiedLeaseRefusal(alias, "released", verdict)
			return LeaseChange{}, nil, reparkAfterRefusal(ctx, d, rec, wake, handBackOverlay(ctx, d, rec, siblings, rewired, err))
		}
	}
	if guard.lost == "" && (!wakeFailed || !parkedContainer(verdict.container)) {
		// The guard read the container before the wait for the lock and the
		// rewire, either of which can outlast work landing there (a
		// conversation sharing the lease): it reads it again right before
		// the reset (DP-4).
		saves, saveErr := saveCopies(ctx, d, []keptCopy{guard.keep})
		if saveErr != nil {
			return LeaseChange{}, nil, reparkAfterRefusal(ctx, d, rec, wake, handBackOverlay(ctx, d, rec, siblings, rewired, saveErr))
		}
		again, held, err := guardRelease(ctx, d, rec, discard)
		if err == nil && again.lost == "" {
			err = guard.keep.unchanged(ctx, d, again.keep)
			if err == nil {
				err = saves.check()
			}
		}
		guard.recovery = saves[0].note
		if err != nil {
			return LeaseChange{}, held, reparkAfterRefusal(ctx, d, rec, wake, handBackOverlay(ctx, d, rec, siblings, rewired, err))
		}
		guard.lost, guard.note = again.lost, joinNotes(guard.note, again.note)
	}
	release := rec
	release.canDrop = true
	view, err := releaseGuarded(ctx, d, release, guard, parkedContainer(verdict.container))
	if err != nil {
		return LeaseChange{}, nil, reparkAfterRefusal(ctx, d, rec, wake, handBackOverlay(ctx, d, rec, siblings, rewired, err))
	}
	return LeaseChange{Leases: []LeaseView{view}, Rewired: rewired}, nil, nil
}

// releaseLost is the release of a lease whose container is no longer its own
// (gone, free, another holder's — why says which): the branch's other leases
// get the overlay without it, as before any release (DP-26), and the record
// is dropped as lost with its mount and alias stanza, under the group's lock
// and the lease's key lock (lockReleaseGroup). Nothing is read from
// the container and the orchestrator releases and deletes nothing: a free
// container is reset by a release whatever lease it carries.
func releaseLost(ctx context.Context, d LeaseDeps, rec leaseRecord, why string, groupLocked bool) (LeaseChange, error) {
	unlock, err := lockSingleRelease(ctx, d, rec, groupLocked)
	if err != nil {
		return LeaseChange{}, err
	}
	defer unlock()
	var rewired []LeaseRewire
	// An alias another zcp took again — maybe for a lease of this branch —
	// still names a lease: the siblings are not handed an overlay without it.
	if d.SSH != nil && !leaseRecordReplaced(d.StateDir, rec) {
		siblings, err := siblingRecords(d.StateDir, rec)
		if err != nil {
			return LeaseChange{}, err
		}
		rewired = rewireLeases(ctx, d, siblings, map[string]bool{rec.alias(): true}, "without "+rec.alias())
	}
	rec.canDrop = true
	view, err := dropLostLease(ctx, d, rec, why)
	if err != nil {
		return LeaseChange{}, err
	}
	return LeaseChange{Leases: []LeaseView{view}, Rewired: rewired}, nil
}

// releaseGuarded releases a lease whose guard passed. It runs the
// unmount, release with a reset — or delete the container when it
// cannot be reset (DP-15) — and drop the record and its alias stanza; a
// container the guard could not reach and the orchestrator no longer gives
// this lease is dropped as lost, released nothing (dropLostLease). The
// guard's note leads the view's. It is the one release step of a lease, alone
// or as a member of its branch's release (DP-23).
// parked is whether the orchestrator listed the lease's container stopped
// when the release asked it (parkedContainer).
func releaseGuarded(ctx context.Context, d LeaseDeps, rec leaseRecord, guard leaseGuardResult, parked bool) (LeaseView, error) {
	var view LeaseView
	var err error
	if guard.lost != "" {
		view, err = dropLostLease(ctx, d, rec, guard.lost)
	} else {
		view, err = releaseAndDetach(ctx, d, rec, rec.alias())
	}
	if err != nil {
		return LeaseView{}, err
	}
	view.Recovery = guard.recovery
	view.Note = joinNotes(guard.note, view.Note, releasedParkedNote(parked, guard, view))
	return view, nil
}

// releaseAndDetach unmounts the lease, releases the container with a reset and
// drops the record and its alias stanza.
func releaseAndDetach(ctx context.Context, d LeaseDeps, rec leaseRecord, alias string) (LeaseView, error) {
	// The mount goes first: a reset or a release pulls the container out from
	// under it. A mount that will not unmount is a note, never a reason to
	// keep the container reserved. A record at the alias that is not this
	// lease's by now (another zcp took the container again under it) comes
	// with that lease's mount: it stays, and the release says so when it
	// finds the record kept.
	unmountNote := ""
	if !leaseRecordReplaced(d.StateDir, rec) {
		unmountNote = d.Host.detachMount(ctx, d, rec)
	}
	view, err := releaseLease(ctx, d, rec, alias, true)
	if err != nil {
		return LeaseView{}, err
	}
	// The record is gone: take its stanza out of the alias file.
	view.Note = joinNotes(view.Note, unmountNote, d.Host.refreshAliases(ctx, d))
	return view, nil
}

// joinNotes joins the non-empty notes.
func joinNotes(notes ...string) string {
	var kept []string
	for _, n := range notes {
		if n != "" {
			kept = append(kept, n)
		}
	}
	return strings.Join(kept, "; ")
}

// releaseLease releases the container with the orchestrator and drops the
// record (every successful outcome drops it). A pool that is gone or being
// deleted holds nothing of the lease: its record is dropped as lost, saying
// why (DP-20), whichever read tells — the search, or the read by id once the
// orchestrator could not be reached or asked.
func releaseLease(ctx context.Context, d LeaseDeps, rec leaseRecord, alias string, reset bool) (LeaseView, error) {
	// The pool as the verdict read it: a search that lags is no proof it is
	// gone, so its miss is decided by the read by id (recordPool).
	rp, gone, err := recordPool(ctx, d, rec)
	switch {
	case gone != "":
		return dropGoneRecord(d.StateDir, rec, gone)
	case err != nil:
		return LeaseView{}, err
	}
	release := func() (LeaseView, error) { return releaseOnOrchestrator(ctx, d, rp, rec, alias, reset) }
	if reset && d.Warm != nil {
		// The pool keeps its warm container: this one is kept, reset, or
		// removed with its own lease (DP-27).
		return d.Warm.keepOrRemove(ctx, d, rp, rec, release)
	}
	return release()
}

// dropGoneRecord drops the record of a lease its pool holds nothing of any
// more, saying why (DP-20).
func dropGoneRecord(stateDir string, rec leaseRecord, why string) (LeaseView, error) {
	return dropLeaseRecord(stateDir, rec, LeaseStateLost, why+", so there was nothing to release; the record is dropped")
}

// releaseOnOrchestrator releases the container with the orchestrator — with
// a reset, or deleting it when it cannot be reset (DP-15) — and drops the
// record; a lease the orchestrator no longer knows, or a pool deleted since,
// is dropped as lost.
func releaseOnOrchestrator(ctx context.Context, d LeaseDeps, rp *resolvedPool, rec leaseRecord, alias string, reset bool) (LeaseView, error) {
	result, err := releaseReservedPlace(ctx, d, rp, rec, alias, reset)
	if err != nil {
		return LeaseView{}, fmt.Errorf("release reserved container: %w", err)
	}
	if result.needsDelete {
		return deleteUnresettable(ctx, d, rp, rec, alias)
	}
	return dropLeaseRecord(d.StateDir, rec, result.state, result.note)
}

type reservedPlaceRelease struct {
	state       string
	note        string
	needsDelete bool
}

// releaseReservedPlace is the orchestrator hand-back of a working lease. The caller updates its own record on success.
func releaseReservedPlace(ctx context.Context, d LeaseDeps, rp *resolvedPool, rec leaseRecord, alias string, reset bool) (reservedPlaceRelease, error) {
	// Asked right before the release: the orchestrator checks no lease on a
	// free container, so a release of one this lease no longer holds would
	// reset it under whoever acquires it next (DP-2).
	switch v := renewOwnership(ctx, d, rp, rec); {
	case v.own.lost():
		return reservedPlaceRelease{state: LeaseStateLost, note: lostDropNote(v.why)}, nil
	case v.own == leaseUnverified:
		return reservedPlaceRelease{}, unverifiedLeaseRefusal(alias, "released", v)
	}
	if _, err := rp.api.Release(ctx, rec.ContainerID, rec.Lease, reset); err != nil {
		var se *platform.SwarmError
		if reset && errors.As(err, &se) && se.Reason == platform.SwarmReasonNoPrimarySnapshot {
			// Never released unreset: the next holder would get its files (DP-15).
			return reservedPlaceRelease{needsDelete: true}, nil
		}
		if errors.As(err, &se) && (se.Reason == platform.SwarmReasonUnknownLease || se.Reason == platform.SwarmReasonContainerNotFound) {
			return reservedPlaceRelease{state: LeaseStateLost, note: "the orchestrator no longer held this container for this lease, so there was nothing to release; the record is dropped"}, nil
		}
		// Final only once a renew agrees, as for a stop, a start and a delete:
		// the record holds the only copy of the lease.
		switch v, held := heldByOtherAsked(ctx, d, rp, rec, err); {
		case held && v.own.lost():
			return reservedPlaceRelease{state: LeaseStateLost, note: lostDropNote(v.why)}, nil
		case held && v.own == leaseUnverified:
			return reservedPlaceRelease{}, heldByOtherUnverifiedRefusal(alias, "released", v)
		}
		// An orchestrator that could not be reached may be one of a pool
		// deleted since the search was read.
		if !errors.As(err, &se) {
			if why := leasePoolGoneWhy(ctx, d, rec); why != "" {
				return reservedPlaceRelease{state: LeaseStateLost, note: why + ", so there was nothing to release; the record is dropped"}, nil
			}
		}
		return reservedPlaceRelease{}, leaseOrchestratorError(ctx, d, rp, "release "+alias, err)
	}
	return reservedPlaceRelease{state: LeaseStateReleased}, nil
}

// dropLeaseRecord removes rec's record and returns its view in the given
// state — only while the record at its alias is still rec's lease (DP-2).
// Another zcp process sharing the state directory may have released the
// container and taken it again under the same alias meanwhile (a released
// container stays in the pool as its warm one, DP-27): that record, its ssh
// stanza and its mount are another lease's, so they are left alone and the
// view says so (recordKept). So is a record zcp cannot read: it cannot tell
// it is the lease's own. The check and the removal hold the alias's record
// lock, so no write of another process lands between them.
func dropLeaseRecord(stateDir string, rec leaseRecord, state, note string) (LeaseView, error) {
	if rec.HolderID != "" && !rec.canDrop {
		return LeaseView{}, mateHeldRefusal(rec.alias())
	}
	v := rec.view(state)
	unlock, err := lockLeaseRecord(stateDir, rec.alias())
	if err != nil {
		return LeaseView{}, &recordStaysError{rec: rec, state: state, err: err}
	}
	defer unlock()
	ended, remembered := endedOnce(stateDir, rec)
	if kept := keptRecordNote(stateDir, rec); kept != "" {
		// A late release of rec spares the alias's next lease only if rec's
		// end is remembered.
		if next, held, err := readLeaseRecord(stateDir, rec.alias()); err == nil && held && next.AcquiredAt != rec.AcquiredAt && !remembered {
			if err := keepEndedLease(stateDir, rec, state); err != nil {
				kept += fmt.Sprintf("; that the earlier lease ended could not be saved (%v), so release the alias only with its branch", err)
			}
		}
		v.Note, v.recordKept = joinNotes(strings.TrimSuffix(note, recordDroppedTail), kept), kept
		return v, nil
	}
	// Written first: a kill in between leaves a lease that can be released
	// again, never an alias whose earlier lease nobody remembers.
	// A lease already remembered as ended is one whose drop was cut short: it
	// did not end outside zcp.
	if remembered && state == LeaseStateLost {
		v = rec.view(ended.State)
		note = ended.words()
	} else if err := keepEndedLease(stateDir, rec, state); err != nil {
		return LeaseView{}, &recordStaysError{rec: rec, state: state, err: fmt.Errorf("its end could not be saved: %w", err)}
	}
	path := filepath.Join(leaseDir(stateDir), rec.alias()+".json")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return LeaseView{}, &recordStaysError{rec: rec, state: state, err: err}
	}
	publishMateLeases(stateDir, "release")
	v.Note = note
	return v, nil
}

// recordStaysError is a lease that holds its container no more, whose record
// could not be dropped. Another lease may take its alias meanwhile, so the call
// that drops the record names the branch and never forces.
type recordStaysError struct {
	rec   leaseRecord
	state string
	err   error
}

func (e *recordStaysError) Error() string {
	return fmt.Sprintf("the container is no longer this lease's (%s), but the record of %s stays: %v. Drop it with %s", e.state, e.rec.alias(), e.err, e.call())
}

func (e *recordStaysError) Unwrap() error { return e.err }

func (e *recordStaysError) call() string { return e.rec.releaseCall() }

// DropCall is the call that drops the lease's record when only the record
// stayed behind a release, "" when v's lease is still held or fully gone.
func (v LeaseView) DropCall() string {
	var stays *recordStaysError
	if errors.As(v.Failure, &stays) {
		return stays.call()
	}
	return ""
}

// recordDroppedTail ends a view's note on a dropped record.
const recordDroppedTail = "; the record is dropped"

// keptRecordNote says why the record at rec's alias is not rec's to drop —
// it names another lease than rec (another lease string, or another
// container), or it cannot be read — and "" when it is rec's, or there is
// none.
func keptRecordNote(stateDir string, rec leaseRecord) string {
	_, _, note := leaseRecordToKeep(stateDir, rec)
	return note
}

// leaseRecordToKeep also gives a metadata rewrite the current task, so a
// checkout started before the Mate told the task cannot overwrite it.
func leaseRecordToKeep(stateDir string, rec leaseRecord) (leaseRecord, bool, string) {
	alias := rec.alias()
	raw, err := os.ReadFile(filepath.Join(leaseDir(stateDir), alias+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return leaseRecord{}, false, ""
	}
	var cur leaseRecord
	if err == nil {
		err = json.Unmarshal(raw, &cur)
	}
	switch {
	case err != nil:
		return leaseRecord{}, false, fmt.Sprintf("%s's record could not be read (%v), so zcp kept it rather than drop a record it cannot tell is this lease's: remove .zcp/state/leases/%s.json if no lease of yours should be recorded there", alias, err, alias)
	case cur.Lease != rec.Lease || cur.ContainerID != rec.ContainerID || cur.HolderID != rec.HolderID:
		return leaseRecord{}, false, alias + " now names another lease — a zcp sharing this state directory took the pool's container again under it — so zcp left that lease's record, ssh alias and mount alone"
	}
	return cur, true, ""
}

// leaseRecordReplaced reports whether the record at rec's alias is not rec's
// to drop, write over or unmount (keptRecordNote).
func leaseRecordReplaced(stateDir string, rec leaseRecord) bool {
	return keptRecordNote(stateDir, rec) != ""
}

// loadLeaseRecord reads the record of one alias.
func loadLeaseRecord(stateDir, alias string) (leaseRecord, error) {
	if !isLeaseAliasShape(alias) {
		return leaseRecord{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("'%s' is not a lease alias", alias),
			"A lease is addressed by <pool>-<container number>, e.g. devpool-3; zerops_lease action=status lists them")
	}
	rec, found, err := readLeaseRecord(stateDir, alias)
	if err != nil || found {
		return rec, err
	}
	return leaseRecord{}, noLeaseRecord(stateDir, alias)
}

// readLeaseRecord distinguishes an absent alias from an unreadable record.
// Callers validate the alias before using it as a filename.
func readLeaseRecord(stateDir, alias string) (leaseRecord, bool, error) {
	path := filepath.Join(leaseDir(stateDir), alias+".json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return leaseRecord{}, false, nil
	}
	var rec leaseRecord
	if err == nil {
		err = json.Unmarshal(raw, &rec)
	}
	if err == nil && rec.alias() != alias {
		err = recordsAnotherLease(rec)
	}
	if err != nil {
		return leaseRecord{}, false, unreadLeaseRecord(stateDir, path, err)
	}
	return rec, true, nil
}

// recordsAnotherLease is the error of a lease record whose file is named for
// another alias than it records.
func recordsAnotherLease(rec leaseRecord) error {
	return fmt.Errorf("it records lease %q, not the one its name says", rec.alias())
}
