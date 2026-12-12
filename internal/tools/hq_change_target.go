package tools

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// Which change a change call means. An open change is (application,
// repository, branch): every call names its change — by branch, or by a lease
// alias or a pair that implies it — and zcp infers one only where exactly one
// candidate exists, never "the newest", and never a change a session opened
// last: subagents share one zcp, and every conversation the container's
// leases (docs/spec-mate.md §10.10).

// The verbs a change call is for, as its words name them.
const (
	changeVerbOpen     = "open"
	changeVerbDescribe = "describe"
	changeVerbClose    = "close"
)

// changeAsk is what a change call names: a pair or a lease alias (service),
// a branch, and what it is to do.
type changeAsk struct {
	Service, Branch, Verb string
}

// changeTarget is the repository a change call is about, and the branch it
// names or implies.
type changeTarget struct {
	AppID, Repo string
	// Branch is the branch the call named, or the lease's it named; "" for
	// none.
	Branch string
	// Lease is the lease alias the call named, "" for none. Its pool and
	// acquisition time identify which checkout it addressed.
	Lease                      string
	leasePool, leaseAcquiredAt string
	// Pair is the pair the call named, else the first wired pair of the
	// repository by hostname; nil when only leases name it.
	Pair *workflow.ServiceMeta
}

// copyRepo reads the placement from the addressed copy's own record.
func copyRepo(meta *workflow.ServiceMeta, lease *ops.LeaseTargetInfo) (hq.RepoRef, bool) {
	switch {
	case lease != nil && lease.HQ != nil:
		return *lease.HQ, true
	case lease == nil && meta != nil && hqPairWired(meta):
		return hq.RepoRef{AppID: meta.HQ.AppID, Repo: meta.HQ.Repo}, true
	default:
		return hq.RepoRef{}, false
	}
}

// resolveChangeTarget is the repository, and the branch, a change call
// means, from zcp's own records alone — before anything asks HQ:
//
//   - service a lease alias: its recorded HQ repository and its branch, never `main`;
//   - service a pair: its repository;
//   - neither: the one repository of the Mate's wired pairs and HQ leases —
//     pairs sharing a repository count once — else the one whose leases hold
//     the branch named; otherwise a refusal naming a pair or lease of each.
//
// open-change needs a named or leased branch, or a named classic pair whose
// branch resolveOpenChangeTarget reads from its dev checkout.
func resolveChangeTarget(stateDir string, ask changeAsk) (changeTarget, error) {
	named := strings.TrimSpace(ask.Branch)
	if named != "" {
		branch, refusal := changeBranchOf(named)
		if refusal != nil {
			return changeTarget{}, refusal
		}
		named = branch
	}
	leases, err := ops.LeaseBranches(stateDir)
	if err != nil {
		return changeTarget{}, fmt.Errorf("read this Mate's leases: %w", err)
	}
	var target changeTarget
	switch service := strings.TrimSpace(ask.Service); {
	case service != "":
		target, err = changeTargetOfService(stateDir, service, named, ask.Verb, leases)
	default:
		target, err = changeTargetOfRepository(stateDir, named, ask.Verb, leases)
	}
	if err != nil {
		return changeTarget{}, err
	}
	if target.Branch == "" {
		target.Branch = named
	}
	if ask.Verb == changeVerbOpen && target.Branch == "" && (strings.TrimSpace(ask.Service) == "" || target.Pair == nil || target.Pair.DevIsPool()) {
		return changeTarget{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			`To open a draft on your branch, pass branch="<branch>" or service="<lease alias>" for the branch a lease holds.`,
			"Cut a branch from main, commit, push it, and name it here.")
	}
	return target, nil
}

// resolveOpenChangeTarget also reads an explicitly addressed classic pair's
// checkout when the call leaves its branch implicit.
func resolveOpenChangeTarget(ctx context.Context, ssh ops.SSHDeployer, stateDir string, ask changeAsk) (changeTarget, *descriptionCopy, error) {
	target, err := resolveChangeTarget(stateDir, ask)
	if err != nil || target.Branch != "" {
		return target, nil, err
	}
	workcopy, err := readDescriptionCopy(ctx, ops.LeaseDeps{SSH: ssh, StateDir: stateDir}, target, ask.Service, false)
	if err != nil {
		return changeTarget{}, nil, fmt.Errorf("read the open change's checkout: %w", err)
	}
	branch, refusal := changeBranchOf(workcopy.branch)
	if refusal != nil {
		return changeTarget{}, nil, refusal
	}
	target.Branch = branch
	return target, &workcopy, nil
}

// changeTargetOfService is the repository a pair or lease alias names.
func changeTargetOfService(stateDir, service, named, verb string, leases []ops.LeaseTargetInfo) (changeTarget, error) {
	if i := slices.IndexFunc(leases, func(l ops.LeaseTargetInfo) bool { return l.Alias == service }); i >= 0 {
		lease := leases[i]
		ref, ok := copyRepo(nil, &lease)
		switch {
		case !ok:
			return changeTarget{}, platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("The lease %s is of %s, a repository outside this Mate's HQ, so it has no change to %s here.", service, cmp.Or(lease.Repo, "a repository zcp did not record"), verb),
				"Name a lease or pair of a repository in this Mate's HQ.")
		case lease.Branch == hqBase:
			return changeTarget{}, platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("The lease %s holds %q, and nothing is opened from %q: it moves only by a merge.", service, hqBase, hqBase),
				"Acquire a lease of a branch of your own (zerops_lease action=acquire branch=\"<branch>\"), push the work there, and name that lease.")
		case named != "" && named != lease.Branch:
			return changeTarget{}, platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("The lease %s holds the branch %q, not %q.", service, lease.Branch, named),
				fmt.Sprintf("Name the branch alone (branch=%q), or the lease alone (service=%q) for its branch %q.", named, service, lease.Branch))
		}
		return changeTarget{
			AppID: ref.AppID, Repo: ref.Repo, Branch: lease.Branch, Pair: firstPairOf(stateDir, ref.AppID, ref.Repo),
			Lease: service, leasePool: lease.Pool, leaseAcquiredAt: lease.AcquiredAt,
		}, nil
	}
	meta, err := workflow.FindServiceMeta(stateDir, service)
	if err != nil {
		return changeTarget{}, fmt.Errorf("read the pair %q: %w", service, err)
	}
	if meta == nil {
		return changeTarget{}, platform.NewPlatformError(platform.ErrServiceNotFound,
			fmt.Sprintf("No pair or lease of this Mate is named %q.", service),
			fmt.Sprintf("Pass the dev or the stage hostname of a pair, or a lease's alias (zerops_lease action=status lists them), whose change this %ss.", verb))
	}
	ref, placed := copyRepo(meta, nil)
	if !placed {
		return changeTarget{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("%s has no repository in HQ yet, so it has no change to %s.", meta.Hostname, verb),
			noRepositoryYet)
	}
	return changeTarget{AppID: ref.AppID, Repo: ref.Repo, Pair: meta}, nil
}

// changeRepository is one HQ repository the Mate works in, with the pairs and
// leases that name it.
type changeRepository struct {
	appID, repo string
	pairs       []*workflow.ServiceMeta
	leases      []ops.LeaseTargetInfo
}

// changeRepositories is every HQ repository the Mate's wired pairs and HQ
// leases name, each once, by name.
func changeRepositories(stateDir string, leases []ops.LeaseTargetInfo) []*changeRepository {
	byKey := map[string]*changeRepository{}
	of := func(appID, repo string) *changeRepository {
		key := appID + "/" + repo
		if byKey[key] == nil {
			byKey[key] = &changeRepository{appID: appID, repo: repo}
		}
		return byKey[key]
	}
	metas, _ := workflow.ListServiceMetas(stateDir)
	for _, m := range metas {
		if ref, placed := copyRepo(m, nil); placed {
			r := of(ref.AppID, ref.Repo)
			r.pairs = append(r.pairs, m)
		}
	}
	for _, l := range leases {
		if ref, placed := copyRepo(nil, &l); placed {
			r := of(ref.AppID, ref.Repo)
			r.leases = append(r.leases, l)
		}
	}
	out := make([]*changeRepository, 0, len(byKey))
	for _, r := range byKey {
		slices.SortFunc(r.pairs, func(a, b *workflow.ServiceMeta) int { return cmp.Compare(a.Hostname, b.Hostname) })
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b *changeRepository) int {
		return cmp.Or(cmp.Compare(a.repo, b.repo), cmp.Compare(a.appID, b.appID))
	})
	return out
}

// target is the repository as a change target.
func (r *changeRepository) target() changeTarget {
	t := changeTarget{AppID: r.appID, Repo: r.repo}
	if len(r.pairs) > 0 {
		t.Pair = r.pairs[0]
	}
	return t
}

// changeTargetOfRepository is the one repository a call naming no service
// can mean.
func changeTargetOfRepository(stateDir, named, verb string, leases []ops.LeaseTargetInfo) (changeTarget, error) {
	repos := changeRepositories(stateDir, leases)
	switch len(repos) {
	case 0:
		return changeTarget{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"No pair of this Mate has its repository in HQ yet, so there is no change to "+verb+".",
			noRepositoryYet)
	case 1:
		return repos[0].target(), nil
	}
	if named != "" {
		var holding []*changeRepository
		for _, r := range repos {
			if slices.ContainsFunc(r.leases, func(l ops.LeaseTargetInfo) bool { return l.Branch == named }) {
				holding = append(holding, r)
			}
		}
		if len(holding) == 1 {
			return holding[0].target(), nil
		}
	}
	names := make([]string, 0, len(repos))
	for _, r := range repos {
		service := ""
		switch {
		case len(r.pairs) > 0:
			service = r.pairs[0].Hostname
		case len(r.leases) > 0:
			service = r.leases[0].Alias
		}
		names = append(names, fmt.Sprintf("service=%q (repository %q)", service, r.repo))
	}
	return changeTarget{}, platform.NewPlatformError(platform.ErrServiceRequired,
		fmt.Sprintf("This Mate works in several repositories in HQ: say which repository's change this %ss.", verb),
		"Pass service= a lease or pair of the repository: "+strings.Join(names, " or ")+".")
}

// firstPairOf is the first wired pair of appID's repo by hostname, nil for
// none.
func firstPairOf(stateDir, appID, repo string) *workflow.ServiceMeta {
	metas, _ := workflow.ListServiceMetas(stateDir)
	var first *workflow.ServiceMeta
	for _, m := range metas {
		if hqPairWired(m) && m.HQ.AppID == appID && m.HQ.Repo == repo && (first == nil || m.Hostname < first.Hostname) {
			first = m
		}
	}
	return first
}

// changeService is the service a change call's answer names, and the parts it
// lists instead when it can name none. It is the pair or lease alias the call
// named; else the repository's only wired pair; else the part whose dev pool
// leases the change's branch — a monorepo's parts are pairs keyed by their
// pools, and a lease is a part's checkout of a branch. Never one of several,
// and never the repository's first pair: a branch leased in several parts
// names none and lists their pools (parts, sorted), and a branch no lease
// holds names none — zcp records no part's directory, so the paths a change
// touched cannot say whose it is.
func changeService(stateDir string, target changeTarget, named, branch string) (string, []string) {
	if named = strings.TrimSpace(named); named != "" {
		return named, nil
	}
	metas, _ := workflow.ListServiceMetas(stateDir)
	var pairs []string
	for _, m := range metas {
		if hqPairWired(m) && m.HQ.AppID == target.AppID && m.HQ.Repo == target.Repo {
			pairs = append(pairs, m.Hostname)
		}
	}
	if len(pairs) == 1 {
		return pairs[0], nil
	}
	var parts []string
	if branch != "" {
		leases, _ := ops.LeaseBranches(stateDir)
		for _, l := range leases {
			if ref, placed := copyRepo(nil, &l); placed && ref.AppID == target.AppID && ref.Repo == target.Repo && l.Branch == branch && l.Pool != "" && !slices.Contains(parts, l.Pool) {
				parts = append(parts, l.Pool)
			}
		}
	}
	slices.Sort(parts)
	if len(parts) == 1 && slices.Contains(pairs, parts[0]) {
		return parts[0], nil
	}
	return "", parts
}

// changePick is the change a call means within its repository.
type changePick struct {
	Number int
	Branch string
	Title  string
	Name   string // Numbered name for agent-facing text.
	// InState: the Mate's own state names it open; else only the ledger
	// does (the state was not read).
	InState bool
	// Handed: a person handed it to this Mate from a Mate that is gone.
	Handed bool
}

// pick is the open change the call means in t's repository: the one on t's
// branch, or — no branch named, for a describe or a close — the only open one
// there. state is the Mate's own state, nil when it could not be read; ledger
// is zcp's record of its changes, read instead. Several open and no branch is
// a refusal listing each; none is the zero pick.
func (t changeTarget) readState(read hq.MateRead) (hq.MateState, error) {
	app, err := read.App()
	if err != nil {
		return hq.MateState{}, err
	}
	state, err := read.State()
	if err != nil {
		return hq.MateState{}, err
	}
	if app == nil || *app != t.AppID {
		return state, nil
	}
	if t.Branch == "" {
		if err := read.ChangeReadError(t.Repo); err != nil {
			return hq.MateState{}, fmt.Errorf("read changes in %q: %w", t.Repo, err)
		}
	} else if _, err := read.ChangeOn(t.Repo, t.Branch); err != nil {
		return hq.MateState{}, fmt.Errorf("read the change on %q: %w", t.Branch, err)
	}
	return state, nil
}

// stateChanges are state's changes touching t's repository that a pick can
// be among: with a branch named, the one on it (a branch names one open
// change in the application), so only an entry that could be on it is read.
func (t changeTarget) stateChanges(state hq.MateState) ([]hq.MateChange, error) {
	if t.Branch == "" {
		return state.Changes(t.Repo)
	}
	on, err := state.ChangeOn(t.Repo, t.Branch)
	if err != nil || on == nil {
		return nil, err
	}
	return []hq.MateChange{*on}, nil
}

func (t changeTarget) pick(state *hq.MateState, ledger []workflow.HQChange, verb string) (changePick, error) {
	candidates, err := t.openCandidates(state, ledger)
	if err != nil {
		return changePick{}, fmt.Errorf("read the open changes in %q: %w", t.Repo, err)
	}
	if t.Branch != "" {
		for _, c := range candidates {
			if c.Branch == t.Branch {
				return c, nil
			}
		}
		return changePick{}, nil
	}
	switch len(candidates) {
	case 0:
		return changePick{}, nil
	case 1:
		return candidates[0], nil
	}
	named := make([]string, 0, len(candidates))
	for _, c := range candidates {
		name := fmt.Sprintf("branch=%q (%s", c.Branch, c.Name)
		if c.Title != "" {
			name += fmt.Sprintf(" %q", c.Title)
		}
		named = append(named, name+")")
	}
	return changePick{}, platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("This Mate has work open on %d branches in %q. Say which branch this %ss.", len(candidates), t.Repo, verb),
		"Pass "+strings.Join(named, " or ")+".")
}

// openCandidates is the open changes touching the repository, by number: as the Mate's
// own state names them when it was read — each one's branch HQ's, or the
// ledger's for an HQ older than branches in the state — else as the ledger
// keeps them; an error when the state's application or its changes in the
// repository were not read.
func (t changeTarget) openCandidates(state *hq.MateState, ledger []workflow.HQChange) ([]changePick, error) {
	kept := func(number int) *workflow.HQChange {
		for i := range ledger {
			if c := &ledger[i]; c.AppID == t.AppID && c.Number == number {
				return c
			}
		}
		return nil
	}
	var out []changePick
	for _, c := range ledger {
		if c.AppID != t.AppID || !c.Touches(t.Repo) || (state != nil && state.Rev() >= c.StateRev) {
			continue
		}
		if c.Told == nil || c.Told.State != hq.ChangeClosed {
			out = append(out, changePick{Number: c.Number, Branch: c.Branch, Title: c.Title, Name: changeName(c.Number, nil, false), Handed: c.Source == workflow.HQChangeFromHanded})
		}
	}
	if state != nil {
		inApp, err := stateInApp(*state, t.AppID)
		if err != nil {
			return nil, err
		}
		if !inApp {
			return out, nil
		}
		changes, err := t.stateChanges(*state)
		if err != nil {
			return nil, err
		}
		for _, c := range changes {
			if !hq.ChangeIsOpen(c.State) {
				continue
			}
			if k := kept(c.Number); k != nil && state.Rev() < k.StateRev {
				continue
			}
			pick := changePick{Number: c.Number, Branch: strings.TrimPrefix(c.Branch, "refs/heads/"), Name: mateChangeName(c), InState: true, Handed: c.Handed}
			if c.Title != nil {
				pick.Title = *c.Title
			}
			if k := kept(c.Number); k != nil {
				pick.Branch = cmp.Or(pick.Branch, k.Branch)
				pick.Title = cmp.Or(pick.Title, k.Title)
			}
			out = append(out, pick)
		}
	}
	slices.SortFunc(out, func(a, b changePick) int { return cmp.Compare(a.Number, b.Number) })
	return out, nil
}
