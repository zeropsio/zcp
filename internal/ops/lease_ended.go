package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// endedLeaseKept is how long zcp remembers a lease that ended.
const endedLeaseKept = 30 * 24 * time.Hour

// endedLease is a lease whose record zcp dropped, kept so that a later call
// naming it is told what became of it.
type endedLease struct {
	Alias  string    `json:"alias"`
	Pool   string    `json:"pool"`
	Branch string    `json:"branch"`
	Repo   string    `json:"repo"`
	State  string    `json:"state"`
	At     time.Time `json:"at"`
	// AcquiredAt tells the lease from a later one under its alias, which the
	// pool gives out again.
	AcquiredAt string `json:"acquiredAt"`
	// Why is what ended it when no call of the agent did: "#12's Accept passed".
	Why string `json:"why,omitempty"`
	// For is the branch whose acquire took its place, "" when none did.
	For string `json:"for,omitempty"`
	// Untold are the conversations that held it and were not told yet that it
	// went to For, each by its serving file.
	Untold []string `json:"untold,omitempty"`
	// Hosts are the web hosts its pages were on, and StableNumber the slot of
	// its container: the pool's next container on it answers the same hosts.
	Hosts        []string `json:"hosts,omitempty"`
	StableNumber int      `json:"stableNumber,omitempty"`
}

func endedLeaseDir(stateDir string) string { return filepath.Join(stateDir, "leases-ended") }

func (e endedLease) path(stateDir string) string {
	return filepath.Join(endedLeaseDir(stateDir), fmt.Sprintf("%s.%d.json", e.Alias, e.At.UnixNano()))
}

// keepEndedLease remembers rec as ended in state, under the record lock its
// caller holds. Without it, a late release that means this lease discards the
// next one of its alias (LeaseReleaseBy), so a failure stops the drop.
func keepEndedLease(stateDir string, rec leaseRecord, state string) error {
	if err := os.MkdirAll(endedLeaseDir(stateDir), 0o700); err != nil {
		return err
	}
	err := writeEndedLease(stateDir, endedLease{
		Alias: rec.alias(), Pool: rec.PoolHostname, Branch: recordBranch(rec), Repo: topology.RepoIdentity(recordRepo(rec)),
		State: state, At: time.Now().UTC(), AcquiredAt: rec.AcquiredAt,
		Hosts: leaseHosts(rec), StableNumber: rec.StableNumber,
	})
	if err != nil {
		return err
	}
	for _, old := range readEndedLeases(stateDir) {
		if time.Since(old.At) > endedLeaseKept {
			_ = os.Remove(old.path(stateDir))
		}
	}
	return nil
}

// leaseHosts are the hosts a page of rec's dev servers is on: its container's
// own, and those zcp last read of them.
func leaseHosts(rec leaseRecord) []string {
	hosts := []string{rec.ContainerHostname}
	status, err := mate.ReadStatus(mate.StatusFilePath())
	if err != nil || status.Copies == nil {
		return hosts
	}
	for _, held := range status.Copies.Leases {
		if held.Alias != rec.alias() || held.AcquiredAt != rec.AcquiredAt || held.DevServers == nil {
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

func writeEndedLease(stateDir string, ended endedLease) error {
	data, err := json.Marshal(ended)
	if err != nil {
		return err
	}
	return atomicWriteFile(ended.path(stateDir), data)
}

// readEndedLeases is every ended lease zcp remembers, the latest first.
func readEndedLeases(stateDir string) []endedLease {
	entries, err := os.ReadDir(endedLeaseDir(stateDir))
	if err != nil {
		return nil
	}
	var leases []endedLease
	for _, entry := range entries {
		var ended endedLease
		raw, err := os.ReadFile(filepath.Join(endedLeaseDir(stateDir), entry.Name()))
		if err == nil && json.Unmarshal(raw, &ended) == nil && isLeaseAliasShape(ended.Alias) {
			leases = append(leases, ended)
		}
	}
	slices.SortFunc(leases, func(a, b endedLease) int { return b.At.Compare(a.At) })
	return leases
}

// readEndedLease is the lease that ended last under alias.
func readEndedLease(stateDir, alias string) (endedLease, bool) {
	if !isLeaseAliasShape(alias) {
		return endedLease{}, false
	}
	leases := readEndedLeases(stateDir)
	i := slices.IndexFunc(leases, func(e endedLease) bool { return e.Alias == alias })
	if i < 0 {
		return endedLease{}, false
	}
	return leases[i], true
}

// endedOnce is rec itself as zcp remembers it ended, which only a drop cut
// short leaves beside its record.
func endedOnce(stateDir string, rec leaseRecord) (endedLease, bool) {
	leases := readEndedLeases(stateDir)
	i := slices.IndexFunc(leases, func(e endedLease) bool {
		return e.Alias == rec.alias() && e.AcquiredAt != "" && e.AcquiredAt == rec.AcquiredAt
	})
	if i < 0 {
		return endedLease{}, false
	}
	return leases[i], true
}

// NameLeaseEnd records why zcp itself ended the leases in views, which it
// released just now.
func NameLeaseEnd(stateDir string, views []LeaseView, why string) {
	for _, v := range views {
		if v.Error == "" {
			changeEndedLease(stateDir, v.Alias, v.AcquiredAt, func(ended *endedLease) bool {
				ended.Why = why
				return true
			})
		}
	}
}

// changeEndedLease changes one ended lease's record, under its lock: the lease
// that alias named and that was acquired at acquiredAt. It is false when there
// is no such record or change answers false, and then nothing is written.
func changeEndedLease(stateDir, alias, acquiredAt string, change func(*endedLease) bool) bool {
	unlock, err := lockLeaseRecord(stateDir, alias)
	if err != nil {
		return false
	}
	defer unlock()
	leases := readEndedLeases(stateDir)
	i := slices.IndexFunc(leases, func(e endedLease) bool { return e.Alias == alias && e.AcquiredAt == acquiredAt })
	if i < 0 || !change(&leases[i]) {
		return false
	}
	_ = writeEndedLease(stateDir, leases[i])
	return true
}

// OweTakenLease records that the lease v went to an acquire of branch, and the
// conversations that held it, which TellTakenLeases tells.
func OweTakenLease(stateDir string, v LeaseView, branch string, conversations []string) {
	changeEndedLease(stateDir, v.Alias, v.AcquiredAt, func(ended *endedLease) bool {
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
		if !slices.Contains(ended.Untold, conversation) || !changeEndedLease(stateDir, ended.Alias, ended.AcquiredAt, func(e *endedLease) bool {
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
		told = append(told, fmt.Sprintf("This conversation's copy is gone: %s. Pushed work stays on branch %s. zerops_lease action=status lists the files zcp saved from it, if any. Tell the person this in one sentence. %s", ended.words(), ended.Branch, again))
	}
	return told
}

// words says that the lease ended, when, and why when zcp ended it itself.
func (e endedLease) words() string {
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

func (e endedLease) view() LeaseView {
	return LeaseView{Alias: e.Alias, Pool: e.Pool, Branch: e.Branch, Repo: e.Repo, State: e.State, Note: e.words()}
}

// refusal refuses a call on the ended lease; of says what the call named when
// that was not its alias.
func (e endedLease) refusal(of string) *platform.PlatformError {
	return platform.NewPlatformError(platform.ErrInvalidParameter, of+e.words(),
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
	leases := readEndedLeases(stateDir)
	i := slices.IndexFunc(leases, func(e endedLease) bool { return slices.Contains(e.Hosts, u.Hostname()) })
	if i < 0 {
		return nil
	}
	ended := leases[i]
	held, err := readLeaseRecords(stateDir)
	if err != nil || slices.ContainsFunc(held, func(rec leaseRecord) bool {
		return rec.PoolHostname == ended.Pool &&
			(rec.StableNumber == ended.StableNumber || rec.StableNumber == 0 || ended.StableNumber == 0)
	}) {
		return nil //nolint:nilerr // an unreadable record may hold the slot: the page opens as before
	}
	return ended.refusal("no copy answers on " + u.Host + " now: ")
}

// noLeaseRecord is the answer about an alias that has no record: what became
// of the lease when zcp remembers it, else that it knows none.
func noLeaseRecord(stateDir, alias string) error {
	if ended, ok := readEndedLease(stateDir, alias); ok {
		return ended.refusal("")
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
// not show that the caller means this one, forced or not. The branch alone
// shows it only while no work can be lost (refuseForcedAgain).
func (by LeaseReleaseBy) refuse(stateDir string, rec leaseRecord, force bool) error {
	alias, branch := rec.alias(), recordBranch(rec)
	call := leaseReleaseCallOf(alias, branch)
	if by.Branch != "" {
		if by.Branch == branch {
			if !force {
				return nil
			}
			return by.refuseForcedAgain(stateDir, rec, func(e endedLease) bool { return e.Alias == alias && e.Pool == rec.PoolHostname })
		}
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("%s holds branch %s, not %s: nothing was released", alias, branch, by.Branch),
			fmt.Sprintf("%s releases it if you mean branch %s", call, branch))
	}
	if by.AcquiredAt == rec.AcquiredAt {
		return nil
	}
	leases := readEndedLeases(stateDir)
	// An ended record of rec itself is a drop cut short, not an earlier lease.
	i := slices.IndexFunc(leases, func(e endedLease) bool { return e.Alias == alias && e.AcquiredAt != rec.AcquiredAt })
	if i < 0 && by.AcquiredAt == "" {
		return nil
	}
	if by.AcquiredAt != "" {
		i = slices.IndexFunc(leases, func(e endedLease) bool { return e.Alias == alias && e.AcquiredAt == by.AcquiredAt })
	}
	before := "the lease you took under it ended"
	if i >= 0 {
		before = leases[i].words()
	}
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("Nothing was released. %s was given out again: %s. It names a newer lease now, of branch %s, which this zcp session did not take and another conversation may work in", alias, before, branch),
		fmt.Sprintf("The ended lease needs no release. Only if you mean the newer one, of branch %s: %s", branch, call))
}

// refuseForcedAgain refuses a forced release of rec that names its branch when
// an earlier lease of that branch ended before rec was acquired (one of says)
// and the caller did not take rec: the call may be the one that ended the earlier
// lease, sent again because its answer was lost, and rec holds another
// conversation's work that a forced release discards unread.
func (by LeaseReleaseBy) refuseForcedAgain(stateDir string, rec leaseRecord, of func(endedLease) bool) error {
	if by.AcquiredAt == rec.AcquiredAt {
		return nil
	}
	branch, repo := recordBranch(rec), topology.RepoIdentity(recordRepo(rec))
	leases := readEndedLeases(stateDir)
	i := slices.IndexFunc(leases, func(e endedLease) bool {
		// On HQ a branch is one change across its application's repositories,
		// which lie side by side there.
		group := e.Repo == repo || rec.HQ != nil && path.Dir(e.Repo) == path.Dir(repo)
		// One that ended after rec was acquired went in the same release, or
		// in one of its own: rec was there then and is no newer copy.
		before := e.Pool == rec.PoolHostname || compareLeaseAcquiredAt(e.At.UTC().Format(time.RFC3339Nano), rec.AcquiredAt) < 0
		return group && before && e.Branch == branch && e.AcquiredAt != rec.AcquiredAt && of(e)
	})
	if i < 0 {
		return nil
	}
	acquire := fmt.Sprintf("zerops_lease action=acquire pool=%s branch=%s", rec.PoolHostname, branch)
	if repo := recordRepo(rec); repo != "" {
		acquire += " repo=" + repo
	}
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("Nothing was released. %s. %s is a newer lease of the same branch, acquired at %s, which this zcp session did not take and another conversation may work in", leases[i].words(), rec.alias(), rec.AcquiredAt),
		fmt.Sprintf("The ended lease needs no release. Only if you mean the newer one: %s releases it while it holds no unsaved work. To discard its work, first take it with %s, which answers that lease, then release it with force. Where that acquire fails because the container does not answer, park it before: %s", leaseReleaseCallOf(rec.alias(), branch), acquire, LeaseParkCall(rec.alias())))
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
	return LeaseChange{Leases: []LeaseView{ended.view()}}, true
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
			change.Ended = append(change.Ended, ended.words()+"; the alias is another lease's now")
			continue
		}
		change.Leases = append(change.Leases, ended.view())
	}
	return change, len(told) > 0
}
