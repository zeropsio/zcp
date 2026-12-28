package leases

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// Record is zcp's own record of a lease it holds. It carries the secret and
// what zcp needs to find its own leases again, and nothing that changes while
// the lease is held: whether it is parked is the orchestrator's, whether its
// checkout finished the container's, its dev servers its supervisor's. The
// container's hostname and stable number, the base a branch was cut from,
// AcquiredAt and the pool's service id are kept because the orchestrator cannot
// give them back. Fields only an older record has (parked, checkoutPending,
// notAnswering, devServers) are ignored and never written again. It is never a
// ServiceMeta.
//
// Its JSON is read by an older zcp running beside this one, which drops a field
// it does not know when it writes the record again.
type Record struct {
	HolderID string `json:"holderId,omitempty"`
	// CanDrop: only the reservation that created this record or the matching id
	// release may remove it. A record loaded by park or unpark retains a platform
	// loss.
	CanDrop           bool   `json:"-"`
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
	Combine      []StartHead          `json:"combine,omitempty"`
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

// StartHead is a branch a Draft carries and the commit it was cut at.
type StartHead struct {
	Branch string `json:"branch"`
	Head   string `json:"head"`
}

// Alias names the lease: its pool and the container's number.
func Alias(pool string, number int64) string {
	return pool + "-" + strconv.FormatInt(number, 10)
}

// Alias names the lease and its record.
func (r Record) Alias() string { return Alias(r.PoolHostname, r.ContainerNumber) }

// MatchesReleaseID reports whether a release that names the lease by id means
// this record: the Mate's by its holder, the agent's as MatchesTaskLeaseID.
func (r Record) MatchesReleaseID(id string) bool {
	if r.HolderID != "" {
		return r.HolderID == id
	}
	return r.MatchesTaskLeaseID(id)
}

// MatchesTaskLeaseID reports whether id is the agent's lease, its alias and when
// it was acquired, or the Mate's, its holder.
func (r Record) MatchesTaskLeaseID(id string) bool {
	if alias, acquiredAt, agentID := strings.Cut(id, "/"); agentID {
		return r.Alias() == alias && acquiredAt != "" && r.AcquiredAt == acquiredAt
	}
	return r.HolderID != "" && r.HolderID == id
}

// Crew is the crew whose worktree the Mate-held copy backs, "" for any other
// lease.
func (r Record) Crew() string {
	if r.HolderID == "" {
		return ""
	}
	handle, backs := strings.CutPrefix(r.Branch, "crewtree/")
	if !backs {
		return ""
	}
	return handle
}

// isOf is nil when r is a record of alias.
func (r Record) isOf(alias string) error {
	switch {
	case r.Alias() != alias:
		return fmt.Errorf("it records lease %q, not the one its name says", r.Alias())
	case platform.ValidateLeaseAlias(alias) != nil:
		return fmt.Errorf("alias %q is not <pool>-<number>", alias)
	}
	return nil
}

// SameLease reports whether both records are of one lease of one container by
// one holder: an alias comes back with another lease once its container is
// released and taken again.
func (r Record) SameLease(other Record) bool {
	return r.Lease == other.Lease && r.ContainerID == other.ContainerID && r.HolderID == other.HolderID
}
