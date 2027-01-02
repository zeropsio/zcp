package tools

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// recordHQOrigin records on a wired pair how the Mate's own state in HQ says
// its repository's code is kept (workflow.HQRepoRef.Origin), so status names
// it without asking HQ. A state of another application, or not naming the
// repository, leaves the record as it is, and a pair gone from disk meanwhile
// (a pool migration re-keyed it) keeps no stub.
func recordHQOrigin(stateDir string, m *workflow.ServiceMeta, state hq.MateState) {
	origin, ok := hqOriginIn(state, m.HQ)
	if !ok || m.HQ.Origin != nil && *m.HQ.Origin == origin {
		return
	}
	_ = workflow.UpsertServiceMeta(stateDir, m.Hostname, func(meta *workflow.ServiceMeta, existed bool) error {
		if !existed || meta.HQ == nil || meta.HQ.AppID != m.HQ.AppID || meta.HQ.Repo != m.HQ.Repo {
			return workflow.ErrSkipWrite
		}
		meta.HQ.Origin = &origin
		return nil
	})
	m.HQ.Origin = &origin
}

// hqOriginIn is how state says the code of the repository ref names is kept,
// false when state cannot say: its application or repositories were not read, it does not
// name that repository, or holds the Mate in another application.
func hqOriginIn(state hq.MateState, ref *workflow.HQRepoRef) (workflow.HQOrigin, bool) {
	if inApp, err := stateInApp(state, ref.AppID); err != nil || !inApp {
		return workflow.HQOrigin{}, false
	}
	repo, err := state.Repo(ref.Repo)
	if err != nil || repo == nil {
		return workflow.HQOrigin{}, false
	}
	if repo.Origin == nil {
		return workflow.HQOrigin{Mode: workflow.HQOriginNone}, true
	}
	return workflow.HQOrigin{Mode: repo.Origin.Mode, URL: repo.Origin.URL}, true
}

// attachBriefingOrigins gives develop's briefings the way HQ keeps each wired
// pair's code, as status gives it. A project that wires no pair asks HQ nothing.
func attachBriefingOrigins(ctx context.Context, services []workflow.ServiceSnapshot, stateDir string, rt runtime.Info, ask func() hq.MateRead) {
	if !slices.ContainsFunc(services, func(s workflow.ServiceSnapshot) bool { return s.HQRepo != "" }) {
		return
	}
	var state *hq.MateState
	if rt.MateEnabled {
		if heard, err := ask().State(); err == nil {
			state = &heard
		}
	}
	attachHQStateOrigins(services, stateDir, state, mateRepoLists(ctx, rt))
}

// attachHQStateOrigins projects the current status from the Mate's state HQ
// answered, and from remotes (gitHubOf) whether a connection to GitHub stopped:
// the address is then a former one, so one GitHub still answers a fetch at is
// current, while only merging waits.
func attachHQStateOrigins(services []workflow.ServiceSnapshot, stateDir string, state *hq.MateState, remotes func(app string) ([]hq.AppRepo, error)) {
	for i := range services {
		if services[i].HQRepo == "" {
			continue
		}
		services[i].HQOrigin = nil
		if state == nil {
			continue
		}
		m, err := workflow.FindServiceMeta(stateDir, services[i].Hostname)
		if err == nil && hqPairWired(m) {
			if origin, ok := hqOriginIn(*state, m.HQ); ok {
				if repo, _ := state.Repo(m.HQ.Repo); repo != nil && origin.Mode == hq.OriginOnGitHub {
					if gitHub := gitHubOf(remotes, m.HQ.AppID, m.HQ.Repo, repo.Origin); gitHub.Stands == hq.GitHubStopped && !gitHub.Fetches() {
						origin.Mode = workflow.HQOriginStopped
					}
				}
				services[i].HQOrigin = &origin
			}
		}
	}
}

// The Mate's start usually moves origin before develop starts. Save the move so the agent sees it once.
// A pool hostname can reach someone else's lease. Each lease sets its own origin.
func hqPairOrigin(ctx context.Context, sshDeployer ops.SSHDeployer, stateDir string, hqc hq.Client, m *workflow.ServiceMeta) string {
	if m.DevIsPool() {
		return ""
	}
	url, err := hqPairOriginTarget(hqc.Address(), hqc.OrgID(), m)
	if err != nil {
		return fmt.Sprintf("its checkout's origin could not be pointed at its repository in HQ: %v", err)
	}
	if url == "" {
		return ""
	}
	// A rewire saves the previous origin as a separate remote. Report a move off GitHub there too.
	var drop strings.Builder
	fmt.Fprintf(&drop, `{ [ "$(git remote get-url %s 2>/dev/null)" != %s ] || git remote remove %s 2>/dev/null || true; } && `,
		ops.KeptOriginRemote, ops.ShellQuote(url), ops.KeptOriginRemote)
	fromGitHub := m.HQ.Origin.Mode == hq.OriginOnGitHub && m.HQ.Origin.URL != ""
	if fromGitHub {
		fmt.Fprintf(&drop, `{ [ "$(git remote get-url %s 2>/dev/null)" != %s ] || { git remote remove %s 2>/dev/null; echo %s %s; }; } && `,
			ops.KeptOriginRemote, ops.ShellQuote(m.HQ.Origin.URL), ops.KeptOriginRemote, originMovedMarker, ops.ShellQuote(m.HQ.Origin.URL))
	}
	out, err := sshDeployer.ExecSSH(ctx, m.Hostname, fmt.Sprintf(
		`cd %s && %scur=$(git remote get-url origin 2>/dev/null || true); if [ "$cur" != %s ]; then { git remote set-url origin %s 2>/dev/null || git remote add origin %s; } && echo %s "$cur"; fi`,
		ops.ShellQuote(hqPairWorkingDir(m)), drop.String(),
		ops.ShellQuote(url), ops.ShellQuote(url), ops.ShellQuote(url), originMovedMarker))
	was, moved := originMovedFrom(string(out))
	switch {
	case err != nil:
		return fmt.Sprintf("its checkout's origin could not be pointed at its repository in HQ, %s (%v) — retrying on the next pass", url, err)
	case !moved:
		return ""
	case fromGitHub && sameGitRepository(was, m.HQ.Origin.URL):
		moved := workflow.HQOriginMoved{From: m.HQ.Origin.URL, To: url}
		if recordHQOriginMoved(stateDir, m, moved) {
			return ""
		}
		// Said now rather than never.
		return originMovedWords(moved)
	}
	return fmt.Sprintf("its checkout's origin is its repository in HQ again (%s)", url)
}

func originMovedWords(moved workflow.HQOriginMoved) string {
	return fmt.Sprintf("its checkout's origin is its repository in HQ now (%s), no longer GitHub. Fetch origin before you push.", moved.To)
}

// recordHQOriginMoved records on the pair that a pass moved its checkout's
// origin off GitHub, for develop's start to tell the agent
// (takeHQOriginMoved): the record is the pair's own file, so it outlives the
// restart a zcp update is. false when it could not be written, or the pair
// is gone from disk or wired to another repository meanwhile.
func recordHQOriginMoved(stateDir string, m *workflow.ServiceMeta, moved workflow.HQOriginMoved) bool {
	recorded := false
	err := workflow.UpsertServiceMeta(stateDir, m.Hostname, func(meta *workflow.ServiceMeta, existed bool) error {
		if !existed || meta.HQ == nil || meta.HQ.AppID != m.HQ.AppID || meta.HQ.Repo != m.HQ.Repo {
			return workflow.ErrSkipWrite
		}
		meta.HQ.OriginMoved = &moved
		recorded = true
		return nil
	})
	if err != nil || !recorded {
		return false
	}
	m.HQ.OriginMoved = &moved
	return true
}

// Two develop starts can see the same move. Only the one that clears it reports it.
func takeHQOriginMoved(stateDir string, m *workflow.ServiceMeta) *workflow.HQOriginMoved {
	if m.HQ.OriginMoved == nil {
		return nil
	}
	var moved *workflow.HQOriginMoved
	err := workflow.UpsertServiceMeta(stateDir, m.Hostname, func(meta *workflow.ServiceMeta, existed bool) error {
		if !existed || meta.HQ == nil || meta.HQ.AppID != m.HQ.AppID || meta.HQ.Repo != m.HQ.Repo || meta.HQ.OriginMoved == nil {
			return workflow.ErrSkipWrite
		}
		moved, meta.HQ.OriginMoved = meta.HQ.OriginMoved, nil
		return nil
	})
	if err != nil {
		return nil
	}
	return moved
}

// originMovedFrom reads what hqPairOrigin's command said: whether origin
// moved — by it, or by the wiring before it, whose kept remote it dropped —
// and the address origin had before, "" for none.
func originMovedFrom(out string) (was string, moved bool) {
	_, rest, moved := strings.Cut(out, originMovedMarker)
	was, _, _ = strings.Cut(rest, "\n")
	return strings.TrimSpace(was), moved
}

// hqPairOriginTarget is where the wiring points a wired pair's checkout's
// origin (hqPairOrigin): its repository at the HQ at address, however its
// record says the code is kept — in HQ, followed, or on GitHub, which HQ
// mirrors. "" when the record does not say, or HQ's address is unknown;
// hq.ErrNoOrganisation when orgID is empty.
func hqPairOriginTarget(address, orgID string, m *workflow.ServiceMeta) (string, error) {
	if m.HQ.Origin == nil {
		return "", nil
	}
	switch m.HQ.Origin.Mode {
	case hq.OriginOnGitHub, workflow.HQOriginStopped, hq.OriginFollowed, workflow.HQOriginNone:
		if address == "" {
			return "", nil
		}
		return hq.RepoURLAt(address, orgID, m.HQ.AppID, m.HQ.Repo)
	}
	return "", nil
}

// hqCheckoutOriginBound bounds status's read of the checkouts' origins: a
// dev service that is stopped or restarting never holds status for long.
const hqCheckoutOriginBound = 5 * time.Second

// attachHQCheckoutOrigin reads, on each wired pair's dev half, its checkout's
// origin as it is now, and where the wiring points it when that differs
// (hqPairOriginTarget) — a checkout an older zcp pointed at GitHub, until a
// pass moves it to HQ: status names what git pushes to, never only what the
// record says it will be. Container only; a read that fails, or does not
// answer within hqCheckoutOriginBound, leaves the half without it. It writes
// only these two fields of services, so it runs beside attachRepoStatus. A
// pool keying its pair holds no checkout of its own — its hostname answers
// from a random container — and is read for none.
func attachHQCheckoutOrigin(ctx context.Context, services []workflow.ServiceSnapshot, ssh ops.SSHDeployer, rt runtime.Info, stateDir string) {
	if !rt.InContainer || ssh == nil {
		return
	}
	address := hqAddress(rt)
	ctx, cancel := context.WithTimeout(ctx, hqCheckoutOriginBound)
	defer cancel()
	var wg sync.WaitGroup
	sem := make(chan struct{}, attachRepoStatusConcurrency)
	for i := range services {
		if services[i].HQRepo == "" || services[i].DevIsPool {
			continue
		}
		m, err := workflow.FindServiceMeta(stateDir, services[i].Hostname)
		if err != nil || !hqPairWired(m) || m.Hostname != services[i].Hostname || m.DevIsPool() {
			continue
		}
		m.HQ.Origin = services[i].HQOrigin
		wg.Add(1)
		go func(i int, m *workflow.ServiceMeta) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out, err := ssh.ExecSSH(ctx, m.Hostname, "cd "+ops.ShellQuote(hqPairWorkingDir(m))+" && { git remote get-url origin 2>/dev/null || true; }")
			if err != nil {
				return
			}
			now := topology.RepoURLWithoutCredential(strings.TrimSpace(string(out)))
			if now == "" {
				now = workflow.HQOriginNone
			}
			// Each goroutine writes only its own index.
			services[i].HQCheckoutOrigin = now
			target, err := hqPairOriginTarget(address, rt.OrgID, m)
			switch {
			case err != nil:
				services[i].HQOriginBlocked = err.Error()
			case target != "" && target != now:
				services[i].HQOriginPending = target
			}
		}(i, m)
	}
	wg.Wait()
}

// originMovedMarker is what hqPairOrigin's command says when it moved origin,
// before the address origin had (originMovedFrom).
const originMovedMarker = "ZCP_ORIGIN_MOVED"

// A checkout move records where origin pointed. Only the current remote can confirm a mirror.
func hqKeptOnGitHub(stateDir string, state hq.MateRead, remotes func(app string) ([]hq.AppRepo, error)) []string {
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return nil
	}
	sort.Slice(metas, func(i, j int) bool { return metas[i].Hostname < metas[j].Hostname })
	guide := mergeGuidanceOf(state)
	app, appErr := state.App()
	listed := map[string][]hq.AppRepo{}
	unread := map[string]bool{}
	// pairRepo is repo as HQ lists it in app, with no remote when HQ lists
	// none, and whether HQ answered.
	pairRepo := func(app, repo string) (hq.AppRepo, bool) {
		if remotes == nil || unread[app] {
			return hq.AppRepo{}, false
		}
		repos, ok := listed[app]
		if !ok {
			var err error
			if repos, err = remotes(app); err != nil {
				unread[app] = true
				return hq.AppRepo{}, false
			}
			listed[app] = repos
		}
		for _, r := range repos {
			if r.Name == repo {
				return r, true
			}
		}
		return hq.AppRepo{}, true
	}
	var lines []string
	for _, m := range metas {
		if !hqPairWired(m) {
			continue
		}
		moved := takeHQOriginMoved(stateDir, m)
		if m.DevIsPool() || m.HQ.Origin == nil || m.HQ.Origin.Mode != hq.OriginOnGitHub {
			continue
		}
		repo, read := pairRepo(m.HQ.AppID, m.HQ.Repo)
		var origin *hq.RepoOrigin
		if held, err := state.Repo(m.HQ.Repo); err == nil && held != nil && appErr == nil && app != nil && *app == m.HQ.AppID {
			origin = held.Origin
		}
		remote, github := repo.Remote, hq.GitHubIn(nil, m.HQ.Repo, origin)
		if read {
			github = repo.GitHub(origin)
		}
		route := repoRoute{host: m.Hostname}
		if moved != nil {
			line := m.Hostname + ": " + originMovedWords(*moved)
			if github.Fetches() && sameGitRepository(moved.From, remote.URL) {
				line += fmt.Sprintf(" A branch you pushed to GitHub yourself is continued under its name: take GitHub's tip of it (%s), push it to origin (%s) and open its draft with open-change.",
					route.git("checkout <branch>", "fetch "+remote.URL+" <branch>", "merge FETCH_HEAD"), route.git("push origin <branch>"))
			}
			lines = append(lines, line)
		}
		var status string
		switch github.Stands {
		case hq.GitHubUnknown:
			status = "but the mirror status is unknown because HQ could not tell"
		case hq.GitHubStopped:
			status = "but its GitHub connection has stopped: " + github.Say() + ". Merging waits"
		case hq.GitHubOff:
			status = "which HQ does not mirror now: " + github.Say()
		case hq.GitHubWorks:
			lines = append(lines, fmt.Sprintf("%s: its code is on GitHub at %s, which HQ mirrors, and its checkout's origin is its repository in HQ: %s",
				m.Hostname, m.HQ.Origin.URL, originOnGitHub(route, guide)))
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: its code is on GitHub at %s, %s. Its checkout's origin stays its repository in HQ: push your branch to origin and open its change; never push to GitHub.",
			m.Hostname, m.HQ.Origin.URL, status))
	}
	return lines
}
