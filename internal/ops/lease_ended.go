package ops

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/leases"
	"github.com/zeropsio/zcp/internal/topology"
)

// endedLeaseKept is how long zcp remembers a lease that ended.
const endedLeaseKept = 30 * 24 * time.Hour

// keepEndedLease reads the last known hosts under the drop's record lock, before publication.
func keepEndedLease(held *leases.Held, rec leases.Record, outcome string) {
	_ = held.KeepEnded(func() leases.Ended {
		return leases.Ended{
			Alias: rec.Alias(), Pool: rec.PoolHostname, Branch: recordBranch(rec), Repo: topology.RepoIdentity(recordRepo(rec)),
			State: outcome, At: time.Now().UTC(), AcquiredAt: rec.AcquiredAt,
			Hosts: leaseHosts(rec), StableNumber: rec.StableNumber,
		}
	}, func(at time.Time) bool { return time.Since(at) > endedLeaseKept })
}

// leaseHosts are the hosts a page of rec's dev servers is on: its container's
// own, and those zcp last read of them.
func leaseHosts(rec leases.Record) []string {
	hosts := []string{rec.ContainerHostname}
	status, err := mate.ReadStatus(mate.StatusFilePath())
	if err != nil || status.Copies == nil {
		return hosts
	}
	for _, held := range status.Copies.Leases {
		if held.Alias != rec.Alias() || held.AcquiredAt != rec.AcquiredAt || held.DevServers == nil {
			continue
		}
		for _, server := range *held.DevServers {
			if u, err := url.Parse(server.URL); err == nil && u.Hostname() != "" {
				hosts = append(hosts, u.Hostname())
			}
		}
	}
	return hosts
}

// With no state folder, history lookups are relative to the working directory.
func readEndedLeases(stateDir string) []leases.Ended {
	return leases.EndedList(state.At(cmp.Or(stateDir, ".")))
}

func readEndedLease(stateDir, alias string) (leases.Ended, bool) {
	return leases.LatestEnded(state.At(cmp.Or(stateDir, ".")), alias)
}

// NameLeaseEnd records why zcp itself ended the leases in views, which it
// released just now.
func NameLeaseEnd(stateDir string, views []LeaseView, why string) {
	for _, v := range views {
		if v.Error == "" {
			changeEndedLease(stateDir, v.Alias, v.AcquiredAt, func(ended *leases.Ended) bool {
				ended.Why = why
				return true
			})
		}
	}
}

// A failed write still leaves the conversation entitled to the answer.
func changeEndedLease(stateDir, alias, acquiredAt string, change func(*leases.Ended) bool) bool {
	changed, _ := leases.ChangeEnded(state.At(stateDir), alias, acquiredAt, change)
	return changed
}

// OweTakenLease records that the lease v went to an acquire of branch, and the
// conversations that held it, which TellTakenLeases tells.
func OweTakenLease(stateDir string, v LeaseView, branch string, conversations []string) {
	changeEndedLease(stateDir, v.Alias, v.AcquiredAt, func(ended *leases.Ended) bool {
		ended.For, ended.Untold = branch, conversations
		return true
	})
}

// TellTakenLeases says of each lease taken from conversation, once, which
// branch took it, that its pushed work is safe and how to take a copy again.
// held are the leases an acquire that tells it answers with.
func TellTakenLeases(stateDir, conversation string, held []LeaseView) []string {
	if stateDir == "" || conversation == "" {
		return nil
	}
	var told []string
	for _, ended := range readEndedLeases(stateDir) {
		// Only a record that owes it costs a lock and a second read.
		if !slices.Contains(ended.Untold, conversation) || !changeEndedLease(stateDir, ended.Alias, ended.AcquiredAt, func(e *leases.Ended) bool {
			i := slices.Index(e.Untold, conversation)
			if i >= 0 {
				e.Untold = slices.Delete(e.Untold, i, i+1)
			}
			return i >= 0
		}) {
			continue
		}
		again := fmt.Sprintf("zerops_lease action=acquire pool=%s branch=%s takes a copy of it again.", ended.Pool, ended.Branch)
		if slices.ContainsFunc(held, func(v LeaseView) bool { return v.Pool == ended.Pool && v.Branch == ended.Branch }) {
			again = "This call took a copy of it again."
		}
		told = append(told, fmt.Sprintf("This conversation's copy is gone: %s. All its work was pushed and is safe on branch %s. Tell the person this in one sentence. %s", endedLeaseWords(ended), ended.Branch, again))
	}
	return told
}

// endedLeaseWords says that the lease ended, when, and why when zcp ended it itself.
func endedLeaseWords(e leases.Ended) string {
	words := fmt.Sprintf("%s (branch %s) is released already, since %s UTC", e.Alias, e.Branch, e.At.UTC().Format("2006-01-02 15:04"))
	switch {
	case e.State == LeaseStateLost:
		return fmt.Sprintf("%s (branch %s) ended outside zcp already, found at %s UTC", e.Alias, e.Branch, e.At.UTC().Format("2006-01-02 15:04"))
	case e.Why != "":
		words += ": zcp released it when " + e.Why
		if e.For != "" {
			words += ", to make room for branch " + e.For
		}
	}
	return words
}

func endedLeaseView(e leases.Ended) LeaseView {
	return LeaseView{Alias: e.Alias, Pool: e.Pool, Branch: e.Branch, Repo: e.Repo, State: e.State, Note: endedLeaseWords(e)}
}

// If the call named a page, of identifies it in the refusal.
func endedLeaseRefusal(e leases.Ended, of string) *platform.PlatformError {
	return platform.NewPlatformError(platform.ErrInvalidParameter, of+endedLeaseWords(e),
		fmt.Sprintf("zerops_lease action=acquire pool=%s branch=%s takes a copy of the branch again; after its change merged, new work takes a new branch", e.Pool, e.Branch))
}

// EndedCopyPage says that page was on a copy that ended and that no copy
// answers on its address now; nil for any other page, and while zcp cannot
// tell whose the address is.
func EndedCopyPage(stateDir, page string) *platform.PlatformError {
	u, err := url.Parse(page)
	if err != nil || u.Hostname() == "" {
		return nil //nolint:nilerr // no address: the browser names what it was given
	}
	past := readEndedLeases(stateDir)
	i := slices.IndexFunc(past, func(e leases.Ended) bool { return slices.Contains(e.Hosts, u.Hostname()) })
	if i < 0 {
		return nil
	}
	ended := past[i]
	held, err := readLeaseRecords(stateDir)
	if err != nil || slices.ContainsFunc(held, func(rec leases.Record) bool {
		return rec.PoolHostname == ended.Pool &&
			(rec.StableNumber == ended.StableNumber || rec.StableNumber == 0 || ended.StableNumber == 0)
	}) {
		return nil //nolint:nilerr // an unreadable record may hold the slot: the page opens as before
	}
	return endedLeaseRefusal(ended, "no copy answers on "+u.Host+" now: ")
}

// noLeaseRecord is the answer about an alias that has no record: what became
// of the lease when zcp remembers it, else that it knows none.
func noLeaseRecord(stateDir, alias string) error {
	if ended, ok := readEndedLease(stateDir, alias); ok {
		return endedLeaseRefusal(ended, "")
	}
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("No lease record for '%s'", alias),
		"zerops_lease action=status lists the leases this zcp holds")
}

// EndedLeaseRefusal refuses a call on host when it is the alias of a lease
// that ended and that no lease holds now: an alias is never a service, so
// "not found" or "not adopted" would send the caller looking for one.
func EndedLeaseRefusal(stateDir, host string) error {
	if _, ended := readEndedLease(stateDir, host); !ended {
		return nil
	}
	if _, held, err := readLeaseRecord(stateDir, host); held || err != nil {
		return nil //nolint:nilerr // an unreadable record: the call's own lookup answers
	}
	return noLeaseRecord(stateDir, host)
}

// LeaseReleaseBy is how the caller of a release by alias knows the lease it
// means: a pool gives an alias out again, so the alias alone may name a later
// lease of another conversation.
type LeaseReleaseBy struct {
	// AcquiredAt is the acquire time of the lease the caller itself took or
	// got back under the alias, "" when it took none.
	AcquiredAt string
	// Branch is the branch the caller says the lease holds, "" when it says none.
	Branch string
}

// refuse refuses the release of rec, the lease its alias names now, when by
// says another branch, or when the alias had another lease before and by does
// not show that the caller means this one. Force changes nothing: it discards
// the work of the lease the caller means.
func (by LeaseReleaseBy) refuse(stateDir string, rec leases.Record, force bool) error {
	alias, branch := rec.Alias(), recordBranch(rec)
	call := leaseReleaseCall(alias, force) + " branch=" + branch
	if by.Branch != "" {
		if by.Branch == branch {
			return nil
		}
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("%s holds branch %s, not %s: nothing was released", alias, branch, by.Branch),
			fmt.Sprintf("%s releases it if you mean branch %s", call, branch))
	}
	if by.AcquiredAt == rec.AcquiredAt {
		return nil
	}
	ended, was := readEndedLease(stateDir, alias)
	if !was && by.AcquiredAt == "" {
		return nil
	}
	before := "the lease you took under it ended"
	if by.AcquiredAt != "" {
		past := readEndedLeases(stateDir)
		i := slices.IndexFunc(past, func(e leases.Ended) bool { return e.Alias == alias && e.AcquiredAt == by.AcquiredAt })
		if was = i >= 0; was {
			ended = past[i]
		}
	}
	if was {
		before = endedLeaseWords(ended)
	}
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("Nothing was released. %s was given out again: %s. It names a newer lease now, of branch %s, which this zcp session did not take and another conversation may work in", alias, before, branch),
		fmt.Sprintf("The ended lease needs no release. Only if you mean the newer one, of branch %s: %s", branch, call))
}

// releasedAlready answers a release of a lease that ended already: there is
// nothing left to do.
func releasedAlready(stateDir, alias string) (LeaseChange, bool) {
	ended, ok := readEndedLease(stateDir, alias)
	if !ok {
		return LeaseChange{}, false
	}
	if _, held, err := readLeaseRecord(stateDir, alias); held || err != nil {
		return LeaseChange{}, false
	}
	return LeaseChange{Leases: []LeaseView{endedLeaseView(ended)}}, true
}

// branchReleasedAlready answers a release of a branch zcp holds no lease of,
// refused with err, when its leases ended already. An alias another lease
// holds now is no lease of the answer, only named in Ended: whoever reads a
// lease as released lets go of what runs under its alias.
func branchReleasedAlready(stateDir, repo, branch string, err error) (LeaseChange, bool) {
	var refusal *platform.PlatformError
	if !errors.Is(err, ErrNoLeaseOfBranch) || !errors.As(err, &refusal) || refusal.Code != platform.ErrInvalidParameter {
		return LeaseChange{}, false
	}
	var change LeaseChange
	var told []string
	for _, ended := range readEndedLeases(stateDir) {
		if ended.Branch != branch || repo != "" && !topology.SameRepoURL(ended.Repo, repo) || slices.Contains(told, ended.Alias) {
			continue
		}
		told = append(told, ended.Alias)
		if _, held, err := readLeaseRecord(stateDir, ended.Alias); held || err != nil {
			change.Ended = append(change.Ended, endedLeaseWords(ended)+"; the alias is another lease's now")
			continue
		}
		change.Leases = append(change.Leases, endedLeaseView(ended))
	}
	return change, len(told) > 0
}
