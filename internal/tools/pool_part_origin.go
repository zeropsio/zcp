package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A part whose pair is keyed by its dev pool (docs/spec-workflows.md §13
// PM-10) has no push-source checkout: the pool's hostname reaches a random
// one of its containers, possibly someone's lease (§8 PS-3). Launch and
// export read such a part from its origin instead (§10 P-LP-20, §9 E10): the
// pair's recorded origin at the ref production builds, fetched into a
// scratch repository of zcp's own — deterministic, and never a container.

// poolPartSource is what the origin of a pool-keyed part holds at the ref
// launch and export read.
type poolPartSource struct {
	// RepoURL is the pair's recorded origin, verbatim (meta.RemoteURL).
	RepoURL string
	// Ref is the ref read: the recorded tracked ref, else the origin's
	// default branch (launchPushProofRef).
	Ref string
	// CommitSHA is the tip the read fetched.
	CommitSHA string
	// ZeropsYAMLBody is the root zerops.yaml (else zerops.yml) CommitSHA
	// holds, "" for neither.
	ZeropsYAMLBody string
}

// poolPartOriginDeps is what the read needs besides the meta: the platform
// client and project the pool's GIT_TOKEN is read through, and the
// container's description.
type poolPartOriginDeps struct {
	client    platform.Client
	rt        runtime.Info
	projectID string
}

// poolPartOriginError is an origin the read could not read: the pool keying
// the pair, the origin and ref asked, what went wrong in git's own words and
// what to fix.
type poolPartOriginError struct {
	pool, origin, ref, said, fix string
}

func (e *poolPartOriginError) Error() string {
	origin := topology.RedactRepoURLCredentials(e.origin)
	if origin == "" {
		origin = "no origin"
	}
	return fmt.Sprintf("zcp could not read %s at %s — the origin of the part keyed by the dev pool %s, which holds no checkout of its own: %s. %s",
		origin, e.ref, e.pool, e.said, e.fix)
}

// originReads is one tool call's reads of pool-keyed parts' origins
// (docs/spec-workflows.md §10 P-LP-20): each origin's tip is fetched once per
// call and every reader of the call — the read-side gate, the source read,
// the baseline, the publish-side gate, export — shares it, and its failure.
// It rides the call's context (withOriginReads), never a package variable.
type originReads struct {
	mu    sync.Mutex
	reads map[string]originRead
}

// originRead is one origin read of a call: what it read, or why it could not.
type originRead struct {
	source *poolPartSource
	err    error
}

type originReadsKey struct{}

// withOriginReads gives ctx a tool call's origin reads, keeping the ones ctx
// already carries.
func withOriginReads(ctx context.Context) context.Context {
	if _, ok := ctx.Value(originReadsKey{}).(*originReads); ok {
		return ctx
	}
	return context.WithValue(ctx, originReadsKey{}, &originReads{reads: map[string]originRead{}})
}

// readPoolPartOrigin reads the origin of the part whose pair meta is keyed by
// its dev pool — once per tool call when ctx carries the call's reads
// (withOriginReads). Nothing reaches the pool, a lease or the stage: the
// origin is fetched in zcp's own process (ops.ReadOriginTip), with the pool's
// GIT_TOKEN as the credential when zcp's token reads it (poolGitTokenFor). A
// failure is a *poolPartOriginError naming what to fix.
func readPoolPartOrigin(ctx context.Context, deps poolPartOriginDeps, meta *workflow.ServiceMeta) (*poolPartSource, error) {
	reads, ok := ctx.Value(originReadsKey{}).(*originReads)
	if !ok {
		return fetchPoolPartOrigin(ctx, deps, meta)
	}
	key := strings.Join([]string{meta.Hostname, strings.TrimSpace(meta.RemoteURL), launchPushProofRef(meta), string(meta.GitPushState)}, "\x00")
	reads.mu.Lock()
	read, done := reads.reads[key]
	reads.mu.Unlock()
	if done {
		return read.source, read.err
	}
	source, err := fetchPoolPartOrigin(ctx, deps, meta)
	reads.mu.Lock()
	reads.reads[key] = originRead{source: source, err: err}
	reads.mu.Unlock()
	return source, err
}

// fetchPoolPartOrigin is readPoolPartOrigin's one fetch.
func fetchPoolPartOrigin(ctx context.Context, deps poolPartOriginDeps, meta *workflow.ServiceMeta) (*poolPartSource, error) {
	ref := launchPushProofRef(meta)
	remote := strings.TrimSpace(meta.RemoteURL)
	if remote != "" && hqPairWired(meta) && ops.IsHQRemote(remote, hqAddress(deps.rt)) {
		return readPoolPartHQOrigin(ctx, deps.rt, meta, remote)
	}
	if remote == "" || meta.GitPushState != topology.GitPushConfigured {
		return nil, &poolPartOriginError{
			pool: meta.Hostname, origin: remote, ref: ref,
			said: fmt.Sprintf("the pair records no configured origin (git-push %q)", meta.GitPushState),
			fix:  "A pool-keyed pair keeps the origin its dev service pushed to, and git-push-setup refuses the pair: the part has no origin zcp can read until one is recorded.",
		}
	}
	token, how := poolGitTokenFor(ctx, deps, meta)
	tip, err := ops.ReadOriginTip(ctx, remote, ref, token)
	if err != nil {
		e := &poolPartOriginError{pool: meta.Hostname, origin: remote, ref: ref, said: fmt.Sprintf("%v (%s)", err, how)}
		if errors.Is(err, ops.ErrOriginRefMissing) {
			e.fix = fmt.Sprintf("Push %s to the origin from a lease of the pool (zerops_lease action=\"acquire\" pool=%q branch=\"<your branch>\"), then call again.", poolPartRefWords(ref), meta.Hostname)
		} else {
			e.fix = fmt.Sprintf("Make the origin readable from this container: reachable, and readable with the person's GIT_TOKEN on the pool %q — a credential the person gives, never one zcp writes or asks for in the conversation. Then call again.", meta.Hostname)
		}
		return nil, e
	}
	return &poolPartSource{RepoURL: remote, Ref: tip.Ref, CommitSHA: tip.CommitSHA, ZeropsYAMLBody: tip.ZeropsYAML}, nil
}

// readPoolPartHQOrigin reads the pair's repository in this container's HQ on
// main — what a Mate's stage tracks (§8 DP-8) — through the Mate credential,
// which hq.Scratch hands git in its environment, scoped to HQ's address. One
// fetch of main's tip answers the commit and the zerops.yaml it holds.
func readPoolPartHQOrigin(ctx context.Context, rt runtime.Info, meta *workflow.ServiceMeta, remote string) (*poolPartSource, error) {
	e := &poolPartOriginError{pool: meta.Hostname, origin: remote, ref: hqBase}
	hqc, err := hq.Open(noHTTPDoer{}, hqIdentity(rt))
	if err != nil {
		e.said = fmt.Sprintf("this container presents no HQ identity to read its repository in HQ (%v)", err)
		e.fix = "Call again once this container is linked to HQ."
		return nil, e
	}
	scratch, err := hqc.OpenScratch(ctx, meta.HQ.AppID, meta.HQ.Repo)
	if err != nil {
		e.said = fmt.Sprintf("its repository in HQ could not be opened (%v)", err)
		e.fix = "Call again once this container can address its repositories in HQ."
		return nil, e
	}
	defer scratch.Close()
	head, found, err := scratch.FetchTip(ctx, hqBase)
	if err != nil {
		e.said = fmt.Sprintf("HQ did not give its %s (%v)", hqBase, err)
		e.fix = "Call again once HQ answers."
		return nil, e
	}
	if !found {
		e.said = fmt.Sprintf("its repository in HQ holds no %s yet", hqBase)
		guide := mergeGuidanceOf(hqIdentity(rt).ReadMate(hq.MatePartApp))
		e.fix = fmt.Sprintf("The part's work reaches %s in HQ through a change %s merges. Call again once one has.", hqBase, guide.who()) + guide.note()
		return nil, e
	}
	body := ""
	for _, name := range []string{"zerops.yaml", "zerops.yml"} {
		file, ok, err := scratch.File(ctx, head, name)
		if err != nil {
			e.said = fmt.Sprintf("HQ's %s at %s could not be read (%v)", name, head, err)
			e.fix = "Call again once HQ answers."
			return nil, e
		}
		if ok {
			body = strings.TrimRight(file, "\n")
			break
		}
	}
	return &poolPartSource{RepoURL: remote, Ref: hqBase, CommitSHA: head, ZeropsYAMLBody: body}, nil
}

// noHTTPDoer is the HTTP client of an HQ client that makes no API call: a
// scratch talks git to HQ, never HTTP through it, so any call is refused.
type noHTTPDoer struct{}

func (noHTTPDoer) Do(*http.Request) (*http.Response, error) {
	return nil, errors.New("the origin read of a pool-keyed part makes no HQ API call")
}

// poolPartRefWords names ref for a person: the default branch for HEAD.
func poolPartRefWords(ref string) string {
	if ref == symbolicHeadRef {
		return "a default branch"
	}
	return "the branch " + ref
}

// poolGitTokenFor is the pool's GIT_TOKEN as the env API reads it — the
// dev's, which the pool migration copied there (PM-4) — and how it was read,
// for a failure to name. "" when zcp's token reads it masked, the pool holds
// none, or the read failed: the origin is then read without a credential,
// which a public repository answers. The value goes to git's environment
// alone, never into a result, an error or a log.
func poolGitTokenFor(ctx context.Context, deps poolPartOriginDeps, meta *workflow.ServiceMeta) (token, how string) {
	if deps.client == nil {
		return "", "read without a credential: no platform client to read the pool's GIT_TOKEN"
	}
	serviceID := ""
	if meta.DevPool != nil {
		serviceID = meta.DevPool.ServiceID
	}
	if serviceID == "" {
		svc, err := ops.LookupService(ctx, deps.client, deps.projectID, meta.Hostname)
		if err != nil {
			return "", fmt.Sprintf("read without a credential: the pool was not found to read its GIT_TOKEN (%v)", err)
		}
		serviceID = svc.ID
	}
	envs, err := ops.FetchServiceEnv(ctx, deps.client, serviceID)
	if err != nil {
		return "", fmt.Sprintf("read without a credential: the pool's GIT_TOKEN could not be read (%v)", err)
	}
	for _, e := range envs {
		if e.Key != ops.GitTokenEnvKey {
			continue
		}
		if e.Masked || e.Content == "" {
			return "", "read without a credential: zcp's token reads the pool's GIT_TOKEN masked — a token that reads sensitive values does"
		}
		return e.Content, "read with the pool's GIT_TOKEN"
	}
	return "", "read without a credential: the pool holds no GIT_TOKEN"
}
